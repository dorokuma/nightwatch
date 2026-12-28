package daemon_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/policy"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/watcher"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

func TestAutopilot_ZeroHumanClosedLoop_HealthProbe_Failover_AdversarialReview_PostVerify_Memory(t *testing.T) {
	ctx := context.Background()
	cfg, st, _ := setupE2ERepoAndConfig(t)
	cfg.Daemon.AutonomyMode = "autopilot"
	cfg.Gate.BaselineCheck = true
	cfg.Autopilot.VerifyRepeats = 2
	cfg.Autopilot.RequireFailToPass = true
	cfg.Autopilot.ReviewerEnabled = true
	cfg.Autopilot.MinReviewConfidence = 85
	cfg.Autopilot.PostApplyVerify = true
	cfg.Autopilot.FreshBaseReverify = true
	cfg.Autopilot.AutoRollbackOnFailure = true
	cfg.Autopilot.NotifyMode = "silent_receipt"

	// Dirty developer file in main worktree MUST stay 100% untouched throughout the zero-human loop!
	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "wip_dev.txt"), "unsaved developer work\n")

	var mu sync.Mutex
	var tgMessages []map[string]any
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(r.URL.Path, "/sendMessage") || strings.Contains(r.URL.Path, "/editMessageText") {
			tgMessages = append(tgMessages, body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 77}})
	}))
	defer tgSrv.Close()
	cfg.Delivery.Telegram.Enabled = true
	tok := "123:AUTO"
	cfg.Delivery.Telegram.BotToken = tok
	cfg.Delivery.Telegram.ChatID = "-10099"
	cfg.Delivery.Telegram.APIBaseURL = tgSrv.URL

	// Primary `agy` fails (simulating quota/timeout) -> automatic failover to `pig`!
	// Attempt 1 writes `TOKEN_MODE=safe`, Adversarial Reviewer critiques it -> Attempt 2 auto-heals to `TOKEN_MODE=safe_verified`!
	var pigCalls atomic.Int32
	eng := &agent.FallbackEngine{
		Primary: agent.FuncEngine{
			EngineName: "agy",
			Fn: func(_ context.Context, _ agent.ProposeRequest) (agent.ProposeResult, error) {
				return agent.ProposeResult{}, errors.New("agy 429 quota exceeded")
			},
		},
		Secondary: agent.FuncEngine{
			EngineName: "pig",
			Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
				n := pigCalls.Add(1)
				if n == 1 {
					writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
					return agent.ProposeResult{RootCause: "set TOKEN_MODE=safe", CommitSummary: "fix: safe mode"}, nil
				}
				if !strings.Contains(req.PriorGateFeedback, "explicit comment") {
					t.Errorf("expected adversarial reviewer critique fed back into attempt 2, got: %s", req.PriorGateFeedback)
				}
				writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "# guarded\nTOKEN_MODE=safe\n")
				return agent.ProposeResult{RootCause: "set TOKEN_MODE=safe with explicit guard comment", CommitSummary: "fix: guarded safe token mode"}, nil
			},
		},
	}

	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}
	var revCalls atomic.Int32
	sup.SetReviewer(agent.FuncReviewer{
		ReviewerName: "critic:pig",
		Fn: func(_ context.Context, req agent.ReviewRequest) (policy.ReviewVerdict, error) {
			if revCalls.Add(1) == 1 {
				return policy.ReviewVerdict{
					Evaluated:  true,
					Approved:   false,
					Confidence: 60,
					RiskFlags:  []string{"missing_comment"},
					Reason:     "add an explicit comment explaining the safe token guard",
				}, nil
			}
			return policy.ReviewVerdict{
				Evaluated:  true,
				Approved:   true,
				Confidence: 95,
				Reason:     "minimal surgical fix verified cleanly",
			}, nil
		},
	})

	// Stage 1: Proactive HealthProbeWatcher detects broken main@HEAD autonomously (ZERO manual emit!)
	probe := &watcher.HealthProbeWatcher{
		RepoID:           cfg.RepoID(),
		RepoPath:         cfg.Repo.Path,
		WorktreesRoot:    cfg.WorktreesRoot(),
		Branch:           "main",
		Command:          cfg.Gate.VerifyCmd,
		OnlyOnHeadChange: true,
		Worktree:         worktree.NewManager(),
		Cursors:          st,
		Emit: func(wCtx context.Context, provider string, ev ingest.TriggerEvent) error {
			_, e := sup.SubmitEventWithProvider(wCtx, provider, ev)
			return e
		},
	}
	emitted, err := probe.PollOnce(ctx)
	if err != nil || emitted != 1 {
		t.Fatalf("expected HealthProbeWatcher to emit 1 failure, got emitted=%d err=%v", emitted, err)
	}

	// Execute closed loop with ZERO human clicks!
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}

	// Verify main branch was automatically healed AND dirty buffer preserved!
	confBytes, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "service.conf"))
	if !strings.Contains(string(confBytes), "# guarded\nTOKEN_MODE=safe") {
		t.Fatalf("expected zero-human autopilot to land attempt-2 reviewed fix, got %q", string(confBytes))
	}
	dirtyBytes, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "wip_dev.txt"))
	if string(dirtyBytes) != "unsaved developer work\n" {
		t.Fatalf("expected dirty developer buffer untouched, got %q", string(dirtyBytes))
	}

	// Verify Autopilot metrics & Verified Episodic Fix Memory writeback!
	ap, _ := st.AutopilotMetrics(cfg.RepoID(), time.Now().UnixMilli())
	if ap.TotalAutoApplied != 1 || ap.TotalPostVerified != 1 || ap.TotalRolledBack != 0 || ap.PositiveMemories != 1 {
		t.Fatalf("unexpected autopilot metrics: %+v", ap)
	}
	mems, _ := st.ListFixMemory(cfg.RepoID(), 5)
	if len(mems) != 1 || mems[0].Outcome != "VERIFIED_LANDED" {
		t.Fatalf("expected 1 VERIFIED_LANDED episodic memory, got %+v", mems)
	}
	if pigCalls.Load() != 2 || revCalls.Load() != 2 {
		t.Fatalf("expected 2 failover attempts + 2 adversarial reviews, got pig=%d rev=%d", pigCalls.Load(), revCalls.Load())
	}
}

