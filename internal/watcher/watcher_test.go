package watcher_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/watcher"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

type memCursorStore struct {
	mu   sync.Mutex
	data map[string]string
}

func (m *memCursorStore) GetWatcherCursor(key string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[key]
	return v, ok
}

func (m *memCursorStore) SetWatcherCursor(key, value string, _ int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = make(map[string]string)
	}
	m.data[key] = value
	return nil
}

func TestHealthProbeWatcher_DetectsBrokenHeadWithoutTouchingDirtyMainWorktree(t *testing.T) {
	repoDir := t.TempDir()
	wtRoot := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		full := append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
		cmd := exec.Command("git", full...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Watcher Test")
	runGit("config", "user.email", "watch@example.com")
	_ = os.WriteFile(filepath.Join(repoDir, "app.cfg"), []byte("OK=false\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("v1\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-m", "broken baseline")
	_ = os.WriteFile(filepath.Join(repoDir, "dirty.txt"), []byte("unsaved user buffer\n"), 0o644)

	cursors := &memCursorStore{}
	var emitted []ingest.TriggerEvent
	w := &watcher.HealthProbeWatcher{
		RepoID:           "repo-1",
		RepoPath:         repoDir,
		WorktreesRoot:    wtRoot,
		Branch:           "main",
		Command:          "grep -q 'OK=true' app.cfg",
		OnlyOnHeadChange: true,
		Worktree:         worktree.NewManager(),
		Cursors:          cursors,
		Emit: func(_ context.Context, _ string, ev ingest.TriggerEvent) error {
			emitted = append(emitted, ev)
			return nil
		},
	}

	n1, err := w.PollOnce(context.Background())
	if err != nil || n1 != 1 || len(emitted) != 1 {
		t.Fatalf("expected 1 emitted failure on broken HEAD, got n=%d len=%d err=%v", n1, len(emitted), err)
	}
	// Second poll on unchanged HEAD should be a 0-work no-op!
	n2, err := w.PollOnce(context.Background())
	if err != nil || n2 != 0 {
		t.Fatalf("expected 0 emissions on unchanged HEAD, got n=%d err=%v", n2, err)
	}
	dirty, _ := os.ReadFile(filepath.Join(repoDir, "dirty.txt"))
	if string(dirty) != "unsaved user buffer\n" {
		t.Fatalf("HealthProbeWatcher must never touch main worktree dirty files, got %q", string(dirty))
	}
}

func TestLogTailWatcher_PersistsOffsetAndHandlesLogRotation(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "service.log")
	_ = os.WriteFile(logFile, []byte("INFO boot ok\npanic: nil pointer dereference\n\tinternal/pay/charge.go:42\n\n"), 0o644)

	cursors := &memCursorStore{}
	var emitted []ingest.TriggerEvent
	w := &watcher.LogTailWatcher{
		RepoID:   "repo-1",
		RepoPath: "/repo",
		Branch:   "main",
		Paths:    []string{logFile},
		Cursors:  cursors,
		Emit: func(_ context.Context, _ string, ev ingest.TriggerEvent) error {
			emitted = append(emitted, ev)
			return nil
		},
	}

	n1, err := w.PollOnce(context.Background())
	if err != nil || n1 != 1 || !strings.Contains(emitted[0].RawLog, "internal/pay/charge.go:42") {
		t.Fatalf("expected 1 panic stack block, got n=%d emitted=%+v err=%v", n1, emitted, err)
	}
	// Poll again with no new data -> 0 emitted
	n2, _ := w.PollOnce(context.Background())
	if n2 != 0 {
		t.Fatalf("expected 0 on unchanged log file, got %d", n2)
	}
	// Simulate log rotation (file truncated to smaller size with new error)
	_ = os.WriteFile(logFile, []byte("ERROR db pool exhausted\n"), 0o644)
	n3, err := w.PollOnce(context.Background())
	if err != nil || n3 != 1 || len(emitted) != 2 {
		t.Fatalf("expected log rotation recovery emitting 1 new error, got n=%d total=%d err=%v", n3, len(emitted), err)
	}
}

func TestGitHubActionsPoller_ZeroNATPollingAndCursorDedup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/repos/acme/app/actions/runs") {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{
					"id":            8801,
					"name":          "CI",
					"display_title": "fix billing",
					"head_branch":   "main",
					"head_sha":      "abcdef1234567890",
					"conclusion":    "failure",
					"html_url":      "https://github.com/acme/app/actions/runs/8801",
					"actor":         map[string]any{"login": "alice", "type": "User"},
				},
			},
		})
	}))
	defer srv.Close()

	cursors := &memCursorStore{}
	var emitted []ingest.TriggerEvent
	w := &watcher.GitHubActionsPoller{
		RepoID:     "repo-1",
		RepoPath:   "/repo",
		RepoSlug:   "acme/app",
		Branch:     "main",
		APIBaseURL: srv.URL,
		Cursors:    cursors,
		Emit: func(_ context.Context, _ string, ev ingest.TriggerEvent) error {
			emitted = append(emitted, ev)
			return nil
		},
	}

	n1, err := w.PollOnce(context.Background())
	if err != nil || n1 != 1 || emitted[0].CommitSHA != "abcdef1234567890" {
		t.Fatalf("expected 1 emitted CI failure, got n=%d emitted=%+v err=%v", n1, emitted, err)
	}
	// Poll again -> same run ID 8801 deduplicated by cursor!
	n2, err := w.PollOnce(context.Background())
	if err != nil || n2 != 0 {
		t.Fatalf("expected cursor dedup returning 0, got n=%d err=%v", n2, err)
	}
}

