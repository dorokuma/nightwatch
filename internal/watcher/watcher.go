package watcher

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/netutil"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

// CursorStore persists watcher checkpoints in SQLite WAL so proactive watchers resume cleanly across daemon restarts.
type CursorStore interface {
	GetWatcherCursor(key string) (string, bool)
	SetWatcherCursor(key, value string, nowMs int64) error
}

// EventEmitter feeds discovered faults directly into Nightwatch's 5-layer anti-loop funnel.
type EventEmitter func(ctx context.Context, provider string, ev ingest.TriggerEvent) error

// Watcher is a zero-human proactive sensor that continuously monitors repository health, logs, or remote CI.
type Watcher interface {
	Name() string
	Interval() time.Duration
	PollOnce(ctx context.Context) (emitted int, err error)
}

// BuildFromConfig instantiates all enabled proactive watchers for every enabled repository.
func BuildFromConfig(cfg config.Config, wt *worktree.Manager, cursors CursorStore, emit EventEmitter) []Watcher {
	var out []Watcher
	for _, repo := range cfg.EffectiveRepos() {
		repoID := repo.RepoID()
		rc := cfg
		if effCfg, err := cfg.RuntimeConfigForRepo(repoID); err == nil {
			rc = effCfg
		}
		wcfg := rc.Watchers
		worktreesRoot := cfg.WorktreesRootFor(repoID)

		if wcfg.HealthProbe.Enabled {
			cmd := strings.TrimSpace(wcfg.HealthProbe.Command)
			if cmd == "" {
				cmd = rc.Gate.VerifyCmd
			}
			branch := strings.TrimSpace(wcfg.HealthProbe.Branch)
			if branch == "" {
				branch = repo.DefaultBranch
			}
			out = append(out, &HealthProbeWatcher{
				RepoID:           repoID,
				RepoPath:         repo.Path,
				WorktreesRoot:    worktreesRoot,
				Branch:           branch,
				SetupCmd:         rc.Worktree.SetupCmd,
				Command:          cmd,
				PassthroughEnv:   rc.Worktree.PassthroughEnv,
				OnlyOnHeadChange: wcfg.HealthProbe.OnlyOnHeadChange,
				IntervalDur:      time.Duration(wcfg.HealthProbe.IntervalSec) * time.Second,
				Timeout:          time.Duration(rc.Gate.TimeoutSec) * time.Second,
				Worktree:         wt,
				Cursors:          cursors,
				Emit:             emit,
			})
		}
		if wcfg.LogTail.Enabled && len(wcfg.LogTail.Paths) > 0 && (!cfg.IsMultiRepo() || (repo.Watchers != nil && len(repo.Watchers.LogTail.Paths) > 0)) {
			branch := strings.TrimSpace(wcfg.LogTail.Branch)
			if branch == "" {
				branch = repo.DefaultBranch
			}
			rawPaths := make([]string, 0, len(wcfg.LogTail.Paths))
			paths := make([]string, 0, len(wcfg.LogTail.Paths))
			for _, p := range wcfg.LogTail.Paths {
				rawPaths = append(rawPaths, p)
				if !filepath.IsAbs(p) {
					p = filepath.Join(repo.Path, p)
				}
				paths = append(paths, p)
			}
			out = append(out, &LogTailWatcher{
				RepoID:            repoID,
				RepoPath:          repo.Path,
				Branch:            branch,
				Paths:             paths,
				RawPaths:          rawPaths,
				ErrorPattern:      wcfg.LogTail.ErrorPattern,
				IntervalDur:       time.Duration(wcfg.LogTail.IntervalSec) * time.Second,
				AllowLegacyCursor: !cfg.IsMultiRepo(),
				Cursors:           cursors,
				Emit:              emit,
			})
		}
		if wcfg.GitHubActions.Enabled {
			repoSlug := ""
			switch {
			case !cfg.IsMultiRepo():
				repoSlug = strings.TrimSpace(wcfg.GitHubActions.Repo)
				if repoSlug == "" {
					repoSlug = strings.TrimSpace(repo.RemoteRepo)
				}
			case repo.Watchers != nil && strings.TrimSpace(repo.Watchers.GitHubActions.Repo) != "":
				repoSlug = strings.TrimSpace(repo.Watchers.GitHubActions.Repo)
			case strings.TrimSpace(cfg.Watchers.GitHubActions.Repo) == "":
				repoSlug = strings.TrimSpace(repo.RemoteRepo)
			default:
				// Global github_actions.repo is a single target in multi-repo mode; never fan it out
				// to unrelated repositories that did not explicitly override it.
				remote := strings.TrimSpace(repo.RemoteRepo)
				if remote != "" && strings.EqualFold(normalizeGitHubRepoSlug(remote), normalizeGitHubRepoSlug(cfg.Watchers.GitHubActions.Repo)) {
					repoSlug = remote
				}
			}
			repoSlug = normalizeGitHubRepoSlug(repoSlug)
			if repoSlug != "" {
				out = append(out, &GitHubActionsPoller{
					RepoID:            repoID,
					RepoPath:          repo.Path,
					RepoSlug:          repoSlug,
					Branch:            strings.TrimSpace(wcfg.GitHubActions.Branch),
					Token:             strings.TrimSpace(wcfg.GitHubActions.Token),
					APIBaseURL:        strings.TrimSpace(wcfg.GitHubActions.APIBaseURL),
					IntervalDur:       time.Duration(wcfg.GitHubActions.IntervalSec) * time.Second,
					AllowLegacyCursor: !cfg.IsMultiRepo(),
					Cursors:           cursors,
					Emit:              emit,
				})
				if len(cfg.Network.ProxyFallbackChain) > 0 {
					last := out[len(out)-1].(*GitHubActionsPoller)
					last.Client = netutil.NewHTTPClient(cfg.Network.ProxyConfig(), 12*time.Second)
				}
			}
		}
	}
	return out
}

