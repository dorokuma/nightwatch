package visual

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	maxAuthorCandidateURLs = 6
	maxAuthorMediaURLs     = 2
)

var (
	mdImageRe     = regexp.MustCompile(`!\[[^\]]*\]\(\s*<?([^)\s>]+)`)
	mdLinkRe      = regexp.MustCompile(`\[[^\]]*\]\(\s*<?(https://[^)\s>]+)`)
	htmlImgSrcRe  = regexp.MustCompile(`(?i)<img\b[^>]*\bsrc\s*=\s*(?:"([^"]+)"|'([^']+)'|([^\s>]+))`)
	bareGHAssetRe = regexp.MustCompile(`(?i)https://github\.com/user-attachments/assets/[A-Za-z0-9._-]+`)
)

// lookupAuthorMediaIPs resolves hostnames for the SSRF guard; tests may stub it.
var lookupAuthorMediaIPs = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

type authorMediaCandidate struct {
	raw             string
	requireImageExt bool
}

// stripMarkdownCodeAndComments removes fenced Markdown code blocks (``` / ~~~) and HTML comments
// (including unclosed trailing <!-- comments) so invisible comment/code text cannot smuggle decoy media.
func stripMarkdownCodeAndComments(prBody string) string {
	normalized := strings.ReplaceAll(prBody, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	var kept []string
	var fenceChar byte
	var fenceLen int
	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if fenceLen == 0 {
			if c, n := countLeadingFence(trimmed); n >= 3 {
				rest := trimmed[n:]
				// Single-line fence such as ``` ![x](url) ``` or ~~~ <img ...> ~~~.
				if !(c == '`' && !strings.Contains(rest, strings.Repeat("`", n))) &&
					strings.Contains(rest, strings.Repeat(string(c), n)) {
					continue
				}
				fenceChar = c
				fenceLen = n
				continue
			}
			kept = append(kept, line)
			continue
		}
		if c, n := countLeadingFence(trimmed); c == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
			fenceChar = 0
			fenceLen = 0
		}
	}
	withoutCode := strings.Join(kept, "\n")
	var out strings.Builder
	s := withoutCode
	for {
		start := strings.Index(s, "<!--")
		if start < 0 {
			out.WriteString(s)
			break
		}
		out.WriteString(s[:start])
		end := strings.Index(s[start+4:], "-->")
		if end < 0 {
			// Unclosed HTML comment hides everything after it in GitHub Markdown rendering.
			break
		}
		s = s[start+4+end+3:]
	}
	return out.String()
}

func countLeadingFence(s string) (byte, int) {
	if len(s) == 0 || (s[0] != '`' && s[0] != '~') {
		return 0, 0
	}
	c := s[0]
	n := 0
	for n < len(s) && s[n] == c {
		n++
	}
	return c, n
}

