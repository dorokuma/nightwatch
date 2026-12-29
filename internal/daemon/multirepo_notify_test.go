package daemon_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/watcher"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

// TestMultiRepo_DeliverAutopilotOutcomeUsesPerRepoNotifyMode drives a real zero-touch autopilot
// apply for beta while global notify_mode=always and beta's override is silent_receipt.
// The Telegram sendMessage payload must carry disable_notification=true (silent receipt),
// which would not happen if deliverAutopilotOutcome read the global s.cfg.Autopilot.NotifyMode.
func TestMultiRepo_DeliverAutopilotOutcomeUsesPerRepoNotifyMode(t *testing.T) {
	ctx := context.Background()
	cfg, st, _, _, _, _, _ := newMultiRepoSupervisor(t)
	beta, _ := cfg.RepoByName("beta")
	betaDir := beta.Path
	runGitCmd(t, betaDir, "checkout", "-B", "main")
	runGitCmd(t, betaDir, "config", "user.name", "Multi Test")
	runGitCmd(t, betaDir, "config", "user.email", "multi@example.com")
	writeRepoFile(t, filepath.Join(betaDir, "service.conf"), "TOKEN_MODE=bad\n")
	runGitCmd(t, betaDir, "add", ".")
	runGitCmd(t, betaDir, "commit", "-m", "break beta")

	yes := true
	cfg.Repos[0].Autopilot = &config.AutopilotOverrideConfig{NotifyMode: "silent_receipt", AllowUnsandboxedEngine: &yes}
	cfg.Repos[1].Autopilot = &config.AutopilotOverrideConfig{NotifyMode: "always", AllowUnsandboxedEngine: &yes}
	cfg.Autopilot.NotifyMode = "always"
	cfg.Autopilot.AllowUnsandboxedEngine = true
	cfg.Daemon.AutonomyMode = "autopilot"
	cfg.Gate.VerifyCmd = "grep -q 'TOKEN_MODE=safe' service.conf"
	cfg.Gate.BaselineCheck = false
	if err := cfg.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}

	var silentSends, alertSends atomic.Int32
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(r.URL.Path, "sendMessage") {
			if v, ok := body["disable_notification"].(bool); ok && v {
				silentSends.Add(1)
			} else {
				alertSends.Add(1)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 1}})
	}))
	t.Cleanup(tgSrv.Close)
	cfg.Delivery.Telegram.Enabled = true
	cfg.Delivery.Telegram.BotToken = "123:NOTIFY"
	cfg.Delivery.Telegram.ChatID = "-10077"
	cfg.Delivery.Telegram.APIBaseURL = tgSrv.URL

	eng := agent.FuncEngine{EngineName: "stub", Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
		writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
		return agent.ProposeResult{RootCause: "safe token", CommitSummary: "fix: safe token"}, nil
	}}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, []delivery.Channel{})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := cfg.RuntimeConfigForRepo(beta.RepoID())
	if err != nil {
		t.Fatal(err)
	}
	probe := &watcher.HealthProbeWatcher{
		RepoID:           beta.RepoID(),
		RepoPath:         betaDir,
		WorktreesRoot:    cfg.WorktreesRootFor(beta.RepoID()),
		Branch:           "main",
		Command:          rc.Gate.VerifyCmd,
		OnlyOnHeadChange: true,
		Worktree:         worktree.NewManager(),
		Cursors:          st,
		Emit: func(wCtx context.Context, provider string, ev ingest.TriggerEvent) error {
			_, e := sup.SubmitEventWithProvider(wCtx, provider, ev)
			return e
		},
	}
	if n, err := probe.PollOnce(ctx); err != nil || n != 1 {
		t.Fatalf("expected 1 health probe event, got n=%d err=%v", n, err)
	}
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(filepath.Join(betaDir, "service.conf"))
	if strings.TrimSpace(string(content)) != "TOKEN_MODE=safe" {
		t.Fatalf("expected autopilot to land beta fix, got %q", string(content))
	}
	if silentSends.Load() != 1 || alertSends.Load() != 0 {
		t.Fatalf("expected 1 silent Telegram receipt (beta silent_receipt overrides global always), got silent=%d alert=%d", silentSends.Load(), alertSends.Load())
	}
}
