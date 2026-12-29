package store_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/store"
)

func TestPRWorkflow_HeadDriftPreemptsRefiningAndApprovedQueued(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_000_000)

	// 1. Existing workflow in REFINING with an active pending prompt
	wf, drifted, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 7, PRTitle: "feat: fix", PRAuthor: "alice",
		PRHeadSHA: "sha-1", State: store.PRStateRefining, FencingToken: 3, Rev: 1,
	}, now)
	if err != nil || drifted {
		t.Fatalf("initial upsert failed: drifted=%v err=%v", drifted, err)
	}
	if wf.Rev != 1 || wf.FencingToken != 3 || wf.State != store.PRStateRefining {
		t.Fatalf("unexpected initial workflow: %+v", wf)
	}
	prompt, err := st.CreatePendingPrompt(store.PendingPrompt{
		TargetKind: "pr_workflow", TargetID: wf.WorkflowID, ExpectedRev: wf.Rev,
		ExpectedHeadSHA: "sha-1", ExpiresAtMs: now + 600_000,
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	// New push arrives (sha-2) while REFINING -> atomic preemption
	driftedWF, drifted, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 7, PRHeadSHA: "sha-2", PRTitle: "feat: fix v2",
	}, now+1000)
	if err != nil || !drifted {
		t.Fatalf("expected head drift during REFINING, got drifted=%v err=%v", drifted, err)
	}
	if driftedWF.WorkflowID != wf.WorkflowID || driftedWF.Rev != 2 || driftedWF.FencingToken != 4 {
		t.Fatalf("expected rev=2 fencing=4, got %+v", driftedWF)
	}
	if driftedWF.State != store.PRStateDiscovered || driftedWF.ApprovedHeadSHA != "" || driftedWF.PRHeadSHA != "sha-2" {
		t.Fatalf("expected reset to DISCOVERED with cleared approval, got %+v", driftedWF)
	}
	// Old CAS on stale rev/head MUST conflict
	if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, 1, "sha-2", store.PRStateAuditing, "", "", "", now+2000); !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("expected CAS conflict on stale rev, got %v", err)
	}
	if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, 2, "sha-1", store.PRStateAuditing, "", "", "", now+2000); !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("expected CAS conflict on stale head sha, got %v", err)
	}

	// 2. Move to APPROVED_QUEUED then drift again -> preemption must still apply
	approved, err := st.ApplyPRDecisionCAS(wf.WorkflowID, 2, "sha-2", store.PRStateApprovedQueued, "sha-2", "", "1.2.3", now+3000)
	if err != nil {
		t.Fatalf("CAS to APPROVED_QUEUED failed: %v", err)
	}
	if approved.State != store.PRStateApprovedQueued || approved.ApprovedHeadSHA != "sha-2" || approved.ProposedSemver != "1.2.3" || approved.Rev != 3 {
		t.Fatalf("unexpected approved workflow: %+v", approved)
	}
	prompt2, err := st.CreatePendingPrompt(store.PendingPrompt{
		TargetKind: "pr_workflow", TargetID: wf.WorkflowID, ExpectedRev: approved.Rev,
		ExpectedHeadSHA: "sha-2", ExpiresAtMs: now + 600_000,
	}, now+3500)
	if err != nil {
		t.Fatal(err)
	}

	driftedAgain, drifted, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 7, PRHeadSHA: "sha-3",
	}, now+4000)
	if err != nil || !drifted {
		t.Fatalf("expected head drift during APPROVED_QUEUED, got drifted=%v err=%v", drifted, err)
	}
	if driftedAgain.Rev != 4 || driftedAgain.FencingToken != 5 || driftedAgain.State != store.PRStateDiscovered || driftedAgain.ApprovedHeadSHA != "" {
		t.Fatalf("expected APPROVED_QUEUED preemption reset, got %+v", driftedAgain)
	}
	// Stale CAS using old rev=3 or old head sha-2 MUST fail
	if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, 3, "sha-3", store.PRStateApprovedQueued, "sha-3", "", "", now+5000); !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("expected CAS conflict after APPROVED_QUEUED drift, got %v", err)
	}
	if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, 4, "sha-2", store.PRStateApprovedQueued, "sha-2", "", "", now+5000); !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("expected CAS conflict on old head sha, got %v", err)
	}

	// Pending prompts for this workflow MUST have been superseded on both drifts
	for _, p := range []store.PendingPrompt{prompt, prompt2} {
		if _, err := st.ConsumePendingPrompt(p.PromptID, now+6000); !errors.Is(err, store.ErrPromptNotActive) {
			t.Fatalf("expected superseded prompt %s to be non-active, got %v", p.PromptID, err)
		}
	}

	// Upsert same head sha while non-terminal does NOT drift
	same, drifted, err := st.UpsertPRWorkflow(store.PRWorkflow{RepoID: "repo-a", PRNumber: 7, PRHeadSHA: "sha-3"}, now+7000)
	if err != nil || drifted || same.Rev != 4 {
		t.Fatalf("expected same head sha to be non-drifting, got drifted=%v rev=%d err=%v", drifted, same.Rev, err)
	}

	// Lookup helpers
	byRepoPR, err := st.GetPRWorkflowByRepoPR("repo-a", 7)
	if err != nil || byRepoPR.WorkflowID != wf.WorkflowID {
		t.Fatalf("GetPRWorkflowByRepoPR failed: %+v err=%v", byRepoPR, err)
	}
	if _, err := st.GetPRWorkflowByID(wf.WorkflowID); err != nil {
		t.Fatalf("GetPRWorkflowByID failed: %v", err)
	}
	list, err := st.ListPRWorkflows(store.PRStateDiscovered, 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListPRWorkflows failed: %+v err=%v", list, err)
	}
}

