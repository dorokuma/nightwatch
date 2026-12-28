package watcher_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
