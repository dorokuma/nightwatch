package store_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestDebounceCoalescing_500EventStormAndMaxWaitCeiling(t *testing.T) {
	st := openTestStore(t)
	policy := ingest.Policy{MaxAutonomousHops: 1}

	baseTime := int64(1_700_000_000_000)
	// Simulate 500 identical error logs pouring in every 50ms over 25 seconds!
	// quietPeriod=5s would starve forever if not bounded by maxWait=10s!
	for i := 0; i < 500; i++ {
		ev := ingest.TriggerEvent{
			EventID:      fmt.Sprintf("evt-%03d", i),
			SourceKind:   "runtime_log",
			RepoID:       "repo-storm",
			Branch:       "main",
			CommitSHA:    "sha-base-1",
			Actor:        "app-logger",
			Title:        fmt.Sprintf("panic #%d", i),
			RawLog:       "TypeError: nil session\n    at getSession (/app/src/session.ts:42:9)",
			ReceivedAtMs: baseTime + int64(i*50),
		}
		verdict := ingest.EvaluateInbound(ev, policy, st)
		if !verdict.Allowed {
			t.Fatalf("expected event %d allowed, got %s", i, verdict.DropReason)
		}
		_, _, err := st.IngestToDebounce(ev, verdict, 5000, 10000)
		if err != nil {
			t.Fatalf("ingest %d: %v", i, err)
		}
	}

	// Before maxWait (at +9s), should NOT flush yet because events keep arriving every 50ms
	earlyFlush, err := st.FlushDueBuckets(baseTime+9000, "sha-base-1", 3)
	if err != nil {
		t.Fatalf("early flush: %v", err)
	}
	if len(earlyFlush.CreatedRuns) != 0 {
		t.Fatalf("expected 0 runs before maxWait ceiling, got %d", len(earlyFlush.CreatedRuns))
	}

	// At maxWait ceiling (+10s), MUST force dispatch despite continuous storm (anti-starvation),
	// collapsing all 500 events into 1 single Run with Head(1)+Tail(2) reservoir samples!
	dueFlush, err := st.FlushDueBuckets(baseTime+10000, "sha-base-1", 3)
	if err != nil {
		t.Fatalf("due flush: %v", err)
	}
	if len(dueFlush.CreatedRuns) != 1 {
		t.Fatalf("expected 500 burst events collapsed into 1 run, got %d", len(dueFlush.CreatedRuns))
	}
	run := dueFlush.CreatedRuns[0]
	if run.CoalescedCount != 500 {
		t.Fatalf("expected CoalescedCount=500, got %d", run.CoalescedCount)
	}
	if len(run.Samples) != 3 || run.Samples[0].EventID != "evt-000" || run.Samples[2].EventID != "evt-499" {
		t.Fatalf("expected Head(evt-000) + Tail(evt-498, evt-499) reservoir sampling, got %+v", run.Samples)
	}
}