func TestPRWorkflow_BlockedProtectedPathOnlyAllowsTerminalTransitions(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_100_000)

	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 9, PRHeadSHA: "head-1", TGChatID: -1001, TGThreadID: 42,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "head-1", store.PRStateBlockedProtected, "", "", "", now+1000)
	if err != nil {
		t.Fatalf("transition to BLOCKED_PROTECTED_PATH failed: %v", err)
	}
	if blocked.State != store.PRStateBlockedProtected || blocked.Rev != 2 {
		t.Fatalf("unexpected blocked workflow: %+v", blocked)
	}
	// No jump back to any approval/merge/audit state allowed
	for _, next := range []string{store.PRStateAwaitingTGDecision, store.PRStateApprovedQueued, store.PRStateMerging, store.PRStateAuditing, store.PRStateDiscovered} {
		if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, blocked.Rev, "head-1", next, "head-1", "", "", now+2000); !errors.Is(err, store.ErrPRWorkflowProtectedPathLocked) {
			t.Fatalf("expected protected-path lock for transition to %s, got %v", next, err)
		}
	}
	stillBlocked, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil || stillBlocked.State != store.PRStateBlockedProtected || stillBlocked.Rev != 2 {
		t.Fatalf("blocked workflow must stay unchanged after rejected transitions: %+v err=%v", stillBlocked, err)
	}
	rejected, err := st.ApplyPRDecisionCAS(wf.WorkflowID, blocked.Rev, "head-1", store.PRStateRejected, "", "", "", now+3000)
	if err != nil || rejected.State != store.PRStateRejected {
		t.Fatalf("expected REJECTED allowed from BLOCKED_PROTECTED_PATH, got %+v err=%v", rejected, err)
	}

	// CLOSED_UPSTREAM is also allowed
	wf2, _, err := st.UpsertPRWorkflow(store.PRWorkflow{RepoID: "repo-a", PRNumber: 10, PRHeadSHA: "head-2"}, now+4000)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := st.ApplyPRDecisionCAS(wf2.WorkflowID, wf2.Rev, "head-2", store.PRStateBlockedProtected, "", "", "", now+5000)
	if err != nil {
		t.Fatal(err)
	}
	closed, err := st.ApplyPRDecisionCAS(wf2.WorkflowID, b2.Rev, "head-2", store.PRStateClosedUpstream, "", "", "", now+6000)
	if err != nil || closed.State != store.PRStateClosedUpstream {
		t.Fatalf("expected CLOSED_UPSTREAM allowed, got %+v err=%v", closed, err)
	}

	// Thread lookup by (chat, thread)
	byThread, err := st.GetPRWorkflowByThread(-1001, 42)
	if err != nil || byThread.WorkflowID != wf.WorkflowID {
		t.Fatalf("GetPRWorkflowByThread failed: %+v err=%v", byThread, err)
	}
}

