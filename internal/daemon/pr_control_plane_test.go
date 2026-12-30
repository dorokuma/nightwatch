package daemon_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/watcher"
)

func newPRTestSupervisor(t *testing.T, tgURL string) (*daemon.Supervisor, *store.Store, config.Config) {
	t.Helper()
	cfg := config.Default(t.TempDir())
	cfg.Daemon.StateDir = t.TempDir()
	cfg.Delivery.Telegram.Enabled = true
	cfg.Delivery.Telegram.BotToken = "TEST"
	cfg.Delivery.Telegram.ChatID = "-100"
	cfg.Delivery.Telegram.ForumTopicsEnabled = true
	cfg.Delivery.Telegram.APIBaseURL = tgURL
	cfg.Delivery.Telegram.MaxMsgsPerMinute = 0
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sup, err := daemon.NewSupervisor(cfg, st, nil, agent.FuncEngine{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return sup, st, cfg
}

func callbackActions(markup map[string]any) []string {
	if markup == nil {
		return nil
	}
	kb, _ := markup["inline_keyboard"].([]any)
	var out []string
	for _, rowAny := range kb {
		row, _ := rowAny.([]any)
		for _, btnAny := range row {
			btn, _ := btnAny.(map[string]any)
			data, _ := btn["callback_data"].(string)
			if act, _, _, err := delivery.ParseCompactCallback(data); err == nil {
				out = append(out, act)
			}
		}
	}
	return out
}

func TestPRControlPlane_EndToEndTopicCardCASAndNaturalLanguage(t *testing.T) {
	var (
		mu           sync.Mutex
		sentMessages []string
		sentMarkups  []map[string]any
	)
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/botTEST/")
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "createForumTopic":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_thread_id":4242}}`))
		case "sendMessage":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			sentMessages = append(sentMessages, string(body))
			if mk, ok := payload["reply_markup"].(map[string]any); ok {
				if kb, ok := mk["inline_keyboard"].([]any); ok && len(kb) > 0 {
					sentMarkups = append(sentMarkups, mk)
				}
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":101}}`))
		case "editMessageText":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			sentMessages = append(sentMessages, string(body))
			if mk, ok := payload["reply_markup"].(map[string]any); ok {
				if kb, ok := mk["inline_keyboard"].([]any); ok && len(kb) > 0 {
					sentMarkups = append(sentMarkups, mk)
				}
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":101}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer tg.Close()

	sup, st, _ := newPRTestSupervisor(t, tg.URL)
	ctx := context.Background()

	// 1. PR discovery -> Forum Topic created + clean card with pa.
	sup.OnPRDiscovered(ctx, watcher.DiscoveredPR{
		RepoID: "repo-1", RemoteRepo: "acme/app", PRNumber: 17,
		PRTitle: "fix: improve reliability", PRAuthor: "alice", PRAuthorAssoc: "MEMBER",
		BaseBranch: "main", HeadBranch: "fix", HeadSHA: "sha-v1",
	})
	wf, err := st.GetPRWorkflowByRepoPR("repo-1", 17)
	if err != nil || wf.TGThreadID != 4242 || wf.State != store.PRStateDiscovered || wf.TopicCloseDueMs != 0 {
		t.Fatalf("expected Forum Topic 4242 without 24h close deadline for DISCOVERED, got %+v err=%v", wf, err)
	}
	if wf.TGDecisionMsgID != 101 {
		t.Fatalf("expected decision message id persisted, got %d", wf.TGDecisionMsgID)
	}
	// DISCOVERED is intentionally buttonless under the strict state whitelist.
	mu.Lock()
	if len(sentMarkups) != 0 {
		t.Fatalf("DISCOVERED card must render no buttons, got %v", sentMarkups)
	}
	mu.Unlock()

	// Move to AWAITING_TG_DECISION with waiver list and proposed semver.
	wf, err = st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "sha-v1", store.PRStateAwaitingTGDecision, "", "", "1.2.3", 0)
	if err != nil {
		t.Fatal(err)
	}
	report := `{"non_bugfix":["cosmetic refactor"],"go_evidence_summary":"make check PASS"}`
	_ = st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &report,
	}, 0)
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	// Re-trigger card emission through pb/semver CAS with clean findings.
	_, err = sup.PRDecisionFromTelegram(ctx, "pb", wf.WorkflowID, wf.Rev, "telegram:7")
	if err != nil {
		t.Fatalf("pb on waiver card failed: %v", err)
	}
	mu.Lock()
	lastMarkup := sentMarkups[len(sentMarkups)-1]
	mu.Unlock()
	acts := callbackActions(lastMarkup)
	if len(acts) == 0 || acts[0] != "pw" {
		t.Fatalf("expected waiver card with pw, got %v", acts)
	}

	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	// 2. Natural-language approval MUST ONLY emit prefilled pw confirmation button; state unchanged.
	res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "批准并发布这个 PR", 0)
	if err != nil || !strings.Contains(res, "Confirm") {
		t.Fatalf("approval intent should yield confirmation prompt, got %q err=%v", res, err)
	}
	afterText, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if afterText.State != store.PRStateAwaitingTGDecision || afterText.Rev != wf.Rev {
		t.Fatalf("natural language approval must NOT transition state: %+v", afterText)
	}
	mu.Lock()
	confirmActs := callbackActions(sentMarkups[len(sentMarkups)-1])
	mu.Unlock()
	if len(confirmActs) != 1 || confirmActs[0] != "pw" {
		t.Fatalf("waiver confirmation must offer only pw, got %v", confirmActs)
	}

	// 3. Raw pa callback on waiver card MUST be rejected (hard safety gate in Go).
	if _, err := sup.PRDecisionFromTelegram(ctx, "pa", wf.WorkflowID, wf.Rev, "telegram:7"); err == nil {
		t.Fatal("raw pa callback on waiver card must be rejected")
	}
	// Stale rev MUST be rejected.
	if _, err := sup.PRDecisionFromTelegram(ctx, "pw", wf.WorkflowID, wf.Rev-1, "telegram:7"); err == nil {
		t.Fatal("stale rev callback must be rejected")
	}
	// pb bumps semver and advances rev atomically.
	if _, err := sup.PRDecisionFromTelegram(ctx, "pb", wf.WorkflowID, wf.Rev, "telegram:7"); err != nil {
		t.Fatalf("pb failed: %v", err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	if wf.Rev != afterText.Rev+1 {
		t.Fatalf("pb should bump rev, got %d", wf.Rev)
	}
	// pw then succeeds with current rev.
	if _, err := sup.PRDecisionFromTelegram(ctx, "pw", wf.WorkflowID, wf.Rev, "telegram:7"); err != nil {
		t.Fatalf("pw failed: %v", err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	if wf.State != store.PRStateApprovedQueued {
		t.Fatalf("expected APPROVED_QUEUED after pw, got %s", wf.State)
	}
	// Stale rev after pw transitions must be rejected by CAS.
	if _, err := sup.PRDecisionFromTelegram(ctx, "px", wf.WorkflowID, wf.Rev-1, "telegram:7"); err == nil {
		t.Fatal("stale rev after pw must fail CAS")
	}

	// 4. Head-Drift preemption invalidates old approval & stale buttons.
	sup.OnPRDiscovered(ctx, watcher.DiscoveredPR{
		RepoID: "repo-1", RemoteRepo: "acme/app", PRNumber: 17,
		PRTitle: "fix: improve reliability v2", PRAuthor: "alice",
		BaseBranch: "main", HeadBranch: "fix", HeadSHA: "sha-v2",
	})
	drifted, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if drifted.PRHeadSHA != "sha-v2" || drifted.State != store.PRStateDiscovered || drifted.ApprovedHeadSHA != "" {
		t.Fatalf("expected Head-Drift reset to DISCOVERED with cleared approval, got %+v", drifted)
	}
	if drifted.TopicCloseDueMs != 0 || drifted.TGReportDocMsgID != 0 {
		t.Fatalf("Head-Drift must clear topic_close_due_ms and tg_report_doc_msg_id, got %+v", drifted)
	}
	dueList, err := st.ListPRWorkflowsDueForTopicClose(time.Now().UnixMilli(), 50)
	if err != nil || len(dueList) != 0 {
		t.Fatalf("APPROVED_QUEUED must never be due for topic close, got %v err=%v", dueList, err)
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "pa", wf.WorkflowID, drifted.Rev-1, "telegram:7"); err == nil {
		t.Fatal("stale rev after Head-Drift must fail CAS")
	}

	// 5. BLOCKED_PROTECTED_PATH hard gate: no approval possible.
	blocked, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-blocked11111111", RepoID: "repo-1", PRNumber: 18, PRHeadSHA: "sha-b",
		State: store.PRStateBlockedProtected,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "pa", blocked.WorkflowID, blocked.Rev, "telegram:7"); err == nil {
		t.Fatal("BLOCKED_PROTECTED_PATH must reject pa")
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "px", blocked.WorkflowID, blocked.Rev, "telegram:7"); err != nil {
		t.Fatalf("BLOCKED_PROTECTED_PATH should allow px, got %v", err)
	}
	blockedAfter, _ := st.GetPRWorkflowByID(blocked.WorkflowID)
	if blockedAfter.TopicCloseDueMs <= 0 {
		t.Fatalf("terminal REJECTED must schedule TopicCloseDueMs, got %d", blockedAfter.TopicCloseDueMs)
	}
}

// recorder captures Telegram API method calls and payloads for targeted control-plane assertions.
type prTGRecorder struct {
	mu               sync.Mutex
	calls            []string
	payload          []map[string]any
	setSendErrorMode func(enabled bool)
}

func (r *prTGRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
	r.payload = nil
}

func (r *prTGRecorder) snapshot() ([]string, []map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.calls...), append([]map[string]any{}, r.payload...)
}

func newPRRecordedSupervisorWithConfig(t *testing.T) (*daemon.Supervisor, *store.Store, *prTGRecorder, config.Config) {
	t.Helper()
	rec := &prTGRecorder{}
	var forceReplyMsgID atomic.Int64
	forceReplyMsgID.Store(499)
	var sendErrorMode atomic.Bool
	rec.setSendErrorMode = func(enabled bool) { sendErrorMode.Store(enabled) }
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/botTEST/")
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		rec.mu.Lock()
		rec.calls = append(rec.calls, method)
		rec.payload = append(rec.payload, payload)
		rec.mu.Unlock()
		if method == "sendMessage" && sendErrorMode.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Internal Server Error"}`))
			return
		}
		switch method {
		case "createForumTopic":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_thread_id":4242}}`))
		case "sendDocument":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":900}}`))
		default:
			msgID := int64(101)
			if markup, ok := payload["reply_markup"].(map[string]any); ok && markup["force_reply"] == true {
				msgID = forceReplyMsgID.Add(1)
			}
			_, _ = fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, msgID)
		}
	}))
	t.Cleanup(tg.Close)
	sup, st, cfg := newPRTestSupervisor(t, tg.URL)
	return sup, st, rec, cfg
}