func TestAutopilot_PostApplyFailure_InstantAutoRollback_CircuitOpen_NegativeMemory(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)
	cfg.Daemon.AutonomyMode = "autopilot"
	cfg.Autopilot.PostApplyVerify = true
	cfg.Autopilot.PostApplyCmd = "echo 'CANARY SMOKE FAILED: 500 spike' && exit 1"
	cfg.Autopilot.AutoRollbackOnFailure = true
	cfg.Autopilot.NotifyMode = "digest_only" // Rollbacks MUST still alert urgently!

	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "wip_dev.txt"), "unsaved notes\n")

	var urgentAlerts atomic.Int32
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if txt, _ := body["text"].(string); strings.Contains(txt, "AUTO-ROLLED BACK") {
			urgentAlerts.Add(1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 88}})
	}))
	defer tgSrv.Close()
	cfg.Delivery.Telegram.Enabled = true
	tgRB := "123:RB"
	cfg.Delivery.Telegram.BotToken = tgRB
	cfg.Delivery.Telegram.ChatID = "-10099"
	cfg.Delivery.Telegram.APIBaseURL = tgSrv.URL

	eng := agent.FuncEngine{
		EngineName: "agy",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
			return agent.ProposeResult{RootCause: "fixed config", CommitSummary: "fix: safe token"}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", CommitSHA: baseSHA, Actor: "alice", RawLog: "TokenError",
	})
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}

	// Verify main branch was INSTANTLY rolled back to baseSHA & broken content restored & dirty file untouched!
	curHead := strings.TrimSpace(runGitCmd(t, cfg.Repo.Path, "rev-parse", "HEAD"))
	if curHead != baseSHA {
		t.Fatalf("expected instant auto-rollback to baseSHA %s, got HEAD=%s", baseSHA, curHead)
	}
	confBytes, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "service.conf"))
	if strings.TrimSpace(string(confBytes)) != "TOKEN_MODE=broken" {
		t.Fatalf("expected service.conf rolled back to broken, got %q", string(confBytes))
	}
	dirtyBytes, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "wip_dev.txt"))
	if string(dirtyBytes) != "unsaved notes\n" {
		t.Fatalf("expected dirty file preserved through rollback, got %q", string(dirtyBytes))
	}

	// Verify card marked AUTO_ROLLED_BACK, circuit OPEN, negative fix memory recorded, and urgent alert sent!
	cards, _ := st.ListCards("AUTO_ROLLED_BACK", 5)
	if len(cards) != 1 {
		t.Fatalf("expected 1 AUTO_ROLLED_BACK card, got %+v", cards)
	}
	circuits, _ := st.ListCircuits()
	if len(circuits) == 0 || circuits[0].State != store.CircuitOpen {
		t.Fatalf("expected fingerprint circuit breaker tripped OPEN after auto-rollback, got %+v", circuits)
	}
	mems, _ := st.ListFixMemory(cfg.RepoID(), 5)
	if len(mems) != 1 || mems[0].Outcome != "AUTO_ROLLED_BACK" {
		t.Fatalf("expected 1 AUTO_ROLLED_BACK negative fix memory, got %+v", mems)
	}
	if urgentAlerts.Load() == 0 {
		t.Fatalf("expected rollback alert to bypass digest_only and fire immediately")
	}
}