// TestPRWorkflow_BlockedProtectedPathFencedLockAndImmutableHead verifies that neither
// TransitionPRWorkflowFenced nor UpsertPRWorkflow can escape BLOCKED_PROTECTED_PATH or mutate
// pr_head_sha, and that entering a terminal state invalidates all in-flight fencing tokens.
func TestPRWorkflow_BlockedProtectedPathFencedLockAndImmutableHead(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_150_000)

	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 21, PRHeadSHA: "head-orig", State: store.PRStateAuditing,
		FencingToken: 4, LeaseOwner: "1:boot-a:w0", LeaseExpiresAtMs: now + 600_000,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "head-orig", store.PRStateBlockedProtected, "", "", "", now+100)
	if err != nil {
		t.Fatal(err)
	}
	// Entering BLOCKED_PROTECTED_PATH must immediately invalidate the old worker's token.
	if blocked.FencingToken != wf.FencingToken+1 {
		t.Fatalf("expected fencing token bump on terminal entry, got %d want %d", blocked.FencingToken, wf.FencingToken+1)
	}
	if _, err := st.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken, store.PRStateApprovedQueued, "", now+200); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("expected stale worker token to be invalidated, got %v", err)
	}

	// Even with the CURRENT token, TransitionPRWorkflowFenced cannot escape the protected lock.
	for _, next := range []string{store.PRStateApprovedQueued, store.PRStateMerging, store.PRStateDiscovered} {
		if _, err := st.TransitionPRWorkflowFenced(wf.WorkflowID, blocked.FencingToken, next, "", now+300); !errors.Is(err, store.ErrPRWorkflowProtectedPathLocked) {
			t.Fatalf("expected protected lock for fenced transition to %s, got %v", next, err)
		}
	}
	// UpsertPRWorkflow must NOT drift or overwrite pr_head_sha while blocked/terminal.
	afterUpsert, drifted, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 21, PRHeadSHA: "head-rewritten", State: store.PRStateDiscovered,
	}, now+400)
	if err != nil || drifted || afterUpsert.PRHeadSHA != "head-orig" || afterUpsert.State != store.PRStateBlockedProtected {
		t.Fatalf("blocked workflow must keep immutable head and state, got %+v drifted=%v err=%v", afterUpsert, drifted, err)
	}
	// Old rev replay via ApplyPRDecisionCAS must conflict.
	if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "head-orig", store.PRStateRejected, "", "", "", now+500); !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("expected CAS conflict on stale rev, got %v", err)
	}
	// Only REJECTED / CLOSED_UPSTREAM are allowed via fenced transition.
	rejected, err := st.TransitionPRWorkflowFenced(wf.WorkflowID, blocked.FencingToken, store.PRStateRejected, "policy", now+600)
	if err != nil || rejected.State != store.PRStateRejected {
		t.Fatalf("expected fenced transition to REJECTED allowed, got %+v err=%v", rejected, err)
	}
	if _, drifted, err := st.UpsertPRWorkflow(store.PRWorkflow{RepoID: "repo-a", PRNumber: 21, PRHeadSHA: "head-after-reject"}, now+700); err != nil || drifted {
		t.Fatalf("terminal workflow upsert must not drift, got drifted=%v err=%v", drifted, err)
	}
	final, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil || final.PRHeadSHA != "head-orig" || final.State != store.PRStateRejected {
		t.Fatalf("terminal workflow head/state drifted: %+v err=%v", final, err)
	}
}

