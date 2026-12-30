package release

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dorokuma/nightwatch/internal/netutil"
)

// ReleaseInfo summarizes a GitHub Release returned by the REST API.
type ReleaseInfo struct {
	ID        int64          `json:"id"`
	TagName   string         `json:"tag_name"`
	HTMLURL   string         `json:"html_url"`
	UploadURL string         `json:"upload_url"`
	Draft     bool           `json:"draft"`
	Assets    []ReleaseAsset `json:"assets"`
}

// ReleaseAsset describes one uploaded GitHub Release asset.
type ReleaseAsset struct {
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	SHA256             string `json:"sha256,omitempty"`
}

// GitHubClient talks to the GitHub Releases REST API using an explicit Write PAT and proxy fallback.
type GitHubClient struct {
	APIBaseURL string
	Token      string
	Client     *http.Client
}

// NewGitHubClient constructs a fail-closed GitHub Releases client with proxy fallback and no cross-host redirects.
func NewGitHubClient(apiBaseURL, token string, proxyCfg netutil.ProxyConfig) *GitHubClient {
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	if base == "" {
		base = "https://api.github.com"
	}
	cli := netutil.NewHTTPClient(proxyCfg, 60*time.Second)
	cli.CheckRedirect = func(*http.Request, []*http.Request) error {
		// Never follow redirects on authenticated API writes/uploads (prevents token leakage).
		return http.ErrUseLastResponse
	}
	return &GitHubClient{
		APIBaseURL: base,
		Token:      strings.TrimSpace(token),
		Client:     cli,
	}
}

func (c *GitHubClient) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *GitHubClient) setHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "nightwatch-release/0.2")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
}

// CreateRelease creates a GitHub Release for tag (idempotently fetching existing release on 422 already_exists).
func (c *GitHubClient) CreateRelease(ctx context.Context, remoteRepo, tag, name, body string) (ReleaseInfo, error) {
	slug, err := validateRemoteSlug(remoteRepo)
	if err != nil {
		return ReleaseInfo{}, err
	}
	payload := map[string]any{
		"tag_name": tag,
		"name":     name,
		"body":     body,
		"draft":    false,
	}
	raw, _ := json.Marshal(payload)
	endpoint := fmt.Sprintf("%s/repos/%s/releases", strings.TrimRight(c.APIBaseURL, "/"), slug)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return ReleaseInfo{}, err
	}
	c.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return ReleaseInfo{}, fmt.Errorf("create github release: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		var info ReleaseInfo
		if err := json.Unmarshal(respBody, &info); err != nil {
			return ReleaseInfo{}, fmt.Errorf("decode create release response: %w", err)
		}
		return info, nil
	}
	if resp.StatusCode == http.StatusUnprocessableEntity && strings.Contains(string(respBody), "already_exists") {
		return c.GetReleaseByTag(ctx, slug, tag)
	}
	return ReleaseInfo{}, fmt.Errorf("create github release status %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
}

