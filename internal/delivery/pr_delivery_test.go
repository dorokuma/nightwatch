package delivery_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/store"
)

func collectCallbacks(markup map[string]any) []string {
	if markup == nil {
		return nil
	}
	kb, _ := markup["inline_keyboard"].([][]delivery.TelegramInlineButton)
	var acts []string
	for _, row := range kb {
		for _, btn := range row {
			act, _, _, err := delivery.ParseCompactCallback(btn.CallbackData)
			if err == nil {
				acts = append(acts, act)
			}
		}
	}
	return acts
}

func hasAction(acts []string, want string) bool {
	for _, a := range acts {
		if a == want {
			return true
		}
	}
	return false
}

func TestFormatPRDecisionCardHTML_HardButtonGatesAndEscaping(t *testing.T) {
	base := delivery.PRCardInput{
		WorkflowID:        "prw_1234567890abcdef",
		Rev:               3,
		RepoName:          "alpha",
		PRNumber:          42,
		PRTitle:           "<script>alert('xss')</script> & unsafe",
		PRAuthor:          "<img src=x>",
		HeadSHA:           "deadbeefcafebabe",
		GateTier:          "A",
		State:             store.PRStateAwaitingTGDecision,
		ProposedSemver:    "1.2.3",
		CostUSDMicros:     250_000,
		GoEvidenceSummary: "make check PASS",
	}
	// Clean: pa/pm/pb/pr/px
	text, markup := delivery.FormatPRDecisionCardHTML(base)
	if !strings.Contains(text, "待你拍板") || !strings.Contains(text, "自动化体检：") {
		t.Fatalf("expected Chinese badge/gate labels, got: %s", text)
	}
	if !strings.Contains(text, "提交者") || !strings.Contains(text, "拟发版本 <code>1.2.3</code>") ||
		!strings.Contains(text, "风险档位 <code>低风险</code>") {
		t.Fatalf("expected Chinese contributor, tier and semver labels, got: %s", text)
	}
	for _, forbidden := range []string{"(patch)", "(minor)", "(major)", "非修 Bug", ".md"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("decision card must not contain %q, got: %s", forbidden, text)
		}
	}
	if !strings.Contains(text, "本次费用") {
		t.Fatalf("nonzero cost must be rendered, got: %s", text)
	}
	if strings.Contains(text, "$0.0000") {
		t.Fatalf("zero cost must not render $0.0000, got: %s", text)
	}
	if strings.Contains(text, "<script>") || strings.Contains(text, "<img src=x>") {
		t.Fatalf("untrusted PR text was not HTML-escaped: %s", text)
	}
	acts := collectCallbacks(markup)
	for _, want := range []string{"pa", "pm", "pb", "pr", "px"} {
		if !hasAction(acts, want) {
			t.Fatalf("clean card missing %s: %v", want, acts)
		}
	}
	// DISCOVERED / AWAITING_TG_ANSWER get explicit badges instead of the default "正在自动审计".
	for _, tc := range []struct{ state, badge string }{
		{store.PRStateDiscovered, "🔎 <b>已发现新合并请求</b>"},
		{store.PRStateAwaitingTGAnswer, "💬 <b>等待你回复确认</b>"},
	} {
		st := base
		st.State = tc.state
		text, _ := delivery.FormatPRDecisionCardHTML(st)
		if !strings.Contains(text, tc.badge) || strings.Contains(text, "正在自动审计") {
			t.Fatalf("state %s must show badge %q, got: %s", tc.state, tc.badge, text)
		}
	}
	// BLOCKED_PROTECTED_PATH: plain-Chinese explanation and no misleading 拟发版本.
	blocked := base
	blocked.State = store.PRStateBlockedProtected
	blocked.ProposedSemver = ""
	blocked.ExecutiveSummary = "本次改动触碰了受保护的关键配置或控制文件，系统已自动拦截，禁止合入；请先移除这类改动再重新提交。"
	blocked.ProtectedPathsHit = []string{"Makefile"}
	text, markup = delivery.FormatPRDecisionCardHTML(blocked)
	if strings.Contains(text, "拟发版本") || !strings.Contains(text, "系统已自动拦截") || !strings.Contains(text, "Makefile") {
		t.Fatalf("BLOCKED_PROTECTED_PATH must hide 拟发版本 and show plain-Chinese block, got: %s", text)
	}
	acts = collectCallbacks(markup)
	if len(acts) != 1 || acts[0] != "px" {
		t.Fatalf("BLOCKED_PROTECTED_PATH must render ONLY px, got %v", acts)
	}
	// Empty semver falls back to 补丁版 (consistent with the confirm dialog).
	cleanEmptySemver := base
	cleanEmptySemver.ProposedSemver = ""
	text, _ = delivery.FormatPRDecisionCardHTML(cleanEmptySemver)
	if !strings.Contains(text, "拟发版本 <code>补丁版</code>") || strings.Contains(text, "默认补丁版") {
		t.Fatalf("empty semver must render 补丁版, got: %s", text)
	}
	// Terminal / blocked states must never show 拟发版本.
	for _, state := range []string{
		store.PRStateBlockedProtected, store.PRStateBlocked, store.PRStateDeployed,
		store.PRStateRejected, store.PRStateClosedUpstream,
		store.PRStateDiscovered, store.PRStateAwaitingTGAnswer,
	} {
		st := base
		st.State = state
		text, _ := delivery.FormatPRDecisionCardHTML(st)
		if strings.Contains(text, "拟发版本") {
			t.Fatalf("state %s must not render 拟发版本, got: %s", state, text)
		}
	}
	// MustFix: no pa/pw/pm/pb, only pr + px.
	mustFix := base
	mustFix.MustFix = []string{"critical panic in auth"}
	_, markup = delivery.FormatPRDecisionCardHTML(mustFix)
	acts = collectCallbacks(markup)
	if len(acts) != 2 || !hasAction(acts, "pr") || !hasAction(acts, "px") {
		t.Fatalf("MustFix card must render ONLY pr/px, got %v", acts)
	}
	// Waiver lists: NEVER pa; pw/pm/pb/pr/px and NB1/SF1/C1 printed.
	waiver := base
	waiver.NonBugfix = []string{"refactor helper"}
	waiver.ShouldFix = []string{"add doc"}
	waiver.ConsiderInbox = []string{"rename var"}
	text, markup = delivery.FormatPRDecisionCardHTML(waiver)
	acts = collectCallbacks(markup)
	if hasAction(acts, "pa") {
		t.Fatalf("waiver card MUST NOT render pa: %v", acts)
	}
	for _, want := range []string{"⚠️ 非修故障改动", "🛠 建议优化", "📥 后续备忘"} {
		if !strings.Contains(text, want) {
			t.Fatalf("waiver checklist missing %s in body", want)
		}
	}
	for _, want := range []string{"pw", "pm", "pb", "pr", "px"} {
		if !hasAction(acts, want) {
			t.Fatalf("waiver card missing %s: %v", want, acts)
		}
	}
	if strings.Contains(text, "NB1 NB1:") || strings.Contains(text, "<code>NB1</code> NB1:") {
		t.Fatalf("duplicated NB1 numbering in card: %s", text)
	}
	// Oversized untrusted text truncated below 4096 runes.
	long := base
	long.PRTitle = strings.Repeat("很", 6000)
	text, _ = delivery.FormatPRDecisionCardHTML(long)
	if len([]rune(text)) > 4096 {
		t.Fatalf("oversized card not safely truncated: %d runes", len([]rune(text)))
	}
	// Terminal / queued-execution states must render ZERO clickable buttons.
	for _, state := range []string{
		store.PRStateRejected, store.PRStateClosedUpstream, store.PRStateCompleted,
		store.PRStateFailed, store.PRStateApprovedQueued, store.PRStateMerging,
		store.PRStateReleasing, store.PRStateDeploying,
	} {
		locked := base
		locked.State = state
		_, markup = delivery.FormatPRDecisionCardHTML(locked)
		if markup != nil {
			t.Fatalf("state %s must render nil keyboard, got %v", state, markup)
		}
	}
	// DEPLOYED renders ONLY Emergency Rollback (pd).
	deployed := base
	deployed.State = store.PRStateDeployed
	_, markup = delivery.FormatPRDecisionCardHTML(deployed)
	acts = collectCallbacks(markup)
	if len(acts) != 1 || acts[0] != "pd" {
		t.Fatalf("DEPLOYED must render only pd, got %v", acts)
	}
	// Waiver pm label explicitly accepts the listed items.
	_, markup = delivery.FormatPRDecisionCardHTML(waiver)
	kb, _ := markup["inline_keyboard"].([][]delivery.TelegramInlineButton)
	foundAcceptMerge := false
	for _, btn := range kb[0] {
		if btn.Text == "✅ 接受改动·仅合入" {
			foundAcceptMerge = true
		}
	}
	if !foundAcceptMerge {
		t.Fatalf("waiver pm button must read '✅ 接受改动·仅合入', got %+v", kb[0])
	}
}