// TestPRWorkflow_RecoverOrphansZeroLeaseAndExactBootUUID verifies that a zero lease expiry is
// never treated as expired and that boot UUIDs are matched structurally via exact segment.
func TestPRWorkflow_RecoverOrphansZeroLeaseAndExactBootUUID(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_160_000)

	zeroLease, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 31, PRHeadSHA: "h31", State: store.PRStateAuditing,
		LeaseOwner: "1:boot-current:w0", LeaseExpiresAtMs: 0, FencingToken: 2,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	oldBoot, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 32, PRHeadSHA: "h32", State: store.PRStateAuditing,
		LeaseOwner: "1:odd-boot-current-suffix:w0", LeaseExpiresAtMs: now + 600_000, FencingToken: 2,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	sameBoot, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 33, PRHeadSHA: "h33", State: store.PRStateAuditing,
		LeaseOwner: "1:boot-current:w1", LeaseExpiresAtMs: now + 600_000, FencingToken: 2,
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	recovered, err := st.RecoverOrphanPRWorkflows("boot-current", now+1000)
	if err != nil || len(recovered) != 1 || recovered[0] != oldBoot.WorkflowID {
		t.Fatalf("expected only old-boot workflow recovered, got %v err=%v", recovered, err)
	}
	for _, id := range []string{zeroLease.WorkflowID, sameBoot.WorkflowID} {
		wf, gErr := st.GetPRWorkflowByID(id)
		if gErr != nil || wf.State != store.PRStateAuditing || wf.FencingToken != 2 {
			t.Fatalf("workflow %s must stay untouched, got %+v err=%v", id, wf, gErr)
		}
	}
}

// TestRepoExclusiveLock_DifferentBootSameWorkflowRejected verifies that two overlapping daemon
// boots cannot reuse the same workflow ID to keep a live fencing token.
func TestRepoExclusiveLock_DifferentBootSameWorkflowRejected(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_170_000)

	tok, err := st.AcquireRepoExclusiveLock("repo-a", "wf-same", "merge", "1:boot-old:w0", time.Minute, now)
	if err != nil || tok != 1 {
		t.Fatalf("initial acquire failed: tok=%d err=%v", tok, err)
	}
	if again, err := st.AcquireRepoExclusiveLock("repo-a", "wf-same", "merge", "1:boot-old:w0", time.Minute, now+1000); err != nil || again != tok {
		t.Fatalf("same-boot reentrant acquire must keep token=%d, got %d err=%v", tok, again, err)
	}
	if _, err := st.AcquireRepoExclusiveLock("repo-a", "wf-same", "merge", "1:boot-new:w0", time.Minute, now+2000); !errors.Is(err, store.ErrRepoLockHeld) {
		t.Fatalf("expected ErrRepoLockHeld for different boot with same workflow, got %v", err)
	}
	tok2, err := st.AcquireRepoExclusiveLock("repo-a", "wf-same", "merge", "1:boot-new:w0", time.Minute, now+61_000)
	if err != nil || tok2 != tok+1 {
		t.Fatalf("expected expired-lease takeover token=%d, got %d err=%v", tok+1, tok2, err)
	}
}

