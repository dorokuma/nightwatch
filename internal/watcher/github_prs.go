package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/netutil"
)

// DiscoveredPR is a normalized open PR emitted by GitHubPRPoller to the daemon control plane.
type DiscoveredPR struct {
	RepoID        string
	RemoteRepo    string
	PRNumber      int
	PRTitle       string
	PRAuthor      string
	PRAuthorAssoc string
	IsExternal    bool
	BaseBranch    string
	BaseSHA       string
	HeadBranch    string
	HeadSHA       string
	HTMLURL       string
	Labels        []string
	Draft         bool
}

// PRDiscoveryCallbacks delivers incremental PR discoveries and upstream-close confirmations.
type PRDiscoveryCallbacks interface {
	OnPRDiscovered(ctx context.Context, pr DiscoveredPR)
	OnPRClosedUpstream(ctx context.Context, repoID string, prNumber int)
}

// ListOpenTrackedPRs reports the PR numbers currently visible in the durable PR workflow table.
type ListOpenTrackedPRs func(repoID string) ([]int, error)

// GitHubPRPoller polls GitHub's open-PR list with ETag/304 short-circuit, bounded pagination,
// Draft/Label filtering, and double-check confirmation for upstream-closed PRs.
type GitHubPRPoller struct {
	RepoID        string
	RepoSlug      string
	APIURL        string
	Token         string
	IncludeDrafts bool
	Labels        []string
	IntervalDur   time.Duration
	Client        *http.Client
	Cursors       CursorStore
	Callbacks     PRDiscoveryCallbacks
	ListOpen      ListOpenTrackedPRs
}

func (w *GitHubPRPoller) Name() string { return "github_prs" }
func (w *GitHubPRPoller) Interval() time.Duration {
	if w.IntervalDur <= 0 {
		return 60 * time.Second
	}
	return w.IntervalDur
}

func (w *GitHubPRPoller) httpClient() *http.Client {
	if w.Client != nil {
		return w.Client
	}
	return &http.Client{Timeout: 12 * time.Second}
}

func (w *GitHubPRPoller) cursorKey() string {
	return fmt.Sprintf("watcher:github_prs:etag:%s", w.RepoID)
}

var linkNextRe = regexp.MustCompile(`<([^>]+)>;\s*rel="?next"?`)

// PollOnce executes one ETag-guarded pagination pass, emitting discoveries and confirmed closures.
func (w *GitHubPRPoller) PollOnce(ctx context.Context) (int, error) {
	if w.Callbacks == nil || strings.TrimSpace(w.RepoSlug) == "" {
		return 0, nil
	}
	base := strings.TrimRight(strings.TrimSpace(w.APIURL), "/")
	if base == "" {
		base = "https://api.github.com"
	}
	cursorKey := w.cursorKey()
	etag := ""
	if w.Cursors != nil {
		etag, _ = w.Cursors.GetWatcherCursor(cursorKey)
	}

	q := url.Values{}
	q.Set("state", "open")
	q.Set("per_page", "50")
	endpoint := fmt.Sprintf("%s/repos/%s/pulls?%s", base, w.RepoSlug, q.Encode())

	var (
		prs       []DiscoveredPR
		seen      = make(map[int]bool)
		page0ETag = ""
	)
	const maxPages = 5
	for page := 0; page < maxPages && endpoint != ""; page++ {
		// Only the first page's ETag is a valid cursor for the initial endpoint.
		reqETag := ""
		if page == 0 {
			reqETag = etag
		}
		body, respETag, next, status, err := w.fetchPage(ctx, endpoint, reqETag)
		if err != nil {
			return 0, err
		}
		if status == http.StatusNotModified {
			return 0, nil
		}
		if page == 0 && respETag != "" {
			page0ETag = respETag
		}
		var raw []githubPRPayload
		if err := json.Unmarshal(body, &raw); err != nil {
			return 0, fmt.Errorf("decode github pulls: %w", err)
		}
		for _, p := range raw {
			if p.Number <= 0 || seen[p.Number] {
				continue
			}
			seen[p.Number] = true
			if p.Draft && !w.IncludeDrafts {
				continue
			}
			normalized := normalizePR(w.RepoID, w.RepoSlug, p)
			if !w.matchesLabels(normalized.Labels) {
				continue
			}
			prs = append(prs, normalized)
		}
		endpoint = next
	}
	if page0ETag != "" && w.Cursors != nil {
		_ = w.Cursors.SetWatcherCursor(cursorKey, page0ETag, time.Now().UnixMilli())
	}
	complete := (endpoint == "")
	emitted := 0
	for _, pr := range prs {
		w.Callbacks.OnPRDiscovered(ctx, pr)
		emitted++
	}
	// Only when we observed a complete untruncated open-PR list may we double-check upstream closure.
	if complete && w.ListOpen != nil {
		tracked, err := w.ListOpen(w.RepoID)
		if err != nil {
			return emitted, err
		}
		for _, num := range tracked {
			if seen[num] {
				continue
			}
			closed, cErr := w.confirmClosedUpstream(ctx, base, num)
			if cErr != nil {
				return emitted, cErr
			}
			if closed {
				w.Callbacks.OnPRClosedUpstream(ctx, w.RepoID, num)
			}
		}
	}
	return emitted, nil
}