func TestFormatPRDecisionCardHTML_ExecutiveSummaryChineseAndNoDuplicateNumbering(t *testing.T) {
	in := delivery.PRCardInput{
		WorkflowID:       "prw_1234567890abcdef",
		Rev:              2,
		RepoName:         "demo",
		PRNumber:         7,
		PRTitle:          "优化首页加载",
		PRAuthor:         "alice",
		HeadSHA:          "deadbeefcafebabe",
		GateTier:         "B",
		State:            store.PRStateAwaitingTGDecision,
		ProposedSemver:   "minor",
		ExecutiveSummary: "这个改动给首页加了深色模式，并修复了按钮错位。建议确认界面变化后上线。",
		NonBugfix:        []string{"NB1 NB1: 深色模式属于新增界面功能"},
		MustFix:          []string{"MF1: 顶部导航在窄屏会溢出"},
		CostUSDMicros:    0,
	}
	text, _ := delivery.FormatPRDecisionCardHTML(in)
	if !strings.Contains(text, "📝 <b>白话说明与建议</b>\n") || !strings.Contains(text, in.ExecutiveSummary) {
		t.Fatalf("ExecutiveSummary not rendered in Chinese block: %s", text)
	}
	if strings.Contains(text, "NB1 NB1:") || strings.Contains(text, "MF1 MF1:") ||
		strings.Contains(text, "<code>NB1</code>") || strings.Contains(text, "<code>MF1</code>") {
		t.Fatalf("prefix stripping failed, duplicated numbering found: %s", text)
	}
	if !strings.Contains(text, "深色模式属于新增界面功能") || !strings.Contains(text, "顶部导航在窄屏会溢出") {
		t.Fatalf("cleaned item text missing: %s", text)
	}
	if strings.Contains(text, "$0.0000") || strings.Contains(text, "费用") {
		t.Fatalf("zero cost must not render cost line: %s", text)
	}
	if !strings.Contains(text, "风险档位 <code>中风险</code>") || !strings.Contains(text, "拟发版本 <code>小版本</code>") {
		t.Fatalf("expected Chinese tier and semver labels, got: %s", text)
	}
	for _, forbidden := range []string{"(patch)", "(minor)", "(major)", "非修 Bug", ".md"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("decision card must not contain %q, got: %s", forbidden, text)
		}
	}
	// Pure-prefix checklist items must fall back to the original text instead of rendering empty lines.
	prefixOnly := in
	prefixOnly.NonBugfix = []string{"NB1 NB1:"}
	prefixOnly.MustFix = nil
	text, _ = delivery.FormatPRDecisionCardHTML(prefixOnly)
	if !strings.Contains(text, "• NB1 NB1:\n") {
		t.Fatalf("pure-prefix checklist item must fall back to raw text, got: %s", text)
	}
	// Escaped ExecutiveSummary must never inject raw HTML.
	in.ExecutiveSummary = "<b>注入</b> & 建议"
	text, _ = delivery.FormatPRDecisionCardHTML(in)
	if strings.Contains(text, "<b>注入</b>") || !strings.Contains(text, "&lt;b&gt;注入&lt;/b&gt; &amp; 建议") {
		t.Fatalf("ExecutiveSummary was not HTML-escaped: %s", text)
	}
}

