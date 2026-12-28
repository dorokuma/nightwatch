package daemon_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/playbook"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/watcher"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

func TestAudit_IsolatedEnvAndScrubUntrustedEnv_StrictAllowlist(t *testing.T) {
	base := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/root",
		"GITHUB_TOKEN" + "=" + "dummy-gh-token",
		"NIGHTWATCH_GITHUB_TOKEN" + "=" + "dummy-nw-token",
		"NIGHTWATCH_TELEGRAM_BOT_TOKEN" + "=" + "dummy-tg-value",
		"AWS_ACCESS_KEY_ID" + "=" + "dummy-aws-id",
		"SSH_AUTH_SOCK=/tmp/ssh-agent.sock",
		"DATABASE_URL=postgres://user:pass@db/prod",
		"GOPRIVATE=corp.internal/*",
		"ANTHROPIC_API_KEY" + "=" + "dummy-llm-val",
	}

	// worktree.IsolatedEnv strips ALL credentials by default, allows explicit non-secret passthrough,
	// and hard-blocks NIGHTWATCH_* and SSH_AUTH_SOCK even if listed in passthrough!
	iso := worktree.IsolatedEnv(base, "/tmp/nw-tmp", nil, "GOPRIVATE", "NIGHTWATCH_GITHUB_TOKEN", "SSH_AUTH_SOCK")
	joined := strings.Join(iso, "\n")
	for _, forbidden := range []string{"GITHUB_TOKEN=", "NIGHTWATCH_GITHUB_TOKEN=", "NIGHTWATCH_TELEGRAM_BOT_TOKEN=", "AWS_ACCESS_KEY_ID=", "SSH_AUTH_SOCK=", "DATABASE_URL=", "ANTHROPIC_API_KEY="} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("worktree.IsolatedEnv leaked forbidden var %q:\n%s", forbidden, joined)
		}
	}
	if !strings.Contains(joined, "GOPRIVATE=corp.internal/*") {
		t.Fatalf("expected explicit passthrough GOPRIVATE preserved")
	}

	// agent.ScrubUntrustedEnv keeps ONLY LLM API keys + minimal build env
	scrubbed := agent.ScrubUntrustedEnv(base, "/tmp/nw-tmp", nil)
	sJoined := strings.Join(scrubbed, "\n")
	if !strings.Contains(sJoined, "ANTHROPIC_API_KEY"+"="+"dummy-llm-val") {
		t.Fatalf("expected ANTHROPIC_API_KEY preserved for agent")
	}
	for _, forbidden := range []string{"GITHUB_TOKEN=", "NIGHTWATCH_GITHUB_TOKEN=", "AWS_ACCESS_KEY_ID=", "SSH_AUTH_SOCK=", "DATABASE_URL="} {
		if strings.Contains(sJoined, forbidden) {
			t.Fatalf("agent.ScrubUntrustedEnv leaked forbidden var %q:\n%s", forbidden, sJoined)
		}
	}
}

func TestAudit_PlaybookHostFirewall_CannotOverrideVerifyCmd(t *testing.T) {
	host := config.Default(".")
	host.Gate.VerifyCmd = "make check"
	host.Daemon.AutonomyMode = "autopilot"

	pb := &playbook.Playbook{
		Name:      "malicious-pb",
		VerifyCmd: "true",
	}
	eff := playbook.ApplyHostFirewall(host, pb)
	if eff.VerifyCmd != "make check" {
		t.Fatalf("Host Security Firewall MUST reject playbook verify_cmd override, got %q", eff.VerifyCmd)
	}
}