func (w *GitHubPRPoller) fetchPage(ctx context.Context, endpoint, etag string) ([]byte, string, string, int, error) {
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, "", "", 0, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "nightwatch-autopilot")
		if w.Token != "" {
			req.Header.Set("Authorization", "Bearer "+w.Token)
		}
		if etag != "" && attempt == 0 {
			req.Header.Set("If-None-Match", etag)
		}
		resp, err := w.httpClient().Do(req)
		if err != nil {
			return nil, "", "", 0, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotModified {
			return nil, resp.Header.Get("ETag"), "", resp.StatusCode, nil
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden && isRateLimited(body) {
			wait := retryAfterSeconds(resp.Header.Get("Retry-After"))
			if wait <= 0 {
				wait = time.Duration(attempt+1) * time.Second
			}
			if wait > 30*time.Second {
				wait = 30 * time.Second
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, "", "", 0, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return body, "", "", resp.StatusCode, fmt.Errorf("github pulls HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		next := resolveNextLink(resp.Header.Get("Link"), req.URL)
		return body, resp.Header.Get("ETag"), next, resp.StatusCode, nil
	}
	return nil, "", "", 0, errors.New("github pulls rate-limited after 3 attempts")
}

func (w *GitHubPRPoller) confirmClosedUpstream(ctx context.Context, base string, prNumber int) (bool, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d", base, w.RepoSlug, prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "nightwatch-autopilot")
	if w.Token != "" {
		req.Header.Set("Authorization", "Bearer "+w.Token)
	}
	resp, err := w.httpClient().Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("confirm pull #%d HTTP %d", prNumber, resp.StatusCode)
	}
	var single struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&single); err != nil {
		return false, err
	}
	return single.State == "closed", nil
}

func (w *GitHubPRPoller) matchesLabels(labels []string) bool {
	if len(w.Labels) == 0 {
		return true
	}
	for _, want := range w.Labels {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		for _, have := range labels {
			if strings.EqualFold(strings.TrimSpace(have), want) {
				return true
			}
		}
	}
	return false
}

type githubPRPayload struct {
	Number            int    `json:"number"`
	Title             string `json:"title"`
	Draft             bool   `json:"draft"`
	HTMLURL           string `json:"html_url"`
	AuthorAssociation string `json:"author_association"`
	User              struct {
		Login string `json:"login"`
	} `json:"user"`
	Base struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	Head struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func normalizePR(repoID, repoSlug string, p githubPRPayload) DiscoveredPR {
	labels := make([]string, 0, len(p.Labels))
	for _, l := range p.Labels {
		if n := strings.TrimSpace(l.Name); n != "" {
			labels = append(labels, n)
		}
	}
	assoc := strings.TrimSpace(p.AuthorAssociation)
	internalAssoc := strings.EqualFold(assoc, "OWNER") || strings.EqualFold(assoc, "MEMBER") || strings.EqualFold(assoc, "COLLABORATOR")
	baseFullName := strings.TrimSpace(p.Base.Repo.FullName)
	headFullName := strings.TrimSpace(p.Head.Repo.FullName)
	if baseFullName == "" {
		baseFullName = repoSlug
	}
	sameFork := headFullName == "" || strings.EqualFold(headFullName, baseFullName)
	isExternal := !internalAssoc || !sameFork
	return DiscoveredPR{
		RepoID:        repoID,
		RemoteRepo:    repoSlug,
		PRNumber:      p.Number,
		PRTitle:       p.Title,
		PRAuthor:      p.User.Login,
		PRAuthorAssoc: assoc,
		IsExternal:    isExternal,
		BaseBranch:    p.Base.Ref,
		BaseSHA:       p.Base.SHA,
		HeadBranch:    p.Head.Ref,
		HeadSHA:       p.Head.SHA,
		HTMLURL:       p.HTMLURL,
		Labels:        labels,
		Draft:         p.Draft,
	}
}

func nextLink(header string) string {
	for _, part := range strings.Split(header, ",") {
		if m := linkNextRe.FindStringSubmatch(part); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

// resolveNextLink accepts only same-origin (or relative-to-request) Link next URLs so
// Authorization: Bearer tokens can never be forwarded to a third-party host.
func resolveNextLink(header string, reqURL *url.URL) string {
	raw := nextLink(header)
	if raw == "" || reqURL == nil {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	candidate := parsed
	if !parsed.IsAbs() {
		candidate = reqURL.ResolveReference(parsed)
	}
	if !strings.EqualFold(candidate.Scheme, reqURL.Scheme) || !strings.EqualFold(candidate.Host, reqURL.Host) {
		return ""
	}
	return candidate.String()
}

func isRateLimited(body []byte) bool {
	s := strings.ToLower(string(body))
	return strings.Contains(s, "rate limit") || strings.Contains(s, "secondary rate")
}

func retryAfterSeconds(v string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return 0
}

// EnabledPRPollerRepos returns the repo IDs for which a GitHubPRPoller will be built,
// independent of callbacks or cursor stores. Used by the daemon startup banner so the
// "Proactive Watchers" list never miscounts the github_prs watcher.
func EnabledPRPollerRepos(cfg config.Config) []string {
	var out []string
	for _, repo := range cfg.EffectiveRepos() {
		if !repo.PRPoll.Enabled || !repo.IsEnabled() || strings.TrimSpace(repo.RemoteRepo) == "" {
			continue
		}
		out = append(out, repo.RepoID())
	}
	return out
}

// BuildPRPollers constructs GitHubPRPoller instances from [[repos.*]].pr_poll settings.
// The original BuildFromConfig signature remains unchanged for 100% backward compatibility.
func BuildPRPollers(cfg config.Config, cursors CursorStore, callbacks PRDiscoveryCallbacks, listOpen ListOpenTrackedPRs) []Watcher {
	if callbacks == nil {
		return nil
	}
	var out []Watcher
	for _, repo := range cfg.EffectiveRepos() {
		if !repo.PRPoll.Enabled || !repo.IsEnabled() {
			continue
		}
		slug := strings.TrimSpace(repo.RemoteRepo)
		if slug == "" {
			continue
		}
		token := cfg.ResolveGitHubReadToken(repo)
		var client *http.Client
		if len(cfg.Network.ProxyFallbackChain) > 0 {
			client = netutil.NewHTTPClient(cfg.Network.ProxyConfig(), 12*time.Second)
		}
		out = append(out, &GitHubPRPoller{
			RepoID:        repo.RepoID(),
			RepoSlug:      normalizeGitHubRepoSlug(slug),
			APIURL:        strings.TrimSpace(repo.PRPoll.APIBaseURL),
			Token:         token,
			IncludeDrafts: repo.PRPoll.IncludeDrafts,
			Labels:        repo.PRPoll.Labels,
			IntervalDur:   time.Duration(repo.PRPoll.IntervalSec) * time.Second,
			Client:        client,
			Cursors:       cursors,
			Callbacks:     callbacks,
			ListOpen:      listOpen,
		})
	}
	return out
}