func TestPRIntentClassifier_IsolatedInputAndConfirmationOnly(t *testing.T) {
	// Compile-time proof: input carries only allowed control-plane fields.
	in := delivery.PRClassifierInput{
		UserText: "Approve and release this PR", WorkflowRev: 2, ProposedSemver: "1.2.3",
		HasMustFix: false, HasListedWaivers: false, IsBlockedProtected: false,
		State: store.PRStateAwaitingTGDecision,
	}
	cl := delivery.RulePRIntentClassifier{}
	if got := cl.Classify(in); got != delivery.PRIntentApproveRelease {
		t.Fatalf("expected APPROVE_RELEASE, got %q", got)
	}
	if got := cl.Classify(delivery.PRClassifierInput{UserText: "只合并"}); got != delivery.PRIntentMergeOnly {
		t.Fatalf("expected MERGE_ONLY, got %q", got)
	}
	if got := cl.Classify(delivery.PRClassifierInput{UserText: "切 minor 版本"}); got != delivery.PRIntent("BUMP:minor") {
		t.Fatalf("expected BUMP:minor, got %q", got)
	}
	if got := cl.Classify(delivery.PRClassifierInput{UserText: "拒绝这个 PR"}); got != delivery.PRIntentReject {
		t.Fatalf("expected REJECT, got %q", got)
	}
	if got := cl.Classify(delivery.PRClassifierInput{UserText: "请返修一下"}); got != delivery.PRIntentRefine {
		t.Fatalf("expected REFINE, got %q", got)
	}
	text, markup := delivery.BuildConfirmApproveButton("prw_abcdef1234567890", 7, "1.2.3", false, false)
	if !strings.Contains(text, "请确认你的决定") {
		t.Fatalf("expected Chinese confirmation prompt, got %q", text)
	}
	for _, semverCase := range []struct{ in, want string }{
		{"patch", "补丁版"}, {"minor", "小版本"}, {"major", "大版本"},
		{"skip_release", "仅合入不发版"}, {"", "补丁版"}, {"1.2.3", "1.2.3"},
	} {
		_, mk := delivery.BuildConfirmApproveButton("prw_abcdef1234567890", 7, semverCase.in, false, false)
		if kb, _ := mk["inline_keyboard"].([][]delivery.TelegramInlineButton); len(kb) != 1 || len(kb[0]) != 1 ||
			!strings.Contains(kb[0][0].Text, semverCase.want) {
			t.Fatalf("confirm label for %q must contain %q, got %+v", semverCase.in, semverCase.want, mk)
		} else {
			for _, forbidden := range []string{"(patch)", "(minor)", "(major)", "非修 Bug", ".md"} {
				if strings.Contains(kb[0][0].Text, forbidden) {
					t.Fatalf("confirm label for %q contains %q", semverCase.in, forbidden)
				}
			}
		}
	}
	acts := collectCallbacks(markup)
	if len(acts) != 1 || acts[0] != "pa" {
		t.Fatalf("confirm button must carry pa callback only, got %v", acts)
	}
	_, markup = delivery.BuildConfirmApproveButton("prw_abcdef1234567890", 7, "1.2.3", true, false)
	if acts := collectCallbacks(markup); len(acts) != 1 || acts[0] != "pw" {
		t.Fatalf("waiver confirm button must carry pw, got %v", acts)
	}
	_, markup = delivery.BuildConfirmApproveButton("prw_abcdef1234567890", 7, "1.2.3", false, true)
	if acts := collectCallbacks(markup); len(acts) != 1 || acts[0] != "pm" {
		t.Fatalf("merge-only confirm button must carry pm, got %v", acts)
	}
	_, markup = delivery.BuildConfirmApproveButton("prw_abcdef1234567890", 7, "1.2.3", true, true)
	if acts := collectCallbacks(markup); len(acts) != 1 || acts[0] != "pm" {
		t.Fatalf("waiver merge-only confirm button must carry pm, got %v", acts)
	}
	if kb, _ := markup["inline_keyboard"].([][]delivery.TelegramInlineButton); len(kb) != 1 || len(kb[0]) != 1 ||
		kb[0][0].Text != "✅ 确认接受上述改动·仅合入" {
		t.Fatalf("waiver merge-only confirm label mismatch: %+v", markup)
	}
	text, markup = delivery.BuildConfirmRejectButton("prw_abcdef1234567890", 7)
	if !strings.Contains(text, "请确认拒绝此 PR") {
		t.Fatalf("expected Chinese reject confirmation prompt, got %q", text)
	}
	if acts := collectCallbacks(markup); len(acts) != 1 || acts[0] != "px" {
		t.Fatalf("confirm reject button must carry px only, got %v", acts)
	}
	if kb, _ := markup["inline_keyboard"].([][]delivery.TelegramInlineButton); kb[0][0].Text != "❌ 确认拒绝此 PR" {
		t.Fatalf("confirm reject label mismatch: %+v", markup)
	}
}