func TestBuildFromConfig_MultiRepoAndLogTailLegacyCursorMigration(t *testing.T) {
	stateDir := t.TempDir()
	repoA := filepath.Join(t.TempDir(), "a")
	repoB := filepath.Join(t.TempDir(), "b")
	logFile := filepath.Join(t.TempDir(), "svc.log")
	_ = os.WriteFile(logFile, []byte("INFO boot ok\n"), 0o644)
	raw := `
[[repos]]
name = "a"
path = "` + repoA + `"
remote_repo = "acme/a"

  [repos.watchers.log_tail]
  enabled = true
  paths = ["` + logFile + `"]

[[repos]]
name = "b"
path = "` + repoB + `"
remote_repo = "acme/b"
enabled = false

[daemon]
state_dir = "` + stateDir + `"
`
	cfg, err := config.Parse(raw, stateDir)
	if err != nil {
		t.Fatalf("parse multi-repo watcher config: %v", err)
	}
	watchers := watcher.BuildFromConfig(cfg, worktree.NewManager(), nil, func(_ context.Context, _ string, _ ingest.TriggerEvent) error { return nil })
	if len(watchers) != 1 {
		t.Fatalf("expected 1 watcher for the single enabled repo, got %d", len(watchers))
	}
	lt, ok := watchers[0].(*watcher.LogTailWatcher)
	if !ok || lt.RepoID != cfg.EffectiveRepos()[0].RepoID() || lt.RepoPath != repoA {
		t.Fatalf("watcher not scoped to enabled repo a: %+v", watchers[0])
	}

	// Legacy v0.1 cursor key `watcher:log_tail:<path>` must be honored once (zero rescan) and
	// migrated to the repo-scoped key `watcher:log_tail:<repo_id>:<path>` on advance.
	logFile2 := filepath.Join(t.TempDir(), "svc2.log")
	oldContent := "panic: old error already seen\n"
	_ = os.WriteFile(logFile2, []byte(oldContent), 0o644)
	cursors := &memCursorStore{}
	_ = cursors.SetWatcherCursor("watcher:log_tail:"+logFile2, fmt.Sprintf("%d", len(oldContent)), 0)
	var emitted []ingest.TriggerEvent
	w := &watcher.LogTailWatcher{
		RepoID:            "repo-new",
		RepoPath:          "/repo",
		Branch:            "main",
		Paths:             []string{logFile2},
		AllowLegacyCursor: true,
		Cursors:           cursors,
		Emit: func(_ context.Context, _ string, ev ingest.TriggerEvent) error {
			emitted = append(emitted, ev)
			return nil
		},
	}
	n, err := w.PollOnce(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("expected legacy cursor migration to avoid rescanning old lines, got n=%d err=%v", n, err)
	}
	f, err := os.OpenFile(logFile2, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("ERROR: brand new failure\n")
	_ = f.Close()
	n, err = w.PollOnce(context.Background())
	if err != nil || n != 1 || len(emitted) != 1 {
		t.Fatalf("expected only the appended error line emitted, got n=%d emitted=%d err=%v", n, len(emitted), err)
	}
	if val, ok := cursors.GetWatcherCursor("watcher:log_tail:repo-new:" + logFile2); !ok || val == "" {
		t.Fatalf("expected repo-scoped cursor key written after advance, ok=%v val=%q", ok, val)
	}
}

// TestBuildFromConfig_MultiRepoLogTailRequiresExplicitRepoPaths verifies that in multi-repo mode
// a global [watchers.log_tail] never leaks into repos that did not explicitly declare log_tail.paths,
// even when they configure other watchers such as [repos.watchers.health_probe].
func TestBuildFromConfig_MultiRepoLogTailRequiresExplicitRepoPaths(t *testing.T) {
	stateDir := t.TempDir()
	alphaDir := t.TempDir()
	betaDir := t.TempDir()
	cfg, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+alphaDir+`"

  [repos.watchers.health_probe]
  enabled = true

[[repos]]
name = "beta"
path = "`+betaDir+`"

[daemon]
state_dir = "`+stateDir+`"

[watchers.log_tail]
enabled = true
paths = ["/var/log/sys.log"]
`, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsMultiRepo() {
		t.Fatal("expected multi-repo mode")
	}
	ws := watcher.BuildFromConfig(cfg, nil, nil, func(context.Context, string, ingest.TriggerEvent) error { return nil })
	ltCount := 0
	for _, w := range ws {
		if _, ok := w.(*watcher.LogTailWatcher); ok {
			ltCount++
		}
	}
	if ltCount != 0 {
		t.Fatalf("expected 0 LogTailWatcher without explicit repo log_tail.paths, got %d (watchers=%+v)", ltCount, ws)
	}
}

// TestBuildFromConfig_MultiRepoDoesNotDuplicateGlobalLogTail validates that global [watchers.log_tail]
// is not copied into every [[repos]] target and that relative paths resolve against repo.Path.
func TestBuildFromConfig_MultiRepoDoesNotDuplicateGlobalLogTail(t *testing.T) {
	stateDir := t.TempDir()
	repoA := t.TempDir()
	repoB := t.TempDir()
	cfg, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoA+`"

[[repos]]
name = "beta"
path = "`+repoB+`"

[daemon]
state_dir = "`+stateDir+`"

[watchers.log_tail]
enabled = true
paths = ["service.log"]
`, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsMultiRepo() {
		t.Fatal("expected multi-repo mode")
	}
	ws := watcher.BuildFromConfig(cfg, nil, nil, func(context.Context, string, ingest.TriggerEvent) error { return nil })
	for _, w := range ws {
		if _, isLT := w.(*watcher.LogTailWatcher); isLT {
			t.Fatalf("global log_tail must not be copied into [[repos]] targets, got %+v", w)
		}
	}

	// Explicit per-repo log_tail resolves relative paths against that repo's path and disables legacy cursor.
	cfg2, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoA+`"

[repos.watchers.log_tail]
enabled = true
paths = ["service.log"]

[daemon]
state_dir = "`+stateDir+`"
`, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	ws2 := watcher.BuildFromConfig(cfg2, nil, nil, func(context.Context, string, ingest.TriggerEvent) error { return nil })
	if len(ws2) != 1 {
		t.Fatalf("expected 1 explicit per-repo log_tail watcher, got %d", len(ws2))
	}
	lt, ok := ws2[0].(*watcher.LogTailWatcher)
	if !ok || lt.AllowLegacyCursor || len(lt.Paths) != 1 || lt.Paths[0] != filepath.Join(repoA, "service.log") {
		t.Fatalf("unexpected per-repo log_tail watcher: %+v", ws2[0])
	}
}

// TestBuildFromConfig_MultiRepoGitHubActionsGlobalRepoNoCrossRepoFanout verifies that a global
// [watchers.github_actions].repo in multi-repo mode never fans out to unrelated repositories,
// that cursors are partitioned by RepoID, and that v0.1 single-repo cursors still migrate cleanly.
func TestBuildFromConfig_MultiRepoGitHubActionsGlobalRepoNoCrossRepoFanout(t *testing.T) {
	stateDir := t.TempDir()
	alphaDir := t.TempDir()
	betaDir := t.TempDir()
	parseCfg := func(globalRepo string) config.Config {
		t.Helper()
		cfg, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+alphaDir+`"
remote_repo = "https://github.com/acme/alpha.git"

[[repos]]
name = "beta"
path = "`+betaDir+`"
remote_repo = "acme/beta"

[daemon]
state_dir = "`+stateDir+`"

[watchers.github_actions]
enabled = true
repo = "`+globalRepo+`"
`, stateDir)
		if err != nil {
			t.Fatalf("parse config: %v", err)
		}
		if !cfg.IsMultiRepo() {
			t.Fatal("expected multi-repo mode")
		}
		return cfg
	}
	collectPollers := func(cfg config.Config) map[string]*watcher.GitHubActionsPoller {
		t.Helper()
		out := make(map[string]*watcher.GitHubActionsPoller)
		for _, w := range watcher.BuildFromConfig(cfg, nil, nil, func(context.Context, string, ingest.TriggerEvent) error { return nil }) {
			if p, ok := w.(*watcher.GitHubActionsPoller); ok {
				out[p.RepoID] = p
			}
		}
		return out
	}

	// 1) Global repo="acme/alpha" targets only alpha (URL/.git normalization), never beta.
	cfgAlpha := parseCfg("acme/alpha")
	pollers := collectPollers(cfgAlpha)
	if len(pollers) != 1 {
		t.Fatalf("expected exactly 1 GitHubActionsPoller (alpha only), got %d: %+v", len(pollers), pollers)
	}
	alphaID := cfgAlphaID(t, cfgAlpha)
	alpha, ok := pollers[alphaID]
	if !ok || alpha.RepoSlug != "acme/alpha" || alpha.AllowLegacyCursor {
		t.Fatalf("unexpected alpha poller: %+v", pollers)
	}

	// 2) Global repo="" gives each repo its own remote_repo poller.
	globalEmpty := collectPollers(parseCfg(""))
	if len(globalEmpty) != 2 {
		t.Fatalf("expected 2 pollers when global repo is empty, got %d: %+v", len(globalEmpty), globalEmpty)
	}
	betaID := ""
	for id := range globalEmpty {
		if id != alphaID {
			betaID = id
		}
	}
	if betaID == "" || globalEmpty[betaID].RepoSlug != "acme/beta" {
		t.Fatalf("expected beta poller with its own remote_repo, got %+v", globalEmpty)
	}

	// 3) RepoID-partitioned cursor keys do not overwrite each other; single-repo legacy key migrates.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var runID int64
		switch {
		case r.URL.Path == "/repos/acme/alpha/actions/runs":
			runID = 9001
		case strings.Contains(r.URL.Path, "/repos/acme/beta/actions/runs"):
			runID = 9002
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{"id": runID, "name": "CI", "display_title": "broken", "head_branch": "main", "head_sha": "deadbeef", "conclusion": "failure", "html_url": "https://github.com/x/y/actions/runs/1", "actor": map[string]any{"login": "alice", "type": "User"}},
			},
		})
	}))
	defer srv.Close()

	cursors := &memCursorStore{}
	var emitted []ingest.TriggerEvent
	emit := func(_ context.Context, _ string, ev ingest.TriggerEvent) error {
		emitted = append(emitted, ev)
		return nil
	}
	alphaPoll := *alpha
	alphaPoll.APIBaseURL = srv.URL
	alphaPoll.Cursors = cursors
	alphaPoll.Emit = emit
	betaPoll := *globalEmpty[betaID]
	betaPoll.APIBaseURL = srv.URL
	betaPoll.Cursors = cursors
	betaPoll.Emit = emit

	if n, err := alphaPoll.PollOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("expected alpha poll to emit 1, got n=%d err=%v", n, err)
	}
	if n, err := betaPoll.PollOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("expected beta poll to emit 1, got n=%d err=%v", n, err)
	}
	alphaKey := "watcher:gh_actions:" + alphaID + ":" + alpha.RepoSlug
	betaKey := "watcher:gh_actions:" + betaID + ":acme/beta"
	if _, ok := cursors.GetWatcherCursor(alphaKey); !ok {
		t.Fatalf("expected RepoID-scoped alpha cursor %q", alphaKey)
	}
	if _, ok := cursors.GetWatcherCursor(betaKey); !ok {
		t.Fatalf("expected RepoID-scoped beta cursor %q", betaKey)
	}
	if n, err := alphaPoll.PollOnce(context.Background()); err != nil || n != 0 {
		t.Fatalf("expected alpha cursor dedup, got n=%d err=%v", n, err)
	}
	if n, err := betaPoll.PollOnce(context.Background()); err != nil || n != 0 {
		t.Fatalf("expected beta cursor dedup, got n=%d err=%v", n, err)
	}

	// Multi-repo pollers must never borrow the legacy global cursor key.
	legacyCursors := &memCursorStore{}
	_ = legacyCursors.SetWatcherCursor("watcher:gh_actions:acme/beta", `[9002]`, 0)
	betaLegacy := betaPoll
	betaLegacy.Cursors = legacyCursors
	if n, err := betaLegacy.PollOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("multi-repo poller must not read legacy global cursor, got n=%d err=%v", n, err)
	}

	// v0.1 single-repo poller (AllowLegacyCursor=true) reads legacy cursor with zero re-emission
	// and writes back only to the RepoID-scoped key.
	singleCursors := &memCursorStore{}
	_ = singleCursors.SetWatcherCursor("watcher:gh_actions:acme/beta", `[9002]`, 0)
	single := &watcher.GitHubActionsPoller{
		RepoID:            betaID,
		RepoPath:          betaDir,
		RepoSlug:          "acme/beta",
		APIBaseURL:        srv.URL,
		AllowLegacyCursor: true,
		Cursors:           singleCursors,
		Emit:              emit,
	}
	if n, err := single.PollOnce(context.Background()); err != nil || n != 0 {
		t.Fatalf("expected v0.1 legacy cursor zero re-emission, got n=%d err=%v", n, err)
	}
	if _, ok := singleCursors.GetWatcherCursor(betaKey); !ok {
		t.Fatalf("expected single-repo poller to migrate cursor to %q", betaKey)
	}
}