func hasImagePathExt(urlPath string) bool {
	lower := strings.ToLower(strings.TrimSpace(urlPath))
	for _, ext := range []string{".png", ".jpg", ".jpeg", ".gif"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func hasUnsafeURLPath(raw string, u *url.URL) bool {
	if strings.Contains(raw, "\\") || u == nil {
		return true
	}
	lowerRawPath := strings.ToLower(u.RawPath)
	if strings.Contains(u.Path, "..") || strings.Contains(u.Path, "\\") ||
		strings.Contains(u.RawPath, "..") || strings.Contains(u.RawPath, "\\") ||
		strings.Contains(lowerRawPath, "%2e") || strings.Contains(lowerRawPath, "%5c") {
		return true
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// ExtractAuthorMediaURLs extracts up to 6 de-duplicated, strictly whitelisted HTTPS candidate
// image/GIF URLs from a PR description after stripping fenced code blocks and HTML comments.
func ExtractAuthorMediaURLs(prBody string) []string {
	if strings.TrimSpace(prBody) == "" {
		return nil
	}
	cleaned := stripMarkdownCodeAndComments(prBody)
	if strings.TrimSpace(cleaned) == "" {
		return nil
	}
	var candidates []authorMediaCandidate
	for _, m := range mdImageRe.FindAllStringSubmatch(cleaned, -1) {
		if len(m) > 1 {
			candidates = append(candidates, authorMediaCandidate{raw: m[1]})
		}
	}
	for _, m := range htmlImgSrcRe.FindAllStringSubmatch(cleaned, -1) {
		for i := 1; i < len(m); i++ {
			if strings.TrimSpace(m[i]) != "" {
				candidates = append(candidates, authorMediaCandidate{raw: m[i]})
				break
			}
		}
	}
	for _, loc := range mdLinkRe.FindAllStringSubmatchIndex(cleaned, -1) {
		if len(loc) < 4 || loc[2] < 0 {
			continue
		}
		if loc[0] > 0 && cleaned[loc[0]-1] == '!' {
			continue
		}
		candidates = append(candidates, authorMediaCandidate{
			raw:             cleaned[loc[2]:loc[3]],
			requireImageExt: true,
		})
	}
	for _, loc := range bareGHAssetRe.FindAllStringIndex(cleaned, -1) {
		if loc[0] > 0 {
			prev := cleaned[loc[0]-1]
			if prev == '(' || prev == '<' || prev == '"' || prev == '\'' {
				continue
			}
		}
		candidates = append(candidates, authorMediaCandidate{raw: cleaned[loc[0]:loc[1]]})
	}

	var out []string
	seen := make(map[string]bool)
	for _, cand := range candidates {
		clean := html.UnescapeString(strings.TrimSpace(cand.raw))
		normalized, ok := validateAuthorMediaSourceURLWithRule(clean, cand.requireImageExt)
		if !ok || seen[normalized] {
			continue
		}
		seen[normalized] = true
		out = append(out, normalized)
		if len(out) >= maxAuthorCandidateURLs {
			break
		}
	}
	return out
}

func validateAuthorMediaSourceURL(raw string) (string, bool) {
	return validateAuthorMediaSourceURLWithRule(raw, false)
}

// validateAuthorMediaSourceURLWithRule enforces HTTPS + strict GitHub attachment host whitelist
// + path traversal rejection + image extension rules on [text](url) and raw.githubusercontent.com.
func validateAuthorMediaSourceURLWithRule(raw string, requireImageExt bool) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || hasUnsafeURLPath(raw, u) {
		return "", false
	}
	if !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Host == "" || u.Port() != "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "user-images.githubusercontent.com", "private-user-images.githubusercontent.com":
		if strings.TrimSpace(u.Path) == "" || u.Path == "/" {
			return "", false
		}
		if requireImageExt && !hasImagePathExt(u.Path) {
			return "", false
		}
	case "raw.githubusercontent.com":
		if strings.TrimSpace(u.Path) == "" || u.Path == "/" || !hasImagePathExt(u.Path) {
			return "", false
		}
	case "github.com":
		rest := strings.TrimPrefix(u.Path, "/user-attachments/assets/")
		if !strings.HasPrefix(u.Path, "/user-attachments/assets/") || len(rest) == 0 {
			return "", false
		}
		if requireImageExt && !hasImagePathExt(u.Path) {
			return "", false
		}
	default:
		return "", false
	}
	return u.String(), true
}

func validateAuthorMediaFetchURL(raw string) (*url.URL, error) {
	return validateAuthorMediaFetchURLWithContext(context.Background(), raw, false)
}

// validateAuthorMediaFetchURLWithContext applies the redirect/fetch whitelist (GitHub + GitHub AWS
// S3 asset hosts), rejects path traversal, and blocks loopback/private/CGNAT/unspecified/Fake-IP
// targets (tolerating local Fake-IP 198.18.0.0/15 DNS answers only when allowProxiedFakeIP is true
// because an explicit proxy will resolve the allowlisted public HTTPS hostname itself).
func validateAuthorMediaFetchURLWithContext(ctx context.Context, raw string, allowProxiedFakeIP bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if hasUnsafeURLPath(raw, u) {
		return nil, fmt.Errorf("附件链接路径包含非法跳转")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("仅允许 HTTPS 附件链接")
	}
	if u.User != nil {
		return nil, fmt.Errorf("附件链接不得携带用户信息")
	}
	if u.Host == "" || u.Port() != "" {
		return nil, fmt.Errorf("附件链接主机或端口不合法")
	}
	host := strings.ToLower(u.Hostname())
	allowed := false
	switch {
	case host == "github.com":
		if !strings.HasPrefix(u.Path, "/user-attachments/assets/") || len(strings.TrimPrefix(u.Path, "/user-attachments/assets/")) == 0 {
			return nil, fmt.Errorf("github.com 仅允许 /user-attachments/assets/ 附件路径")
		}
		allowed = true
	case strings.HasSuffix(host, ".githubusercontent.com"):
		if strings.TrimSpace(u.Path) == "" || u.Path == "/" {
			return nil, fmt.Errorf("附件链接缺少资源路径")
		}
		allowed = true
	case strings.HasPrefix(host, "github-production-user-asset-") && strings.HasSuffix(host, ".s3.amazonaws.com"):
		if strings.TrimSpace(u.Path) == "" || u.Path == "/" {
			return nil, fmt.Errorf("附件链接缺少资源路径")
		}
		allowed = true
	}
	if !allowed {
		return nil, fmt.Errorf("附件域名 %q 不在白名单内", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedMediaIP(ip) {
			return nil, fmt.Errorf("拒绝回环或私网附件地址 %q", host)
		}
		return u, nil
	}
	addrs, lerr := lookupAuthorMediaIPs(ctx, host)
	if lerr != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("无法解析附件域名 %q", host)
	}
	for _, addr := range addrs {
		if isBlockedMediaIP(addr.IP) {
			if allowProxiedFakeIP && isFakeBenchmarkIP(addr.IP) {
				continue
			}
			return nil, fmt.Errorf("拒绝回环或私网附件地址 %q", host)
		}
	}
	return u, nil
}

func isFakeBenchmarkIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		return v4[0] == 198 && (v4[1]&0xfe) == 18
	}
	return false
}

func isBlockedMediaIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 0 {
			return true
		}
		// Carrier-Grade NAT 100.64.0.0/10.
		if v4[0] == 100 && (v4[1]&0xc0) == 64 {
			return true
		}
		// RFC 2544 benchmark / Fake-IP 198.18.0.0/15.
		if v4[0] == 198 && (v4[1]&0xfe) == 18 {
			return true
		}
		if v4[0] == 255 && v4[1] == 255 && v4[2] == 255 && v4[3] == 255 {
			return true
		}
		ip = v4
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast()
}

func canonicalProxyDialAddr(pu *url.URL) string {
	if pu == nil || pu.Host == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(pu.Host); err == nil {
		return pu.Host
	}
	port := "80"
	if strings.EqualFold(pu.Scheme, "https") {
		port = "443"
	}
	return net.JoinHostPort(pu.Host, port)
}

func usesExplicitProxy(rt http.RoundTripper, req *http.Request) bool {
	if req == nil {
		return false
	}
	var tr *http.Transport
	switch typed := rt.(type) {
	case nil:
		tr, _ = http.DefaultTransport.(*http.Transport)
	case *http.Transport:
		tr = typed
	default:
		return false
	}
	if tr == nil || tr.Proxy == nil {
		return false
	}
	pu, err := tr.Proxy(req)
	return err == nil && pu != nil
}