func TestAutopilot_BorsFreshBaseReverify_BlocksDriftedSemanticConflict(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)
	cfg.Daemon.AutonomyMode = "autopilot"
	cfg.Autopilot.FreshBaseReverify = true

	// Replace verify script to check BOTH service.conf and guard.conf so a concurrent commit on guard.conf breaks combined state!
	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "scripts", "verify.sh"), "#!/bin/sh\nset -e\ngrep -q '^TOKEN_MODE=safe' service.conf\n! grep -q 'INCOMPATIBLE=true' guard.conf 2>/dev/null || exit 1\n")
	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "guard.conf"), "INCOMPATIBLE=false\n")
	runGitCmd(t, cfg.Repo.Path, "add", "scripts/verify.sh", "guard.conf")
	runGitCmd(t, cfg.Repo.Path, "commit", "-m", "add guard.conf")
	baseSHA = strings.TrimSpace(runGitCmd(t, cfg.Repo.Path, "rev-parse", "HEAD"))

	eng := agent.FuncEngine{
		EngineName: "agy",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			// Fix service.conf in the isolated worktree (at baseSHA, where guard.conf is compatible)
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
			// Concurrently land an unrelated commit on main that causes the COMBINED tree to fail verify.sh!
			writeRepoFile(t, filepath.Join(cfg.Repo.Path, "guard.conf"), "INCOMPATIBLE=true\n")
			runGitCmd(t, cfg.Repo.Path, "add", "guard.conf")
			runGitCmd(t, cfg.Repo.Path, "commit", "-m", "concurrent commit breaking combined verification")
			return agent.ProposeResult{RootCause: "fixed service.conf", CommitSummary: "fix: safe token"}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", CommitSHA: baseSHA, Actor: "alice", RawLog: "TokenError",
	})
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}

	// Bors Fresh-Base Re-Verification MUST have refused auto-apply and escalated the card to PENDING!
	pending, _ := st.ListCards("PENDING", 5)
	if len(pending) != 1 {
		t.Fatalf("expected Bors fresh-base re-verification failure to escalate card to PENDING, got %+v", pending)
	}
	confBytes, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "service.conf"))
	if strings.TrimSpace(string(confBytes)) != "TOKEN_MODE=broken" {
		t.Fatalf("expected main service.conf untouched when Bors fresh-base re-verify failed, got %q", string(confBytes))
	}
}