// RunLoop executes a single Watcher on its configured interval until ctx is canceled.
func RunLoop(ctx context.Context, w Watcher) {
	if w == nil {
		return
	}
	interval := w.Interval()
	if interval < 2*time.Second {
		interval = 2 * time.Second
	}
	// Run an initial probe promptly after daemon boot.
	_, _ = w.PollOnce(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = w.PollOnce(ctx)
		}
	}
}

// --- 1. HealthProbeWatcher (Zero-Webhook Local CI/Health Sensor) ---

type HealthProbeWatcher struct {
	RepoID           string
	RepoPath         string
	WorktreesRoot    string
	Branch           string
	SetupCmd         string
	Command          string
	PassthroughEnv   []string
	OnlyOnHeadChange bool
	IntervalDur      time.Duration
	Timeout          time.Duration
	Worktree         *worktree.Manager
	Cursors          CursorStore
	Emit             EventEmitter
}

func (w *HealthProbeWatcher) Name() string { return "health_probe" }
func (w *HealthProbeWatcher) Interval() time.Duration {
	if w.IntervalDur <= 0 {
		return 120 * time.Second
	}
	return w.IntervalDur
}

func (w *HealthProbeWatcher) PollOnce(ctx context.Context) (int, error) {
	if w.Worktree == nil || w.Emit == nil || strings.TrimSpace(w.Command) == "" {
		return 0, nil
	}
	headSHA, err := w.Worktree.ResolveHeadSHA(ctx, w.RepoPath, w.Branch)
	if err != nil || headSHA == "" {
		return 0, err
	}
	cursorKey := fmt.Sprintf("watcher:health_probe:%s:%s", w.RepoID, w.Branch)
	if w.OnlyOnHeadChange && w.Cursors != nil {
		if prev, ok := w.Cursors.GetWatcherCursor(cursorKey); ok && prev == headSHA {
			return 0, nil
		}
	}

	short := headSHA
	if len(short) > 7 {
		short = short[:7]
	}
	res, runErr := w.Worktree.VerifyCommitInEphemeralWorktree(
		ctx, w.RepoPath, w.WorktreesRoot, "probe-"+short, headSHA, w.SetupCmd, w.Command, w.Timeout, w.PassthroughEnv...,
	)
	if runErr != nil && res.Combined == "" {
		// NEVER advance cursor on infrastructure/worktree error so the same HEAD will be retried!
		return 0, runErr
	}
	if res.ExitCode == 0 {
		if w.Cursors != nil {
			_ = w.Cursors.SetWatcherCursor(cursorKey, headSHA, time.Now().UnixMilli())
		}
		return 0, nil
	}

	ev := ingest.TriggerEvent{
		SourceKind: "health_probe",
		RepoID:     w.RepoID,
		RepoRoot:   w.RepoPath,
		Branch:     w.Branch,
		CommitSHA:  headSHA,
		Actor:      "system:health_probe",
		Title:      fmt.Sprintf("Health probe failed (%s) on %s@%s", w.Command, w.Branch, short),
		RawLog:     res.Combined,
	}
	if err := w.Emit(ctx, "watcher:health_probe", ev); err != nil {
		return 0, err
	}
	if w.Cursors != nil {
		_ = w.Cursors.SetWatcherCursor(cursorKey, headSHA, time.Now().UnixMilli())
	}
	return 1, nil
}