// TestPRWorkflow_HeadDriftClearsLeaseAndScopesPromptSupersede verifies that Head-Drift preemption
// clears lease fields and only supersedes PENDING prompts of target_kind='pr_workflow'.
func TestPRWorkflow_HeadDriftClearsLeaseAndScopesPromptSupersede(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_180_000)

	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 41, PRHeadSHA: "sha-1", State: store.PRStateRefining,
		FencingToken: 2, LeaseOwner: "1:boot-a:w0", LeaseExpiresAtMs: now + 600_000,
		LastHeartbeatAtMs: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	prPrompt, err := st.CreatePendingPrompt(store.PendingPrompt{
		TargetKind: "pr_workflow", TargetID: wf.WorkflowID, ExpiresAtMs: now + 600_000,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	otherPrompt, err := st.CreatePendingPrompt(store.PendingPrompt{
		TargetKind: "other_kind", TargetID: wf.WorkflowID, ExpiresAtMs: now + 600_000,
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	drifted, wasDrift, err := st.UpsertPRWorkflow(store.PRWorkflow{RepoID: "repo-a", PRNumber: 41, PRHeadSHA: "sha-2"}, now+1000)
	if err != nil || !wasDrift {
		t.Fatalf("expected head drift, got drifted=%v err=%v", wasDrift, err)
	}
	if drifted.LeaseOwner != "" || drifted.LeaseExpiresAtMs != 0 || drifted.LastHeartbeatAtMs != 0 {
		t.Fatalf("head drift must clear lease fields, got %+v", drifted)
	}
	if _, err := st.ConsumePendingPrompt(prPrompt.PromptID, now+2000); !errors.Is(err, store.ErrPromptNotActive) {
		t.Fatalf("expected pr_workflow prompt superseded, got %v", err)
	}
	if _, err := st.ConsumePendingPrompt(otherPrompt.PromptID, now+2000); err != nil {
		t.Fatalf("other_kind prompt must remain PENDING, got %v", err)
	}
}

// TestPRWorkflow_ListActivePRWorktreeBasenames verifies non-terminal PR audit worktrees are reported.
func TestPRWorkflow_ListActivePRWorktreeBasenames(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_190_000)

	active, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 51, PRHeadSHA: "h51", State: store.PRStateAuditing,
		AuditWorktreePath: filepath.Join("/state/pr-worktrees/repo-a", "prw_live"),
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 52, PRHeadSHA: "h52", State: store.PRStateRejected,
		AuditWorktreePath: filepath.Join("/state/pr-worktrees/repo-a", "prw_done"),
	}, now+1); err != nil {
		t.Fatal(err)
	}
	got, err := st.ListActivePRWorktreeBasenames("repo-a")
	if err != nil || !got["prw_live"] || got["prw_done"] {
		t.Fatalf("unexpected active PR worktree basenames: %+v err=%v", got, err)
	}
	if active.AuditWorktreePath == "" {
		t.Fatal("expected audit worktree path set")
	}
}

func TestRepoExclusiveLocks_MutualExclusionExpiryTakeoverAndStaleRelease(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_200_000)

	tok1, err := st.AcquireRepoExclusiveLock("repo-a", "wf-1", "merge", "host:boot-a:w0", time.Minute, now)
	if err != nil || tok1 != 1 {
		t.Fatalf("expected first acquire token=1, got token=%d err=%v", tok1, err)
	}
	if _, err := st.AcquireRepoExclusiveLock("repo-a", "wf-2", "merge", "host:boot-a:w1", time.Minute, now+1000); !errors.Is(err, store.ErrRepoLockHeld) {
		t.Fatalf("expected ErrRepoLockHeld for concurrent workflow, got %v", err)
	}
	if err := st.HeartbeatRepoExclusiveLock("repo-a", "wf-1", tok1, time.Minute, now+10_000); err != nil {
		t.Fatalf("heartbeat failed: %v", err)
	}
	if err := st.HeartbeatRepoExclusiveLock("repo-a", "wf-2", tok1, time.Minute, now+10_000); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("expected fencing mismatch for wrong holder, got %v", err)
	}

	// Lease expired at now+70s -> safe takeover by wf-2 with monotonically increasing fencing token
	tok2, err := st.AcquireRepoExclusiveLock("repo-a", "wf-2", "deploy", "host:boot-a:w1", time.Minute, now+70_000)
	if err != nil || tok2 != tok1+1 {
		t.Fatalf("expected takeover token=%d, got token=%d err=%v", tok1+1, tok2, err)
	}
	// Stale release with old token MUST be rejected and must not release the new holder's lock
	if err := st.ReleaseRepoExclusiveLock("repo-a", "wf-1", tok1); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("expected stale release rejection, got %v", err)
	}
	if err := st.HeartbeatRepoExclusiveLock("repo-a", "wf-2", tok2, time.Minute, now+71_000); err != nil {
		t.Fatalf("new holder lock must survive stale release, got %v", err)
	}
	if err := st.ReleaseRepoExclusiveLock("repo-a", "wf-2", tok2); err != nil {
		t.Fatalf("valid release failed: %v", err)
	}
	tok3, err := st.AcquireRepoExclusiveLock("repo-a", "wf-1", "merge", "host:boot-a:w0", time.Minute, now+72_000)
	if err != nil || tok3 != tok2+1 {
		t.Fatalf("expected post-release acquire token=%d, got token=%d err=%v", tok2+1, tok3, err)
	}
}