// wrapAuthorMediaTransport clones *http.Transport and enforces dial-time IP validation on direct
// connections (defeating DNS Rebinding TOCTOU by dialing only already-validated public IP literals),
// while letting explicit HTTP/HTTPS proxy connections dial their configured proxy endpoint.
func wrapAuthorMediaTransport(baseRT http.RoundTripper) http.RoundTripper {
	var origTr *http.Transport
	switch typed := baseRT.(type) {
	case nil:
		origTr, _ = http.DefaultTransport.(*http.Transport)
	case *http.Transport:
		origTr = typed
	default:
		return baseRT
	}
	if origTr == nil {
		return baseRT
	}
	tr := origTr.Clone()
	origProxy := tr.Proxy
	var proxyAddrs sync.Map
	if origProxy != nil {
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			pu, err := origProxy(req)
			if err == nil && pu != nil {
				if addr := canonicalProxyDialAddr(pu); addr != "" {
					proxyAddrs.Store(addr, true)
				}
			}
			return pu, err
		}
	}
	origDial := tr.DialContext
	if origDial == nil {
		origDial = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	tr.DialContext = func(dCtx context.Context, network, addr string) (net.Conn, error) {
		if _, isProxy := proxyAddrs.Load(addr); isProxy {
			return origDial(dCtx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip := net.ParseIP(host); ip != nil {
			if isBlockedMediaIP(ip) {
				return nil, fmt.Errorf("拒绝直连回环或私网附件地址 %q", host)
			}
			return origDial(dCtx, network, addr)
		}
		addrs, err := lookupAuthorMediaIPs(dCtx, host)
		if err != nil || len(addrs) == 0 {
			return nil, fmt.Errorf("无法解析附件域名 %q", host)
		}
		for _, a := range addrs {
			if isBlockedMediaIP(a.IP) {
				return nil, fmt.Errorf("拒绝直连回环或私网附件地址 %q", host)
			}
		}
		var lastErr error
		for _, a := range addrs {
			conn, dialErr := origDial(dCtx, network, net.JoinHostPort(a.IP.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("无法连接附件域名 %q", host)
		}
		return nil, lastErr
	}
	return tr
}

// FetchAuthorMedia downloads up to 2 whitelisted author-provided images/GIFs with a hardened
// redirect policy (max 3 hops, HTTPS + GitHub/S3 whitelist per hop, Jar=nil, credentials never
// sent, loopback/private/CGNAT/Fake-IP rejected with dial-time DNS rebinding protection),
// magic-number validation, bounded size, and atomic writes.
func FetchAuthorMedia(ctx context.Context, httpClient *http.Client, urls []string, dstDir string, prNumber int) ([]Artifact, error) {
	if len(urls) == 0 {
		return nil, nil
	}
	base := httpClient
	if base == nil {
		base = &http.Client{Timeout: 20 * time.Second}
	}
	clone := *base
	clone.Jar = nil
	clone.Transport = wrapAuthorMediaTransport(base.Transport)
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 3 {
			return errors.New("附件重定向次数超过上限")
		}
		proxied := usesExplicitProxy(base.Transport, req)
		if _, err := validateAuthorMediaFetchURLWithContext(req.Context(), req.URL.String(), proxied); err != nil {
			return err
		}
		req.Header.Del("Authorization")
		req.Header.Del("Proxy-Authorization")
		req.Header.Del("Cookie")
		return nil
	}
	var artifacts []Artifact
	var firstErr error
	noteErr := func(e error) {
		if e != nil && firstErr == nil {
			firstErr = e
		}
	}
	for _, raw := range urls {
		if len(artifacts) >= maxAuthorMediaURLs {
			break
		}
		if ctx.Err() != nil {
			noteErr(ctx.Err())
			break
		}
		cleanedRaw := html.UnescapeString(strings.TrimSpace(raw))
		probeReq, rerr := http.NewRequestWithContext(ctx, http.MethodGet, cleanedRaw, nil)
		proxied := rerr == nil && usesExplicitProxy(base.Transport, probeReq)
		u, verr := validateAuthorMediaFetchURLWithContext(ctx, cleanedRaw, proxied)
		if verr != nil {
			noteErr(verr)
			continue
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if rerr != nil {
			noteErr(rerr)
			continue
		}
		req.Header.Set("User-Agent", "nightwatch-visual/0.3")
		req.Header.Set("Accept", "image/png,image/jpeg,image/gif")
		resp, derr := clone.Do(req)
		if derr != nil {
			noteErr(derr)
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxGIFBytes+1))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			noteErr(fmt.Errorf("下载作者附件 HTTP %d", resp.StatusCode))
			continue
		}
		if readErr != nil {
			noteErr(readErr)
			continue
		}
		if int64(len(data)) > MaxGIFBytes {
			noteErr(errors.New("作者附件超过 8 MiB 上限"))
			continue
		}
		ext, kind, merr := detectAuthorMediaType(data)
		if merr != nil {
			noteErr(merr)
			continue
		}
		limit := int64(MaxPhotoBytes)
		if ext == ".gif" {
			limit = MaxGIFBytes
		}
		if int64(len(data)) > limit {
			noteErr(fmt.Errorf("作者附件超过大小上限（%d 字节）", limit))
			continue
		}
		outName := fmt.Sprintf("author-%02d%s", len(artifacts)+1, ext)
		if _, werr := writeArtifactAtomic(dstDir, outName, data); werr != nil {
			noteErr(werr)
			continue
		}
		caption := fmt.Sprintf("作者实拍效果图（PR #%d）", prNumber)
		if kind == "animation" {
			caption = fmt.Sprintf("作者演示动图（PR #%d）", prNumber)
		}
		sum := sha256.Sum256(data)
		artifacts = append(artifacts, Artifact{
			Kind:     kind,
			Filename: outName,
			Caption:  caption,
			Source:   "author",
			SHA256:   hex.EncodeToString(sum[:]),
			Bytes:    int64(len(data)),
		})
	}
	if len(artifacts) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return artifacts, firstErr
}

func detectAuthorMediaType(data []byte) (ext, kind string, err error) {
	if len(data) >= len(pngMagic) && bytes.Equal(data[:len(pngMagic)], pngMagic) {
		return ".png", "photo", nil
	}
	if len(data) >= 6 && (bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a"))) {
		return ".gif", "animation", nil
	}
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return ".jpg", "photo", nil
	}
	return "", "", errors.New("附件不是合法的 PNG/JPEG/GIF 图片")
}