func TestPRCardWhitelistStatesAndBoundedHTMLIntegrity(t *testing.T) {
	base := delivery.PRCardInput{
		WorkflowID: "prw_1234567890abcdef", Rev: 3, RepoName: "alpha", PRNumber: 42,
		PRTitle: "audit", PRAuthor: "alice", HeadSHA: "deadbeefcafebabe",
		GateTier: "A", State: store.PRStateAwaitingTGDecision, ProposedSemver: "1.2.3",
	}
	// Non-decision states (including future states) MUST NOT render any approval button.
	for _, state := range []string{
		store.PRStateDiscovered, store.PRStateAwaitingTGAnswer, store.PRStatePreparingWorktree,
		store.PRStatePreGateCheck, store.PRStateAuditing, store.PRStateRefining,
		store.PRStateApprovedQueued, store.PRStateMerging, store.PRStateReleasing,
		store.PRStateDeploying, store.PRStateBlocked, store.PRStateBlockedProtected,
	} {
		in := base
		in.State = state
		_, markup := delivery.FormatPRDecisionCardHTML(in)
		acts := collectCallbacks(markup)
		for _, forbidden := range []string{"pa", "pw", "pm", "pb", "pr"} {
			if hasAction(acts, forbidden) {
				t.Fatalf("state %s must not render %s, got %v", state, forbidden, acts)
			}
		}
	}
	// Active audit states render ONLY pk.
	for _, state := range []string{
		store.PRStatePreparingWorktree, store.PRStatePreGateCheck, store.PRStateAuditing, store.PRStateRefining,
	} {
		in := base
		in.State = state
		_, markup := delivery.FormatPRDecisionCardHTML(in)
		if acts := collectCallbacks(markup); len(acts) != 1 || acts[0] != "pk" {
			t.Fatalf("state %s must render only pk, got %v", state, acts)
		}
	}
	// ParseError / ProtectedPathsHit on AWAITING_TG_DECISION renders ONLY px.
	for _, mod := range []func(*delivery.PRCardInput){
		func(c *delivery.PRCardInput) { c.ParseError = true },
		func(c *delivery.PRCardInput) { c.ProtectedPathsHit = []string{"Makefile"} },
	} {
		in := base
		mod(&in)
		_, markup := delivery.FormatPRDecisionCardHTML(in)
		if acts := collectCallbacks(markup); len(acts) != 1 || acts[0] != "px" {
			t.Fatalf("fail-closed card must render only px, got %v", acts)
		}
	}
	// Four oversized checklist groups with HTML-special characters must be bounded <=3700 runes
	// and never contain truncated tags/entities.
	big := base
	big.ParseError = true
	big.PRTitle = strings.Repeat("<title>&", 80)
	item := strings.Repeat("a&b<code>", 60)
	big.MustFix = make([]string, 12)
	big.NonBugfix = make([]string, 12)
	big.ShouldFix = make([]string, 12)
	big.ConsiderInbox = make([]string, 12)
	for i := range big.MustFix {
		big.MustFix[i] = item + string(rune('A'+i))
		big.NonBugfix[i] = item + string(rune('A'+i))
		big.ShouldFix[i] = item + string(rune('A'+i))
		big.ConsiderInbox[i] = item + string(rune('A'+i))
	}
	text, _ := delivery.FormatPRDecisionCardHTML(big)
	if n := len([]rune(text)); n > 3700 {
		t.Fatalf("card exceeded 3700 runes: %d", n)
	}
	if !strings.Contains(text, "… 内容过长已省略，完整细节请查看下方完整报告附件") {
		t.Fatalf("oversized card must carry complete truncation note, got %d runes: %q", len([]rune(text)), text)
	}
	for _, forbidden := range []string{"(patch)", "(minor)", "(major)", "非修 Bug", ".md"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("oversized card must not contain %q", forbidden)
		}
	}
	if strings.Count(text, "<") != strings.Count(text, ">") ||
		strings.Contains(text, "&amp") && !strings.Contains(text, ";") {
		t.Fatalf("card contains unbalanced HTML tags or a broken entity")
	}
	// Verify every '<' starts a complete, known closing tag and no '&' lacks its semicolon.
	for i, r := range text {
		if r == '&' {
			end := strings.IndexByte(text[i:], ';')
			if end < 0 || end > 10 {
				t.Fatalf("incomplete HTML entity near %q", text[i:i+10])
			}
		}
	}
	if strings.Count(text, "<b>") != strings.Count(text, "</b>") ||
		strings.Count(text, "<code>") != strings.Count(text, "</code>") {
		t.Fatalf("unbalanced HTML tags: b=%d/%d code=%d/%d",
			strings.Count(text, "<b>"), strings.Count(text, "</b>"),
			strings.Count(text, "<code>"), strings.Count(text, "</code>"))
	}
	if strings.Contains(text, "<script>") || strings.Contains(text, "<title>") {
		t.Fatalf("unescaped untrusted HTML leaked into card")
	}
}

