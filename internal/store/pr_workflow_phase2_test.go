package store_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/store"
)

func TestPRWorkflowPhase2_ClaimHeartbeatTGAndAuditArtifacts(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_000_000)
	wf1, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-aaaa000000000001", RepoID: "repo-a", PRNumber: 11, PRHeadSHA: "sha1", State: store.PRStateDiscovered,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	wf2, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-aaaa000000000002", RepoID: "repo-a", PRNumber: 12, PRHeadSHA: "sha2", State: store.PRStateDiscovered,
	}, now+100)
	if err != nil {
		t.Fatal(err)
	}
	// Update only TGThreadID + TGChatID must NOT clear other TG IDs once set.
	chatID, threadID, progressID := int64(-1001), int64(42), int64(77)
	if err := st.UpdatePRWorkflowTG(wf1.WorkflowID, store.PRWorkflowTGUpdate{
		TGChatID: &chatID, TGThreadID: &threadID, TGProgressMsgID: &progressID,
	}, now+200); err != nil {
		t.Fatal(err)
	}
	due := now + 24*int64(time.Hour/time.Millisecond)
	if err := st.UpdatePRWorkflowTG(wf1.WorkflowID, store.PRWorkflowTGUpdate{TopicCloseDueMs: &due}, now+300); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetPRWorkflowByID(wf1.WorkflowID)
	if err != nil || got.TGProgressMsgID != progressID || got.TGThreadID != threadID || got.TopicCloseDueMs != due {
		t.Fatalf("UpdatePRWorkflowTG clobbered existing IDs: %+v err=%v", got, err)
	}
	if _, err := st.GetPRWorkflowByThread(chatID, threadID); err != nil {
		t.Fatalf("lookup by thread failed: %v", err)
	}

	// Claim earliest eligible workflow, bump fencing token, then lease blocks second claim.
	claimed, ok, err := st.ClaimNextPRWorkflow([]string{store.PRStateDiscovered}, "boot1:worker", 30*time.Second, now+400)
	if err != nil || !ok || claimed.WorkflowID != wf1.WorkflowID || claimed.FencingToken != 1 || claimed.LeaseExpiresAtMs != now+400+30_000 {
		t.Fatalf("unexpected claim: %+v ok=%v err=%v", claimed, ok, err)
	}
	second, ok, err := st.ClaimNextPRWorkflow([]string{store.PRStateDiscovered}, "boot1:worker2", 30*time.Second, now+500)
	if err != nil || !ok || second.WorkflowID != wf2.WorkflowID {
		t.Fatalf("expected second workflow claim, got %+v ok=%v err=%v", second, ok, err)
	}
	// Expired lease allows takeover.
	reclaimed, ok, err := st.ClaimNextPRWorkflow([]string{store.PRStateDiscovered}, "boot2:worker", 30*time.Second, now+400+30_001)
	if err != nil || !ok || reclaimed.WorkflowID != wf1.WorkflowID || reclaimed.FencingToken != 2 {
		t.Fatalf("expected expired lease takeover with token=2, got %+v ok=%v err=%v", reclaimed, ok, err)
	}
	if err := st.HeartbeatPRWorkflow(wf1.WorkflowID, 1, 30*time.Second, now+500_000); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("stale heartbeat should fail, got %v", err)
	}
	if err := st.HeartbeatPRWorkflow(wf1.WorkflowID, 2, 30*time.Second, now+500_000); err != nil {
		t.Fatalf("current heartbeat failed: %v", err)
	}

	// Audit artifacts: fencing guard, additive cost, terminal lock.
	tier, path, evidence, report, semver := "A", "/tmp/pr-audit", `{"ok":true}`, `{"must_fix":[]}`, "1.2.4"
	addCost := int64(150_000)
	patch := store.PRWorkflowAuditPatch{
		GateTier: &tier, AuditWorktreePath: &path, GoGateEvidenceJSON: &evidence,
		AuditReportJSON: &report, ProposedSemver: &semver, AddCostUSDMicros: &addCost,
	}
	if err := st.UpdatePRWorkflowAuditArtifacts(wf1.WorkflowID, 1, patch, now+600); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("stale fencing token must be rejected, got %v", err)
	}
	if err := st.UpdatePRWorkflowAuditArtifacts(wf1.WorkflowID, 2, patch, now+600); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdatePRWorkflowAuditArtifacts(wf1.WorkflowID, 2, store.PRWorkflowAuditPatch{AddCostUSDMicros: &addCost}, now+700); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetPRWorkflowByID(wf1.WorkflowID)
	if got.CostUSDMicros != 300_000 || got.GateTier != "A" || got.ProposedSemver != "1.2.4" || got.AuditReportJSON != report {
		t.Fatalf("unexpected audit artifacts: %+v", got)
	}
	rejected, err := st.ApplyPRDecisionCAS(wf1.WorkflowID, got.Rev, "sha1", store.PRStateRejected, "", "", "", now+800)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdatePRWorkflowAuditArtifacts(wf1.WorkflowID, rejected.FencingToken, store.PRWorkflowAuditPatch{ProposedSemver: &semver}, now+900); !errors.Is(err, store.ErrPRWorkflowTerminalLocked) {
		t.Fatalf("terminal state must reject audit artifact writes, got %v", err)
	}
}