// --- 2. LogTailWatcher (Offset-Persisted Runtime Error Log Sensor) ---

type LogTailWatcher struct {
	RepoID            string
	RepoPath          string
	Branch            string
	Paths             []string
	RawPaths          []string // original configured path strings, parallel to Paths for v0.1 relative cursor migration
	ErrorPattern      string
	IntervalDur       time.Duration
	AllowLegacyCursor bool // true only in v0.1 single-repo mode; multi-repo must not borrow old EOF cursors
	Cursors           CursorStore
	Emit              EventEmitter
}

func (w *LogTailWatcher) Name() string { return "log_tail" }
func (w *LogTailWatcher) Interval() time.Duration {
	if w.IntervalDur <= 0 {
		return 10 * time.Second
	}
	return w.IntervalDur
}

func (w *LogTailWatcher) PollOnce(ctx context.Context) (int, error) {
	if w.Emit == nil || len(w.Paths) == 0 {
		return 0, nil
	}
	pat := w.ErrorPattern
	if strings.TrimSpace(pat) == "" {
		pat = `(?i)(panic:|fatal:|exception|traceback|\bERROR\b|\bFAIL\b)`
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return 0, fmt.Errorf("compile log_tail error_pattern: %w", err)
	}

	emitted := 0
	for i, p := range w.Paths {
		info, statErr := os.Stat(p)
		if statErr != nil || info.IsDir() {
			continue
		}
		cursorKey := fmt.Sprintf("watcher:log_tail:%s:%s", w.RepoID, p)
		var offset int64
		if w.Cursors != nil {
			raw, ok := w.Cursors.GetWatcherCursor(cursorKey)
			if !ok && w.AllowLegacyCursor {
				// Smooth zero-rescan migration from v0.1 single-repo cursor key `watcher:log_tail:<path>`.
				raw, ok = w.Cursors.GetWatcherCursor("watcher:log_tail:" + p)
				if !ok && i < len(w.RawPaths) && w.RawPaths[i] != "" && w.RawPaths[i] != p {
					raw, ok = w.Cursors.GetWatcherCursor("watcher:log_tail:" + w.RawPaths[i])
				}
			}
			if ok {
				if parsed, pErr := strconv.ParseInt(raw, 10, 64); pErr == nil && parsed >= 0 {
					offset = parsed
				}
			}
		}
		// Handle log rotation cleanly
		if info.Size() < offset {
			offset = 0
		}
		if info.Size() == offset {
			continue
		}

		f, openErr := os.Open(p)
		if openErr != nil {
			continue
		}
		const maxReadBytes = 512 * 1024
		toRead := info.Size() - offset
		if toRead > maxReadBytes {
			offset = info.Size() - maxReadBytes
			toRead = maxReadBytes
		}
		_, _ = f.Seek(offset, io.SeekStart)
		buf := make([]byte, toRead)
		n, _ := io.ReadFull(f, buf)
		_ = f.Close()

		chunk := buf[:n]
		// Advance cursor ONLY to the last complete newline so partial mid-write lines are never split!
		lastNL := strings.LastIndexByte(string(chunk), '\n')
		if lastNL < 0 {
			continue
		}
		completeBytes := lastNL + 1
		blocks := extractErrorBlocks(string(chunk[:completeBytes]), re)
		allEmittedOK := true
		for _, blk := range blocks {
			title := firstNonEmptyLine(blk)
			if len(title) > 140 {
				title = title[:140]
			}
			ev := ingest.TriggerEvent{
				SourceKind: "runtime_error",
				RepoID:     w.RepoID,
				RepoRoot:   w.RepoPath,
				Branch:     w.Branch,
				Actor:      "system:log_tail",
				Title:      title,
				RawLog:     blk,
			}
			if eErr := w.Emit(ctx, "watcher:log_tail", ev); eErr == nil {
				emitted++
			} else {
				allEmittedOK = false
			}
		}
		// Advance cursor ONLY after all error blocks in this chunk emitted cleanly!
		if allEmittedOK && w.Cursors != nil {
			newOffset := offset + int64(completeBytes)
			_ = w.Cursors.SetWatcherCursor(cursorKey, strconv.FormatInt(newOffset, 10), time.Now().UnixMilli())
		}
	}
	return emitted, nil
}

