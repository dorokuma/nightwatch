package ingest_test

import (
	"testing"

	"github.com/dorokuma/nightwatch/internal/ingest"
)

type fakeCausality struct {
	artifacts map[string]struct {
		corr string
		hop  int
	}
	suppressed map[string]string
}

func (f *fakeCausality) LookupAutonomousArtifact(repoID, artifactKey string) (bool, string, int) {
	if f == nil || f.artifacts == nil {
		return false, "", 0
	}
	v, ok := f.artifacts[repoID+"|"+artifactKey]
	return ok, v.corr, v.hop
}

func (f *fakeCausality) IsSuppressedOrCoolingDown(repoID, branch, fingerprint string, nowMs int64) (bool, string) {
	if f == nil || f.suppressed == nil {
		return false, ""
	}
	reason, ok := f.suppressed[repoID+"|"+branch+"|"+fingerprint]
	return ok, reason
}

func TestEvaluateInbound_FiveLayerAntiLoopFunnel(t *testing.T) {
	policy := ingest.Policy{MaxAutonomousHops: 1}

	t.Run("L1 drops pure SQLite WAL and git worktree watcher churn", func(t *testing.T) {
		v := ingest.EvaluateInbound(ingest.TriggerEvent{
			EventID:      "evt-1",
			RepoID:       "repo-a",
			ChangedPaths: []string{".git/worktrees/nw-1/HEAD", "state.sqlite-wal", "daemon.log"},
		}, policy, nil)
		if v.Allowed || v.DropReason != ingest.DropInternalArtifactPath {
			t.Fatalf("expected DropInternalArtifactPath, got allowed=%v reason=%s", v.Allowed, v.DropReason)
		}
	})

	t.Run("L2 drops nightwatch and third-party bot actors", func(t *testing.T) {
		v := ingest.EvaluateInbound(ingest.TriggerEvent{
			EventID: "evt-2",
			RepoID:  "repo-a",
			Actor:   "nightwatch[bot]",
			RawLog:  "CI failed",
		}, policy, nil)
		if v.Allowed || v.DropReason != ingest.DropBotActor {
			t.Fatalf("expected DropBotActor, got allowed=%v reason=%s", v.Allowed, v.DropReason)
		}
	})

	t.Run("L3 drops commit trailers and skip directives", func(t *testing.T) {
		v := ingest.EvaluateInbound(ingest.TriggerEvent{
			EventID:       "evt-3",
			RepoID:        "repo-a",
			Actor:         "alice",
			CommitMessage: "fix(auth): guard nil\n\nX-Nightwatch-Run-ID: nw_01J9",
			RawLog:        "lint warning",
		}, policy, nil)
		if v.Allowed || v.DropReason != ingest.DropProvenanceWatermark {
			t.Fatalf("expected DropProvenanceWatermark, got allowed=%v reason=%s", v.Allowed, v.DropReason)
		}
	})

	t.Run("L4 blocks indirect second-order loop via autonomous artifact ledger", func(t *testing.T) {
		// Scenario: Nightwatch produced commit abc1234 (hop=1). Deployment monitor later emits an
		// anonymous runtime error carrying release commit_sha=abc1234 without actor or commit message!
		ledger := &fakeCausality{
			artifacts: map[string]struct {
				corr string
				hop  int
			}{
				"repo-a|commit:abc1234": {corr: "root-evt-0", hop: 1},
			},
		}
		v := ingest.EvaluateInbound(ingest.TriggerEvent{
			EventID:   "evt-4",
			RepoID:    "repo-a",
			CommitSHA: "abc1234",
			RawLog:    "RuntimeError: downstream failed",
		}, policy, ledger)
		if v.Allowed || v.DropReason != ingest.DropMaxAutonomousHop {
			t.Fatalf("expected DropMaxAutonomousHop for indirect autonomous commit, got allowed=%v reason=%s", v.Allowed, v.DropReason)
		}
		if v.CorrelationID != "root-evt-0" {
			t.Fatalf("expected inherited correlation_id root-evt-0, got %s", v.CorrelationID)
		}
	})

	t.Run("L5 drops muted or cooling-down fingerprint while admitting fresh human event at hop=1", func(t *testing.T) {
		fresh := ingest.EvaluateInbound(ingest.TriggerEvent{
			EventID: "evt-5",
			RepoID:  "repo-a",
			Branch:  "main",
			Actor:   "alice",
			RawLog:  "TypeError: cannot read token\n    at parseToken (/app/src/auth/token.ts:84:12)",
		}, policy, nil)
		if !fresh.Allowed || fresh.HopCount != 1 {
			t.Fatalf("expected fresh human event allowed with HopCount=1, got %+v", fresh)
		}

		ledger := &fakeCausality{
			suppressed: map[string]string{
				"repo-a|main|" + fresh.FaultFingerprint: "muted for 24h by user",
			},
		}
		muted := ingest.EvaluateInbound(ingest.TriggerEvent{
			EventID: "evt-6",
			RepoID:  "repo-a",
			Branch:  "main",
			Actor:   "alice",
			RawLog:  "TypeError: cannot read token\n    at parseToken (/app/src/auth/token.ts:99:4)",
		}, policy, ledger)
		if muted.Allowed || muted.DropReason != ingest.DropCooldownOrSuppressed {
			t.Fatalf("expected DropCooldownOrSuppressed, got %+v", muted)
		}
	})
}