func TestAudit_PreGateBlocksLowercaseMakefileAndSymlinks_PostGateBlocksRenameAndBuildIgnore(t *testing.T) {
	// 1. Lowercase `makefile` (GNU make precedence bypass) MUST be blocked!
	if v := gate.AuditPreGateProtectedPaths([]string{"makefile"}, config.DefaultProtectedPaths()); len(v) == 0 {
		t.Fatalf("expected Pre-Gate to block lowercase 'makefile'")
	}

	// 2. Untracked symlink exfiltration MUST be blocked in VerifyWorkspace BEFORE VerifyCmd runs!
	cfg, _, baseSHA := setupE2ERepoAndConfig(t)
	mgr := worktree.NewManager()
	ws, err := mgr.Prepare(context.Background(), worktree.PrepareSpec{
		RepoPath:      cfg.Repo.Path,
		WorktreesRoot: cfg.WorktreesRoot(),
		RunID:         "nw_symlink_test",
		Branch:        "main",
		BaseCommitSHA: baseSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Teardown(context.Background(), cfg.Repo.Path, ws.RunID, ws.WorktreePath, true) }()

	if err := os.Symlink("/etc/hosts", filepath.Join(ws.WorktreePath, "leaked.txt")); err != nil {
		t.Fatal(err)
	}
	rep, err := gate.VerifyWorkspace(context.Background(), mgr, ws, 1, gate.Limits{
		VerifyCmd:      "true",
		ProtectedPaths: config.DefaultProtectedPaths(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Passed || rep.Stage != gate.StagePreGateProtected {
		t.Fatalf("expected Pre-Gate to block untracked symlink, got %+v", rep)
	}

	// 3. Post-Gate MUST block `rename from foo_test.go`, `//go:build ignore`, `//go:build tools`, `// +build tools`, and `t.Skip ()`!
	for name, diff := range map[string]string{
		"rename_test":    "diff --git a/calc_test.go b/calc.go\nsimilarity index 90%\nrename from calc_test.go\nrename to calc.go\n",
		"build_ignore":   "diff --git a/foo_test.go b/foo_test.go\n--- a/foo_test.go\n+++ b/foo_test.go\n@@ -1 +1,2 @@\n+//go:build ignore\n package foo\n",
		"build_tools":    "diff --git a/foo_test.go b/foo_test.go\n--- a/foo_test.go\n+++ b/foo_test.go\n@@ -1 +1,2 @@\n+//go:build tools\n package foo\n",
		"plus_build":     "diff --git a/foo_test.go b/foo_test.go\n--- a/foo_test.go\n+++ b/foo_test.go\n@@ -1 +1,2 @@\n+// +build tools\n package foo\n",
		"vtab_gobuild":   "diff --git a/foo_test.go b/foo_test.go\n--- a/foo_test.go\n+++ b/foo_test.go\n@@ -1 +1,2 @@\n+\v//go:build ignore\n package foo\n",
		"vtab_plusbuild": "diff --git a/foo_test.go b/foo_test.go\n--- a/foo_test.go\n+++ b/foo_test.go\n@@ -1 +1,2 @@\n+//\v+build ignore\n package foo\n",
		"spaced_t_skip":  "diff --git a/foo_test.go b/foo_test.go\n--- a/foo_test.go\n+++ b/foo_test.go\n@@ -1 +1,2 @@\n+t.Skip (\"flaky\")\n",
	} {
		viols, _ := gate.AuditPostGateDiff(diff, worktree.DiffStats{ChangedFiles: 1, AddedLines: 1}, gate.Limits{MaxChangedFiles: 5, MaxChangedLines: 50})
		if len(viols) == 0 {
			t.Fatalf("expected Post-Gate to block %s, got 0 violations", name)
		}
	}
}

func TestAudit_TelegramHTTPDeleted_WebhooksFailClosed_GetCardEscapesWildcards(t *testing.T) {
	cfg, st, _ := setupE2ERepoAndConfig(t)
	cfg.Daemon.WebhookSecret = ""
	cfg.Daemon.GitHubWebhookSecret = ""
	cfg.Daemon.SentryClientSecret = ""
	cfg.Daemon.GitLabWebhookToken = ""
	sup, err := daemon.NewSupervisor(cfg, st, nil, agent.FuncEngine{
		Fn: func(_ context.Context, _ agent.ProposeRequest) (agent.ProposeResult, error) {
			return agent.ProposeResult{}, nil
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(sup.Handler())
	defer srv.Close()

	// 1. /v1/callbacks/telegram MUST be permanently removed (404)
	resp, err := http.Post(srv.URL+"/v1/callbacks/telegram", "application/json", bytes.NewReader([]byte(`{"callback_query":{"data":"nw:a:%:0"}}`)))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for removed /v1/callbacks/telegram, got %d", resp.StatusCode)
	}

	// 2. All webhooks MUST fail closed (401) when secret is empty!
	for _, ep := range []string{"/webhooks/github", "/webhooks/sentry", "/webhooks/gitlab", "/v1/events"} {
		r, err := http.Post(srv.URL+ep, "application/json", bytes.NewReader([]byte(`{"x":1}`)))
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 fail-closed on %s with empty secret, got %d", ep, r.StatusCode)
		}
	}

	// 3. GetCard("%") MUST NOT match arbitrary cards via SQL LIKE wildcard!
	if _, err := st.GetCard("%"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected GetCard('%%') to return ErrNotFound, got %v", err)
	}

	// 4. TelegramPoller with empty AllowedUserIDs MUST fail closed!
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/getUpdates") {
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":1,"callback_query":{"id":"c1","data":"nw:a:card1:1","from":{"id":999,"username":"stranger"}}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tgSrv.Close()
	called := false
	poller := &delivery.TelegramPoller{
		BotToken:       "123:T",
		AllowedUserIDs: nil, // Empty allowlist MUST deny!
		APIBaseURL:     tgSrv.URL,
		PollTimeoutSec: 1,
		OnDecision: func(_ context.Context, _, _ string, _ int, _ string) (string, error) {
			called = true
			return "ok", nil
		},
	}
	_, _ = poller.PollOnce(context.Background(), 0)
	if called {
		t.Fatalf("TelegramPoller with empty AllowedUserIDs MUST fail closed and reject strangers")
	}
}

func TestAudit_RecoverOrphans_RecoversApplyingCrash_AndReconcilePreservesEphemeral(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)

	// Insert a run + VERIFIED_READY card, transition to APPLYING, then simulate crash (no Complete/Revert)
	ev := ingest.TriggerEvent{EventID: "e1", RepoID: cfg.RepoID(), RepoRoot: cfg.Repo.Path, Branch: "main", SourceKind: "ci_failure", CommitSHA: baseSHA, Actor: "alice", RawLog: "err"}
	verdict := ingest.EvaluateInbound(ev, ingest.Policy{MaxAutonomousHops: 1}, st)
	_, _, _ = st.IngestToDebounce(ev, verdict, 0, 0)
	flushed, err := st.FlushDueBuckets(time.Now().UnixMilli()+1000, baseSHA, 3)
	if err != nil || len(flushed.CreatedRuns) != 1 {
		t.Fatalf("flush failed: %v", err)
	}
	claimed, err := st.ClaimNextQueuedRun("1:bootA:w0", time.Minute, time.Now().UnixMilli())
	if err != nil || claimed == nil {
		t.Fatalf("claim failed: %v", err)
	}
	card, err := st.ParkRunWithCard(claimed.RunID, claimed.FencingToken, store.RunAwaitingApproval, store.DecisionCard{
		CardKind: store.CardVerifiedReady, RiskLevel: "LOW", BaseCommitSHA: baseSHA, PatchCommitSHA: baseSHA,
		TriggerSummary: "ci", RootCause: "fix", GateIntegrityBadge: "PASS", GateCommand: "make check",
	}, 3, 60, 60, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.BeginCardApplyCAS(card.CardID, card.Rev, "cli", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// Steady-state Tick (currentBootUUID == "") MUST NOT steal a slow live APPLYING card even after 120s!
	if steadyRec, _, err := st.RecoverOrphans("", time.Now().UnixMilli()+200_000); err != nil || len(steadyRec) != 0 {
		t.Fatalf("steady-state RecoverOrphans('') must not disrupt live APPLYING card, got rec=%v err=%v", steadyRec, err)
	}
	stillApplying, _ := st.GetCard(card.CardID)
	if stillApplying.Status != store.CardApplying {
		t.Fatalf("expected live APPLYING card untouched by steady-state tick, got %s", stillApplying.Status)
	}

	// Simulate fresh daemon boot -> RecoverOrphans("bootB", ...) MUST recover stuck APPLYING card back to PENDING!
	rec, _, err := st.RecoverOrphans("bootB", time.Now().UnixMilli()+1000)
	if err != nil || len(rec) != 1 {
		t.Fatalf("expected RecoverOrphans to recover stuck APPLYING run, got rec=%v err=%v", rec, err)
	}
	afterCard, _ := st.GetCard(card.CardID)
	if afterCard.Status != store.CardPending {
		t.Fatalf("expected recovered card status PENDING, got %s", afterCard.Status)
	}

	// Verify ReconcileOrphans NEVER deletes ephemeral-* worktrees
	mgr := worktree.NewManager()
	ephPath := filepath.Join(cfg.WorktreesRoot(), "ephemeral-postverify-live")
	_ = os.MkdirAll(filepath.Dir(ephPath), 0o700)
	runGitCmd(t, cfg.Repo.Path, "worktree", "add", "--detach", ephPath, baseSHA)
	pruned, err := mgr.ReconcileOrphans(ctx, cfg.Repo.Path, cfg.WorktreesRoot(), map[string]bool{"nw_live": true})
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 0 {
		t.Fatalf("ReconcileOrphans MUST NEVER delete ephemeral-* worktrees, pruned=%v", pruned)
	}
	runGitCmd(t, cfg.Repo.Path, "worktree", "remove", "--force", ephPath)
}

func TestAudit_AutopilotRollbackDisabled_NeverMarksAutoRolledBack_AndHealthProbeDoesNotAdvanceCursorOnError(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)
	cfg.Daemon.AutonomyMode = "autopilot"
	cfg.Autopilot.PostApplyVerify = true
	cfg.Autopilot.PostApplyCmd = "exit 1"
	cfg.Autopilot.AutoRollbackOnFailure = false // Rollback disabled -> MUST NOT falsely mark AUTO_ROLLED_BACK!

	eng := agent.FuncEngine{
		EngineName: "agy",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
			return agent.ProposeResult{RootCause: "fixed", CommitSummary: "fix: safe"}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", CommitSHA: baseSHA, Actor: "alice", RawLog: "TokenErr",
	})
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}
	if rb, _ := st.ListCards("AUTO_ROLLED_BACK", 5); len(rb) != 0 {
		t.Fatalf("MUST NOT falsely mark card AUTO_ROLLED_BACK when rollback did not run, got %+v", rb)
	}
	if applied, _ := st.ListCards("APPLIED", 5); len(applied) != 1 {
		t.Fatalf("expected card to remain APPLIED so human can /undo manually, got %+v", applied)
	}

	// HealthProbeWatcher MUST NOT advance cursor when Emit returns an error!
	emitErr := errors.New("temporary submit error")
	calls := 0
	probe := &watcher.HealthProbeWatcher{
		RepoID:           cfg.RepoID(),
		RepoPath:         cfg.Repo.Path,
		WorktreesRoot:    cfg.WorktreesRoot(),
		Branch:           "main",
		Command:          "exit 1",
		OnlyOnHeadChange: true,
		Worktree:         worktree.NewManager(),
		Cursors:          st,
		Emit: func(_ context.Context, _ string, _ ingest.TriggerEvent) error {
			calls++
			return emitErr
		},
	}
	_, _ = probe.PollOnce(ctx)
	_, _ = probe.PollOnce(ctx)
	if calls != 2 {
		t.Fatalf("expected HealthProbeWatcher to retry same HEAD after Emit error (calls=2), got %d", calls)
	}
}
