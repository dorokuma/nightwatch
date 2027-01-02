package daemon_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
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
	if err != nil || !strings.Contains(res, "请确认") {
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
	rawBody          []string
	setSendErrorMode func(enabled bool)
	onSendDocument   func(payload map[string]any, callIndex int) (string, bool)
	onSendMessage    func(payload map[string]any, callIndex int) (string, bool)
	// onEditMessage pauses an editMessageText request BEFORE it is recorded, modeling an
	// in-flight request that only lands at Telegram once the barrier is released.
	onEditMessage func(payload map[string]any, callIndex int)
}

// Hook setters take the recorder mutex so test goroutines and the HTTP handler never race
// on the hook fields under -race.
func (r *prTGRecorder) setOnSendDocument(hook func(payload map[string]any, callIndex int) (string, bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onSendDocument = hook
}

func (r *prTGRecorder) setOnSendMessage(hook func(payload map[string]any, callIndex int) (string, bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onSendMessage = hook
}

func (r *prTGRecorder) setOnEditMessage(hook func(payload map[string]any, callIndex int)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onEditMessage = hook
}

func (r *prTGRecorder) messageCallIndex(method string) int {
	n := 0
	for _, c := range r.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (r *prTGRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = nil
	r.payload = nil
	r.rawBody = nil
}

func (r *prTGRecorder) snapshot() ([]string, []map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.calls...), append([]map[string]any{}, r.payload...)
}

func (r *prTGRecorder) snapshotWithBodies() ([]string, []map[string]any, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.calls...), append([]map[string]any{}, r.payload...), append([]string{}, r.rawBody...)
}

func (r *prTGRecorder) snapshotDocTexts() ([]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var methods, texts []string
	for i, m := range r.calls {
		if m != "sendDocument" {
			continue
		}
		methods = append(methods, m)
		text := r.rawBody[i]
		texts = append(texts, text)
	}
	return methods, texts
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
		// The edit hook pauses an editMessageText request BEFORE it is recorded, modeling a
		// request that only lands at Telegram after the barrier is released.
		if method == "editMessageText" {
			rec.mu.Lock()
			editHook := rec.onEditMessage
			editIndex := 1
			for _, c := range rec.calls {
				if c == "editMessageText" {
					editIndex++
				}
			}
			rec.mu.Unlock()
			if editHook != nil {
				editHook(payload, editIndex)
			}
		}
		rec.mu.Lock()
		rec.calls = append(rec.calls, method)
		rec.payload = append(rec.payload, payload)
		rec.rawBody = append(rec.rawBody, string(body))
		docIndex := 0
		msgIndex := 0
		for _, c := range rec.calls {
			if c == "sendDocument" {
				docIndex++
			}
			if c == "sendMessage" {
				msgIndex++
			}
		}
		hook := rec.onSendDocument
		msgHook := rec.onSendMessage
		rec.mu.Unlock()
		if method == "sendDocument" && hook != nil {
			if content, ok := hook(payload, docIndex); ok {
				_, _ = w.Write([]byte(content))
				return
			}
		}
		if method == "sendMessage" && msgHook != nil {
			if content, ok := msgHook(payload, msgIndex); ok {
				_, _ = w.Write([]byte(content))
				return
			}
		}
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
	if res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "/approve "+itoaTest(wf.Rev), 0); err != nil || !strings.Contains(res, "按钮") {
		t.Fatalf("/approve must be refused by gate findings, got %q err=%v", res, err)
	}
	// Missing / non-integer /approve rev rejected with usage hint.
	for _, cmd := range []string{"/approve", "/approve abc"} {
		res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", cmd, 0)
		if err != nil || res != "用法：/approve <rev>" {
			t.Fatalf("%q must return usage hint, got %q err=%v", cmd, res, err)
		}
	}
	// Natural-language approval with MustFix/protected path must NOT emit a confirm-approve button.
	rec.reset()
	res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "批准并发布这个 PR", 0)
	if err != nil || !strings.Contains(res, "⛔") {
		t.Fatalf("approval intent with MustFix/protected path must be refused, got %q err=%v", res, err)
	}
	methods, _ := rec.snapshot()
	if hasCall(methods, "sendMessage") {
		t.Fatalf("blocked approval must not emit an approve button, calls=%v", methods)
	}
	// Natural-language reject only emits a 1-tap confirmation button, NEVER REJECTED.
	rec.reset()
	res, err = sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "拒绝这个 PR", 0)
	if err != nil || !strings.Contains(res, "请确认") {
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
	if !strings.Contains(res, "已记录") {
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
		{"malformed audit report", `{"must_fix":"string-not-array"}`, "", "无法解析"},
		{"invalid audit JSON", `{not-json`, "", "无法解析"},
		{"go gate protected path", `{"go_evidence_summary":"PASS"}`, `{"protected_paths_hit":["Makefile"],"verify_passed":true}`, "受保护"},
		{"go gate verify_passed false", `{"go_evidence_summary":"PASS"}`, `{"verify_passed":false,"summary":"make check FAIL"}`, "自动化体检未通过"},
		{"go gate evidence malformed", `{"go_evidence_summary":"PASS"}`, `{"verify_passed":"yes"}`, "无法解析"},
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
				_, err := sup.PRDecisionFromTelegram(ctx, action, cur.WorkflowID, cur.Rev, "telegram:7")
				if err == nil {
					t.Fatalf("%s must be blocked for action %s", tc.name, action)
				}
				if tc.wantBlock == "自动化体检未通过" {
					if !strings.Contains(err.Error(), "必须先修") {
						t.Fatalf("%s must be blocked by MustFix for action %s, got err=%v", tc.name, action, err)
					}
					continue
				}
				if !strings.Contains(err.Error(), tc.wantBlock) && !errors.Is(err, store.ErrPRWorkflowProtectedPathLocked) {
					t.Fatalf("%s must be blocked by %s for action %s, got err=%v", tc.name, tc.wantBlock, action, err)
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
		GateTier: "C", ProposedSemver: "1.0.0", TGThreadID: 4242, TGChatID: -100,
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
	if err != nil || !strings.Contains(res, "PR #88") || !strings.Contains(res, "待你拍板") ||
		!strings.Contains(res, "风险档位 <code>高风险</code>") {
		t.Fatalf("question must return read-only status summary with Chinese tier, got %q err=%v", res, err)
	}
	// /bump and pb callback must both refuse under MustFix.
	if res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "/bump major", 0); err != nil || !strings.Contains(res, "不能修改发版档位") {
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
	if err != nil || !strings.Contains(res, "已拒绝 PR #77") {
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
	if err != nil || !strings.Contains(res, "拟发版本已切换为 小版本") {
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
	if err != nil || !strings.Contains(res, "拟发版本已切换为 大版本") {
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
	if _, err := sup.PRDecisionFromTelegram(ctx, "pr", wf.WorkflowID, wf.Rev, "telegram:7"); err == nil || !strings.Contains(err.Error(), "待你拍板") {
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
		if err != nil || !strings.Contains(res, "已记录") {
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
	if err != nil || strings.Contains(res, "已记录") {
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
	if err != nil || !strings.Contains(res, "已记录") {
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

func TestPRControlPlane_ExecutiveSummaryAndGoEvidenceDedup(t *testing.T) {
	sup, st, rec := newPRRecordedSupervisor(t)
	ctx := context.Background()

	summary := "这个 PR 修复了窄屏按钮错位，并补充了回归测试，建议批准上线。"
	goSummary := "测试与构建全部通过（耗时 1.2 秒）"
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-1", PRNumber: 91, PRHeadSHA: "sha-exec-91",
		State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	reportJSON := `{"summary":` + mustJSONString(summary) + `,"go_evidence_summary":` + mustJSONString(goSummary) + `}`
	evidenceJSON := `{"verify_passed":true,"summary":` + mustJSONString(goSummary) + `}`
	patch := store.PRWorkflowAuditPatch{
		AuditReportJSON:    &reportJSON,
		GoGateEvidenceJSON: &evidenceJSON,
	}
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, patch, 0); err != nil {
		t.Fatal(err)
	}
	decisionMsgID := int64(601)
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{TGDecisionMsgID: &decisionMsgID}, 0); err != nil {
		t.Fatal(err)
	}
	cur, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	// Trigger the real card refresh path (pb callback) so the rendered HTML can be asserted.
	if _, err := sup.PRDecisionFromTelegram(ctx, "pb", cur.WorkflowID, cur.Rev, "telegram:7"); err != nil {
		t.Fatal(err)
	}
	_, payloads := rec.snapshot()
	var cardHTML string
	for _, p := range payloads {
		if text, ok := p["text"].(string); ok && strings.Contains(text, "📝 <b>白话说明与建议</b>") {
			cardHTML = text
		}
	}
	if cardHTML == "" {
		t.Fatalf("decision card with executive summary not sent, payloads=%+v", payloads)
	}
	if !strings.Contains(cardHTML, "📝 <b>白话说明与建议</b>\n"+summary) {
		t.Fatalf("ExecutiveSummary from AuditReportJSON.summary not rendered: %s", cardHTML)
	}
	if strings.Count(cardHTML, goSummary) != 1 {
		t.Fatalf("Go Gate summary duplicated (%d occurrences): %s", strings.Count(cardHTML, goSummary), cardHTML)
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func ptrInt64Test(v int64) *int64 { return &v }

func TestPRControlPlane_RefineResetsReportDocMsgID(t *testing.T) {
	sup, st, rec, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()

	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-1", PRNumber: 92, PRHeadSHA: "sha-refine-doc-92",
		TGChatID: -100, TGThreadID: 4242,
		State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	oldReport := `{"markdown_report":"# 旧报告\nOLD_REPORT_SENTINEL\n` + strings.Repeat("旧内容占位行\n", 30) + `"}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &oldReport,
	}, 0); err != nil {
		t.Fatal(err)
	}
	oldDoc := int64(777)
	decision := int64(888)
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGDecisionMsgID:  &decision,
		TGReportDocMsgID: &oldDoc,
	}, 0); err != nil {
		t.Fatal(err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	_, err = sup.PRDecisionFromTelegram(ctx, "pr", wf.WorkflowID, wf.Rev, "telegram:7")
	if err != nil {
		t.Fatalf("pr callback failed: %v", err)
	}
	rec.reset()
	prompt := activePendingPromptsForTarget(t, cfg.DBPath(), wf.WorkflowID)
	if len(prompt) != 1 {
		t.Fatalf("expected one pending refine prompt, got %+v", prompt)
	}
	res, err := sup.PRTextFromTelegram(ctx, "-100", 4242, 7, "telegram:7", "请把页脚间距调小一点", prompt[0].PromptMsgID)
	if err != nil || !strings.Contains(res, "已记录") {
		t.Fatalf("refine feedback failed: res=%q err=%v", res, err)
	}
	refined, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	if refined.State != store.PRStateRefining {
		t.Fatalf("expected REFINING, got state=%s", refined.State)
	}
	// REFINING is not in sendCurrentPRCard's upload whitelist, so the stale doc marker may
	// persist until the refreshed report lands and atomically resets it in the store.
	if refined.TGReportDocMsgID != 777 {
		t.Fatalf("REFINING must keep stale TGReportDocMsgID until the new report lands, got %d", refined.TGReportDocMsgID)
	}
	methods, _ := rec.snapshot()
	if callCount(methods, "sendDocument") != 0 {
		t.Fatalf("REFINING must upload 0 documents, got calls=%v", methods)
	}
	// Simulate the refreshed audit report landing and transitioning to AWAITING_TG_DECISION.
	newReport := `{"markdown_report":"# 新报告\nNEW_REPORT_SENTINEL\n` + strings.Repeat("新内容占位行\n", 30) + `"}`
	if err := st.UpdatePRWorkflowAuditArtifacts(refined.WorkflowID, refined.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &newReport,
	}, 0); err != nil {
		t.Fatal(err)
	}
	// The new audit report landing must atomically reset the stale doc marker to 0.
	if resetWf, wErr := st.GetPRWorkflowByID(refined.WorkflowID); wErr != nil || resetWf.TGReportDocMsgID != 0 {
		t.Fatalf("new audit report must atomically reset TGReportDocMsgID to 0, got %+v err=%v", resetWf, wErr)
	}
	updated, err := st.TransitionPRWorkflowFenced(refined.WorkflowID, refined.FencingToken,
		store.PRStateAwaitingTGDecision, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	rec.reset()
	sup.SendCurrentPRCardForTest(context.Background(), updated.WorkflowID, updated.TGThreadID)
	methods, docTexts := rec.snapshotDocTexts()
	if len(methods) != 1 {
		t.Fatalf("expected exactly 1 document upload after new report, got %v", methods)
	}
	docText := docTexts[0]
	if !strings.Contains(docText, "NEW_REPORT_SENTINEL") || strings.Contains(docText, "OLD_REPORT_SENTINEL") {
		t.Fatalf("uploaded report must contain new sentinel only, got %q", docText)
	}
	after, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if after.TGReportDocMsgID != 900 {
		t.Fatalf("expected persisted new doc msg id 900, got %d", after.TGReportDocMsgID)
	}
	// A byte-identical re-audit report still atomically resets the uploaded .md marker without
	// bumping rev (the rev bump condition stays tied to a changed report/evidence).
	if err := st.UpdatePRWorkflowAuditArtifacts(after.WorkflowID, after.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &newReport,
	}, 0); err != nil {
		t.Fatal(err)
	}
	afterSame, _ := st.GetPRWorkflowByID(after.WorkflowID)
	if afterSame.TGReportDocMsgID != 0 {
		t.Fatalf("identical audit report must still atomically reset TGReportDocMsgID to 0, got %d", afterSame.TGReportDocMsgID)
	}
	if afterSame.Rev != after.Rev {
		t.Fatalf("identical audit report must not bump rev, got %d (before %d)", afterSame.Rev, after.Rev)
	}
}

// TestPRControlPlane_StoreGenerationGuardDirectly verifies the CAS guard on
// UpdatePRWorkflowTG at the store seam, including ErrNotFound for a missing workflow.
func TestPRControlPlane_StoreGenerationGuardDirectly(t *testing.T) {
	_, st, _, _ := newPRRecordedSupervisorWithConfig(t)
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-guard", PRNumber: 95, PRHeadSHA: "sha-guard",
		State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	guard := ptrInt64Test(wf.FencingToken)
	expRev := wf.Rev
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGReportDocMsgID: ptrInt64Test(111), ExpectedFencingToken: guard, ExpectedRev: &expRev,
	}, 0); err != nil {
		t.Fatal(err)
	}
	staleToken := wf.FencingToken - 1
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGReportDocMsgID: ptrInt64Test(999), ExpectedFencingToken: &staleToken,
	}, 0); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("expected ErrFencingTokenMismatch, got %v", err)
	}
	staleRev := wf.Rev + 5
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGReportDocMsgID: ptrInt64Test(999), ExpectedRev: &staleRev,
	}, 0); !errors.Is(err, store.ErrRevMismatch) {
		t.Fatalf("expected ErrRevMismatch, got %v", err)
	}
	// Both guards supplied: matching fencing token + stale rev must classify as ErrRevMismatch.
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGReportDocMsgID: ptrInt64Test(999), ExpectedFencingToken: guard, ExpectedRev: &staleRev,
	}, 0); !errors.Is(err, store.ErrRevMismatch) {
		t.Fatalf("expected ErrRevMismatch with matching token + stale rev, got %v", err)
	}
	// Both guards supplied: stale fencing token + matching rev must classify as ErrFencingTokenMismatch.
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGReportDocMsgID: ptrInt64Test(999), ExpectedFencingToken: &staleToken, ExpectedRev: &expRev,
	}, 0); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("expected ErrFencingTokenMismatch with stale token + matching rev, got %v", err)
	}
	if err := st.UpdatePRWorkflowTG("missing-workflow", store.PRWorkflowTGUpdate{
		TGReportDocMsgID: ptrInt64Test(999), ExpectedFencingToken: guard,
	}, 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing workflow, got %v", err)
	}
	got, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if got.TGReportDocMsgID != 111 {
		t.Fatalf("stale writeback must not change TGReportDocMsgID, got %d", got.TGReportDocMsgID)
	}
}

// TestPRControlPlane_StaleDocumentWritebackCannotOverwriteNewGeneration verifies the
// ExpectedFencingToken + ExpectedRev CAS guard on tg_report_doc_msg_id with a channel barrier:
// generation 1's slow sendDocument is still in flight when generation 2's new report lands
// (bumping rev and atomically resetting TGReportDocMsgID). sendCurrentPRCard is serialized per
// workflow (Oracle S-R3-1), so generation 2 queues on the card lock behind generation 1; once
// generation 1 returns, its stale guarded writeback is rejected and the new generation persists 900.
func TestPRControlPlane_StaleDocumentWritebackCannotOverwriteNewGeneration(t *testing.T) {
	sup, st, rec, _ := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-1", PRNumber: 94, PRHeadSHA: "sha-gen-94",
		TGChatID: -100, TGThreadID: 4242,
		State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	oldReport := `{"markdown_report":"# 旧世代报告\nOLD_GEN_SENTINEL\n` + strings.Repeat("旧内容\n", 50) + `"}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &oldReport,
	}, 0); err != nil {
		t.Fatal(err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	firstSendEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	rec.setOnSendDocument(func(payload map[string]any, callIndex int) (string, bool) {
		if callIndex == 1 {
			close(firstSendEntered)
			<-releaseFirst
			return `{"ok":true,"result":{"message_id":111}}`, true
		}
		return `{"ok":true,"result":{"message_id":900}}`, true
	})
	// Generation 1: slow sendDocument that blocks its HTTP response until released.
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		sup.SendCurrentPRCardForTest(ctx, wf.WorkflowID, wf.TGThreadID)
	}()
	<-firstSendEntered
	// Generation 2: new report lands (bumps rev + atomically resets TGReportDocMsgID), then
	// queues on the per-workflow card lock behind generation 1's in-flight render.
	newReport := `{"markdown_report":"# 新世代报告\nNEW_GEN_SENTINEL\n` + strings.Repeat("新内容\n", 50) + `"}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &newReport,
	}, 0); err != nil {
		t.Fatal(err)
	}
	latest, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		sup.SendCurrentPRCardForTest(ctx, latest.WorkflowID, latest.TGThreadID)
	}()
	// Release generation 1: its guarded writeback carries the stale rev and must be rejected.
	close(releaseFirst)
	<-firstDone
	<-secondDone
	final, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if final.TGReportDocMsgID != 900 {
		t.Fatalf("stale generation 1 writeback must not overwrite newer docID 900, got %d", final.TGReportDocMsgID)
	}
}

func TestPRControlPlane_ShortForumTopicNameUsesRepoAndPRNumber(t *testing.T) {
	var topicName string
	tg, sup := newCustomTopicRecorder(t, func(payload map[string]any) {
		topicName, _ = payload["name"].(string)
	})
	defer tg.Close()
	sup.OnPRDiscovered(context.Background(), watcher.DiscoveredPR{
		RepoID: "repo-1", RemoteRepo: "acme/app", PRNumber: 26,
		PRTitle:  "an extremely long English title that must never appear in the forum topic name",
		PRAuthor: "alice", PRAuthorAssoc: "MEMBER",
		BaseBranch: "main", HeadBranch: "fix", HeadSHA: "sha-topic",
	})
	if topicName != "repo-1 PR #26" || strings.Contains(topicName, "extremely long") {
		t.Fatalf("expected short topic name 'repo-1 PR #26', got %q", topicName)
	}
}

// TestPRControlPlane_EmptyRepoIDTopicNameFallback verifies the minimal PR #<N> topic name
// fallback when both RepoID and the configured repo name are empty.
func TestPRControlPlane_EmptyRepoIDTopicNameFallback(t *testing.T) {
	var topicName string
	tg, sup := newCustomTopicRecorder(t, func(payload map[string]any) {
		topicName, _ = payload["name"].(string)
	})
	defer tg.Close()
	// Exercise ensurePRForumTopic directly with RepoID="" + empty repo name
	// (the normal UpsertPRWorkflow path requires a non-empty repo_id).
	sup.EnsurePRForumTopicForTest(context.Background(), store.PRWorkflow{
		WorkflowID: "prw-empty-repo", RepoID: "", PRNumber: 26,
	})
	if topicName != "PR #26" {
		t.Fatalf("expected minimal topic name 'PR #26' directly, got %q", topicName)
	}
}

// editPayloads collects the payloads of editMessageText calls in arrival order.
func editPayloads(methods []string, payloads []map[string]any) []map[string]any {
	var out []map[string]any
	for i, m := range methods {
		if m == "editMessageText" {
			out = append(out, payloads[i])
		}
	}
	return out
}

// TestPRControlPlane_ConcurrentCardEditConvergesToLatestGeneration verifies Oracle S-R3-1:
// sendCurrentPRCard is serialized per workflow and compensates when the DB generation advances
// while an EditHTML is in flight, so Telegram never ends up stuck on a stale generation.
func TestPRControlPlane_ConcurrentCardEditConvergesToLatestGeneration(t *testing.T) {
	// Sub-case 1 (Oracle S-R3-1 6-step interleaving): thread A's REFINING/rev=n EditHTML pauses
	// at an HTTP handler barrier; thread B advances the DB to AWAITING_TG_DECISION/rev=n+1 and
	// calls sendCurrentPRCard. With per-workflow serialization B must block behind A's lock, and
	// after release the last editMessageText received must be the latest 待你拍板 card.
	t.Run("serialized_edit_and_latest_generation_wins", func(t *testing.T) {
		sup, st, rec, _ := newPRRecordedSupervisorWithConfig(t)
		ctx := context.Background()
		wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
			RepoID: "repo-1", PRNumber: 99, PRHeadSHA: "sha-conc-99",
			TGChatID: -100, TGThreadID: 4242,
			State: store.PRStateAwaitingTGDecision,
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		decisionMsgID := int64(101)
		if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
			TGDecisionMsgID: &decisionMsgID,
		}, 0); err != nil {
			t.Fatal(err)
		}
		// Thread A's generation: REFINING/rev=n with an existing decision message.
		refining, err := st.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken, store.PRStateRefining, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		editEntered := make(chan struct{})
		releaseEdit := make(chan struct{})
		var enterOnce sync.Once
		rec.setOnEditMessage(func(payload map[string]any, callIndex int) {
			if callIndex == 1 {
				enterOnce.Do(func() { close(editEntered) })
				<-releaseEdit
			}
		})
		threadA := make(chan struct{})
		go func() {
			defer close(threadA)
			sup.SendCurrentPRCardForTest(ctx, refining.WorkflowID, refining.TGThreadID)
		}()
		<-editEntered
		// Thread B: advance DB to AWAITING_TG_DECISION/rev=n+1, then call sendCurrentPRCard.
		latest, err := st.TransitionPRWorkflowFenced(refining.WorkflowID, refining.FencingToken, store.PRStateAwaitingTGDecision, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		threadB := make(chan struct{})
		go func() {
			defer close(threadB)
			sup.SendCurrentPRCardForTest(ctx, latest.WorkflowID, latest.TGThreadID)
		}()
		bFinishedEarly := false
		select {
		case <-threadB:
			bFinishedEarly = true
		case <-time.After(200 * time.Millisecond):
		}
		close(releaseEdit)
		<-threadA
		<-threadB
		if bFinishedEarly {
			t.Fatal("thread B must block on the per-workflow card lock while thread A's EditHTML is in flight")
		}
		methods, payloads := rec.snapshot()
		edits := editPayloads(methods, payloads)
		if len(edits) < 2 {
			t.Fatalf("expected at least 2 editMessageText calls, got %d (%v)", len(edits), methods)
		}
		if firstText, _ := edits[0]["text"].(string); !strings.Contains(firstText, "正在按意见复审") {
			t.Fatalf("thread A must first render the stale REFINING card, got %q", firstText)
		}
		lastEdit := edits[len(edits)-1]
		lastText, _ := lastEdit["text"].(string)
		if !strings.Contains(lastText, "待你拍板") || strings.Contains(lastText, "正在按意见复审") {
			t.Fatalf("last editMessageText must converge to the latest 待你拍板 card, got %q", lastText)
		}
		markup, _ := lastEdit["reply_markup"].(map[string]any)
		acts := callbackActions(markup)
		if len(acts) == 0 || acts[0] != "pa" {
			t.Fatalf("latest card must carry decision buttons with pa first, got %v", acts)
		}
	})

	// Sub-case 2 (bounded drift compensation): the DB advances while thread A's EditHTML is in
	// flight and nobody else calls sendCurrentPRCard. Thread A alone must re-edit once to the
	// latest generation so the visible card never stays on the stale REFINING card.
	t.Run("in_flight_edit_drift_compensation_without_second_send", func(t *testing.T) {
		sup, st, rec, _ := newPRRecordedSupervisorWithConfig(t)
		ctx := context.Background()
		wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
			RepoID: "repo-1", PRNumber: 100, PRHeadSHA: "sha-drift-100",
			TGChatID: -100, TGThreadID: 4242,
			State: store.PRStateAwaitingTGDecision,
		}, 0)
		if err != nil {
			t.Fatal(err)
		}
		decisionMsgID := int64(101)
		if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
			TGDecisionMsgID: &decisionMsgID,
		}, 0); err != nil {
			t.Fatal(err)
		}
		refining, err := st.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken, store.PRStateRefining, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		editEntered := make(chan struct{})
		releaseEdit := make(chan struct{})
		var enterOnce sync.Once
		rec.setOnEditMessage(func(payload map[string]any, callIndex int) {
			if callIndex == 1 {
				enterOnce.Do(func() { close(editEntered) })
				<-releaseEdit
			}
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			sup.SendCurrentPRCardForTest(ctx, refining.WorkflowID, refining.TGThreadID)
		}()
		<-editEntered
		if _, err := st.TransitionPRWorkflowFenced(refining.WorkflowID, refining.FencingToken, store.PRStateAwaitingTGDecision, "", 0); err != nil {
			t.Fatal(err)
		}
		close(releaseEdit)
		<-done
		methods, payloads := rec.snapshot()
		edits := editPayloads(methods, payloads)
		if len(edits) != 2 {
			t.Fatalf("expected exactly 2 editMessageText calls (stale + 1 bounded refresh), got %d (%v)", len(edits), methods)
		}
		lastEdit := edits[len(edits)-1]
		lastText, _ := lastEdit["text"].(string)
		if !strings.Contains(lastText, "待你拍板") || strings.Contains(lastText, "正在按意见复审") {
			t.Fatalf("bounded refresh must converge to the latest 待你拍板 card, got %q", lastText)
		}
		markup, _ := lastEdit["reply_markup"].(map[string]any)
		acts := callbackActions(markup)
		if len(acts) == 0 || acts[0] != "pa" {
			t.Fatalf("refreshed card must carry decision buttons with pa first, got %v", acts)
		}
	})
}

func TestPRControlPlane_StaleDecisionMsgWritebackCannotOverwriteNewGeneration(t *testing.T) {
	_, st, _, _ := newPRRecordedSupervisorWithConfig(t)
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: "repo-decision", PRNumber: 96, PRHeadSHA: "sha-decision-96",
		TGChatID: -100, TGThreadID: 4242, State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	oldMsgID := int64(55)
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGDecisionMsgID: &oldMsgID,
	}, 0); err != nil {
		t.Fatal(err)
	}
	staleGen, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	// New generation lands: bumps rev and invalidates the stale card's buttons.
	newGen, err := st.TransitionPRWorkflowFenced(wf.WorkflowID, staleGen.FencingToken,
		store.PRStateRefining, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	newGen, err = st.TransitionPRWorkflowFenced(wf.WorkflowID, newGen.FencingToken,
		store.PRStateAwaitingTGDecision, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Generation 2 persists its own decision message ID 55 under the new rev.
	newDecisionID := int64(55)
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGDecisionMsgID:      &newDecisionID,
		ExpectedFencingToken: &newGen.FencingToken,
		ExpectedRev:          &newGen.Rev,
	}, 0); err != nil {
		t.Fatal(err)
	}
	// Generation 1's slow sendMessage returns msg 777; its guarded writeback carries the
	// stale rev/fencing token and must NOT overwrite generation 2's persisted msg ID 55.
	staleMsgID := int64(777)
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGDecisionMsgID:      &staleMsgID,
		ExpectedFencingToken: &staleGen.FencingToken,
		ExpectedRev:          &staleGen.Rev,
	}, 0); !errors.Is(err, store.ErrRevMismatch) {
		t.Fatalf("stale decision writeback must fail with ErrRevMismatch, got %v", err)
	}
	final, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if final.TGDecisionMsgID != 55 {
		t.Fatalf("stale generation decision msg writeback must not overwrite newer ID 55, got %d", final.TGDecisionMsgID)
	}
}

func newCustomTopicRecorder(t *testing.T, onCreate func(map[string]any)) (*httptest.Server, *daemon.Supervisor) {
	t.Helper()
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/botTEST/")
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if method == "createForumTopic" && onCreate != nil {
			onCreate(payload)
		}
		if method == "createForumTopic" {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_thread_id":4242}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":101}}`))
	}))
	sup, _, _ := newPRTestSupervisor(t, tg.URL)
	return tg, sup
}

func TestPRControlPlane_VisualArtifactsSentOnceAndCardSummary(t *testing.T) {
	sup, st, rec, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-visual1111111111", RepoID: "repo-1", PRNumber: 93, PRHeadSHA: "sha-vis-93",
		TGChatID: -100, TGThreadID: 4242, State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	dir := cfg.PRVisualsGenDirFor(wf.WorkflowID, wf.FencingToken)
	if dir == "" {
		t.Fatal("visuals dir must be valid for workflow id")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	pngData := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4,
		0x89, 0x00, 0x00, 0x00, 0x0A, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E, 0x44, 0xAE,
		0x42, 0x60, 0x82,
	}
	gifData := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	if err := os.WriteFile(filepath.Join(dir, "storyboard-before-after-01.png"), pngData, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "storyboard-interaction-01.gif"), gifData, 0o644); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(t.TempDir(), "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("KEEP"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sentinel, filepath.Join(dir, "evil-01.png")); err != nil {
		t.Fatal(err)
	}
	report := `{"markdown_report":"# 可视化测试报告\n` + strings.Repeat("审计正文内容\\n", 40) + `","visual_artifacts":[` +
		`{"kind":"photo","filename":"storyboard-before-after-01.png","caption":"交互示意图（非实机像素）","source":"storyboard"},` +
		`{"kind":"animation","filename":"storyboard-interaction-01.gif","caption":"交互演示动图","source":"storyboard"}]}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &report,
	}, 0); err != nil {
		t.Fatal(err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)
	decisionMsgID := int64(101)
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{TGDecisionMsgID: &decisionMsgID}, 0); err != nil {
		t.Fatal(err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)

	rec.reset()
	sup.SendCurrentPRCardForTest(ctx, wf.WorkflowID, wf.TGThreadID)
	methods, payloads, bodies := rec.snapshotWithBodies()
	if callCount(methods, "sendPhoto") != 1 || callCount(methods, "sendAnimation") != 1 || callCount(methods, "sendDocument") != 1 {
		t.Fatalf("expected exactly 1 sendPhoto + 1 sendAnimation + 1 sendDocument, got calls=%v", methods)
	}
	var cardText string
	for i, m := range methods {
		if m == "editMessageText" {
			if txt, ok := payloads[i]["text"].(string); ok {
				cardText = txt
			}
		}
		if m == "sendPhoto" {
			if !strings.Contains(bodies[i], `name="photo"`) || !strings.Contains(bodies[i], `filename="storyboard-before-after-01.png"`) {
				t.Fatalf("sendPhoto multipart field/filename mismatch: %s", bodies[i])
			}
			if !strings.Contains(bodies[i], `name="disable_notification"`) || !strings.Contains(bodies[i], "true") {
				t.Fatalf("sendPhoto must be silent: %s", bodies[i])
			}
		}
		if m == "sendAnimation" {
			if !strings.Contains(bodies[i], `name="animation"`) || !strings.Contains(bodies[i], `filename="storyboard-interaction-01.gif"`) {
				t.Fatalf("sendAnimation multipart field/filename mismatch: %s", bodies[i])
			}
		}
	}
	if !strings.Contains(cardText, "可视化预览：") || !strings.Contains(cardText, "已附 2 份交互示意图与演示动图，详见下方") {
		t.Fatalf("decision card missing Chinese visual summary: %q", cardText)
	}
	if data, _ := os.ReadFile(sentinel); string(data) != "KEEP" {
		t.Fatalf("symlink artifact target must never be read/sent: %q", string(data))
	}
	after, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if after.TGReportDocMsgID != 900 {
		t.Fatalf("expected persisted TGReportDocMsgID=900, got %d", after.TGReportDocMsgID)
	}

	// Second render for the same generation must not resend photos/animations or the .md report.
	rec.reset()
	sup.SendCurrentPRCardForTest(ctx, wf.WorkflowID, wf.TGThreadID)
	methods2, _ := rec.snapshot()
	if callCount(methods2, "sendPhoto") != 0 || callCount(methods2, "sendAnimation") != 0 || callCount(methods2, "sendDocument") != 0 {
		t.Fatalf("visuals/report must be pushed at most once per generation, got calls=%v", methods2)
	}

	// Traversal filenames, symlinked artifacts, and non-existent files must be skipped while
	// still uploading the .md report for a different workflow generation.
	wf2, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-visual2222222222", RepoID: "repo-1", PRNumber: 94, PRHeadSHA: "sha-vis-94",
		TGChatID: -100, TGThreadID: 4242, State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	dir2 := cfg.PRVisualsGenDirFor(wf2.WorkflowID, wf2.FencingToken)
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sentinel, filepath.Join(dir2, "evil-01.png")); err != nil {
		t.Fatal(err)
	}
	badReport := `{"markdown_report":"# 可视化异常校验\n` + strings.Repeat("正文内容\\n", 40) + `","visual_artifacts":[` +
		`{"kind":"photo","filename":"../escape.png","source":"storyboard"},` +
		`{"kind":"photo","filename":"evil-01.png","source":"storyboard"},` +
		`{"kind":"photo","filename":"missing-01.png","source":"storyboard"}]}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf2.WorkflowID, wf2.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &badReport,
	}, 0); err != nil {
		t.Fatal(err)
	}
	wf2, _ = st.GetPRWorkflowByID(wf2.WorkflowID)
	dec2 := int64(102)
	if err := st.UpdatePRWorkflowTG(wf2.WorkflowID, store.PRWorkflowTGUpdate{TGDecisionMsgID: &dec2}, 0); err != nil {
		t.Fatal(err)
	}
	rec.reset()
	sup.SendCurrentPRCardForTest(ctx, wf2.WorkflowID, wf2.TGThreadID)
	methods3, _ := rec.snapshot()
	if callCount(methods3, "sendPhoto") != 0 || callCount(methods3, "sendAnimation") != 0 {
		t.Fatalf("invalid/symlink/missing visual artifacts must be skipped, got calls=%v", methods3)
	}
	if callCount(methods3, "sendDocument") != 1 {
		t.Fatalf("invalid visuals must not block .md report upload, got calls=%v", methods3)
	}
	if data, _ := os.ReadFile(sentinel); string(data) != "KEEP" {
		t.Fatalf("symlink artifact target must never be read/sent: %q", string(data))
	}
}

func TestPRControlPlane_MP4AnimationArtifactDeliveryMIMEAndIdempotency(t *testing.T) {
	sup, st, rec, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-vismp41111111111", RepoID: "repo-1", PRNumber: 193, PRHeadSHA: "sha-mp4-193",
		TGChatID: -100, TGThreadID: 4242, State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	dir := cfg.PRVisualsGenDirFor(wf.WorkflowID, wf.FencingToken)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// 5.5 MiB valid ISO BMFF ftyp .mp4 (> 5 MiB MaxPhotoBytes, <= 8 MiB MaxGIFBytes; 32-byte ftyp box = 0x20).
	mp4Data := append([]byte("\x00\x00\x00\x20ftypisom\x00\x00\x02\x00isomiso2avc1mp41"), bytes.Repeat([]byte{0x00}, 5500*1024)...)
	mp4Sum := sha256.Sum256(mp4Data)
	mp4SHA := hex.EncodeToString(mp4Sum[:])
	if err := os.WriteFile(filepath.Join(dir, "storyboard-interaction-01.mp4"), mp4Data, 0o644); err != nil {
		t.Fatal(err)
	}
	// Invalid MP4 header (boxSize=4 < 8) must be rejected by visualMediaMagicOK -> visual.IsValidMP4Header.
	badMP4 := []byte("\x00\x00\x00\x04ftypisom0000")
	if err := os.WriteFile(filepath.Join(dir, "preview-01.mp4"), badMP4, 0o644); err != nil {
		t.Fatal(err)
	}
	report := fmt.Sprintf(`{"markdown_report":%s,"visual_artifacts":[`+
		`{"kind":"animation","filename":"storyboard-interaction-01.mp4","caption":"交互演示动图","source":"storyboard","sha256":%q,"bytes":%d},`+
		`{"kind":"animation","filename":"preview-01.mp4","caption":"损坏动图","source":"preview_cmd","bytes":%d}]}`,
		mustJSONString("# MP4 报告\n"+strings.Repeat("审计正文\n", 50)), mp4SHA, len(mp4Data), len(badMP4))
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &report,
	}, 0); err != nil {
		t.Fatal(err)
	}
	decID := int64(101)
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{TGDecisionMsgID: &decID}, 0); err != nil {
		t.Fatal(err)
	}

	// Simulate first sendDocument failing so TGReportDocMsgID remains 0 across the retry boundary.
	rec.setOnSendDocument(func(_ map[string]any, callIndex int) (string, bool) {
		if callIndex == 1 {
			return "not-json-500-simulated", true
		}
		return `{"ok":true,"result":{"message_id":960}}`, true
	})

	rec.reset()
	sup.SendCurrentPRCardForTest(ctx, wf.WorkflowID, wf.TGThreadID)
	methods1, payloads1, bodies1 := rec.snapshotWithBodies()
	if got := callCount(methods1, "sendAnimation"); got != 1 {
		t.Fatalf("expected valid 5.5 MiB .mp4 sent once and bad boxSize .mp4 skipped, sendAnimation=%d calls=%v", got, methods1)
	}
	var cardText string
	for i, m := range methods1 {
		if m == "editMessageText" {
			if txt, ok := payloads1[i]["text"].(string); ok {
				cardText = txt
			}
		}
		if m == "sendAnimation" {
			if !strings.Contains(bodies1[i], `name="animation"`) ||
				!strings.Contains(bodies1[i], `filename="storyboard-interaction-01.mp4"`) ||
				!strings.Contains(bodies1[i], "Content-Type: video/mp4") {
				t.Fatalf("sendAnimation MP4 multipart headers mismatch: %s", bodies1[i][:min(len(bodies1[i]), 500)])
			}
		}
	}
	if !strings.Contains(cardText, "已附 1 份交互示意图与演示动图，详见下方") {
		t.Fatalf("decision card missing MP4 storyboard animation summary: %q", cardText)
	}
	markerPath := filepath.Join(dir, ".sent-"+mp4SHA)
	if info, mErr := os.Lstat(markerPath); mErr != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected .sent-<sha256> idempotency marker at %s: info=%+v err=%v", markerPath, info, mErr)
	}

	// Retry sendCurrentPRCard: .sent-<sha256> marker must skip re-uploading the .mp4 while sendDocument succeeds.
	sup.SendCurrentPRCardForTest(ctx, wf.WorkflowID, wf.TGThreadID)
	methods2, _, bodies2 := rec.snapshotWithBodies()
	if got := callCount(methods2, "sendAnimation"); got != 1 {
		t.Fatalf("retry must NOT resend already-sent .mp4 animation, total sendAnimation=%d calls=%v", got, methods2)
	}
	for i, m := range methods2 {
		if m == "sendDocument" && !strings.Contains(bodies2[i], "Content-Type: text/markdown; charset=utf-8") {
			t.Fatalf("sendDocument .md upload missing explicit text/markdown Content-Type: %s", bodies2[i][:min(len(bodies2[i]), 500)])
		}
	}
	after, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if after.TGReportDocMsgID != 960 {
		t.Fatalf("expected retry to persist TGReportDocMsgID=960, got %d", after.TGReportDocMsgID)
	}
}