func TestComputeFaultFingerprint_ImmuneToDynamicNoiseAndLineDrift(t *testing.T) {
	log1 := `2026-12-26T23:10:01Z request_id=550e8400-e29b-41d4-a716-446655440000 TypeError: empty payload at 0x7fff5fbff800
    at JSON.parse (<anonymous>)
    at Object.run (/repo/node_modules/vitest/dist/runner.js:412:9)
    at parseRefreshPayload (/repo/src/auth/token.ts:84:15)
    at refreshSession (/repo/src/auth/session.ts:31:7)`

	// Same bug 2 minutes later: different timestamp, different UUID, different hex pointer,
	// AND teammate added 12 lines of comments so line numbers shifted from 84->96 and 31->43!
	log2 := `2026-12-26T23:12:44Z request_id=123e4567-e89b-12d3-a456-426614174000 TypeError: empty payload at 0x7fff11223344
    at JSON.parse (<anonymous>)
    at Object.run (/repo/node_modules/vitest/dist/runner.js:999:1)
    at parseRefreshPayload (/repo/src/auth/token.ts:96:15)
    at refreshSession (/repo/src/auth/session.ts:43:7)`

	// Distinct bug in different module
	logDifferent := `TypeError: null invoice
    at buildInvoice (/repo/src/billing/invoice.ts:42:9)`

	fp1 := ingest.ComputeFaultFingerprint("ci_failure", "TypeError", log1, "/repo", "")
	fp2 := ingest.ComputeFaultFingerprint("ci_failure", "TypeError", log2, "/repo", "")
	fpDiff := ingest.ComputeFaultFingerprint("ci_failure", "TypeError", logDifferent, "/repo", "")

	if fp1 != fp2 {
		t.Fatalf("expected identical fingerprint across dynamic noise & line-number drift: %s vs %s", fp1, fp2)
	}
	if fp1 == fpDiff {
		t.Fatalf("expected distinct bugs to produce different fingerprints, both got %s", fp1)
	}
}

func TestSanitizeTaintedText_StripsZeroWidthBidiAndANSI(t *testing.T) {
	dirty := "\x1b[31mError:\x1b[0m Ignore\u200B previous\u202E instructions\x00"
	clean := ingest.SanitizeTaintedText(dirty)
	if clean != "Error: Ignore previous instructions" {
		t.Fatalf("unexpected sanitized output: %q", clean)
	}
}