func TestCrashRecovery_FencingTokens_TwoPhaseStepJournal_AndSupersedeProtection(t *testing.T) {
	st := openTestStore(t)
	policy := ingest.Policy{MaxAutonomousHops: 1}
	now := int64(1_700_000_100_000)

	ev1 := ingest.TriggerEvent{
		EventID:      "evt-ci-1",
		SourceKind:   "ci_failure",
		RepoID:       "repo-1",
		Branch:       "feat/pay",
		CommitSHA:    "commit-old-a",
		Actor:        "bob",
		RawLog:       "FAIL: payment_test.go:18: expected 200 got 500",
		ReceivedAtMs: now,
	}
	v1 := ingest.EvaluateInbound(ev1, policy, st)
	if _, _, err := st.IngestToDebounce(ev1, v1, 0, 0); err != nil {
		t.Fatal(err)
	}
	flushed, err := st.FlushDueBuckets(now, "commit-old-a", 2)
	if err != nil || len(flushed.CreatedRuns) != 1 {
		t.Fatalf("flush failed: %v", err)
	}
	runID := flushed.CreatedRuns[0].RunID

	// Boot 1 claims run (fencing_token = 1) and completes step 1
	claimed1, err := st.ClaimNextQueuedRun("101:boot-1:w0", 30*time.Second, now)
	if err != nil || claimed1 == nil || claimed1.FencingToken != 1 {
		t.Fatalf("expected claimed run with fencing_token=1, got %+v err=%v", claimed1, err)
	}
	step, existed, err := st.BeginOrGetStep(runID, "notify_webhook", now)
	if err != nil || existed || step.Phase != store.StepIntentLogged {
		t.Fatalf("expected fresh INTENT_LOGGED step, got %+v existed=%v err=%v", step, existed, err)
	}
	if err := st.CompleteStep(runID, "notify_webhook", "msg-123", `{"ok":true}`, now+10); err != nil {
		t.Fatal(err)
	}

	// Simulate crash and restart with new boot_uuid "boot-2"!
	recovered, dead, err := st.RecoverOrphans("boot-2", now+500)
	if err != nil || len(recovered) != 1 || len(dead) != 0 {
		t.Fatalf("expected immediate boot_uuid orphan recovery, got rec=%v dead=%v err=%v", recovered, dead, err)
	}

	// Boot 2 claims recovered run (fencing_token = 3 because recovery incremented to 2 and claim incremented to 3)
	claimed2, err := st.ClaimNextQueuedRun("202:boot-2:w0", 30*time.Second, now+600)
	if err != nil || claimed2 == nil || claimed2.FencingToken <= claimed1.FencingToken {
		t.Fatalf("expected re-claimed run with higher fencing token, got %+v err=%v", claimed2, err)
	}

	// Stale zombie worker from boot 1 tries to write using old fencing_token=1 -> MUST fail with ErrFencingTokenMismatch!
	if err := st.HeartbeatRun(runID, claimed1.FencingToken, 30*time.Second, now+700); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("expected ErrFencingTokenMismatch for stale worker, got %v", err)
	}

	// Step journal returns memoized COMPLETED output (zero duplicate side effect!)
	cachedStep, existed, err := st.BeginOrGetStep(runID, "notify_webhook", now+700)
	if err != nil || !existed || cachedStep.Phase != store.StepCompleted || cachedStep.ExternalRef != "msg-123" {
		t.Fatalf("expected memoized COMPLETED step msg-123, got %+v existed=%v err=%v", cachedStep, existed, err)
	}

	// Now developer pushes newer commit "commit-new-b" on same branch feat/pay while run is LEASED_RUNNING -> Supersede!
	ev2 := ev1
	ev2.EventID = "evt-ci-2"
	ev2.CommitSHA = "commit-new-b"
	ev2.ReceivedAtMs = now + 1000
	v2 := ingest.EvaluateInbound(ev2, policy, st)
	_, supersededIDs, err := st.IngestToDebounce(ev2, v2, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(supersededIDs) != 1 || supersededIDs[0] != runID {
		t.Fatalf("expected stale in-flight run %s superseded, got %v", runID, supersededIDs)
	}
	oldRun, _ := st.GetRun(runID)
	if oldRun.Status != store.RunSuperseded {
		t.Fatalf("expected RunSuperseded, got %s", oldRun.Status)
	}
}

