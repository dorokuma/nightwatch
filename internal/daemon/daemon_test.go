package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/store"
)

func setupE2ERepoAndConfig(t *testing.T) (config.Config, *store.Store, string) {
	t.Helper()
	repoDir := t.TempDir()
	stateDir := t.TempDir()

	runGitCmd(t, repoDir, "init", "-b", "main")
	runGitCmd(t, repoDir, "config", "user.name", "Human Dev")
	runGitCmd(t, repoDir, "config", "user.email", "human@example.com")

	// Makefile verifies token.txt contains expected verified value (without running slow nested compilers)
	writeRepoFile(t, filepath.Join(repoDir, "Makefile"), "check:\n\t@sh ./scripts/verify.sh\n")
	writeRepoFile(t, filepath.Join(repoDir, "scripts", "verify.sh"), "#!/bin/sh\nset -e\ngrep -q '^TOKEN_MODE=safe' service.conf\n")
	writeRepoFile(t, filepath.Join(repoDir, "service.conf"), "TOKEN_MODE=broken\n")
	writeRepoFile(t, filepath.Join(repoDir, "service_test.go"), "package service\n")
	writeRepoFile(t, filepath.Join(repoDir, "notes.md"), "initial notes\n")

	runGitCmd(t, repoDir, "add", ".")
	runGitCmd(t, repoDir, "commit", "-m", "initial broken baseline")
	baseSHA := strings.TrimSpace(runGitCmd(t, repoDir, "rev-parse", "HEAD"))

	cfg := config.Default(repoDir)
	cfg.Daemon.StateDir = stateDir
	key := "whsec_e2e_fixture"
	cfg.Daemon.WebhookSecret = key
	cfg.Daemon.WorkerConcurrency = 1
	cfg.Debounce.QuietPeriodMs = 2000
	cfg.Debounce.MaxWaitMs = 10000
	cfg.Debounce.CooldownSec = 60
	cfg.Delivery.Telegram.AllowedUserIDs = []string{"4242"}
	if err := cfg.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return cfg, st, baseSHA
}

func runGitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func writeRepoFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEnd_StormCoalesce_BoundedSelfHeal_Refine_ZeroTouchApply_AndAntiLoopBlock(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)

	// Keep an uncommitted dirty edit in developer's main worktree throughout the entire autopilot lifecycle!
	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "notes.md"), "developer unsaved notes in main worktree\n")

	var invocations atomic.Int32
	eng := agent.FuncEngine{
		EngineName: "test-self-healer",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			n := invocations.Add(1)
			if strings.Contains(req.HumanRefineFeedback, "safe_strict") {
				writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe_strict\n")
				return agent.ProposeResult{
					RootCause:     "service.conf:1 upgraded TOKEN_MODE to safe_strict per human review",
					CommitSummary: "fix(conf): enforce safe_strict token mode",
				}, nil
			}
			if n == 1 {
				// Attempt 1 fails `make check` so self-healing loop must feed gate failure into Attempt 2!
				writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=still_wrong\n")
				return agent.ProposeResult{
					RootCause:     "first hypothesis incomplete",
					CommitSummary: "fix: attempt 1",
				}, nil
			}
			// Attempt 2 inspects feedback and fixes service.conf so `make check` turns green!
			if req.PriorGateFeedback == "" {
				t.Errorf("expected PriorGateFeedback populated on self-heal attempt 2")
			}
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
			return agent.ProposeResult{
				RootCause:     "service.conf:1 TOKEN_MODE=broken caused verification failure",
				CommitSummary: "fix(conf): restore safe token mode",
			}, nil
		},
	}

	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Burst 12 identical error events into supervisor -> coalesced into 1 bucket!
	now := time.Now().UnixMilli()
	for i := 0; i < 12; i++ {
		out, err := sup.SubmitEvent(ctx, ingest.TriggerEvent{
			SourceKind:   "ci_failure",
			Branch:       "main",
			CommitSHA:    baseSHA,
			Actor:        "alice",
			Title:        "CI check failed",
			RawLog:       fmt.Sprintf("2026-12-26T23:00:%02dZ Error: invalid token mode at service.go:42", i),
			ReceivedAtMs: now + int64(i*10),
		})
		if err != nil || !out.Verdict.Allowed {
			t.Fatalf("submit %d failed: %+v err=%v", i, out, err)
		}
	}

	// 2. Run supervisor tick (force flush) -> executes Attempt 1 (fails gate) -> Attempt 2 (passes gate) -> parks AWAITING_APPROVAL!
	processed, err := sup.Tick(ctx, now+5000, true)
	if err != nil || processed != 1 {
		t.Fatalf("expected 1 coalesced run processed, got %d err=%v", processed, err)
	}

	cards, err := st.ListCards("PENDING", 10)
	if err != nil || len(cards) != 1 {
		t.Fatalf("expected 1 PENDING decision card, got %+v err=%v", cards, err)
	}
	card := cards[0]
	if card.CardKind != store.CardVerifiedReady || card.CoalescedCount != 12 || card.Rev != 1 {
		t.Fatalf("unexpected card rev 1: %+v", card)
	}

	// 3. Human sends Refine feedback -> resumes in warm worktree, re-verifies `make check`, produces rev 2!
	if _, err := sup.RefineCard(ctx, card.CardID, card.Rev, "cli:alice", "Use safe_strict instead of safe"); err != nil {
		t.Fatalf("refine card: %v", err)
	}
	if n, err := sup.Tick(ctx, time.Now().UnixMilli(), false); err != nil || n != 1 {
		t.Fatalf("expected refined run executed, got n=%d err=%v", n, err)
	}
	refinedCard, err := st.GetCard(card.CardID)
	if err != nil || refinedCard.Rev != 2 || refinedCard.Status != store.CardPending {
		t.Fatalf("expected rev=2 PENDING card after refine, got %+v err=%v", refinedCard, err)
	}
	if !strings.Contains(refinedCard.PatchDiff, "TOKEN_MODE=safe_strict") {
		t.Fatalf("expected refined diff to contain safe_strict, got:\n%s", refinedCard.PatchDiff)
	}

	// 4. Human clicks Approve & Apply -> Zero-Touch Apply merges into checked-out main WITHOUT disturbing dirty notes.md!
	appliedCard, applyRes, err := sup.ApproveCard(ctx, refinedCard.CardID, refinedCard.Rev, "cli:alice")
	if err != nil {
		t.Fatalf("approve card: %v", err)
	}
	if appliedCard.Status != store.CardApplied || applyRes.Strategy != "checked_out_ff_only" {
		t.Fatalf("expected checked_out_ff_only APPLIED, got card=%+v res=%+v", appliedCard, applyRes)
	}
	confBytes, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "service.conf"))
	notesBytes, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "notes.md"))
	if strings.TrimSpace(string(confBytes)) != "TOKEN_MODE=safe_strict" {
		t.Fatalf("expected main service.conf updated to safe_strict, got %q", string(confBytes))
	}
	if string(notesBytes) != "developer unsaved notes in main worktree\n" {
		t.Fatalf("developer dirty notes.md was disturbed: %q", string(notesBytes))
	}

	// 5. Anti-Loop Proof (L2/L3/L4 Defense-in-Depth): A new monitoring alert referencing the commit Nightwatch just applied
	// MUST be deterministically dropped (caught by L2 bot author, L3 trailer watermark, or L4 hop ledger)!
	loopOut, err := sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "runtime_log",
		Branch:     "main",
		CommitSHA:  applyRes.AppliedCommit,
		RawLog:     "brand new unrelated warning on autonomous commit",
	})
	if err != nil {
		t.Fatal(err)
	}
	if loopOut.Verdict.Allowed {
		t.Fatalf("expected second-order event on autonomous commit deterministically dropped, got %+v", loopOut.Verdict)
	}
}