func TestAutopilot_DenyPathEscalatesGracefullyToHumanApproval(t *testing.T) {
	ctx := context.Background()
	cfg, st, _ := setupE2ERepoAndConfig(t)
	cfg.Daemon.AutonomyMode = "autopilot"

	// Put target file under internal/auth/ (covered by default autopilot deny_paths: **/auth/**)
	_ = os.MkdirAll(filepath.Join(cfg.Repo.Path, "internal", "auth"), 0o755)
	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "internal", "auth", "token.cfg"), "AUTH_SAFE=false\n")
	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "scripts", "verify.sh"), "#!/bin/sh\ngrep -q 'AUTH_SAFE=true' internal/auth/token.cfg\n")
	runGitCmd(t, cfg.Repo.Path, "add", ".")
	runGitCmd(t, cfg.Repo.Path, "commit", "-m", "add auth config")
	baseSHA := strings.TrimSpace(runGitCmd(t, cfg.Repo.Path, "rev-parse", "HEAD"))

	eng := agent.FuncEngine{
		EngineName: "agy",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			writeRepoFile(t, filepath.Join(req.WorktreePath, "internal", "auth", "token.cfg"), "AUTH_SAFE=true\n")
			return agent.ProposeResult{RootCause: "enabled AUTH_SAFE", CommitSummary: "fix(auth): enable guard"}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", CommitSHA: baseSHA, Actor: "alice", RawLog: "AuthBroken",
	})
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}

	// Gate passed, BUT Policy Gate denied auto-apply due to **/auth/** -> gracefully parked PENDING!
	pending, _ := st.ListCards("PENDING", 5)
	if len(pending) != 1 || pending[0].CardKind != store.CardVerifiedReady {
		t.Fatalf("expected sensitive auth patch to escalate to PENDING VERIFIED_READY card, got %+v", pending)
	}
	ap, _ := st.AutopilotMetrics(cfg.RepoID(), time.Now().UnixMilli())
	if ap.TotalAutoApplied != 0 {
		t.Fatalf("expected 0 auto-applies for sensitive auth path, got %+v", ap)
	}
}

type fakePRPublisher struct {
	called int
	spec   worktree.PRSpec
}

func (f *fakePRPublisher) PublishPR(_ context.Context, spec worktree.PRSpec) (worktree.PRResult, error) {
	f.called++
	f.spec = spec
	return worktree.PRResult{
		HeadBranch:   spec.HeadBranch,
		PRURL:        "https://github.com/dorokuma/nightwatch/pull/42",
		AutoMergeSet: spec.AutoMerge,
		Detail:       "opened PR https://github.com/dorokuma/nightwatch/pull/42 [auto-merge enabled]",
	}, nil
}

func TestAutopilot_PRMode_MaterializesBranchPublishesPRAndPreservesMainWorktree(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)
	cfg.Daemon.AutonomyMode = "autopilot"
	cfg.Autopilot.PRMode = true
	cfg.Autopilot.PRAutoMerge = true

	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "wip_dev.txt"), "unsaved local work\n")

	eng := agent.FuncEngine{
		EngineName: "agy",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
			return agent.ProposeResult{RootCause: "service.conf token mode guard", CommitSummary: "fix: enable safe token mode"}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}
	pub := &fakePRPublisher{}
	sup.SetPRPublisher(pub)

	_, _ = sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", CommitSHA: baseSHA, Actor: "alice", RawLog: "TokenError",
	})
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}

	if pub.called != 1 {
		t.Fatalf("expected PRPublisher called once, got %d", pub.called)
	}
	if !strings.HasPrefix(pub.spec.HeadBranch, "nightwatch/auto-") || !strings.Contains(pub.spec.BodyMarkdown, "<!-- nightwatch:meta") {
		t.Fatalf("unexpected PR spec: %+v", pub.spec)
	}
	// Main branch MUST remain untouched at baseSHA (branch-protected repo invariant!)
	curMain := strings.TrimSpace(runGitCmd(t, cfg.Repo.Path, "rev-parse", "refs/heads/main"))
	if curMain != baseSHA {
		t.Fatalf("PR mode MUST NOT advance protected main branch: want %s, got %s", baseSHA, curMain)
	}
	// PR branch MUST exist pointing at verified commit
	if prSHA := strings.TrimSpace(runGitCmd(t, cfg.Repo.Path, "rev-parse", "refs/heads/"+pub.spec.HeadBranch)); prSHA == "" || prSHA == baseSHA {
		t.Fatalf("expected materialized PR branch %s to point at verified commit, got %q", pub.spec.HeadBranch, prSHA)
	}
	// Dirty developer file untouched
	dirty, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "wip_dev.txt"))
	if string(dirty) != "unsaved local work\n" {
		t.Fatalf("expected dirty file untouched, got %q", string(dirty))
	}
	// Card marked APPLIED with PR outcome & undo cleanly deletes the PR branch
	applied, _ := st.ListCards("APPLIED", 5)
	if len(applied) != 1 || !strings.Contains(applied[0].ApplyOutcome, "pull/42") {
		t.Fatalf("expected 1 APPLIED card with PR URL, got %+v", applied)
	}
	if _, _, err := sup.UndoCardApply(ctx, applied[0].CardID, "cli"); err != nil {
		t.Fatalf("expected UndoCardApply to delete PR branch cleanly: %v", err)
	}
}