func TestPRControlPlane_ConcurrentPBSemverBumpDoesNotResendReportOrVisuals(t *testing.T) {
	sup, st, rec, _ := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-pbconc1111111111", RepoID: "repo-1", PRNumber: 109, PRHeadSHA: "sha-pb-109",
		TGChatID: -100, TGThreadID: 4242, State: store.PRStateAwaitingTGDecision,
		ProposedSemver: "patch",
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	report := `{"markdown_report":"# 并发版本切换测试报告\n` + strings.Repeat("审计内容行\\n", 40) + `","go_evidence_summary":"PASS"}`
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &report,
	}, 0); err != nil {
		t.Fatal(err)
	}
	decMsg := int64(101)
	if err := st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{TGDecisionMsgID: &decMsg}, 0); err != nil {
		t.Fatal(err)
	}
	wf, _ = st.GetPRWorkflowByID(wf.WorkflowID)

	docEntered := make(chan struct{})
	releaseDoc := make(chan struct{})
	var once sync.Once
	rec.setOnSendDocument(func(_ map[string]any, callIndex int) (string, bool) {
		if callIndex == 1 {
			once.Do(func() { close(docEntered) })
			<-releaseDoc
			return `{"ok":true,"result":{"message_id":901}}`, true
		}
		return `{"ok":true,"result":{"message_id":902}}`, true
	})

	cardDone := make(chan struct{})
	go func() {
		defer close(cardDone)
		sup.SendCurrentPRCardForTest(ctx, wf.WorkflowID, wf.TGThreadID)
	}()
	<-docEntered

	// Operator taps pb while sendDocument is in flight: rev bumps (1 -> 2), proposed_semver -> minor,
	// while fencing_token and audit_report_json remain identical.
	pbDone := make(chan error, 1)
	go func() {
		_, err := sup.PRDecisionFromTelegram(ctx, "pb", wf.WorkflowID, wf.Rev, "telegram:7")
		pbDone <- err
	}()
	// Let pb commit its DB CAS update before releasing sendDocument (PRDecisionFromTelegram applies
	// ApplyPRDecisionCASWithGuard BEFORE waiting on sendCurrentPRCard's per-workflow card lock).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cur, gErr := st.GetPRWorkflowByID(wf.WorkflowID); gErr == nil && cur.ProposedSemver == "minor" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(releaseDoc)
	<-cardDone
	if err := <-pbDone; err != nil {
		t.Fatalf("concurrent pb failed: %v", err)
	}

	methods, payloads := rec.snapshot()
	if got := callCount(methods, "sendDocument"); got != 1 {
		t.Fatalf("concurrent pb semver bump must NOT re-upload .md report a second time, sendDocument count=%d calls=%v", got, methods)
	}
	after, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if after.TGReportDocMsgID != 901 || after.ProposedSemver != "minor" {
		t.Fatalf("expected TGReportDocMsgID=901 and ProposedSemver=minor, got %+v", after)
	}
	edits := editPayloads(methods, payloads)
	if len(edits) == 0 {
		t.Fatalf("expected edited decision card, calls=%v", methods)
	}
	lastText, _ := edits[len(edits)-1]["text"].(string)
	if !strings.Contains(lastText, "小版本") {
		t.Fatalf("final card must converge to bumped 小版本 semver, got %q", lastText)
	}
}