func newPRRecordedSupervisor(t *testing.T) (*daemon.Supervisor, *store.Store, *prTGRecorder) {
	sup, st, rec, _ := newPRRecordedSupervisorWithConfig(t)
	return sup, st, rec
}

func messageIDFromPayload(payload map[string]any) int64 {
	v, _ := payload["message_id"].(float64)
	return int64(v)
}

func hasCall(methods []string, want string) bool {
	for _, m := range methods {
		if m == want {
			return true
		}
	}
	return false
}

func TestPRControlPlane_SemverCycleWaiverPersistenceAndTerminalButtons(t *testing.T) {
	sup, st, rec := newPRRecordedSupervisor(t)
	ctx := context.Background()
	sup.OnPRDiscovered(ctx, watcher.DiscoveredPR{
		RepoID: "repo-1", RemoteRepo: "acme/app", PRNumber: 21,
		PRTitle: "semver cycle", PRAuthor: "alice", PRAuthorAssoc: "MEMBER",
		BaseBranch: "main", HeadBranch: "fix", HeadSHA: "sha-1",
	})
	wf, err := st.GetPRWorkflowByRepoPR("repo-1", 21)
	if err != nil {
		t.Fatal(err)
	}
	// report >200 chars so the .md attachment path is exercised too.
	report := `{"markdown_report":"# Audit\nAll good","go_evidence_summary":"` + strings.Repeat("make check PASS ", 20) + `"}`
	wf, err = st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "sha-1", store.PRStateAwaitingTGDecision, "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &report,
	}, 0)
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)

	// Empty semver is treated as patch -> next minor -> major -> skip_release -> patch.
	want := []string{"minor", "major", "skip_release", "patch"}
	for i, expected := range want {
		if _, err := sup.PRDecisionFromTelegram(ctx, "pb", wf.WorkflowID, wf.Rev, "telegram:7"); err != nil {
			t.Fatalf("pb step %d failed: %v", i, err)
		}
		wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
		if wf.ProposedSemver != expected {
			t.Fatalf("pb step %d: got %q, want %q", i, wf.ProposedSemver, expected)
		}
	}
	// In-place card edits, no repeated sendMessage or repeated .md upload.
	methods, _ := rec.snapshot()
	if hasCall(methods, "sendDocument") {
		// The first card sent after topic creation may already have uploaded the report once.
		if count := callCount(methods, "sendDocument"); count != 1 {
			t.Fatalf("report .md must be uploaded at most once, got %d", count)
		}
	}
	rec.reset()
	before := callCount(methods, "sendMessage")
	if _, err := sup.PRDecisionFromTelegram(ctx, "pb", wf.WorkflowID, wf.Rev, "telegram:7"); err != nil {
		t.Fatal(err)
	}
	methods, _ = rec.snapshot()
	if !hasCall(methods, "editMessageText") || hasCall(methods, "sendMessage") || hasCall(methods, "sendDocument") {
		t.Fatalf("card refresh must edit in place with no repost/attachment: calls=%v (before sendMessage=%d)", methods, before)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	if wf.TGDecisionMsgID != 101 || wf.TGReportDocMsgID != 900 {
		t.Fatalf("expected persisted message IDs, got decision=%d doc=%d", wf.TGDecisionMsgID, wf.TGReportDocMsgID)
	}

	// Attach waiver items and test pw / pm waiver_decision_json + proposed_semver.
	reportWithWaivers := `{"non_bugfix":["NB1"],"should_fix":["SF1"],"consider_inbox":["C1"],"markdown_report":"# Audit"}`
	_ = st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &reportWithWaivers,
	}, 0)
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	if _, err := sup.PRDecisionFromTelegram(ctx, "pw", wf.WorkflowID, wf.Rev, "telegram:7"); err != nil {
		t.Fatalf("pw failed: %v", err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	var waiver map[string]any
	if err := json.Unmarshal([]byte(wf.WaiverDecisionJSON), &waiver); err != nil {
		t.Fatalf("pw must persist waiver_decision_json, got %q err=%v", wf.WaiverDecisionJSON, err)
	}
	for _, key := range []string{"actor", "action", "rev", "head_sha", "non_bugfix", "should_fix", "consider_inbox", "accepted_at_ms"} {
		if _, ok := waiver[key]; !ok {
			t.Fatalf("waiver JSON missing %s: %v", key, waiver)
		}
	}
	if waiver["action"] != "pw" || waiver["actor"] != "telegram:7" {
		t.Fatalf("unexpected waiver actor/action: %v", waiver)
	}
	if wf.TopicCloseDueMs != 0 {
		t.Fatalf("APPROVED_QUEUED is not terminal/deployed: must NOT schedule TopicCloseDueMs, got %d", wf.TopicCloseDueMs)
	}
	// APPROVED_QUEUED card renders zero buttons and rejects further decisions.
	rec.reset()
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	_, lockedMarkup := delivery.FormatPRDecisionCardHTML(delivery.PRCardInput{
		WorkflowID: wf.WorkflowID, Rev: wf.Rev, State: wf.State,
	})
	if lockedMarkup != nil {
		t.Fatalf("APPROVED_QUEUED card must render nil keyboard, got %v", lockedMarkup)
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "pa", wf.WorkflowID, wf.Rev, "telegram:7"); err == nil {
		t.Fatal("APPROVED_QUEUED must reject further decisions")
	}
}

func callCount(methods []string, want string) int {
	n := 0
	for _, m := range methods {
		if m == want {
			n++
		}
	}
	return n
}

func lastInlineCallback(markup map[string]any) string {
	if markup == nil {
		return ""
	}
	kb, _ := markup["inline_keyboard"].([]any)
	if len(kb) == 0 || len(kb[0].([]any)) == 0 {
		return ""
	}
	btn, _ := kb[0].([]any)[0].(map[string]any)
	data, _ := btn["callback_data"].(string)
	return data
}

func TestPRControlPlane_MustFixRefinePreservesAuditReportAndGatedText(t *testing.T) {
	sup, st, rec, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	sup.OnPRDiscovered(ctx, watcher.DiscoveredPR{
		RepoID: "repo-1", RemoteRepo: "acme/app", PRNumber: 31,
		PRTitle: "must-fix gate", PRAuthor: "alice", PRAuthorAssoc: "MEMBER",
		BaseBranch: "main", HeadBranch: "fix", HeadSHA: "sha-31",
	})
	wf, err := st.GetPRWorkflowByRepoPR("repo-1", 31)
	if err != nil {
		t.Fatal(err)
	}
	report := `{"must_fix":["critical panic in auth"],"protected_paths_hit":["Makefile"],"non_bugfix":["NB1"]}`
	wf, err = st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "sha-31", store.PRStateAwaitingTGDecision, "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &report,
	}, 0)
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)

	// /approve with explicit rev still refuses when MustFix / protected path / waivers exist.
	if res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "/approve "+itoaTest(wf.Rev), 0); err != nil || !strings.Contains(res, "button") {
		t.Fatalf("/approve must be refused by gate findings, got %q err=%v", res, err)
	}
	// Missing / non-integer /approve rev rejected with usage hint.
	for _, cmd := range []string{"/approve", "/approve abc"} {
		res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", cmd, 0)
		if err != nil || res != "Usage: /approve <rev>" {
			t.Fatalf("%q must return usage hint, got %q err=%v", cmd, res, err)
		}
	}
	// Natural-language approval with MustFix/protected path must NOT emit a confirm-approve button.
	rec.reset()
	res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "批准并发布这个 PR", 0)
	if err != nil || !strings.Contains(res, "blocked") {
		t.Fatalf("approval intent with MustFix/protected path must be refused, got %q err=%v", res, err)
	}
	methods, _ := rec.snapshot()
	if hasCall(methods, "sendMessage") {
		t.Fatalf("blocked approval must not emit an approve button, calls=%v", methods)
	}
	// Natural-language reject only emits a 1-tap confirmation button, NEVER REJECTED.
	rec.reset()
	res, err = sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "拒绝这个 PR", 0)
	if err != nil || !strings.Contains(res, "Confirm") {
		t.Fatalf("natural-language reject must emit confirmation, got %q err=%v", res, err)
	}
	methods, payloads := rec.snapshot()
	if !hasCall(methods, "sendMessage") {
		t.Fatalf("expected confirm reject message, calls=%v", methods)
	}
	var lastMarkup map[string]any
	for i, m := range methods {
		if m == "sendMessage" {
			lastMarkup, _ = payloads[i]["reply_markup"].(map[string]any)
		}
	}
	cbData := lastInlineCallback(lastMarkup)
	act, _, _, pErr := delivery.ParseCompactCallback(cbData)
	if pErr != nil || act != "px" {
		t.Fatalf("confirm reject button must carry px, got %q err=%v", cbData, pErr)
	}
	afterRejectText, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if afterRejectText.State != store.PRStateAwaitingTGDecision {
		t.Fatalf("free-text reject must NOT transition to REJECTED, got %s", afterRejectText.State)
	}

	// Feedback via pending prompt appends to MessagesJSON, keeps AuditReportJSON (MustFix) intact,
	// and moves AWAITING_TG_DECISION -> REFINING (bumping rev).
	promptWf := wf
	_, err = st.CreatePendingPrompt(store.PendingPrompt{
		TGChatID: -100, TGThreadID: 4242, TGUserID: 7, PromptMsgID: 88,
		TargetKind: "pr_workflow", TargetID: promptWf.WorkflowID,
		ExpectedRev: promptWf.Rev, ExpectedHeadSHA: promptWf.PRHeadSHA,
		Status: store.PRPromptStatusPending, ExpiresAtMs: time.Now().UnixMilli() + 600_000,
	}, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	revBefore := promptWf.Rev
	res, err = sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "please fix the panic", 88)
	if err != nil {
		t.Fatalf("feedback refine failed: %v", err)
	}
	if !strings.Contains(res, "Refinement guidance recorded") {
		t.Fatalf("unexpected feedback refine response: %q", res)
	}
	// Feedback was recorded immediately: the consumed prompt must not be replaced by a stale-rev one.
	if n := pendingPromptCount(t, cfg.DBPath(), wf.WorkflowID); n != 0 {
		t.Fatalf("feedback path must not create a stale pending prompt, got %d", n)
	}
	refined, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if refined.AuditReportJSON != report {
		t.Fatalf("promptPRRefine overwrote AuditReportJSON: %q", refined.AuditReportJSON)
	}
	if refined.State != store.PRStateRefining || refined.Rev != revBefore+1 {
		t.Fatalf("feedback should move to REFINING and bump rev, got state=%s rev=%d (before %d)", refined.State, refined.Rev, revBefore)
	}
	var messages []map[string]any
	if err := json.Unmarshal([]byte(refined.MessagesJSON), &messages); err != nil || len(messages) != 1 {
		t.Fatalf("expected one structured message, got %q err=%v", refined.MessagesJSON, err)
	}
	if messages[0]["role"] != "user" || messages[0]["actor"] != "telegram:7" || messages[0]["text"] != "please fix the panic" || messages[0]["ts_ms"] == nil {
		t.Fatalf("unexpected structured message: %v", messages[0])
	}
}