func TestPRWorkflow_RecoverOrphansPendingPromptsAndLedgers(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_300_000)

	// Orphan PR workflow recovery by boot_uuid and expiry
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 11, PRHeadSHA: "h1", State: store.PRStateAuditing,
		LeaseOwner: "1:boot-old:w0", LeaseExpiresAtMs: now + 600_000, FencingToken: 2,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := st.RecoverOrphanPRWorkflows("boot-new", now+1000)
	if err != nil || len(recovered) != 1 || recovered[0] != wf.WorkflowID {
		t.Fatalf("expected orphan workflow recovered, got %v err=%v", recovered, err)
	}
	after, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil || after.State != store.PRStateDiscovered || after.LeaseOwner != "" || after.FencingToken != 3 {
		t.Fatalf("unexpected recovered workflow: %+v err=%v", after, err)
	}
	// Fenced transition with stale token fails; current token succeeds
	if _, err := st.TransitionPRWorkflowFenced(wf.WorkflowID, 2, store.PRStateAuditing, "", now+2000); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("expected fencing mismatch on stale transition, got %v", err)
	}
	if _, err := st.TransitionPRWorkflowFenced(wf.WorkflowID, 3, store.PRStateAuditing, "", now+3000); err != nil {
		t.Fatalf("fenced transition failed: %v", err)
	}

	// Pending prompt consume + expiry + supersede
	p1, err := st.CreatePendingPrompt(store.PendingPrompt{
		TGChatID: -100, TGUserID: 42, TargetKind: "pr_workflow", TargetID: wf.WorkflowID,
		ExpectedRev: 1, ExpectedHeadSHA: "h1", ExpiresAtMs: now + 60_000,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	consumed, err := st.ConsumePendingPrompt(p1.PromptID, now+1000)
	if err != nil || consumed.Status != store.PRPromptStatusConsumed {
		t.Fatalf("expected CONSUMED prompt, got %+v err=%v", consumed, err)
	}
	if _, err := st.ConsumePendingPrompt(p1.PromptID, now+2000); !errors.Is(err, store.ErrPromptNotActive) {
		t.Fatalf("expected double consume rejection, got %v", err)
	}
	expired, err := st.CreatePendingPrompt(store.PendingPrompt{
		TargetKind: "pr_workflow", TargetID: wf.WorkflowID, ExpiresAtMs: now + 100,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ConsumePendingPrompt(expired.PromptID, now+500); !errors.Is(err, store.ErrPromptNotActive) {
		t.Fatalf("expected expired prompt rejection, got %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := st.CreatePendingPrompt(store.PendingPrompt{
			TargetKind: "pr_workflow", TargetID: wf.WorkflowID, ExpiresAtMs: now + 60_000,
		}, now); err != nil {
			t.Fatal(err)
		}
	}
	n, err := st.SupersedePromptsForTarget("pr_workflow", wf.WorkflowID, now+3000)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 active PENDING prompt superseded (CreatePendingPrompt supersedes prior), got n=%d err=%v", n, err)
	}

	// Release ledger upsert + fetch (FK requires existing workflow)
	rel, err := st.UpsertReleaseRecord(store.ReleaseRecord{
		WorkflowID: wf.WorkflowID, RepoID: "repo-a", AdapterMode: "script_assets",
		PrevVersion: "0.1.0", NextVersion: "0.2.0", TagName: "v0.2.0",
		MergeCommitSHA: "merge-1", ReleaseCommitSHA: "rel-1", State: "PLANNED",
	}, now)
	if err != nil {
		t.Fatalf("UpsertReleaseRecord failed: %v", err)
	}
	if rel.ReleaseID == "" || rel.State != "PLANNED" {
		t.Fatalf("unexpected release record: %+v", rel)
	}
	rel.State = "PUSHED"
	rel.ReleaseURL = "https://example.invalid/releases/v0.2.0"
	rel, err = st.UpsertReleaseRecord(rel, now+1000)
	if err != nil {
		t.Fatal(err)
	}
	fetched, err := st.GetReleaseRecord(rel.ReleaseID)
	if err != nil || fetched.State != "PUSHED" || fetched.ReleaseURL != rel.ReleaseURL || fetched.CreatedAtMs != rel.CreatedAtMs {
		t.Fatalf("GetReleaseRecord mismatch: %+v err=%v", fetched, err)
	}

	// Deploy snapshot create/update/incomplete listing
	snap, err := st.CreateDeploySnapshot(store.DeploySnapshot{
		WorkflowID: wf.WorkflowID, ReleaseID: rel.ReleaseID, RepoID: "repo-a",
		Strategy: "script_install", State: "STAGING_OK", TargetsBackupJSON: `{"a":"sha"}`,
	}, now)
	if err != nil {
		t.Fatalf("CreateDeploySnapshot failed: %v", err)
	}
	snap.State = "SWAPPED"
	snap.HealthReportJSON = `{"ok":true}`
	updated, err := st.UpdateDeploySnapshot(snap, now+1000)
	if err != nil || updated.State != "SWAPPED" || updated.TargetsBackupJSON != `{"a":"sha"}` || updated.HealthReportJSON != `{"ok":true}` {
		t.Fatalf("UpdateDeploySnapshot failed: %+v err=%v", updated, err)
	}
	incomplete, err := st.ListIncompleteDeploySnapshots(10)
	if err != nil || len(incomplete) != 1 || incomplete[0].SnapshotID != snap.SnapshotID {
		t.Fatalf("expected 1 incomplete deploy snapshot, got %+v err=%v", incomplete, err)
	}
	updated.State = store.PRDeployStateSucceeded
	updated.CompletedAtMs = now + 5000
	if _, err := st.UpdateDeploySnapshot(updated, now+5000); err != nil {
		t.Fatal(err)
	}
	incomplete, err = st.ListIncompleteDeploySnapshots(10)
	if err != nil || len(incomplete) != 0 {
		t.Fatalf("expected 0 incomplete snapshots after SUCCEEDED, got %+v err=%v", incomplete, err)
	}
}

// TestPRWorkflow_TerminalStateNeverEscapesAndFencedEntryInvalidatesToken verifies that:
//  1. REJECTED reached from BLOCKED_PROTECTED_PATH via CAS cannot leave to any other state;
//  2. entering a terminal state via TransitionPRWorkflowFenced bumps the fencing token so the
//     original token can never be reused to escape;
//  3. UpsertPRWorkflow never rewrites pr_head_sha while a workflow is MERGING.
func TestPRWorkflow_TerminalStateNeverEscapesAndFencedEntryInvalidatesToken(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_200_000)

	// (1) BLOCKED_PROTECTED_PATH ->(CAS) REJECTED ->(CAS) anything else must be refused.
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 41, PRHeadSHA: "sha-41",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "sha-41", store.PRStateBlockedProtected, "", "", "", now+100)
	if err != nil {
		t.Fatal(err)
	}
	rejected, err := st.ApplyPRDecisionCAS(wf.WorkflowID, blocked.Rev, "sha-41", store.PRStateRejected, "", "", "", now+200)
	if err != nil || rejected.State != store.PRStateRejected {
		t.Fatalf("expected CAS transition to REJECTED, got %+v err=%v", rejected, err)
	}
	for _, next := range []string{store.PRStateApprovedQueued, store.PRStateDiscovered} {
		if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, rejected.Rev, "sha-41", next, "", "", "", now+300); !errors.Is(err, store.ErrPRWorkflowTerminalLocked) {
			t.Fatalf("expected ErrPRWorkflowTerminalLocked escaping REJECTED to %s, got %v", next, err)
		}
	}
	stillRejected, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil || stillRejected.State != store.PRStateRejected || stillRejected.Rev != rejected.Rev {
		t.Fatalf("REJECTED row must be unchanged: %+v err=%v", stillRejected, err)
	}

	// (2) Fenced transition into REJECTED bumps the token; the same token cannot then escape.
	wf2, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 42, PRHeadSHA: "sha-42",
		State: store.PRStateAuditing, FencingToken: 7,
	}, now+400)
	if err != nil {
		t.Fatal(err)
	}
	fencedRejected, err := st.TransitionPRWorkflowFenced(wf2.WorkflowID, 7, store.PRStateRejected, "policy", now+500)
	if err != nil || fencedRejected.State != store.PRStateRejected {
		t.Fatalf("expected fenced transition to REJECTED, got %+v err=%v", fencedRejected, err)
	}
	if fencedRejected.FencingToken != 8 {
		t.Fatalf("expected fencing token bumped to 8 on terminal entry, got %d", fencedRejected.FencingToken)
	}
	if _, err := st.TransitionPRWorkflowFenced(wf2.WorkflowID, 7, store.PRStateDiscovered, "", now+600); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("expected original token to be invalidated after terminal entry, got %v", err)
	}
	if _, err := st.TransitionPRWorkflowFenced(wf2.WorkflowID, 8, store.PRStateDiscovered, "", now+700); !errors.Is(err, store.ErrPRWorkflowTerminalLocked) {
		t.Fatalf("expected ErrPRWorkflowTerminalLocked even with fresh token, got %v", err)
	}
	stillFencedRejected, err := st.GetPRWorkflowByID(wf2.WorkflowID)
	if err != nil || stillFencedRejected.State != store.PRStateRejected {
		t.Fatalf("fenced REJECTED row must stay REJECTED: %+v err=%v", stillFencedRejected, err)
	}

	// (3) MERGING keeps pr_head_sha immutable on UpsertPRWorkflow without bumping rev.
	merging, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 43, PRHeadSHA: "sha-43-merge",
		State: store.PRStateMerging, Rev: 5, FencingToken: 2,
	}, now+800)
	if err != nil {
		t.Fatal(err)
	}
	if _, drifted, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-a", PRNumber: 43, PRHeadSHA: "sha-43-rewritten", State: store.PRStateDiscovered,
	}, now+900); err != nil || drifted {
		t.Fatalf("MERGING upsert must not drift, got drifted=%v err=%v", drifted, err)
	}
	afterMergeUpsert, err := st.GetPRWorkflowByID(merging.WorkflowID)
	if err != nil || afterMergeUpsert.PRHeadSHA != "sha-43-merge" || afterMergeUpsert.State != store.PRStateMerging || afterMergeUpsert.Rev != 5 {
		t.Fatalf("MERGING pr_head_sha/state/rev must be immutable: %+v err=%v", afterMergeUpsert, err)
	}
}

func TestMigrateV4_IdempotentReopenPreservesPRWorkflow(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{RepoID: "repo-a", PRNumber: 1, PRHeadSHA: "sha"}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen migrated db failed: %v", err)
	}
	defer func() { _ = st2.Close() }()
	got, err := st2.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil || got.PRHeadSHA != "sha" {
		t.Fatalf("expected workflow preserved across idempotent migrateV4 reopen, got %+v err=%v", got, err)
	}
}