func extractErrorBlocks(chunk string, re *regexp.Regexp) []string {
	lines := strings.Split(strings.ReplaceAll(chunk, "\r\n", "\n"), "\n")
	var blocks []string
	for i := 0; i < len(lines); i++ {
		if !re.MatchString(lines[i]) {
			continue
		}
		end := i + 1
		for end < len(lines) && end-i < 16 {
			l := lines[end]
			if strings.TrimSpace(l) == "" {
				break
			}
			// Capture indented stack frames / trace continuation lines
			if strings.HasPrefix(l, " ") || strings.HasPrefix(l, "\t") || strings.Contains(l, ".go:") || strings.Contains(l, ".py") || strings.Contains(l, ".ts:") || strings.Contains(l, "at ") {
				end++
				continue
			}
			break
		}
		blocks = append(blocks, strings.Join(lines[i:end], "\n"))
		i = end - 1
		if len(blocks) >= 5 {
			break
		}
	}
	return blocks
}

func firstNonEmptyLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			return t
		}
	}
	return "runtime error detected in log"
}

// --- 3. GitHubActionsPoller (Zero-NAT Outbound CI Failure Poller) ---

type GitHubActionsPoller struct {
	RepoID            string
	RepoPath          string
	RepoSlug          string // "owner/repo"
	Branch            string
	Token             string
	APIBaseURL        string
	IntervalDur       time.Duration
	AllowLegacyCursor bool // true only in v0.1 single-repo mode; multi-repo must not borrow old global cursors
	Client            *http.Client
	Cursors           CursorStore
	Emit              EventEmitter
}

func (w *GitHubActionsPoller) Name() string { return "github_actions" }
func (w *GitHubActionsPoller) Interval() time.Duration {
	if w.IntervalDur <= 0 {
		return 60 * time.Second
	}
	return w.IntervalDur
}