func TestPRWorkflowPhase2_SemverCASPendingPromptAndTopicClose(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_000_000)
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-b", PRNumber: 33, PRHeadSHA: "sha-33",
		State: store.PRStateAwaitingTGDecision, ProposedSemver: "1.0.0",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// GetPRWorkflowBySuffix: exact trailing suffix and ambiguity guard.
	if found, err := st.GetPRWorkflowBySuffix(wf.WorkflowID[len(wf.WorkflowID)-8:]); err != nil || found.WorkflowID != wf.WorkflowID {
		t.Fatalf("suffix lookup failed: %+v err=%v", found, err)
	}
	if _, err := st.GetPRWorkflowBySuffix("no-such-suffix"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	other, _, _ := st.UpsertPRWorkflow(store.PRWorkflow{RepoID: "repo-c", PRNumber: 34, PRHeadSHA: "sha-34"}, now)
	// Create two workflows sharing a 4-char suffix using explicit IDs.
	_, _, _ = st.UpsertPRWorkflow(store.PRWorkflow{WorkflowID: "prw-aaaa1111", RepoID: "repo-b", PRNumber: 35, PRHeadSHA: "sha-35"}, now)
	_, _, _ = st.UpsertPRWorkflow(store.PRWorkflow{WorkflowID: "prw-bbbb1111", RepoID: "repo-b", PRNumber: 36, PRHeadSHA: "sha-36"}, now)
	if _, err := st.GetPRWorkflowBySuffix("1111"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
	_ = other

	// Guarded semver CAS binds rev + pr_head_sha via ApplyPRDecisionCASWithGuard.
	_, err = st.ApplyPRDecisionCASWithGuard(wf.WorkflowID, wf.Rev, "wrong-sha",
		wf.State, "", "", "1.0.1", now+100, nil)
	if !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("expected ErrPRWorkflowCASConflict for head drift, got %v", err)
	}
	_, err = st.ApplyPRDecisionCASWithGuard(wf.WorkflowID, 999, "sha-33",
		wf.State, "", "", "1.0.1", now+100, nil)
	if !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("expected ErrPRWorkflowCASConflict for stale rev, got %v", err)
	}
	updated, err := st.ApplyPRDecisionCASWithGuard(wf.WorkflowID, 1, "sha-33",
		wf.State, "", "", "2.0.0", now+100, nil)
	if err != nil || updated.Rev != 2 || updated.ProposedSemver != "2.0.0" {
		t.Fatalf("guarded semver CAS failed: %+v err=%v", updated, err)
	}
	if _, err := st.ApplyPRDecisionCASWithGuard(wf.WorkflowID, 1, "sha-33",
		wf.State, "", "", "3.0.0", now+200, nil); !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("stale rev after CAS must fail, got %v", err)
	}
	if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, 2, "sha-33", store.PRStateRejected, "", "", "", now+300); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPRDecisionCASWithGuard(wf.WorkflowID, 3, "sha-33",
		wf.State, "", "", "3.0.0", now+400, nil); !errors.Is(err, store.ErrPRWorkflowTerminalLocked) {
		t.Fatalf("expected ErrPRWorkflowTerminalLocked, got %v", err)
	}

	// PendingPrompt lookup by reply & thread, with expiry & status filtering.
	prompt, err := st.CreatePendingPrompt(store.PendingPrompt{
		TGChatID: -100, TGThreadID: 55, TGUserID: 7, PromptMsgID: 99,
		TargetKind: "pr_workflow", TargetID: wf.WorkflowID, ExpectedRev: 1, ExpectedHeadSHA: "sha-33",
		ExpiresAtMs: now + 60_000,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.FindActivePendingPromptByReply("-100", 7, 99, now+100); err != nil || got.PromptID != prompt.PromptID {
		t.Fatalf("find by reply failed: %+v err=%v", got, err)
	}
	if got, err := st.FindActivePendingPromptByThread("-100", 7, 55, now+100); err != nil || got.PromptID != prompt.PromptID {
		t.Fatalf("find by thread failed: %+v err=%v", got, err)
	}
	if _, err := st.FindActivePendingPromptByReply("-100", 7, 99, now+60_001); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired prompt must not be active, got %v", err)
	}
	if _, err := st.ConsumePendingPrompt(prompt.PromptID, now+200); err != nil {
		t.Fatal(err)
	}
	if _, err := st.FindActivePendingPromptByThread("-100", 7, 55, now+300); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("consumed prompt must not be active, got %v", err)
	}

	// Topic close due sweep.
	closeWF, _, _ := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-b", PRNumber: 37, PRHeadSHA: "s37", State: store.PRStateRejected,
	}, now)
	thread := int64(88)
	due := now + 1000
	if err := st.UpdatePRWorkflowTG(closeWF.WorkflowID, store.PRWorkflowTGUpdate{TGThreadID: &thread, TopicCloseDueMs: &due}, now); err != nil {
		t.Fatal(err)
	}
	dueList, err := st.ListPRWorkflowsDueForTopicClose(now+999, 10)
	if err != nil || len(dueList) != 0 {
		t.Fatalf("too-early topic close sweep returned %d rows err=%v", len(dueList), err)
	}
	dueList, err = st.ListPRWorkflowsDueForTopicClose(now+1000, 10)
	if err != nil || len(dueList) != 1 || dueList[0].WorkflowID != closeWF.WorkflowID {
		t.Fatalf("expected 1 due topic, got %d err=%v", len(dueList), err)
	}
	if err := st.MarkPRWorkflowTopicClosed(closeWF.WorkflowID, now+1100); err != nil {
		t.Fatal(err)
	}
	dueList, _ = st.ListPRWorkflowsDueForTopicClose(now+2000, 10)
	if len(dueList) != 0 {
		t.Fatalf("marked topic should not reappear, got %d", len(dueList))
	}
}