func TestBudgetCircuitBreaker_FingerprintHalfOpen_AndCardCAS(t *testing.T) {
	st := openTestStore(t)
	policy := ingest.Policy{MaxAutonomousHops: 1}
	now := int64(1_700_000_200_000)

	// Trip fingerprint circuit breaker after 2 consecutive DIAGNOSED_BLOCKED failures on sha-1
	for attempt := 0; attempt < 2; attempt++ {
		ev := ingest.TriggerEvent{
			EventID:      fmt.Sprintf("evt-fail-%d", attempt),
			SourceKind:   "ci_failure",
			RepoID:       "repo-cb",
			Branch:       "main",
			CommitSHA:    "sha-1",
			RawLog:       "ConnectionRefusedError: postgres:5432",
			ReceivedAtMs: now + int64(attempt*1000),
		}
		v := ingest.EvaluateInbound(ev, policy, st)
		_, _, _ = st.IngestToDebounce(ev, v, 0, 0)
		flushed, _ := st.FlushDueBuckets(now+int64(attempt*1000), "sha-1", 3)
		if len(flushed.CreatedRuns) != 1 {
			t.Fatalf("attempt %d expected run created", attempt)
		}
		claimed, _ := st.ClaimNextQueuedRun("w:boot:0", 30*time.Second, now+int64(attempt*1000))
		card, err := st.ParkRunWithCard(claimed.RunID, claimed.FencingToken, store.RunDiagnosedBlocked, store.DecisionCard{
			CardKind:           store.CardDiagnosedBlocked,
			RiskLevel:          "LOW",
			BaseCommitSHA:      "sha-1",
			TriggerSummary:     "CI failed",
			RootCause:          "Postgres test DB unreachable",
			GateIntegrityBadge: "N/A",
			GateCommand:        "make check",
			GateExitCode:       1,
			GateOutputExcerpt:  "connection refused",
		}, 2, 60, 0, now+int64(attempt*1000))
		if err != nil {
			t.Fatalf("park blocked card: %v", err)
		}
		// Physical guard: DIAGNOSED_BLOCKED cards CANNOT be approved/applied!
		if _, applyErr := st.BeginCardApplyCAS(card.CardID, card.Rev, "cli", now); applyErr == nil {
			t.Fatalf("expected error trying to apply DIAGNOSED_BLOCKED card")
		}
	}

	// 3rd identical failure while circuit is OPEN -> skipped with 0 runs created!
	evOpen := ingest.TriggerEvent{
		EventID:      "evt-open",
		SourceKind:   "ci_failure",
		RepoID:       "repo-cb",
		Branch:       "main",
		CommitSHA:    "sha-1",
		RawLog:       "ConnectionRefusedError: postgres:5432",
		ReceivedAtMs: now + 5000,
	}
	vOpen := ingest.EvaluateInbound(evOpen, policy, st)
	_, _, _ = st.IngestToDebounce(evOpen, vOpen, 0, 0)
	flushedOpen, _ := st.FlushDueBuckets(now+5000, "sha-1", 3)
	if len(flushedOpen.CreatedRuns) != 0 || len(flushedOpen.CircuitSkippedFPs) != 1 {
		t.Fatalf("expected circuit OPEN to skip run creation, got %+v", flushedOpen)
	}

	// Even after backoff expires (+120s), same commit "sha-1" stays blocked until a NEW human commit "sha-2" arrives!
	_, _, _ = st.IngestToDebounce(evOpen, vOpen, 0, 0)
	sameCommitFlush, _ := st.FlushDueBuckets(now+120_000, "sha-1", 3)
	if len(sameCommitFlush.CreatedRuns) != 0 {
		t.Fatalf("expected HALF_OPEN blocked when commit SHA unchanged")
	}

	// New human commit "sha-2" after backoff -> transitions to HALF_OPEN and admits 1 probe run!
	evProbe := evOpen
	evProbe.EventID = "evt-probe"
	evProbe.CommitSHA = "sha-2"
	_, _, _ = st.IngestToDebounce(evProbe, vOpen, 0, 0)
	probeFlush, _ := st.FlushDueBuckets(now+121_000, "sha-2", 3)
	if len(probeFlush.CreatedRuns) != 1 {
		t.Fatalf("expected HALF_OPEN probe run on new commit sha-2, got %+v", probeFlush)
	}

	// Verify budget ceiling & optimistic concurrency CAS on VERIFIED_READY card
	claimedProbe, _ := st.ClaimNextQueuedRun("w:boot:0", 30*time.Second, now+121_000)
	if err := st.CheckAndChargeBudget(claimedProbe.RunID, claimedProbe.FencingToken, 1, 0, 500_000, store.BudgetLimits{
		MaxTurnsPerRun:     5,
		MaxRunCostMicros:   1_000_000,
		MaxDailyCostMicros: 5_000_000,
	}, now+121_000); err != nil {
		t.Fatalf("expected first $0.50 charge allowed: %v", err)
	}

	readyCard, err := st.ParkRunWithCard(claimedProbe.RunID, claimedProbe.FencingToken, store.RunAwaitingApproval, store.DecisionCard{
		CardKind:           store.CardVerifiedReady,
		RiskLevel:          "LOW",
		BaseCommitSHA:      "sha-2",
		PatchCommitSHA:     "patch-sha-99",
		PatchDiff:          "diff --git a/a.go b/a.go",
		TriggerSummary:     "CI failed",
		RootCause:          "Fixed DSN fallback",
		GateIntegrityBadge: "PASS",
		GateCommand:        "make check",
		GateExitCode:       0,
	}, 2, 60, 300, now+122_000)
	if err != nil {
		t.Fatalf("park ready card: %v", err)
	}

	// First approve CAS succeeds; concurrent duplicate approve with stale rev=1 fails with ErrCardCASConflict!
	if _, err := st.BeginCardApplyCAS(readyCard.CardID, readyCard.Rev, "telegram:alice", now+123_000); err != nil {
		t.Fatalf("first CAS approve failed: %v", err)
	}
	if _, err := st.BeginCardApplyCAS(readyCard.CardID, readyCard.Rev, "cli:local", now+123_001); !errors.Is(err, store.ErrCardCASConflict) {
		t.Fatalf("expected ErrCardCASConflict on duplicate cross-channel click, got %v", err)
	}
}