func (w *GitHubActionsPoller) PollOnce(ctx context.Context) (int, error) {
	if w.Emit == nil || strings.TrimSpace(w.RepoSlug) == "" {
		return 0, nil
	}
	base := strings.TrimRight(w.APIBaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	q := url.Values{}
	q.Set("status", "failure")
	q.Set("per_page", "10")
	if w.Branch != "" {
		q.Set("branch", w.Branch)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/actions/runs?%s", base, w.RepoSlug, q.Encode())

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "nightwatch-autopilot")
	if w.Token != "" {
		req.Header.Set("Authorization", "Bearer "+w.Token)
	}

	client := w.Client
	if client == nil {
		client = &http.Client{Timeout: 12 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("github actions poll HTTP %d", resp.StatusCode)
	}

	var payload struct {
		WorkflowRuns []struct {
			ID           int64  `json:"id"`
			Name         string `json:"name"`
			DisplayTitle string `json:"display_title"`
			HeadBranch   string `json:"head_branch"`
			HeadSHA      string `json:"head_sha"`
			Conclusion   string `json:"conclusion"`
			HTMLURL      string `json:"html_url"`
			Actor        struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"actor"`
		} `json:"workflow_runs"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2*1024*1024)).Decode(&payload); err != nil {
		return 0, err
	}

	legacyCursorKey := "watcher:gh_actions:" + w.RepoSlug
	cursorKey := legacyCursorKey
	if strings.TrimSpace(w.RepoID) != "" {
		cursorKey = fmt.Sprintf("watcher:gh_actions:%s:%s", w.RepoID, w.RepoSlug)
	}
	seenIDs := make(map[int64]bool)
	var seenOrder []int64
	if w.Cursors != nil {
		raw, ok := w.Cursors.GetWatcherCursor(cursorKey)
		if !ok && w.AllowLegacyCursor && cursorKey != legacyCursorKey {
			raw, ok = w.Cursors.GetWatcherCursor(legacyCursorKey)
		}
		if ok && raw != "" {
			if err := json.Unmarshal([]byte(raw), &seenOrder); err == nil {
				for _, id := range seenOrder {
					seenIDs[id] = true
				}
			} else if legacyID, pErr := strconv.ParseInt(raw, 10, 64); pErr == nil && legacyID > 0 {
				seenIDs[legacyID] = true
				seenOrder = append(seenOrder, legacyID)
			}
		}
	}

	emitted := 0
	for _, r := range payload.WorkflowRuns {
		if seenIDs[r.ID] {
			continue
		}
		branch := strings.TrimSpace(r.HeadBranch)
		if branch == "" {
			branch = w.Branch
		}
		actor := r.Actor.Login
		if strings.EqualFold(r.Actor.Type, "Bot") && !strings.HasSuffix(strings.ToLower(actor), "[bot]") {
			actor += "[bot]"
		}
		ev := ingest.TriggerEvent{
			EventID:    fmt.Sprintf("gha_%d", r.ID),
			SourceKind: "ci_failure",
			RepoID:     w.RepoID,
			RepoRoot:   w.RepoPath,
			Branch:     branch,
			CommitSHA:  r.HeadSHA,
			Actor:      actor,
			Title:      fmt.Sprintf("GitHub Actions failed: %s (%s)", r.Name, r.DisplayTitle),
			RawLog:     fmt.Sprintf("Workflow %q failed on %s@%s (run_id=%d, conclusion=%s)\nURL: %s", r.Name, branch, r.HeadSHA, r.ID, r.Conclusion, r.HTMLURL),
		}
		if eErr := w.Emit(ctx, "watcher:github_actions", ev); eErr == nil {
			seenIDs[r.ID] = true
			seenOrder = append(seenOrder, r.ID)
			emitted++
		}
	}

	if len(seenOrder) > 100 {
		seenOrder = seenOrder[len(seenOrder)-100:]
	}
	if w.Cursors != nil && len(seenOrder) > 0 {
		if raw, mErr := json.Marshal(seenOrder); mErr == nil {
			_ = w.Cursors.SetWatcherCursor(cursorKey, string(raw), time.Now().UnixMilli())
		}
	}
	return emitted, nil
}

// normalizeGitHubRepoSlug strips protocol, host, trailing .git and surrounding slashes so
// remote_repo URLs and owner/repo slugs compare identically (case-insensitively), while
// preserving the original case for v0.1 single-repo legacy cursor key compatibility.
func normalizeGitHubRepoSlug(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		s = s[idx+3:]
		if slash := strings.Index(s, "/"); slash >= 0 {
			s = s[slash+1:]
		} else {
			s = ""
		}
	} else if strings.HasPrefix(s, "git@") {
		s = strings.TrimPrefix(s, "git@")
		if colon := strings.Index(s, ":"); colon >= 0 {
			s = s[colon+1:]
		}
	}
	s = strings.Trim(s, "/")
	if len(s) >= 4 && strings.EqualFold(s[len(s)-4:], ".git") {
		s = s[:len(s)-4]
	}
	return strings.Trim(s, "/")
}
