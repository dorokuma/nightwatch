package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/netutil"
	"github.com/dorokuma/nightwatch/internal/sandbox"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/visual"
)

const maxVisualArtifactsPerAudit = 4

// normalizeGitHubRemoteSlug normalizes owner/repo, owner/repo.git, HTTPS GitHub URLs, and
// git@github.com:owner/repo(.git) SSH remotes into a strict two-segment "owner/repo" slug.
func normalizeGitHubRemoteSlug(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	switch {
	case strings.Contains(s, "://"):
		idx := strings.Index(s, "://")
		rest := s[idx+3:]
		if at := strings.Index(rest, "@"); at >= 0 {
			rest = rest[at+1:]
		}
		if slash := strings.Index(rest, "/"); slash >= 0 {
			s = rest[slash+1:]
		} else {
			return ""
		}
	case strings.HasPrefix(s, "git@"):
		rest := strings.TrimPrefix(s, "git@")
		if colon := strings.Index(rest, ":"); colon >= 0 {
			s = rest[colon+1:]
		} else {
			return ""
		}
	}
	s = strings.Trim(s, "/")
	if len(s) >= 4 && strings.EqualFold(s[len(s)-4:], ".git") {
		s = s[:len(s)-4]
	}
	s = strings.Trim(s, "/")
	owner, repoName, ok := strings.Cut(s, "/")
	if !ok || strings.Contains(repoName, "/") {
		return ""
	}
	if !isSafeGitHubSlugSegment(owner) || !isSafeGitHubSlugSegment(repoName) {
		return ""
	}
	return owner + "/" + repoName
}

func isSafeGitHubSlugSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "..") {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// githubPRBodyFetcher reads a PR description body through the read-only GitHub API using the
// read PAT resolved by the daemon (or unauthenticated for public repositories). It never follows
// redirects (preventing token downgrade/leakage) and never logs or returns credentials.
type githubPRBodyFetcher struct {
	client *http.Client
}

func (f githubPRBodyFetcher) FetchPRBody(ctx context.Context, repo config.RepoTargetConfig, prNumber int, readToken string) (string, error) {
	slug := normalizeGitHubRemoteSlug(repo.RemoteRepo)
	if slug == "" || prNumber <= 0 {
		return "", nil
	}
	base := strings.TrimRight(strings.TrimSpace(repo.PRPoll.APIBaseURL), "/")
	if base == "" {
		base = "https://api.github.com"
	}
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d", base, slug, prNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	if token := strings.TrimSpace(readToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "nightwatch-pr-audit")
	baseClient := f.client
	if baseClient == nil {
		baseClient = &http.Client{Timeout: 12 * time.Second}
	}
	clone := *baseClient
	clone.Jar = nil
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := clone.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("github pull body HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", err
	}
	return payload.Body, nil
}

// buildVisualArtifacts produces visual evidence for one audit generation in strict priority and
// 4-slot budget order:
//  1. preview_cmd real-device capture (trusted host command; >=4 short-circuits);
//  2. author-provided PR description images/GIFs (only when <4 slots used);
//  3. schematic before/after PNG + looping interaction.mp4 (or .gif fallback) when no trusted preview exists and
//     either no author screenshots exist OR the PR is external (anti-masking; external author
//     images cap at 1 so the PNG+animation storyboard pair is never truncated);
//  4. real SVG icon diff rendering filling only remaining slots.
//
// Every failure degrades to a Markdown note and NEVER blocks the audit or pollutes MustFix.
func (o *Orchestrator) buildVisualArtifacts(ctx context.Context, wf store.PRWorkflow, repo config.RepoTargetConfig, st *sandbox.Stage, wtDir string, env []string, touched []string, readToken string, report *AuditReport) {
	if report == nil {
		return
	}
	wfBaseDir := o.Cfg.PRVisualsDirFor(wf.WorkflowID)
	dstDir := o.Cfg.PRVisualsGenDirFor(wf.WorkflowID, wf.FencingToken)
	if wfBaseDir == "" || dstDir == "" {
		report.VisualNotes = append(report.VisualNotes, "未生成可视化预览：工作流编号不合法。")
		return
	}
	if err := resetVisualsDir(dstDir); err != nil {
		report.VisualNotes = append(report.VisualNotes, "未生成可视化预览：无法准备输出目录。")
		return
	}
	pruneOlderVisualGenerations(wfBaseDir, wf.FencingToken)

	redactValues := o.Cfg.CollectSecretValues()
	note := func(prefix string, err error) {
		if err == nil {
			return
		}
		msg := strings.TrimSpace(gate.ScrubSecrets(err.Error(), redactValues))
		if msg == "" {
			msg = "未知错误"
		}
		report.VisualNotes = append(report.VisualNotes, prefix+"："+msg)
	}

	var previewArts []visual.Artifact
	hasTrustedPreview := false

	// Priority 1: host-configured real-device preview command.
	if cmdStr := strings.TrimSpace(repo.Audit.PreviewCmd); cmdStr != "" {
		arts, err := visual.RunPreviewCmd(ctx, o.Sandbox, st, cmdStr, dstDir, repo.Name, wf.PRNumber)
		previewArts = append(previewArts, arts...)
		if len(previewArts) > 0 {
			hasTrustedPreview = true
		}
		note("实机出图命令未生成可用截图，已跳过", err)
	}
	if len(previewArts) >= maxVisualArtifactsPerAudit {
		planned := previewArts[:maxVisualArtifactsPerAudit]
		pruneUnselectedVisualFiles(dstDir, planned)
		report.VisualArtifacts = planned
		return
	}

	// Priority 2: author-provided images/GIFs from the PR description (only when <4 slots used).
	var authorArts []visual.Artifact
	body := ""
	customAPIBase := strings.TrimRight(strings.TrimSpace(repo.PRPoll.APIBaseURL), "/")
	hasLiveGitHubPoll := strings.TrimSpace(readToken) != "" || repo.PRPoll.Enabled ||
		(customAPIBase != "" && !strings.EqualFold(customAPIBase, "https://api.github.com"))
	if o.PRBodyFetcher != nil {
		if b, err := o.PRBodyFetcher.FetchPRBody(ctx, repo, wf.PRNumber, readToken); err == nil {
			body = b
		}
	} else if normalizeGitHubRemoteSlug(repo.RemoteRepo) != "" && hasLiveGitHubPoll {
		fetcher := githubPRBodyFetcher{client: netutil.NewHTTPClient(o.Cfg.Network.ProxyConfig(), 12*time.Second)}
		if b, err := fetcher.FetchPRBody(ctx, repo, wf.PRNumber, readToken); err == nil {
			body = b
		}
	}
	if urls := visual.ExtractAuthorMediaURLs(body); len(urls) > 0 {
		client := o.VisualHTTPClient
		if client == nil {
			client = netutil.NewHTTPClient(o.Cfg.Network.ProxyConfig(), 20*time.Second)
		}
		arts, _ := visual.FetchAuthorMedia(ctx, client, urls, dstDir, wf.PRNumber)
		authorArts = append(authorArts, arts...)
	}

	// Priority 3: schematic storyboard fallback + external-PR anti-masking.
	var storyboardArts []visual.Artifact
	if !hasTrustedPreview && report.VisualStoryboard != nil && (len(authorArts) == 0 || wf.IsExternal) {
		arts, err := visual.RenderStoryboardMedia(ctx, o.Sandbox, *report.VisualStoryboard, dstDir, repo.Name, wf.PRNumber)
		if len(arts) > maxVisualArtifactsPerAudit {
			arts = arts[:maxVisualArtifactsPerAudit]
		}
		storyboardArts = append(storyboardArts, arts...)
		note("代码分镜示意图生成未完整成功，已跳过部分内容", err)
		if wf.IsExternal && len(authorArts) > 0 && len(storyboardArts) > 0 {
			maxAuthorKeep := maxVisualArtifactsPerAudit - len(storyboardArts)
			if maxAuthorKeep > 1 {
				maxAuthorKeep = 1
			}
			if maxAuthorKeep < 0 {
				maxAuthorKeep = 0
			}
			if len(authorArts) > maxAuthorKeep {
				authorArts = authorArts[:maxAuthorKeep]
			}
		}
	}

	var planned []visual.Artifact
	planned = append(planned, previewArts...)
	if rem := maxVisualArtifactsPerAudit - len(planned); rem > 0 && len(authorArts) > 0 {
		if len(authorArts) > rem {
			authorArts = authorArts[:rem]
		}
		planned = append(planned, authorArts...)
	}
	if rem := maxVisualArtifactsPerAudit - len(planned); rem > 0 && len(storyboardArts) > 0 {
		if len(storyboardArts) > rem {
			storyboardArts = storyboardArts[:rem]
		}
		planned = append(planned, storyboardArts...)
	}

	// Priority 4: real SVG icon diff rendering fills only remaining slots so storyboard animations are never cut off.
	if remaining := maxVisualArtifactsPerAudit - len(planned); remaining > 0 {
		baseSHA := strings.TrimSpace(wf.BaseSHA)
		if baseSHA == "" && strings.TrimSpace(wf.BaseBranch) != "" {
			if resolved, rerr := gitOutput(ctx, wtDir, env, "rev-parse", strings.TrimSpace(wf.BaseBranch)); rerr == nil {
				baseSHA = strings.TrimSpace(resolved)
			}
		}
		if arts, err := visual.RenderChangedSVGsLimit(ctx, o.Sandbox, repo.Path, wtDir, env, baseSHA, wf.PRHeadSHA, touched, dstDir, remaining); len(arts) > 0 || err != nil {
			if len(arts) > remaining {
				arts = arts[:remaining]
			}
			planned = append(planned, arts...)
			if err != nil {
				prefix := "真实图标渲染失败，已跳过"
				if len(arts) > 0 {
					prefix = "部分真实图标渲染失败，已跳过"
				}
				note(prefix, err)
			}
		}
	}

	if len(planned) > maxVisualArtifactsPerAudit {
		planned = planned[:maxVisualArtifactsPerAudit]
	}
	pruneUnselectedVisualFiles(dstDir, planned)
	report.VisualArtifacts = planned
}

func pruneOlderVisualGenerations(wfBaseDir string, currentToken int64) {
	if currentToken <= 0 {
		return
	}
	entries, err := os.ReadDir(wfBaseDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "f") || len(name) < 2 {
			continue
		}
		tok, perr := strconv.ParseInt(name[1:], 10, 64)
		if perr != nil || tok < 0 || tok >= currentToken {
			continue
		}
		_ = os.RemoveAll(filepath.Join(wfBaseDir, name))
	}
}