func cfgAlphaID(t *testing.T, cfg config.Config) string {
	t.Helper()
	for _, r := range cfg.EffectiveRepos() {
		if r.Name == "alpha" {
			return r.RepoID()
		}
	}
	t.Fatal("alpha repo not found")
	return ""
}

// TestBuildFromConfig_SingleRepoRelativeLogTailLegacyCursorZeroRescan verifies that v0.1
// relative log_tail.paths still match the legacy `watcher:log_tail:svc.log` cursor key with
// zero rescan and migrate forward to the repo-scoped key on advance.
func TestBuildFromConfig_SingleRepoRelativeLogTailLegacyCursorZeroRescan(t *testing.T) {
	stateDir := t.TempDir()
	repoDir := t.TempDir()
	logFile := filepath.Join(repoDir, "svc.log")
	oldContent := "panic: already handled\n"
	_ = os.WriteFile(logFile, []byte(oldContent), 0o644)
	cfg, err := config.Parse(`
[repo]
name = "legacy"
path = "`+repoDir+`"

[daemon]
state_dir = "`+stateDir+`"

[watchers.log_tail]
enabled = true
paths = ["svc.log"]
`, stateDir)
	if err != nil {
		t.Fatalf("parse single-repo config: %v", err)
	}
	if cfg.IsMultiRepo() {
		t.Fatal("expected v0.1 single-repo mode")
	}
	cursors := &memCursorStore{}
	_ = cursors.SetWatcherCursor("watcher:log_tail:svc.log", fmt.Sprintf("%d", len(oldContent)), 0)
	var emitted []ingest.TriggerEvent
	ws := watcher.BuildFromConfig(cfg, nil, cursors, func(_ context.Context, _ string, ev ingest.TriggerEvent) error {
		emitted = append(emitted, ev)
		return nil
	})
	var lt *watcher.LogTailWatcher
	for _, w := range ws {
		if cand, ok := w.(*watcher.LogTailWatcher); ok {
			lt = cand
		}
	}
	if lt == nil {
		t.Fatalf("expected LogTailWatcher from BuildFromConfig, got %+v", ws)
	}
	if n, err := lt.PollOnce(context.Background()); err != nil || n != 0 || len(emitted) != 0 {
		t.Fatalf("expected legacy relative cursor zero-rescan, got n=%d emitted=%d err=%v", n, len(emitted), err)
	}

	f, err := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("ERROR: new failure\n")
	_ = f.Close()
	n, err := lt.PollOnce(context.Background())
	if err != nil || n != 1 || len(emitted) != 1 {
		t.Fatalf("expected only appended error emitted, got n=%d emitted=%d err=%v", n, len(emitted), err)
	}
	newKey := fmt.Sprintf("watcher:log_tail:%s:%s", lt.RepoID, logFile)
	val, ok := cursors.GetWatcherCursor(newKey)
	if !ok || val != fmt.Sprintf("%d", int64(len(oldContent)+len("ERROR: new failure\n"))) {
		t.Fatalf("expected migrated cursor %q to equal new file length, ok=%v val=%q", newKey, ok, val)
	}
}