func TestPRWorkflowPhase2_GuardedCASSemverAuditRevFencingAndTopicCloseGuards(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_000_000)
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-guard", PRNumber: 71, PRHeadSHA: "sha-g1",
		State: store.PRStateAwaitingTGDecision, ProposedSemver: "1.0.0",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	thread := int64(777)
	due := now + 1000
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGThreadID: &thread, TGReportDocMsgID: ptrInt64Test(900), TopicCloseDueMs: &due,
	}, now); err != nil {
		t.Fatal(err)
	}
	// ListPRWorkflowsDueForTopicClose MUST exclude non-terminal states.
	if list, err := st.ListPRWorkflowsDueForTopicClose(now+2000, 10); err != nil || len(list) != 0 {
		t.Fatalf("non-terminal workflow must not be due for topic close: %v err=%v", list, err)
	}
	// ApplyPRDecisionCASWithGuard runs guard inside the same writer transaction.
	guardCalls := 0
	if _, err := st.ApplyPRDecisionCASWithGuard(wf.WorkflowID, wf.Rev, "sha-g1",
		store.PRStateApprovedQueued, "sha-g1", "", "", now+100,
		func(cur store.PRWorkflow) error {
			guardCalls++
			if cur.PRHeadSHA != "sha-g1" || cur.State != store.PRStateAwaitingTGDecision {
				t.Errorf("guard saw stale workflow: %+v", cur)
			}
			return errors.New("guard veto")
		}); err == nil || !strings.Contains(err.Error(), "guard veto") {
		t.Fatalf("guard error must abort CAS, got %v", err)
	}
	if guardCalls != 1 {
		t.Fatalf("guard must be called once inside transaction, got %d", guardCalls)
	}
	cur, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if cur.State != store.PRStateAwaitingTGDecision || cur.Rev != wf.Rev {
		t.Fatalf("guard veto must leave workflow untouched: %+v", cur)
	}
	// Rewriting AuditReportJSON / GoGateEvidenceJSON in AWAITING_TG_DECISION bumps rev.
	report := `{"go_evidence_summary":"PASS"}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, cur.FencingToken,
		store.PRWorkflowAuditPatch{AuditReportJSON: &report}, now+200); err != nil {
		t.Fatal(err)
	}
	cur, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	if cur.Rev != wf.Rev+1 {
		t.Fatalf("AuditReportJSON rewrite must bump rev, got %d (before %d)", cur.Rev, wf.Rev)
	}
	evidence := `{"verify_passed":true,"summary":"make check PASS"}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, cur.FencingToken,
		store.PRWorkflowAuditPatch{GoGateEvidenceJSON: &evidence}, now+300); err != nil {
		t.Fatal(err)
	}
	cur, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	if cur.Rev != wf.Rev+2 {
		t.Fatalf("GoGateEvidenceJSON rewrite must bump rev, got %d", cur.Rev)
	}
	// pk -> BLOCKED must increment fencing_token.
	tokenBefore := cur.FencingToken
	blocked, err := st.ApplyPRDecisionCAS(wf.WorkflowID, cur.Rev, "sha-g1", store.PRStateBlocked, "", "", "", now+400)
	if err != nil || blocked.FencingToken != tokenBefore+1 {
		t.Fatalf("pk -> BLOCKED must increment fencing_token (%d -> %d), got %+v err=%v",
			tokenBefore, tokenBefore+1, blocked, err)
	}
	// Head-Drift clears topic_close_due_ms and tg_report_doc_msg_id.
	blockedDue := now + 5000
	_ = st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TopicCloseDueMs: &blockedDue, TGReportDocMsgID: ptrInt64Test(900),
	}, now+450)
	active, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-guard", PRNumber: 72, PRHeadSHA: "sha-h1", State: store.PRStateAwaitingTGDecision,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpdatePRWorkflowTG(active.WorkflowID, store.PRWorkflowTGUpdate{
		TGThreadID: &thread, TGReportDocMsgID: ptrInt64Test(901), TopicCloseDueMs: &due,
	}, now)
	oldAudit, oldGoGate, oldWaiver := `{"must_fix":[]}`, `{"verify_passed":true}`, `{"action":"pw"}`
	oldSemver := "2.0.0"
	if err := st.UpdatePRWorkflowAuditArtifacts(active.WorkflowID, active.FencingToken,
		store.PRWorkflowAuditPatch{
			AuditReportJSON:    &oldAudit,
			GoGateEvidenceJSON: &oldGoGate,
			ProposedSemver:     &oldSemver,
		}, now+100); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPRDecisionCAS(active.WorkflowID, active.Rev+1, "sha-h1",
		store.PRStateAwaitingTGDecision, "sha-h1", oldWaiver, oldSemver, now+150); err != nil {
		t.Fatal(err)
	}
	drifted, isDrifted, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-guard", PRNumber: 72, PRHeadSHA: "sha-h2", State: store.PRStateAwaitingTGDecision,
	}, now+500)
	if err != nil || !isDrifted || drifted.TopicCloseDueMs != 0 || drifted.TGReportDocMsgID != 0 {
		t.Fatalf("Head-Drift must clear topic_close_due_ms and tg_report_doc_msg_id, got %+v drifted=%v err=%v", drifted, isDrifted, err)
	}
	if drifted.AuditReportJSON != "" || drifted.GoGateEvidenceJSON != "" || drifted.WaiverDecisionJSON != "" || drifted.ProposedSemver != "" {
		t.Fatalf("Head-Drift must clear stale audit/evidence/waiver/semver from the old head, got %+v", drifted)
	}
	persisted, err := st.GetPRWorkflowByID(active.WorkflowID)
	if err != nil || persisted.AuditReportJSON != "" || persisted.GoGateEvidenceJSON != "" ||
		persisted.WaiverDecisionJSON != "" || persisted.ProposedSemver != "" {
		t.Fatalf("Head-Drift stale artifacts persisted in DB: %+v err=%v", persisted, err)
	}
}