// GetReleaseByTag fetches a GitHub Release by its exact tag name.
func (c *GitHubClient) GetReleaseByTag(ctx context.Context, remoteRepo, tag string) (ReleaseInfo, error) {
	slug, err := validateRemoteSlug(remoteRepo)
	if err != nil {
		return ReleaseInfo{}, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/releases/tags/%s", strings.TrimRight(c.APIBaseURL, "/"), slug, url.PathEscape(tag))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ReleaseInfo{}, err
	}
	c.setHeaders(req)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return ReleaseInfo{}, fmt.Errorf("get release by tag %s: %w", tag, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return ReleaseInfo{}, fmt.Errorf("get release by tag %s status %d: %s", tag, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var info ReleaseInfo
	if err := json.Unmarshal(respBody, &info); err != nil {
		return ReleaseInfo{}, fmt.Errorf("decode release response: %w", err)
	}
	return info, nil
}

// UploadReleaseAsset uploads a local file to a GitHub Release upload_url and returns its verified SHA-256.
func (c *GitHubClient) UploadReleaseAsset(ctx context.Context, uploadURLTemplate, assetPath string) (ReleaseAsset, error) {
	cleanUpload := strings.TrimSpace(uploadURLTemplate)
	if idx := strings.IndexByte(cleanUpload, '{'); idx >= 0 {
		cleanUpload = cleanUpload[:idx]
	}
	if err := validateUploadURLHost(c.APIBaseURL, cleanUpload); err != nil {
		return ReleaseAsset{}, err
	}
	f, err := os.OpenFile(assetPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ReleaseAsset{}, fmt.Errorf("open asset %s (no-follow): %w", assetPath, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ReleaseAsset{}, err
	}
	if !info.Mode().IsRegular() {
		return ReleaseAsset{}, fmt.Errorf("release asset %s is not a regular file", assetPath)
	}
	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return ReleaseAsset{}, err
	}
	sum := hex.EncodeToString(hasher.Sum(nil))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return ReleaseAsset{}, err
	}

	u, err := url.Parse(cleanUpload)
	if err != nil {
		return ReleaseAsset{}, fmt.Errorf("parse upload url: %w", err)
	}
	q := u.Query()
	q.Set("name", filepath.Base(assetPath))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), f)
	if err != nil {
		return ReleaseAsset{}, err
	}
	req.ContentLength = info.Size()
	c.setHeaders(req)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return ReleaseAsset{}, fmt.Errorf("upload release asset %s: %w", filepath.Base(assetPath), err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return ReleaseAsset{}, fmt.Errorf("upload release asset %s status %d: %s", filepath.Base(assetPath), resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var asset ReleaseAsset
	if err := json.Unmarshal(respBody, &asset); err != nil {
		return ReleaseAsset{}, fmt.Errorf("decode uploaded asset response: %w", err)
	}
	asset.SHA256 = sum
	return asset, nil
}

// WaitForCIReleaseAssets polls GetReleaseByTag until Mode B1 CI publishes expected assets (and optional checksums).
func (c *GitHubClient) WaitForCIReleaseAssets(ctx context.Context, remoteRepo, tag string, minAssets int, requireChecksums bool, pollInterval, timeout time.Duration) (ReleaseInfo, error) {
	if minAssets <= 0 {
		minAssets = 1
	}
	if pollInterval <= 0 {
		pollInterval = 5 * time.Second
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		info, err := c.GetReleaseByTag(ctx, remoteRepo, tag)
		if err == nil && !info.Draft && len(info.Assets) >= minAssets {
			if !requireChecksums || hasChecksumAsset(info.Assets) {
				return info, nil
			}
			lastErr = fmt.Errorf("release %s has %d assets but checksum asset not published yet", tag, len(info.Assets))
		} else if err != nil {
			lastErr = err
		} else {
			lastErr = fmt.Errorf("release %s pending CI assets (have=%d want>=%d draft=%t)", tag, len(info.Assets), minAssets, info.Draft)
		}
		if time.Now().After(deadline) {
			return ReleaseInfo{}, fmt.Errorf("timed out waiting for CI release %s: %w", tag, lastErr)
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ReleaseInfo{}, ctx.Err()
		case <-timer.C:
		}
	}
}

func hasChecksumAsset(assets []ReleaseAsset) bool {
	for _, a := range assets {
		upper := strings.ToUpper(strings.TrimSpace(a.Name))
		if upper == "SHA256SUMS" || upper == "SHA256SUMS.TXT" || strings.HasSuffix(upper, ".SHA256") {
			return true
		}
	}
	return false
}

func validateRemoteSlug(remote string) (string, error) {
	s := strings.TrimSpace(remote)
	s = strings.TrimSuffix(s, ".git")
	s = strings.TrimPrefix(s, "https://github.com/")
	s = strings.TrimPrefix(s, "http://github.com/")
	s = strings.TrimPrefix(s, "git@github.com:")
	parts := strings.Split(strings.Trim(s, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("invalid GitHub remote_repo slug %q", remote)
	}
	return parts[0] + "/" + parts[1], nil
}

func validateUploadURLHost(apiBase, uploadBase string) error {
	au, err := url.Parse(apiBase)
	if err != nil {
		return fmt.Errorf("parse api base url: %w", err)
	}
	uu, err := url.Parse(uploadBase)
	if err != nil || uu.Scheme == "" || uu.Host == "" {
		return errors.New("invalid release upload_url")
	}
	// Allow exact same host (for httptest / GHE) or official GitHub uploads host.
	if strings.EqualFold(au.Host, uu.Host) {
		return nil
	}
	if strings.EqualFold(au.Hostname(), "api.github.com") && strings.EqualFold(uu.Hostname(), "uploads.github.com") && uu.Scheme == "https" {
		return nil
	}
	return fmt.Errorf("refusing release asset upload to untrusted host %q (api host %q)", uu.Host, au.Host)
}