func makeLargeValidPNG(t *testing.T, minBytes int) []byte {
	t.Helper()
	// Build a valid PNG and pad with an ancillary tEXt chunk before IEND so it stays a 100%
	// valid PNG > 4 MiB without spending seconds compressing millions of random pixels under -race.
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var base bytes.Buffer
	if err := png.Encode(&base, img); err != nil {
		t.Fatal(err)
	}
	raw := base.Bytes()
	if len(raw) >= minBytes {
		return raw
	}
	// Insert padding bytes before the final 12-byte IEND chunk; PNG magic header remains intact.
	padLen := minBytes - len(raw) + 64
	var out bytes.Buffer
	out.Write(raw[:len(raw)-12])
	out.Write(bytes.Repeat([]byte{'A'}, padLen))
	out.Write(raw[len(raw)-12:])
	return out.Bytes()
}

func TestPRControlPlane_Visual45MBPhotoSHA256GuardIdempotentRetryAndTerminalGC(t *testing.T) {
	sup, st, rec, cfg := newPRRecordedSupervisorWithConfig(t)
	ctx := context.Background()

	// 1. Static-only storyboard summary ("交互示意图" without "与演示动图"), 4.5 MiB author PNG
	// allowed under 5 MiB MaxPhotoBytes, SHA-256 tampered file rejected, and sendDocument first
	// HTTP 500 retry skips already-sent photos via .sent-<sha256> marker!
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-vis45mb111111111", RepoID: "repo-1", PRNumber: 110, PRHeadSHA: "sha-110",
		TGChatID: -100, TGThreadID: 4242, State: store.PRStateAwaitingTGDecision,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	genDir := cfg.PRVisualsGenDirFor(wf.WorkflowID, wf.FencingToken)
	if err := os.MkdirAll(genDir, 0o700); err != nil {
		t.Fatal(err)
	}
	photo45MB := makeLargeValidPNG(t, 4500*1024)
	sum45 := sha256.Sum256(photo45MB)
	sha45 := hex.EncodeToString(sum45[:])
	if err := os.WriteFile(filepath.Join(genDir, "author-01.png"), photo45MB, 0o644); err != nil {
		t.Fatal(err)
	}
	// Tampered storyboard file: disk bytes do not match recorded SHA-256.
	smallPNG := makeLargeValidPNG(t, 128)
	if err := os.WriteFile(filepath.Join(genDir, "storyboard-before-after-01.png"), smallPNG, 0o644); err != nil {
		t.Fatal(err)
	}
	wrongSHA := strings.Repeat("f", 64)
	report := fmt.Sprintf(`{"markdown_report":%s,"visual_artifacts":[`+
		`{"kind":"photo","filename":"author-01.png","caption":"作者大图","source":"author","sha256":%q,"bytes":%d},`+
		`{"kind":"photo","filename":"storyboard-before-after-01.png","caption":"篡改图","source":"storyboard","sha256":%q,"bytes":%d}]}`,
		mustJSONString("# 报告\n"+strings.Repeat("正文\n", 60)), sha45, len(photo45MB), wrongSHA, len(smallPNG))
	if err := st.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
		AuditReportJSON: &report,
	}, 0); err != nil {
		t.Fatal(err)
	}
	decID := int64(101)
	_ = st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{TGDecisionMsgID: &decID}, 0)

	// Make first sendDocument fail with invalid JSON / 500-equivalent error so TGReportDocMsgID stays 0.
	rec.setOnSendDocument(func(_ map[string]any, callIndex int) (string, bool) {
		if callIndex == 1 {
			return "not-json-500-simulated", true
		}
		return `{"ok":true,"result":{"message_id":950}}`, true
	})

	sup.SendCurrentPRCardForTest(ctx, wf.WorkflowID, wf.TGThreadID)
	methods1, payloads1 := rec.snapshot()
	if got := callCount(methods1, "sendPhoto"); got != 1 {
		t.Fatalf("expected 4.5 MiB photo sent once and tampered photo skipped, sendPhoto=%d calls=%v", got, methods1)
	}
	edits1 := editPayloads(methods1, payloads1)
	if len(edits1) == 0 {
		t.Fatalf("expected card edit, calls=%v", methods1)
	}
	cardHTML, _ := edits1[len(edits1)-1]["text"].(string)
	if !strings.Contains(cardHTML, "已附 1 份交互示意图") || strings.Contains(cardHTML, "与演示动图") {
		t.Fatalf("static-only storyboard must not claim animation GIF in summary: %q", cardHTML)
	}
	midWF, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if midWF.TGReportDocMsgID != 0 {
		t.Fatalf("failed first sendDocument must leave TGReportDocMsgID=0, got %d", midWF.TGReportDocMsgID)
	}

	// Retry sendCurrentPRCard: .sent-<sha256> marker must skip re-uploading the 4.5 MiB photo!
	sup.SendCurrentPRCardForTest(ctx, wf.WorkflowID, wf.TGThreadID)
	methods2, _ := rec.snapshot()
	if got := callCount(methods2, "sendPhoto"); got != 1 {
		t.Fatalf("retry after sendDocument failure must NOT resend already-sent photo, total sendPhoto=%d calls=%v", got, methods2)
	}
	afterWF, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if afterWF.TGReportDocMsgID != 950 {
		t.Fatalf("expected retry to persist TGReportDocMsgID=950, got %d", afterWF.TGReportDocMsgID)
	}

	// 2. Direct Store seam check for SetPRWorkflowReportDocMsgIDIfCurrent.
	if err := st.SetPRWorkflowReportDocMsgIDIfCurrent(wf.WorkflowID, afterWF.FencingToken, afterWF.AuditReportJSON, 951, 0); !errors.Is(err, store.ErrPRWorkflowCASConflict) {
		t.Fatalf("non-zero tg_report_doc_msg_id must reject second writeback with ErrPRWorkflowCASConflict, got %v", err)
	}
	if err := st.SetPRWorkflowReportDocMsgIDIfCurrent(wf.WorkflowID, afterWF.FencingToken+9, afterWF.AuditReportJSON, 951, 0); !errors.Is(err, store.ErrFencingTokenMismatch) {
		t.Fatalf("stale fencing token must return ErrFencingTokenMismatch, got %v", err)
	}

	// 3. Terminal & expired-DEPLOYED visual directories are reclaimed by SweepPRTopicClose and
	// RunMaintenance, while AWAITING_TG_DECISION, BLOCKED_PROTECTED_PATH, AUDITING, and active
	// DEPLOYED directories remain intact.
	nowMs := time.Now().UnixMilli()
	type gcCase struct {
		id         string
		pr         int
		state      string
		dueMs      int64
		wantRemove bool
	}
	cases := []gcCase{
		{"prw-gcrejected111111", 201, store.PRStateRejected, 0, true},
		{"prw-gcclosed11111111", 202, store.PRStateClosedUpstream, 0, true},
		{"prw-gccompleted11111", 203, store.PRStateCompleted, 0, true},
		{"prw-gcfailed11111111", 204, store.PRStateFailed, 0, true},
		{"prw-gcdepexpired1111", 205, store.PRStateDeployed, nowMs - 1000, true},
		{"prw-gcdepactive11111", 206, store.PRStateDeployed, nowMs + 3600_000, false},
		{"prw-gcawaiting111111", 207, store.PRStateAwaitingTGDecision, 0, false},
		{"prw-gcblockedprot111", 208, store.PRStateBlockedProtected, 0, false},
		{"prw-gcauditing111111", 209, store.PRStateAuditing, 0, false},
	}
	for _, tc := range cases {
		created, _, uErr := st.UpsertPRWorkflow(store.PRWorkflow{
			WorkflowID: tc.id, RepoID: "repo-1", PRNumber: tc.pr, PRHeadSHA: "sha-gc",
			TGChatID: -100, TGThreadID: 4242, State: tc.state,
		}, nowMs)
		if uErr != nil {
			t.Fatal(uErr)
		}
		if tc.dueMs != 0 {
			due := tc.dueMs
			if err := st.UpdatePRWorkflowTG(created.WorkflowID, store.PRWorkflowTGUpdate{TopicCloseDueMs: &due}, nowMs); err != nil {
				t.Fatal(err)
			}
		}
		d := cfg.PRVisualsGenDirFor(created.WorkflowID, created.FencingToken)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "a.png"), smallPNG, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	orphanDir := cfg.PRVisualsDirFor("prw-gcorphan99999999")
	if err := os.MkdirAll(filepath.Join(orphanDir, "f1"), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := sup.RunMaintenance(ctx); err != nil {
		t.Fatalf("RunMaintenance failed: %v", err)
	}
	sup.SweepPRTopicClose(ctx)

	if _, err := os.Lstat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("orphan visual dir %s must be reclaimed (err=%v)", orphanDir, err)
	}
	for _, tc := range cases {
		wfDir := cfg.PRVisualsDirFor(tc.id)
		_, statErr := os.Lstat(wfDir)
		if tc.wantRemove && !os.IsNotExist(statErr) {
			t.Fatalf("state %s (%s) visual dir must be reclaimed, statErr=%v", tc.state, tc.id, statErr)
		}
		if !tc.wantRemove && statErr != nil {
			t.Fatalf("state %s (%s) visual dir must NOT be deleted, statErr=%v", tc.state, tc.id, statErr)
		}
	}
}