func ptrInt64Test(v int64) *int64 { return &v }

func TestPRWorkflowPhase2_HeadDriftClearsWorktreeSessionMessagesAndGateTier(t *testing.T) {
	st := openTestStore(t)
	now := int64(1_800_000_000_000)
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-driftclean0000001", RepoID: "repo-drift", PRNumber: 91,
		PRHeadSHA: "sha-old", State: store.PRStateAwaitingTGDecision,
		AuditReportJSON: `{"must_fix":["old"]}`, ProposedSemver: "1.2.3",
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	tierA, worktree, session, messages := "A", "/tmp/nightwatch-old-pr", "/tmp/nightwatch-old-session", `[{"role":"user","text":"old guidance"}]`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		GateTier: &tierA, AuditWorktreePath: &worktree, SessionPath: &session, MessagesJSON: &messages,
	}, now+100); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil || before.GateTier != "A" || before.AuditWorktreePath != worktree || before.SessionPath != session || before.MessagesJSON != messages {
		t.Fatalf("failed to seed stale head state: %+v err=%v", before, err)
	}

	// Incoming tier B must replace A; empty incoming tier defaults back to C.
	drifted, isDrifted, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-driftclean0000001", RepoID: "repo-drift", PRNumber: 91,
		PRHeadSHA: "sha-new", GateTier: "B",
	}, now+200)
	if err != nil || !isDrifted {
		t.Fatalf("expected Head-Drift, got drifted=%v err=%v", isDrifted, err)
	}
	if drifted.AuditWorktreePath != "" || drifted.SessionPath != "" || drifted.MessagesJSON != "[]" || drifted.GateTier != "B" {
		t.Fatalf("Head-Drift must clear worktree/session/messages and reset gate_tier to B, got %+v", drifted)
	}
	persisted, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil || persisted.AuditWorktreePath != "" || persisted.SessionPath != "" || persisted.MessagesJSON != "[]" || persisted.GateTier != "B" {
		t.Fatalf("Head-Drift cleanup not persisted: %+v err=%v", persisted, err)
	}

	// Another drift with empty incoming gate tier must reset to C.
	drifted2, isDrifted, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-driftclean0000001", RepoID: "repo-drift", PRNumber: 91,
		PRHeadSHA: "sha-newer",
	}, now+300)
	if err != nil || !isDrifted || drifted2.GateTier != "C" || drifted2.MessagesJSON != "[]" {
		t.Fatalf("empty tier on Head-Drift must default to C, got %+v drifted=%v err=%v", drifted2, isDrifted, err)
	}
}