func pruneUnselectedVisualFiles(dstDir string, selected []visual.Artifact) {
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		return
	}
	keep := make(map[string]bool, len(selected))
	for _, art := range selected {
		keep[art.Filename] = true
	}
	for _, entry := range entries {
		name := entry.Name()
		if keep[name] || strings.HasPrefix(name, ".sent-") {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dstDir, name))
	}
}

// resetVisualsDir atomically swaps in a fresh 0700 directory, removing all previous-generation
// files without swallowing rename/stat errors or leaking temporary staging directories on error.
func resetVisualsDir(dstDir string) error {
	parent := filepath.Dir(dstDir)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	var stagedOld string
	var tmpDir string
	defer func() {
		if tmpDir != "" {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if _, err := os.Lstat(dstDir); err == nil {
		tmp, terr := os.MkdirTemp(parent, ".old-")
		if terr != nil {
			return terr
		}
		tmpDir = tmp
		stagedOld = filepath.Join(tmp, "prev")
		if rerr := os.Rename(dstDir, stagedOld); rerr != nil {
			if !errors.Is(rerr, os.ErrNotExist) {
				return rerr
			}
			stagedOld = ""
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		if stagedOld != "" {
			_ = os.Rename(stagedOld, dstDir)
		}
		return err
	}
	if err := os.Chmod(dstDir, 0o700); err != nil {
		_ = os.RemoveAll(dstDir)
		if stagedOld != "" {
			_ = os.Rename(stagedOld, dstDir)
		}
		return err
	}
	return nil
}

func visualSourceZH(source string) string {
	switch strings.TrimSpace(source) {
	case "preview_cmd":
		return "实机截图"
	case "author":
		return "作者实拍"
	case "svg_diff":
		return "真实图标渲染"
	case "storyboard":
		return "代码分镜示意图"
	default:
		return source
	}
}