func itoaTest(n int) string {
	return fmt.Sprintf("%d", n)
}

func pendingPromptCount(t *testing.T, dbPath, targetID string) int {
	t.Helper()
	var n int
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*) FROM pending_prompts WHERE target_id = ? AND status = ?`,
		targetID, store.PRPromptStatusPending).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPRControlPlane_AbortAndEmergencyRollbackGating(t *testing.T) {
	sup, st, _, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	active, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-active11111111", RepoID: "repo-1", PRNumber: 41,
		PRHeadSHA: "sha-41", State: store.PRStateAuditing, TGThreadID: 4242,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CreatePendingPrompt(store.PendingPrompt{
		TGChatID: -100, TGThreadID: 4242, TGUserID: 7, PromptMsgID: 88,
		TargetKind: "pr_workflow", TargetID: active.WorkflowID,
		ExpectedRev: active.Rev, ExpectedHeadSHA: active.PRHeadSHA,
		Status: store.PRPromptStatusPending, ExpiresAtMs: time.Now().UnixMilli() + 600_000,
	}, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "pk", active.WorkflowID, active.Rev, "telegram:7"); err != nil {
		t.Fatalf("pk in AUDITING must succeed: %v", err)
	}
	aborted, _ := st.GetPRWorkflowByID(active.WorkflowID)
	if aborted.State != store.PRStateBlocked {
		t.Fatalf("pk must move to PRStateBlocked, got %s", aborted.State)
	}
	if aborted.FencingToken != active.FencingToken+1 {
		t.Fatalf("pk -> BLOCKED must increment fencing_token (%d -> %d), got %d",
			active.FencingToken, active.FencingToken+1, aborted.FencingToken)
	}
	if n := pendingPromptCount(t, cfg.DBPath(), active.WorkflowID); n != 0 {
		t.Fatalf("pk must supersede pending prompts, got %d", n)
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "pk", active.WorkflowID, aborted.Rev, "telegram:7"); err == nil {
		t.Fatal("pk in BLOCKED must be rejected")
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "pd", active.WorkflowID, aborted.Rev, "telegram:7"); err == nil {
		t.Fatal("pd in BLOCKED must be rejected")
	}
	deployed, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-deployed1111111", RepoID: "repo-1", PRNumber: 42,
		PRHeadSHA: "sha-42", State: store.PRStateDeployed,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "pd", deployed.WorkflowID, deployed.Rev+1, "telegram:7"); !errors.Is(err, store.ErrRevMismatch) {
		t.Fatalf("pd with stale rev must return ErrRevMismatch, got %v", err)
	}
	// Phase 3 real rollback fails closed when no configured repo/snapshot exists (full happy-path
	// emergency rollback is verified in TestPRShipWorker_EndToEndShipEmergencyRollbackLockAndBootAlert).
	if _, err := sup.PRDecisionFromTelegram(ctx, "pd", deployed.WorkflowID, deployed.Rev, "telegram:7"); err == nil {
		t.Fatal("pd without a persisted deploy snapshot / repo must fail closed")
	}
	if n := pendingPromptCount(t, cfg.DBPath(), deployed.WorkflowID); n != 0 {
		t.Fatalf("pd must not create a refine prompt, got %d", n)
	}
}

func TestTelegramPoller_ForumGeneralPRsListsWorkflowsWithoutThreadRecord(t *testing.T) {
	var (
		mu      sync.Mutex
		calls   []string
		payload []map[string]any
	)
	updates := `{"ok":true,"result":[` +
		`{"update_id":1,"message":{"message_id":10,"message_thread_id":1,"is_topic_message":true,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":7},"text":"/prs"}}` +
		`]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "getUpdates") {
			_, _ = w.Write([]byte(updates))
			return
		}
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		calls = append(calls, strings.TrimPrefix(r.URL.Path, "/botTEST/"))
		payload = append(payload, p)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer srv.Close()

	sup, st, _ := newPRTestSupervisor(t, srv.URL)
	ctx := context.Background()
	if _, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-general111111111", RepoID: "repo-1", PRNumber: 61,
		PRHeadSHA: "sha-61", State: store.PRStateAwaitingTGDecision, TGThreadID: 4242,
	}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetPRWorkflowByThread(-100, 1); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected no pr_workflows row for General thread 1, got %v", err)
	}
	poller := &delivery.TelegramPoller{
		BotToken: "TEST", APIBaseURL: srv.URL, AllowedUserIDs: []string{"7"},
		Callbacks: sup,
	}
	if _, err := poller.PollOnce(ctx, 0); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var sentText string
	var threadID int64
	for i, m := range calls {
		if m != "sendMessage" {
			continue
		}
		threadFloat, _ := payload[i]["message_thread_id"].(float64)
		threadID = int64(threadFloat)
		sentText, _ = payload[i]["text"].(string)
	}
	if threadID != 1 {
		t.Fatalf("reply must carry message_thread_id=1, got %d (calls=%v payload=%v)", threadID, calls, payload)
	}
	if !strings.Contains(sentText, "PR #61") || strings.Contains(sentText, "not found") {
		t.Fatalf("General /prs must list workflows without not-found error, got %q", sentText)
	}
}

func TestPRControlPlane_SweepPRTopicCloseDoesNotRepostDiscoveredCards(t *testing.T) {
	sup, st, rec := newPRRecordedSupervisor(t)
	ctx := context.Background()
	sup.OnPRDiscovered(ctx, watcher.DiscoveredPR{
		RepoID: "repo-1", RemoteRepo: "acme/app", PRNumber: 51,
		PRTitle: "stay quiet", PRAuthor: "alice", PRAuthorAssoc: "MEMBER",
		BaseBranch: "main", HeadBranch: "fix", HeadSHA: "sha-51",
	})
	rec.reset()
	for i := 0; i < 3; i++ {
		sup.SweepPRTopicClose(ctx)
	}
	methods, _ := rec.snapshot()
	if len(methods) != 0 {
		t.Fatalf("SweepPRTopicClose must not repost DISCOVERED cards or reopen topics, calls=%v", methods)
	}
	wf, _ := st.GetPRWorkflowByRepoPR("repo-1", 51)
	if wf.TopicCloseDueMs != 0 {
		t.Fatalf("DISCOVERED topic must have no close deadline, got %d", wf.TopicCloseDueMs)
	}
}

func TestPRControlPlane_FailClosedAuditAndGoGateEvidenceBlocksAllApprovals(t *testing.T) {
	sup, st, _ := newPRRecordedSupervisor(t)
	ctx := context.Background()
	cases := []struct {
		name      string
		audit     string
		goGate    string
		wantBlock string
	}{
		{"malformed audit report", `{"must_fix":"string-not-array"}`, "", "unparseable"},
		{"invalid audit JSON", `{not-json`, "", "unparseable"},
		{"go gate protected path", `{"go_evidence_summary":"PASS"}`, `{"protected_paths_hit":["Makefile"],"verify_passed":true}`, "protected"},
		{"go gate verify_passed false", `{"go_evidence_summary":"PASS"}`, `{"verify_passed":false,"summary":"make check FAIL"}`, "must-fix"},
		{"go gate evidence malformed", `{"go_evidence_summary":"PASS"}`, `{"verify_passed":"yes"}`, "unparseable"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
				WorkflowID: fmt.Sprintf("prw-evidence%08d", i), RepoID: "repo-1", PRNumber: 100 + i,
				PRHeadSHA: fmt.Sprintf("sha-ev-%d", i), State: store.PRStateAwaitingTGDecision,
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			patch := store.PRWorkflowAuditPatch{
				AuditReportJSON:    &tc.audit,
				GoGateEvidenceJSON: &tc.goGate,
			}
			if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, patch, 0); err != nil {
				t.Fatal(err)
			}
			cur, _ := st.GetPRWorkflowByID(wf.WorkflowID)
			for _, action := range []string{"pa", "pw", "pm"} {
				if _, err := sup.PRDecisionFromTelegram(ctx, action, cur.WorkflowID, cur.Rev, "telegram:7"); err == nil {
					t.Fatalf("%s must be blocked by %s for action %s", tc.name, tc.wantBlock, action)
				}
			}
			still, _ := st.GetPRWorkflowByID(cur.WorkflowID)
			if still.State != store.PRStateAwaitingTGDecision {
				t.Fatalf("fail-closed evidence must not change state, got %s", still.State)
			}
		})
	}
}

func TestPRControlPlane_MustFixBlocksPBAndAskIsStrictlyReadOnly(t *testing.T) {
	sup, st, _ := newPRRecordedSupervisor(t)
	ctx := context.Background()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-ask11111111111", RepoID: "repo-1", PRNumber: 88,
		PRHeadSHA: "sha-ask", State: store.PRStateAwaitingTGDecision,
		ProposedSemver: "1.0.0", TGThreadID: 4242, TGChatID: -100,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	report := `{"must_fix":["critical panic"],"go_evidence_summary":"make check PASS"}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken,
		store.PRWorkflowAuditPatch{AuditReportJSON: &report}, 0); err != nil {
		t.Fatal(err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	// Question containing "major" must be ASK, never BUMP:major.
	res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "is this a major problem?", 0)
	if err != nil || !strings.Contains(res, "PR #88") || !strings.Contains(res, "AWAITING_TG_DECISION") {
		t.Fatalf("question must return read-only status summary, got %q err=%v", res, err)
	}
	// /bump and pb callback must both refuse under MustFix.
	if res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "/bump major", 0); err != nil || !strings.Contains(res, "block") {
		t.Fatalf("/bump under MustFix must be refused, got %q err=%v", res, err)
	}
	if _, err := sup.PRDecisionFromTelegram(ctx, "pb", wf.WorkflowID, wf.Rev, "telegram:7"); err == nil {
		t.Fatal("pb callback under MustFix must be refused")
	}
	// "怎么看?" must be strictly read-only: state, rev and MessagesJSON unchanged.
	res, err = sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "怎么看?", 0)
	if err != nil || !strings.Contains(res, "PR #88") {
		t.Fatalf("Chinese question must return read-only summary, got %q err=%v", res, err)
	}
	after, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if after.State != store.PRStateAwaitingTGDecision || after.Rev != wf.Rev || after.MessagesJSON != wf.MessagesJSON ||
		after.ProposedSemver != wf.ProposedSemver {
		t.Fatalf("ASK intent mutated workflow: before=%+v after=%+v", wf, after)
	}
	// HasPRContextInThread distinguishes PR topics from v0.1 General topics.
	if !sup.HasPRContextInThread("-100", 4242, 7, 0) {
		t.Fatal("expected PR context in thread 4242")
	}
	if sup.HasPRContextInThread("-100", 1, 7, 0) {
		t.Fatal("General topic 1 must not claim PR context")
	}
}

func TestPRControlPlane_SlashCommandsBypassPendingPromptsAndReplyBoundPrompts(t *testing.T) {
	sup, st, rec, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-slash11111111111", RepoID: "repo-1", PRNumber: 77,
		PRHeadSHA: "sha-slash", State: store.PRStateAwaitingTGDecision,
		ProposedSemver: "1.0.0", TGThreadID: 4242, TGChatID: -100,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	seedPrompt := func(promptMsgID int64) {
		t.Helper()
		_, err := st.CreatePendingPrompt(store.PendingPrompt{
			TGChatID: -100, TGThreadID: 4242, TGUserID: 7, PromptMsgID: promptMsgID,
			TargetKind: "pr_workflow", TargetID: wf.WorkflowID,
			ExpectedRev: wf.Rev, ExpectedHeadSHA: wf.PRHeadSHA,
			Status: store.PRPromptStatusPending, ExpiresAtMs: time.Now().UnixMilli() + 600_000,
		}, time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
	}
	seedPrompt(88)

	// /reject with an active thread-scoped prompt must execute px, not be consumed as refine feedback.
	res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "/reject", 0)
	if err != nil || !strings.Contains(res, "Rejected PR #77") {
		t.Fatalf("/reject under active prompt must execute rejection, got %q err=%v", res, err)
	}
	if n := pendingPromptCount(t, cfg.DBPath(), wf.WorkflowID); n != 0 {
		t.Fatalf("px must supersede pending prompts for the rejected workflow, got %d pending", n)
	}
	afterReject, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if afterReject.State != store.PRStateRejected || len(afterReject.MessagesJSON) != 2 || strings.Contains(afterReject.MessagesJSON, "/reject") {
		t.Fatalf("/reject was treated as refinement feedback: %+v", afterReject)
	}

	// Fresh workflow for /bump minor under an active prompt.
	wf2, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-slash22222222222", RepoID: "repo-1", PRNumber: 78,
		PRHeadSHA: "sha-slash2", State: store.PRStateAwaitingTGDecision,
		ProposedSemver: "1.0.0", TGThreadID: 4343, TGChatID: -100,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CreatePendingPrompt(store.PendingPrompt{
		TGChatID: -100, TGThreadID: 4343, TGUserID: 7, PromptMsgID: 89,
		TargetKind: "pr_workflow", TargetID: wf2.WorkflowID,
		ExpectedRev: wf2.Rev, ExpectedHeadSHA: wf2.PRHeadSHA,
		Status: store.PRPromptStatusPending, ExpiresAtMs: time.Now().UnixMilli() + 600_000,
	}, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	res, err = sup.PRTextFromTelegram(ctx, "-100", 4343, 7, "telegram:7", "/bump minor", 0)
	if err != nil || !strings.Contains(res, "Bumped to <code>minor</code>") {
		t.Fatalf("/bump minor under active prompt must execute bump, got %q err=%v", res, err)
	}
	if n := pendingPromptCount(t, cfg.DBPath(), wf2.WorkflowID); n != 1 {
		t.Fatalf("/bump executed by slash command must not consume the pending prompt as refine text, got %d pending", n)
	}
	afterBump, _ := st.GetPRWorkflowByID(wf2.WorkflowID)
	if afterBump.ProposedSemver != "minor" || strings.Contains(afterBump.MessagesJSON, "/bump") {
		t.Fatalf("/bump did not apply semver cleanly: %+v", afterBump)
	}

	// Reply-scoped prompt (prompt_msg_id=88): an unrelated reply (replyToMsgID=999) with "大版本"
	// must execute BUMP:major without rewriting replyToMsgID to 0 or consuming the prompt.
	wf3, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-slash33333333333", RepoID: "repo-1", PRNumber: 79,
		PRHeadSHA: "sha-slash3", State: store.PRStateAwaitingTGDecision,
		ProposedSemver: "1.0.0", TGThreadID: 4444, TGChatID: -100,
		TGDecisionMsgID: 101,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CreatePendingPrompt(store.PendingPrompt{
		TGChatID: -100, TGThreadID: 4444, TGUserID: 7, PromptMsgID: 88,
		TargetKind: "pr_workflow", TargetID: wf3.WorkflowID,
		ExpectedRev: wf3.Rev, ExpectedHeadSHA: wf3.PRHeadSHA,
		Status: store.PRPromptStatusPending, ExpiresAtMs: time.Now().UnixMilli() + 600_000,
	}, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	rec.reset()
	res, err = sup.PRTextFromTelegram(ctx, "-100", 4444, 7, "telegram:7", "大版本", 999)
	if err != nil || !strings.Contains(res, "Bumped to <code>major</code>") {
		t.Fatalf("reply-scoped prompt must not hijack BUMP:major, got %q err=%v", res, err)
	}
	if n := pendingPromptCount(t, cfg.DBPath(), wf3.WorkflowID); n != 1 {
		t.Fatalf("reply-scoped prompt must remain PENDING, got %d", n)
	}
	afterMajor, _ := st.GetPRWorkflowByID(wf3.WorkflowID)
	if afterMajor.ProposedSemver != "major" || afterMajor.MessagesJSON != "[]" || strings.Contains(afterMajor.MessagesJSON, "/bump major") {
		t.Fatalf("BUMP:major must not write /bump major to MessagesJSON: %+v", afterMajor)
	}
	methods, _ := rec.snapshot()
	if !hasCall(methods, "editMessageText") {
		t.Fatalf("BUMP:major must refresh the card in place, calls=%v", methods)
	}
}

func TestPRControlPlane_RefineCallbackRevGuardAndInPlaceCardRefresh(t *testing.T) {
	sup, st, rec, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-refinecb111111111", RepoID: "repo-1", PRNumber: 81,
		PRHeadSHA: "sha-ref", State: store.PRStateAwaitingTGDecision,
		TGThreadID: 4242, TGChatID: -100,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Stale rev must fail with ErrRevMismatch and create no orphan prompt.
	if _, err := sup.PRDecisionFromTelegram(ctx, "pr", wf.WorkflowID, wf.Rev-1, "telegram:7"); !errors.Is(err, store.ErrRevMismatch) {
		t.Fatalf("stale rev pr callback must return ErrRevMismatch, got %v", err)
	}
	if n := pendingPromptCount(t, cfg.DBPath(), wf.WorkflowID); n != 0 {
		t.Fatalf("stale rev pr callback must not create a prompt, got %d", n)
	}
	// Non-decision state must be rejected too.
	if _, err := st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "sha-ref", store.PRStateAuditing, "", "", "", 0); err != nil {
		t.Fatal(err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	if _, err := sup.PRDecisionFromTelegram(ctx, "pr", wf.WorkflowID, wf.Rev, "telegram:7"); err == nil || strings.Contains(err.Error(), "requires") == false {
		t.Fatalf("pr callback in AUDITING must be rejected, got %v", err)
	}
	// Back to AWAITING_TG_DECISION, then normal feedback-driven refine must refresh card in place with pk only.
	wf, err = st.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, "sha-ref", store.PRStateAwaitingTGDecision, "", "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	decisionMsgID := int64(101)
	_ = st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{TGDecisionMsgID: &decisionMsgID}, 0)
	_, err = st.CreatePendingPrompt(store.PendingPrompt{
		TGChatID: -100, TGThreadID: 4242, TGUserID: 7, PromptMsgID: 88,
		TargetKind: "pr_workflow", TargetID: wf.WorkflowID,
		ExpectedRev: wf.Rev, ExpectedHeadSHA: wf.PRHeadSHA,
		Status: store.PRPromptStatusPending, ExpiresAtMs: time.Now().UnixMilli() + 600_000,
	}, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	rec.reset()
	if _, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "please fix the panic", 88); err != nil {
		t.Fatalf("feedback refine failed: %v", err)
	}
	if n := pendingPromptCount(t, cfg.DBPath(), wf.WorkflowID); n != 0 {
		t.Fatalf("feedback path must not create a stale pending prompt, got %d", n)
	}
	refined, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if refined.State != store.PRStateRefining {
		t.Fatalf("expected REFINING, got %s", refined.State)
	}
	methods, payloads := rec.snapshot()
	var lastMarkup map[string]any
	for i, m := range methods {
		if m == "editMessageText" {
			lastMarkup, _ = payloads[i]["reply_markup"].(map[string]any)
		}
	}
	if len(callbackActions(lastMarkup)) != 1 || callbackActions(lastMarkup)[0] != "pk" {
		t.Fatalf("REFINING card must be refreshed in place with only pk, calls=%v markup=%v", methods, lastMarkup)
	}
}

func TestPRControlPlane_RefinePromptBindsSentMessageIDForReply(t *testing.T) {
	sup, st, rec, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-refprompt11111111", RepoID: "repo-1", PRNumber: 82,
		PRHeadSHA: "sha", State: store.PRStateAwaitingTGDecision,
		ProposedSemver: "1.2.3", TGThreadID: 4242, TGChatID: -100,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	rec.reset()
	if _, err := sup.PRDecisionFromTelegram(ctx, "pr", wf.WorkflowID, 1, "telegram:7"); err != nil {
		t.Fatalf("pr callback failed: %v", err)
	}
	methods, payloads := rec.snapshot()
	if !hasCall(methods, "sendMessage") {
		t.Fatalf("expected ForceReply prompt sendMessage, calls=%v", methods)
	}
	var sentPromptPayload map[string]any
	for i, m := range methods {
		if m == "sendMessage" {
			sentPromptPayload = payloads[i]
		}
	}
	if markup, ok := sentPromptPayload["reply_markup"].(map[string]any); !ok ||
		markup["force_reply"] != true || markup["selective"] != nil {
		t.Fatalf("prompt must carry ForceReply markup without selective=true, got %v", sentPromptPayload["reply_markup"])
	}

	pending := activePendingPromptsForTarget(t, cfg.DBPath(), wf.WorkflowID)
	if len(pending) != 1 {
		t.Fatalf("expected single PENDING prompt, got %d", len(pending))
	}
	firstPromptMsgID := pending[0].PromptMsgID
	if firstPromptMsgID != 500 {
		t.Fatalf("expected first prompt_msg_id=500 (mock sendMessage result), got %d", firstPromptMsgID)
	}

	assertReplyRefineConsumesPrompt := func(label, text string, prNumber int, wantMsgID int64) {
		t.Helper()
		fresh, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
			WorkflowID: "prw-refprompt" + label, RepoID: "repo-1",
			PRNumber: prNumber, PRHeadSHA: "sha", State: store.PRStateAwaitingTGDecision,
			ProposedSemver: "1.2.3", TGThreadID: 4242, TGChatID: -100,
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sup.PRDecisionFromTelegram(ctx, "pr", fresh.WorkflowID, 1, "telegram:7"); err != nil {
			t.Fatal(err)
		}
		prompts := activePendingPromptsForTarget(t, cfg.DBPath(), fresh.WorkflowID)
		if len(prompts) != 1 || prompts[0].PromptMsgID != wantMsgID {
			t.Fatalf("expected prompt_msg_id=%d for %s, got %+v", wantMsgID, label, prompts)
		}
		res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", text, wantMsgID)
		if err != nil || !strings.Contains(res, "Refinement guidance recorded") {
			t.Fatalf("reply %d with %q must consume refine prompt, got %q err=%v", wantMsgID, text, res, err)
		}
		if n := pendingPromptCount(t, cfg.DBPath(), fresh.WorkflowID); n != 0 {
			t.Fatalf("reply %d with %q must leave no PENDING prompt, got %d", wantMsgID, text, n)
		}
		after, _ := st.GetPRWorkflowByID(fresh.WorkflowID)
		if after.State != store.PRStateRefining || after.ProposedSemver != "1.2.3" {
			t.Fatalf("reply %d with %q must move to REFINING without changing semver, got %+v", wantMsgID, text, after)
		}
		var messages []map[string]any
		if err := json.Unmarshal([]byte(after.MessagesJSON), &messages); err != nil || len(messages) != 1 {
			t.Fatalf("expected one structured message, got %q err=%v", after.MessagesJSON, err)
		}
		if messages[0]["text"] != text {
			t.Fatalf("expected text %q in MessagesJSON, got %v", text, messages[0]["text"])
		}
	}

	// Plain guidance text without any refine keyword, sent as a Reply to the prompt (message_id=501).
	assertReplyRefineConsumesPrompt("aaaaaaaa", "please fix the nil pointer", 83, 501)
	// A semver-bump phrase must also be consumed as guidance when replying to the exact prompt (message_id=502).
	assertReplyRefineConsumesPrompt("bbbbbbbb", "大版本", 84, 502)

	// Reply to an unrelated message (999) must not consume the prompt.
	res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "please fix the panic", 999)
	if err != nil || strings.Contains(res, "Refinement guidance recorded") {
		t.Fatalf("unrelated reply 999 must not consume refine prompt, got %q err=%v", res, err)
	}
	if n := pendingPromptCount(t, cfg.DBPath(), wf.WorkflowID); n != 1 {
		t.Fatalf("unrelated reply 999 must leave prompt PENDING, got %d", n)
	}
	unchanged, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if unchanged.State != store.PRStateAwaitingTGDecision || unchanged.ProposedSemver != "1.2.3" || unchanged.MessagesJSON != "[]" {
		t.Fatalf("unrelated reply 999 mutated workflow: %+v", unchanged)
	}

	// Send failure on Telegram must abort before CreatePendingPrompt, leaving the existing
	// PENDING prompt bound to the real message_id intact (no prompt_msg_id=0 supersede row).
	rec.setSendErrorMode(true)
	res, err = sup.PRDecisionFromTelegram(ctx, "pr", wf.WorkflowID, wf.Rev, "telegram:7")
	rec.setSendErrorMode(false)
	if err == nil || !strings.Contains(err.Error(), "send refine prompt") {
		t.Fatalf("failed ForceReply send must return send refine prompt error, got %q err=%v", res, err)
	}
	remaining := activePendingPromptsForTarget(t, cfg.DBPath(), wf.WorkflowID)
	if len(remaining) != 1 || remaining[0].PromptMsgID != firstPromptMsgID {
		t.Fatalf("send failure must leave original prompt_msg_id=%d PENDING, got %+v", firstPromptMsgID, remaining)
	}
	var allRows []store.PendingPrompt
	db, err := sql.Open("sqlite3", "file:"+cfg.DBPath()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT prompt_id, tg_chat_id, tg_thread_id, tg_user_id, prompt_msg_id,
		target_kind, target_id, expected_rev, expected_head_sha, status, expires_at_ms, created_at_ms
		FROM pending_prompts WHERE target_id = ?`, wf.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var p store.PendingPrompt
		if err := rows.Scan(&p.PromptID, &p.TGChatID, &p.TGThreadID, &p.TGUserID, &p.PromptMsgID,
			&p.TargetKind, &p.TargetID, &p.ExpectedRev, &p.ExpectedHeadSHA, &p.Status,
			&p.ExpiresAtMs, &p.CreatedAtMs); err != nil {
			t.Fatal(err)
		}
		allRows = append(allRows, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	_ = rows.Close()
	if len(allRows) != 1 || allRows[0].Status != store.PRPromptStatusPending || allRows[0].PromptMsgID != firstPromptMsgID {
		t.Fatalf("send failure must create no prompt_msg_id=0 row, got %+v", allRows)
	}
	res, err = sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "please fix the timeout", firstPromptMsgID)
	if err != nil || !strings.Contains(res, "Refinement guidance recorded") {
		t.Fatalf("reply %d after send failure must still record guidance, got %q err=%v", firstPromptMsgID, res, err)
	}
	if n := pendingPromptCount(t, cfg.DBPath(), wf.WorkflowID); n != 0 {
		t.Fatalf("reply after send failure must leave no PENDING prompt, got %d", n)
	}
	refined, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if refined.State != store.PRStateRefining || refined.ProposedSemver != "1.2.3" {
		t.Fatalf("reply after send failure must move to REFINING, got %+v", refined)
	}
}

func activePendingPromptsForTarget(t *testing.T, dbPath, targetID string) []store.PendingPrompt {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT prompt_id, tg_chat_id, tg_thread_id, tg_user_id, prompt_msg_id,
		target_kind, target_id, expected_rev, expected_head_sha, status, expires_at_ms, created_at_ms
		FROM pending_prompts WHERE target_id = ? AND status = ?`, targetID, store.PRPromptStatusPending)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []store.PendingPrompt
	for rows.Next() {
		var p store.PendingPrompt
		if err := rows.Scan(&p.PromptID, &p.TGChatID, &p.TGThreadID, &p.TGUserID, &p.PromptMsgID,
			&p.TargetKind, &p.TargetID, &p.ExpectedRev, &p.ExpectedHeadSHA, &p.Status,
			&p.ExpiresAtMs, &p.CreatedAtMs); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