func TestThrashingEscalationToDiagnosedBlocked_AndWebhookTelegramHTTPGateway(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)

	// Subtest A: Unfixable thrashing escalates cleanly to DIAGNOSED_BLOCKED and resets worktree
	thrashEng := agent.FuncEngine{
		EngineName: "thrasher",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), fmt.Sprintf("TOKEN_MODE=still_bad_%d\n", req.Attempt))
			return agent.ProposeResult{RootCause: "blocked on missing external migration"}, nil
		},
	}
	supBlocked, err := daemon.NewSupervisor(cfg, st, nil, thrashEng, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = supBlocked.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "runtime_log", Branch: "main", CommitSHA: baseSHA, RawLog: "Error: DB column missing",
	})
	if _, err := supBlocked.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}
	cards, _ := st.ListCards("PENDING", 10)
	if len(cards) != 1 || cards[0].CardKind != store.CardDiagnosedBlocked {
		t.Fatalf("expected DIAGNOSED_BLOCKED card, got %+v", cards)
	}
	// Worktree must have been reset cleanly to baseSHA (no broken service.conf left behind!)
	wtConf, err := os.ReadFile(filepath.Join(cards[0].WorktreePath, "service.conf"))
	if err != nil || strings.TrimSpace(string(wtConf)) != "TOKEN_MODE=broken" {
		t.Fatalf("expected DIAGNOSED_BLOCKED worktree cleanly reset to baseline, got %q err=%v", string(wtConf), err)
	}
	_, _ = supBlocked.RejectCard(ctx, cards[0].CardID, cards[0].Rev, "cli", 0, "dismiss")

	// Subtest B: Signed HTTP Webhook event ingestion + Telegram compact callback approval
	fixEng := agent.FuncEngine{
		EngineName: "fixer",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
			return agent.ProposeResult{RootCause: "fixed via webhook trigger", CommitSummary: "fix: webhook"}, nil
		},
	}
	supHTTP, err := daemon.NewSupervisor(cfg, st, nil, fixEng, nil)
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := httptest.NewServer(supHTTP.Handler())
	defer httpSrv.Close()

	// Unsigned request to POST /v1/events MUST return 401 Unauthorized
	evBody, _ := json.Marshal(ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", CommitSHA: baseSHA, Title: "Webhook CI fail", RawLog: "TokenModeFailure",
	})
	respUnauth, err := http.Post(httpSrv.URL+"/v1/events", "application/json", bytes.NewReader(evBody))
	if err != nil || respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unsigned webhook, got status=%v err=%v", respUnauth.StatusCode, err)
	}
	_ = respUnauth.Body.Close()

	// Properly signed Standard Webhooks POST /v1/events -> 202 Accepted
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	reqSigned, _ := http.NewRequest(http.MethodPost, httpSrv.URL+"/v1/events", bytes.NewReader(evBody))
	reqSigned.Header.Set("Content-Type", "application/json")
	reqSigned.Header.Set("webhook-id", "msg_wh_99")
	reqSigned.Header.Set("webhook-timestamp", ts)
	reqSigned.Header.Set("webhook-signature", delivery.SignStandardWebhook(cfg.Daemon.WebhookSecret, "msg_wh_99", ts, evBody))
	respOK, err := http.DefaultClient.Do(reqSigned)
	if err != nil || respOK.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted for signed webhook, got %v err=%v", respOK.StatusCode, err)
	}
	_ = respOK.Body.Close()

	_, _ = supHTTP.Tick(ctx, time.Now().UnixMilli(), true)
	pending, _ := st.ListCards("PENDING", 10)
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending card from webhook, got %+v", pending)
	}
	targetCard := pending[0]
	cbData := delivery.EncodeCompactCallback("a", targetCard.CardID, targetCard.Rev)

	// Removed /v1/callbacks/telegram HTTP endpoint MUST return 404 (Telegram uses Zero-NAT long polling only!)
	unauthTG, _ := json.Marshal(map[string]any{
		"callback_query": map[string]any{"id": "cb1", "data": cbData, "from": map[string]any{"id": 9999}},
	})
	respGone, _ := http.Post(httpSrv.URL+"/v1/callbacks/telegram", "application/json", bytes.NewReader(unauthTG))
	if respGone.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 Not Found for removed /v1/callbacks/telegram endpoint, got %d", respGone.StatusCode)
	}
	_ = respGone.Body.Close()

	// Approve directly via CAS API -> applies patch to main!
	if _, _, err := supHTTP.ApproveCard(ctx, targetCard.CardID, targetCard.Rev, "telegram:4242"); err != nil {
		t.Fatalf("ApproveCard failed: %v", err)
	}

	finalConf, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "service.conf"))
	if strings.TrimSpace(string(finalConf)) != "TOKEN_MODE=safe" {
		t.Fatalf("expected approve to apply fix to main, got %q", string(finalConf))
	}
}