func TestPRIntentClassifier_QuestionPriorityAndWordBoundaries(t *testing.T) {
	cl := delivery.RulePRIntentClassifier{}
	cases := []struct {
		text string
		want delivery.PRIntent
	}{
		{"is this a major problem?", delivery.PRIntentAsk},
		{"怎么看?", delivery.PRIntentAsk},
		{"why is the patch failing?", delivery.PRIntentAsk},
		{"unchanged behavior please", delivery.PRIntentUnknown},
		{"why was this changed?", delivery.PRIntentAsk},
		{"bump major", delivery.PRIntent("BUMP:major")},
		{"major version", delivery.PRIntent("BUMP:major")},
		{"大版本", delivery.PRIntent("BUMP:major")},
		{"切 minor 版本", delivery.PRIntent("BUMP:minor")},
		{"skip_release", delivery.PRIntent("BUMP:skip_release")},
		{"不发版", delivery.PRIntent("BUMP:skip_release")},
		{"please change the timeout", delivery.PRIntentRefine},
	}
	for _, tc := range cases {
		if got := cl.Classify(delivery.PRClassifierInput{UserText: tc.text}); got != tc.want {
			t.Errorf("Classify(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestPRIntentClassifier_NoLivelockAndChineseQuestionPriority(t *testing.T) {
	cl := delivery.RulePRIntentClassifier{}
	// Finite-step returns for inputs that previously livelocked containsWholeWord.
	for _, text := range []string{
		"the patching needs a patch",
		"xmajor major",
		"this is majorly a major release",
	} {
		_ = cl.Classify(delivery.PRClassifierInput{UserText: text})
	}
	// Questions containing unanchored Chinese verbs or 'bump ' must be strictly ASK.
	for _, text := range []string{"这个 patch 需要批准吗?", "should I bump major?"} {
		if got := cl.Classify(delivery.PRClassifierInput{UserText: text}); got != delivery.PRIntentAsk {
			t.Errorf("Classify(%q) = %q, want PRIntentAsk", text, got)
		}
	}
}

func TestTelegramChannel_ForumAPI429BackoffRateLimitAndSendDocument(t *testing.T) {
	var (
		mu             sync.Mutex
		calls          []string
		retryAfter     = 1
		sleepDurations []time.Duration
		lastFormFile   string
		lastFormBody   string
		lastThread     string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/botTEST/")
		mu.Lock()
		calls = append(calls, method)
		mu.Unlock()
		if method == "sendMessage" && retryAfter > 0 {
			retryAfter--
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"parameters":{"retry_after":0.001}}`))
			return
		}
		if method == "sendMessage" {
			body, _ := io.ReadAll(r.Body)
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			mu.Lock()
			lastThread = ""
			if v, ok := payload["message_thread_id"]; ok {
				lastThread = jsonNumberString(v)
			}
			mu.Unlock()
		}
		if method == "createForumTopic" {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_thread_id":777}}`))
			return
		}
		if method == "sendDocument" {
			_ = r.ParseMultipartForm(1 << 20)
			f, hdr, err := r.FormFile("document")
			if err == nil {
				b, _ := io.ReadAll(f)
				_ = f.Close()
				mu.Lock()
				lastFormFile = hdr.Filename
				lastFormBody = string(b)
				lastThread = r.FormValue("message_thread_id")
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":91}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer srv.Close()

	ch := &delivery.TelegramChannel{
		BotToken:   "TEST",
		APIBaseURL: srv.URL,
		SleepFn: func(_ context.Context, d time.Duration) error {
			mu.Lock()
			sleepDurations = append(sleepDurations, d)
			mu.Unlock()
			return nil
		},
	}
	tid, err := ch.CreateForumTopic(context.Background(), "-100", strings.Repeat("标", 140))
	if err != nil || tid != 777 {
		t.Fatalf("CreateForumTopic got tid=%d err=%v", tid, err)
	}
	msgID, err := ch.SendHTMLInThread(context.Background(), "-100", 777, "<b>hi</b>", nil, true)
	if err != nil || msgID != 1 {
		t.Fatalf("SendHTMLInThread got msgID=%d err=%v", msgID, err)
	}
	mu.Lock()
	if lastThread != "777" {
		t.Fatalf("expected message_thread_id=777, got %q", lastThread)
	}
	mu.Unlock()
	if err := ch.EditForumTopic(context.Background(), "-100", 777, "renamed"); err != nil {
		t.Fatal(err)
	}
	if err := ch.CloseForumTopic(context.Background(), "-100", 777); err != nil {
		t.Fatal(err)
	}
	if err := ch.ReopenForumTopic(context.Background(), "-100", 777); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.SendDocumentInThread(context.Background(), "-100", 777, "pr-42-audit.md", []byte("# Audit Report"), "caption", true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if lastFormFile != "pr-42-audit.md" || lastFormBody != "# Audit Report" || lastThread != "777" {
		t.Fatalf("unexpected multipart upload: file=%q body=%q thread=%q", lastFormFile, lastFormBody, lastThread)
	}
	mu.Unlock()

	// Rate limiter: MaxMsgsPerMinute=2 -> 3rd sendMessage must sleep via SleepFn.
	// Use a separate channel so earlier Forum Topic calls do not consume its 2-slot window.
	rateCh := &delivery.TelegramChannel{
		BotToken: "TEST", APIBaseURL: srv.URL, MaxMsgsPerMinute: 2,
		SleepFn: ch.SleepFn,
		RateLimitWait: func() {
			mu.Lock()
			sleepDurations = append(sleepDurations, time.Minute)
			mu.Unlock()
		},
	}
	before := len(sleepDurations)
	_, _ = rateCh.SendHTML(context.Background(), "-100", "1", nil, false)
	_, _ = rateCh.SendHTML(context.Background(), "-100", "2", nil, false)
	_, _ = rateCh.SendHTML(context.Background(), "-100", "3", nil, false)
	mu.Lock()
	after := len(sleepDurations)
	mu.Unlock()
	if after <= before {
		t.Fatalf("expected rate limiter to invoke SleepFn on 3rd request, sleeps=%v", sleepDurations)
	}
	mu.Lock()
	methods := append([]string{}, calls...)
	mu.Unlock()
	if countMethod(methods, "sendMessage") < 5 {
		t.Fatalf("expected 429 retry to re-issue sendMessage, calls=%v", methods)
	}
	found429Backoff := false
	for _, d := range sleepDurations {
		if d < time.Second {
			found429Backoff = true
			break
		}
	}
	if !found429Backoff {
		t.Fatalf("expected 429 retry_after backoff sleep, got %v", sleepDurations)
	}
	// Path traversal filename must be rejected BEFORE consuming a send slot or making HTTP calls.
	travCh := &delivery.TelegramChannel{BotToken: "TEST", APIBaseURL: srv.URL, MaxMsgsPerMinute: 1}
	if _, err := travCh.SendDocumentInThread(context.Background(), "-100", 777, "../secrets.env", []byte("x"), "", false); err == nil {
		t.Fatal("path traversal filename must be rejected")
	}
}

func TestTelegramPoller_PRCallbacksAndPendingPromptRecovery(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/state.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UnixMilli()
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-aaaa1111bbbb2222", RepoID: "repo-a", PRNumber: 9,
		PRHeadSHA: "abc123", State: store.PRStateAwaitingTGDecision,
		ProposedSemver: "1.0.1", AuditReportJSON: `{"go_evidence_summary":"PASS"}`,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	threadID := int64(555)
	chatID := int64(-100)
	due := now + 24*int64(time.Hour/time.Millisecond)
	_ = st.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGChatID: &chatID, TGThreadID: &threadID, TopicCloseDueMs: &due,
	}, now)
	_, err = st.CreatePendingPrompt(store.PendingPrompt{
		TGChatID: chatID, TGThreadID: threadID, TGUserID: 7, PromptMsgID: 88,
		TargetKind: "pr_workflow", TargetID: wf.WorkflowID, ExpectedRev: wf.Rev,
		ExpectedHeadSHA: wf.PRHeadSHA, ExpiresAtMs: now + 600_000,
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	updates := `{"ok":true,"result":[` +
		`{"update_id":1,"message":{"message_id":101,"message_thread_id":555,"is_topic_message":true,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":7},"reply_to_message":{"message_id":88},"text":"please refine the error handling"}}` +
		`]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "getUpdates") {
			_, _ = w.Write([]byte(updates))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer srv.Close()

	called := false
	poller := &delivery.TelegramPoller{
		BotToken: "TEST", APIBaseURL: srv.URL, AllowedUserIDs: []string{"7"},
		SleepFn: func(context.Context, time.Duration) error { return nil },
		PRCallbacks: &stubPRCallbacks{
			onText: func(_ context.Context, c string, th, u int64, actor, text string, replyTo int64) (string, error) {
				called = true
				if c != "-100" || th != 555 || u != 7 || replyTo != 88 {
					t.Errorf("unexpected topic routing: chat=%s thread=%d user=%d reply=%d", c, th, u, replyTo)
				}
				p, err := st.FindActivePendingPromptByReply(c, u, replyTo, time.Now().UnixMilli())
				if err != nil || p.TargetID != wf.WorkflowID {
					t.Errorf("pending prompt not found across restart: %+v err=%v", p, err)
				}
				return "refine accepted", nil
			},
		},
	}
	if _, err := poller.PollOnce(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("PR text callback was not routed from Forum Topic")
	}
}

type stubPRCallbacks struct {
	onText    func(context.Context, string, int64, int64, string, string, int64) (string, error)
	hasThread func(string, int64, int64, int64) bool
}

func (s *stubPRCallbacks) HasPRContextInThread(chatID string, threadID, userID, replyTo int64) bool {
	if s.hasThread != nil {
		return s.hasThread(chatID, threadID, userID, replyTo)
	}
	return true
}

func TestTelegramPoller_PRThreadRepliesPreserveThreadIDAndGeneralFallsThrough(t *testing.T) {
	var (
		mu      sync.Mutex
		calls   []string
		payload []map[string]any
	)
	updates := `{"ok":true,"result":[` +
		`{"update_id":1,"message":{"message_id":10,"message_thread_id":555,"is_topic_message":true,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":7},"text":"/prs"}}` +
		`,{"update_id":2,"message":{"message_id":11,"message_thread_id":555,"is_topic_message":true,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":7},"text":"hello PR"}}` +
		`,{"update_id":4,"message":{"message_id":13,"message_thread_id":1,"is_topic_message":true,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":7},"text":"/approve card123"}}` +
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

	prTextCalls := 0
	hasPRListCall := false
	legacyApprove := ""
	poller := &delivery.TelegramPoller{
		BotToken: "TEST", APIBaseURL: srv.URL, AllowedUserIDs: []string{"7"},
		PRCallbacks: &stubPRCallbacks{
			onText: func(_ context.Context, _ string, th, _ int64, _, text string, _ int64) (string, error) {
				if text == "/prs" {
					hasPRListCall = true
					return "📋 PR list", nil
				}
				prTextCalls++
				return fmt.Sprintf("PR reply %d", th), nil
			},
			hasThread: func(_ string, th, _, _ int64) bool { return th == 555 },
		},
		Callbacks: &stubBotCallbacks{onApprove: func(_ context.Context, suffix string, _ int, _ string) (store.DecisionCard, string, error) {
			legacyApprove = suffix
			return store.DecisionCard{CardID: suffix}, "approved", nil
		}},
	}
	if _, err := poller.PollOnce(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if prTextCalls != 1 {
		t.Fatalf("expected 1 PR free-text call in topic 555, got %d", prTextCalls)
	}
	if hasPRListCall {
		t.Fatalf("/prs in topic 555 must route to PRListFromTelegram, not PRTextFromTelegram")
	}
	if legacyApprove != "card123" {
		t.Fatalf("threadID=1 /approve must fall through to v0.1, got %q", legacyApprove)
	}
	mu.Lock()
	defer mu.Unlock()
	var sendMessagesWithThread int
	for i, m := range calls {
		if m != "sendMessage" {
			continue
		}
		thread, _ := payload[i]["message_thread_id"].(float64)
		if int64(thread) == 555 {
			sendMessagesWithThread++
		}
		if int64(thread) == 0 && strings.Contains(fmt.Sprint(payload[i]["text"]), "PR reply") {
			t.Fatalf("PR topic reply leaked to General: %v", payload[i])
		}
	}
	if sendMessagesWithThread != 2 {
		t.Fatalf("PR topic replies must carry message_thread_id=555, got %d sends (%v)", sendMessagesWithThread, payload)
	}
}

type stubBotCallbacks struct {
	delivery.TelegramBotCallbacks
	onApprove func(context.Context, string, int, string) (store.DecisionCard, string, error)
}

func (s *stubBotCallbacks) ApproveFromTelegram(ctx context.Context, suffix string, rev int, actor string) (store.DecisionCard, string, error) {
	return s.onApprove(ctx, suffix, rev, actor)
}

func (s *stubBotCallbacks) GetCardByIDOrSuffix(id string) (store.DecisionCard, error) {
	return store.DecisionCard{CardID: id}, nil
}

func (s *stubBotCallbacks) PreviewCardStrategy(context.Context, string) string { return "" }

func (s *stubPRCallbacks) PRDecisionFromTelegram(context.Context, string, string, int, string) (string, error) {
	return "ok", nil
}
func (s *stubPRCallbacks) PRListFromTelegram(context.Context, string, int64, string) (string, error) {
	return "list", nil
}
func (s *stubPRCallbacks) PRTextFromTelegram(ctx context.Context, chatID string, threadID, userID int64, actor, text string, replyTo int64) (string, error) {
	return s.onText(ctx, chatID, threadID, userID, actor, text, replyTo)
}

func countMethod(methods []string, want string) int {
	n := 0
	for _, m := range methods {
		if m == want {
			n++
		}
	}
	return n
}

func jsonNumberString(v any) string {
	b, _ := json.Marshal(v)
	return strings.Trim(string(b), `"`)
}

func TestPRIntentClassifier_FixedASCIIBoundariesAndChineseQuestionWords(t *testing.T) {
	cl := delivery.RulePRIntentClassifier{}
	asks := []string{
		"这个patch需要批准么",
		"这个 patch 需要批准么",
		"是否需要修改",
		"如何打这个 patch",
	}
	for _, text := range asks {
		if got := cl.Classify(delivery.PRClassifierInput{UserText: text}); got != delivery.PRIntentAsk {
			t.Errorf("Classify(%q) = %q, want PRIntentAsk", text, got)
		}
	}
	wholeWordCases := []struct {
		text string
		want delivery.PRIntent
	}{
		{"这个patch", delivery.PRIntent("BUMP:patch")},
		{"切minor版本", delivery.PRIntent("BUMP:minor")},
		{"unchanged behavior please", delivery.PRIntentUnknown},
	}
	for _, tc := range wholeWordCases {
		if got := cl.Classify(delivery.PRClassifierInput{UserText: tc.text}); got != tc.want {
			t.Errorf("Classify(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestTelegramChannel_MediaCaptionPlainTextAnd1000RuneClamp(t *testing.T) {
	type capturedUpload struct {
		method    string
		parseMode string
		hasParse  bool
		caption   string
	}
	var (
		mu      sync.Mutex
		uploads []capturedUpload
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(2 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, hasParse := r.MultipartForm.Value["parse_mode"]
		parseMode := r.FormValue("parse_mode")
		if hasParse {
			// Real Telegram Bot API returns HTTP 400 on unescaped '&' or unclosed '<' under HTML parse_mode,
			// and renders <a href="..."> phishing links if HTML parse_mode is enabled.
			http.Error(w, `{"ok":false,"description":"Bad Request: can't parse entities"}`, http.StatusBadRequest)
			return
		}
		mu.Lock()
		uploads = append(uploads, capturedUpload{
			method:    strings.TrimPrefix(r.URL.Path, "/botTEST/"),
			parseMode: parseMode,
			hasParse:  hasParse,
			caption:   r.FormValue("caption"),
		})
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":303}}`))
	}))
	defer srv.Close()

	ch := &delivery.TelegramChannel{BotToken: "TEST", APIBaseURL: srv.URL}
	caption := `真实图标渲染：icons/<a href="https://evil.example">钓鱼</a>&raw<tag.svg ` + strings.Repeat("说", 1200)
	msgID, err := ch.SendPhotoInThread(context.Background(), "-100", 777, "svg-diff-01.png", []byte("PNGDATA"), caption, true)
	if err != nil || msgID != 303 {
		t.Fatalf("SendPhotoInThread must omit parse_mode and succeed: msgID=%d err=%v", msgID, err)
	}
	animID, err := ch.SendAnimationInThread(context.Background(), "-100", 777, "demo.gif", []byte("GIF89a"), caption, true)
	if err != nil || animID != 303 {
		t.Fatalf("SendAnimationInThread must omit parse_mode and succeed: msgID=%d err=%v", animID, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(uploads) != 2 {
		t.Fatalf("expected 2 media uploads, got %d", len(uploads))
	}
	for i, u := range uploads {
		if u.hasParse || u.parseMode != "" {
			t.Fatalf("upload %d (%s) must not include parse_mode, got %q", i, u.method, u.parseMode)
		}
		runeCount := len([]rune(u.caption))
		if runeCount == 0 || runeCount > 1000 {
			t.Fatalf("upload %d (%s) caption rune count = %d, want 1..1000", i, u.method, runeCount)
		}
		if !strings.Contains(u.caption, `<a href="https://evil.example">钓鱼</a>&raw<tag.svg`) {
			t.Fatalf("upload %d (%s) plain-text caption prefix altered: %q", i, u.method, u.caption[:80])
		}
	}
}

func TestTelegramChannel_MultipartExplicitMIMEContentTypes(t *testing.T) {
	type capturedPart struct {
		method      string
		field       string
		filename    string
		contentType string
		rawBody     string
	}
	var (
		mu           sync.Mutex
		httpRequests int
		parts        []capturedPart
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		httpRequests++
		mu.Unlock()
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if err := r.ParseMultipartForm(2 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		method := strings.TrimPrefix(r.URL.Path, "/botTEST/")
		field := "document"
		switch method {
		case "sendAnimation":
			field = "animation"
		case "sendPhoto":
			field = "photo"
		}
		f, hdr, err := r.FormFile(field)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_ = f.Close()
		mu.Lock()
		parts = append(parts, capturedPart{
			method:      method,
			field:       field,
			filename:    hdr.Filename,
			contentType: hdr.Header.Get("Content-Type"),
			rawBody:     string(raw),
		})
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":404}}`))
	}))
	defer srv.Close()

	ch := &delivery.TelegramChannel{BotToken: "TEST", APIBaseURL: srv.URL}
	ctx := context.Background()
	cases := []struct {
		send     func(filename string) (int64, error)
		method   string
		field    string
		filename string
		wantMIME string
	}{
		{
			send: func(fn string) (int64, error) {
				return ch.SendAnimationInThread(ctx, "-100", 777, fn, []byte("\x00\x00\x00\x14ftypisom\x00\x00\x02\x00isom\x00\x00\x00\x08mdat"), "mp4", true)
			},
			method:   "sendAnimation",
			field:    "animation",
			filename: "storyboard-interaction-01.mp4",
			wantMIME: "video/mp4",
		},
		{
			send: func(fn string) (int64, error) {
				return ch.SendAnimationInThread(ctx, "-100", 777, fn, []byte("GIF89a"), "gif", true)
			},
			method:   "sendAnimation",
			field:    "animation",
			filename: "storyboard-interaction-01.gif",
			wantMIME: "image/gif",
		},
		{
			send: func(fn string) (int64, error) {
				return ch.SendPhotoInThread(ctx, "-100", 777, fn, []byte("\x89PNG\r\n\x1a\n"), "png", true)
			},
			method:   "sendPhoto",
			field:    "photo",
			filename: `a"b.png`,
			wantMIME: "image/png",
		},
		{
			send: func(fn string) (int64, error) {
				return ch.SendPhotoInThread(ctx, "-100", 777, fn, []byte{0xFF, 0xD8, 0xFF}, "jpg", true)
			},
			method:   "sendPhoto",
			field:    "photo",
			filename: "author-01.jpeg",
			wantMIME: "image/jpeg",
		},
		{
			send: func(fn string) (int64, error) {
				return ch.SendDocumentInThread(ctx, "-100", 777, fn, []byte("# Audit"), "md", true)
			},
			method:   "sendDocument",
			field:    "document",
			filename: "audit.md",
			wantMIME: "text/markdown; charset=utf-8",
		},
		{
			send: func(fn string) (int64, error) {
				return ch.SendDocumentInThread(ctx, "-100", 777, fn, []byte("BIN"), "bin", true)
			},
			method:   "sendDocument",
			field:    "document",
			filename: `raw"quote.bin`,
			wantMIME: "application/octet-stream",
		},
	}
	for i, tc := range cases {
		msgID, err := tc.send(tc.filename)
		if err != nil || msgID != 404 {
			t.Fatalf("case %d (%s) upload failed: msgID=%d err=%v", i, tc.filename, msgID, err)
		}
	}
	mu.Lock()
	gotParts := append([]capturedPart(nil), parts...)
	hitsBeforeBad := httpRequests
	mu.Unlock()
	if len(gotParts) != len(cases) {
		t.Fatalf("expected %d uploaded parts, got %d", len(cases), len(gotParts))
	}
	for i, tc := range cases {
		got := gotParts[i]
		if got.method != tc.method || got.field != tc.field || got.filename != tc.filename {
			t.Fatalf("case %d part routing/filename = %+v, want method=%s field=%s filename=%s",
				i, got, tc.method, tc.field, tc.filename)
		}
		if got.contentType != tc.wantMIME || !strings.Contains(got.rawBody, "Content-Type: "+tc.wantMIME) {
			t.Fatalf("case %d (%s) part Content-Type = %q, want %q (raw headers=%q)",
				i, tc.filename, got.contentType, tc.wantMIME, got.rawBody)
		}
	}

	// Oracle SF-1 probes: any ASCII control character (< 0x20 or 0x7f, including CRLF header-smuggling
	// and DEL) must fail closed BEFORE consuming a rate-limit slot or issuing any HTTP request, while
	// a legal double-quote filename (a"b.png) still succeeds in the single rate-limit slot.
	rateSleeps := 0
	slotCh := &delivery.TelegramChannel{
		BotToken:         "TEST",
		APIBaseURL:       srv.URL,
		MaxMsgsPerMinute: 1,
		SleepFn: func(context.Context, time.Duration) error {
			rateSleeps++
			return fmt.Errorf("unexpected rate-limit slot consumption")
		},
	}
	for _, badFilename := range []string{
		"pr-42-\r\naudit.md",
		"bad\"\r\nContent-Type: text/html\r\n\r\nsmuggled.md",
		"pr-42-\x7faudit.md",
		"pr-42-audit.md\r\n",
	} {
		if _, err := slotCh.SendDocumentInThread(ctx, "-100", 777, badFilename, []byte("# Audit"), "md", true); err == nil || !strings.Contains(err.Error(), "invalid attachment filename") {
			t.Fatalf("control-char filename %q must fail closed with invalid attachment filename, got err=%v", badFilename, err)
		}
	}
	mu.Lock()
	hitsAfterBad := httpRequests
	mu.Unlock()
	if hitsAfterBad != hitsBeforeBad {
		t.Fatalf("rejected control-char filenames must emit 0 HTTP requests, delta=%d", hitsAfterBad-hitsBeforeBad)
	}
	if msgID, err := slotCh.SendPhotoInThread(ctx, "-100", 777, `a"b.png`, []byte("\x89PNG\r\n\x1a\n"), "quoted", true); err != nil || msgID != 404 {
		t.Fatalf("legal quoted filename on 1-slot channel failed (slot consumed by rejected call? sleeps=%d): msgID=%d err=%v", rateSleeps, msgID, err)
	}
	if rateSleeps != 0 {
		t.Fatalf("rejected filenames must consume 0 send slots, got rateSleeps=%d", rateSleeps)
	}
	mu.Lock()
	lastPart := parts[len(parts)-1]
	mu.Unlock()
	if lastPart.filename != `a"b.png` || lastPart.contentType != "image/png" {
		t.Fatalf("quoted filename round-trip mismatch: %+v", lastPart)
	}
}
