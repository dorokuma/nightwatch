package delivery

import (
	"fmt"
	"html"
	"regexp"
	"strings"
)

// PRCardInput is the sole payload rendered into a Phase 2 PR decision card.
// All PR-derived text fields are treated as untrusted and HTML-escaped unconditionally.
type PRCardInput struct {
	WorkflowID           string
	Rev                  int
	RepoName             string
	PRNumber             int
	PRTitle              string
	PRAuthor             string
	IsExternal           bool
	HeadSHA              string
	GateTier             string
	State                string
	ProposedSemver       string
	ExecutiveSummary     string
	GoEvidenceSummary    string
	ReviewerVerdict      string
	OracleVerdict        string
	MustFix              []string
	NonBugfix            []string
	ShouldFix            []string
	ConsiderInbox        []string
	ProtectedPathsHit    []string
	ParseError           bool
	CanEmergencyRollback bool
	CostUSDMicros        int64
	VisualSummary        string
}

const prCardRuneLimit = 3700
const prCardTruncationNote = "\n\n… 内容过长已省略，完整细节请查看下方完整报告附件"

// Precompiled prefix stripper for pre-numbered checklist items (e.g. "NB1 NB1:", "MF2: ").
var prCardItemPrefixRe = regexp.MustCompile(`(?i)^(MF|NB|SF|C)\d*(?:\s+(?:MF|NB|SF|C)\d*)?\s*[:：\-\.\)\]]+\s*`)

// FormatPRDecisionCardHTML renders one high-density, hard-gated decision card plus its inline keyboard.
// The rendered HTML is guaranteed <= 3700 runes (below clampTelegramText's 3950 ceiling) and is
// assembled from complete escaped text segments so no <code>/<b>/&amp; construct is ever cut in half.
// Button gating is enforced deterministically in Go via buildPRDecisionKeyboard's strict state whitelist.
func FormatPRDecisionCardHTML(in PRCardInput) (string, map[string]any) {
	text, dropped := renderPRCardBody(in, prCardRuneLimit)
	if dropped {
		// Reserve room for the complete tail note and re-assemble from complete escaped
		// fragments so no <code>/<b>/&amp; construct is ever cut in half.
		text, _ = renderPRCardBody(in, prCardRuneLimit-len([]rune(prCardTruncationNote)))
		text += prCardTruncationNote
	}
	return text, buildPRDecisionKeyboard(in)
}

// renderPRCardBody assembles complete escaped HTML fragments within budget runes and reports
// whether any fragment was dropped due to the budget.
func renderPRCardBody(in PRCardInput, budget int) (string, bool) {
	var b strings.Builder
	used := 0
	dropped := false

	// appendPlain writes a complete, already-escaped HTML fragment only when the full
	// fragment fits in the remaining rune budget.
	appendPlain := func(fragment string) bool {
		n := len([]rune(fragment))
		if used+n > budget {
			dropped = true
			return false
		}
		b.WriteString(fragment)
		used += n
		return true
	}
	// appendText escapes untrusted plain text (truncating it first) and wraps it in
	// complete tags, never splitting a tag or HTML entity.
	appendText := func(prefix, text, suffix string, maxRunes int) bool {
		safe := html.EscapeString(truncateRunes(text, maxRunes))
		return appendPlain(prefix + safe + suffix)
	}
	writeChecklist := func(label string, items []string, _ string) {
		if len(items) == 0 {
			return
		}
		if !appendPlain(fmt.Sprintf("\n<b>%s（%d 项）</b>\n", label, len(items))) {
			return
		}
		max := len(items)
		if max > 8 {
			max = 8
		}
		for i := 0; i < max; i++ {
			clean := strings.TrimSpace(prCardItemPrefixRe.ReplaceAllString(strings.TrimSpace(items[i]), ""))
			if clean == "" {
				clean = strings.TrimSpace(items[i])
			}
			if !appendText("• ", clean, "\n", 180) {
				return
			}
		}
		if len(items) > max {
			appendPlain(fmt.Sprintf("… 另有 %d 项，详见完整报告附件\n", len(items)-max))
		}
	}
	renderBody(appendPlain, appendText, writeChecklist, in)
	return b.String(), dropped
}

func prCardSemverZH(semver string) string {
	switch strings.TrimSpace(strings.ToLower(semver)) {
	case "patch":
		return "补丁版"
	case "minor":
		return "小版本"
	case "major":
		return "大版本"
	case "skip_release":
		return "仅合入不发版"
	case "":
		return "补丁版"
	default:
		return semver
	}
}

func prCardTierZH(tier string) string {
	switch strings.ToUpper(strings.TrimSpace(tier)) {
	case "A":
		return "低风险"
	case "B":
		return "中风险"
	case "C":
		return "高风险"
	default:
		return tier
	}
}

func prCardVerdictZH(verdict string) string {
	switch strings.ToUpper(strings.TrimSpace(verdict)) {
	case "COMPLETED":
		return "通过"
	case "DEGRADED":
		return "异常降级（已自动拦截）"
	case "BLOCKED_PRE_GATE":
		return "前置拦截（触碰受保护文件）"
	default:
		return verdict
	}
}

// prCardShowsProposedSemver restricts the proposed-release label to states where a release
// decision is still possible; blocked/terminal/discovered states must not imply an upcoming release.
func prCardShowsProposedSemver(state string) bool {
	switch state {
	case "BLOCKED_PROTECTED_PATH", "BLOCKED", "REJECTED", "CLOSED_UPSTREAM", "DISCOVERED", "AWAITING_TG_ANSWER", "COMPLETED", "FAILED", "DEPLOYED":
		return false
	default:
		return true
	}
}

func renderBody(appendPlain func(string) bool, appendText func(string, string, string, int) bool,
	writeChecklist func(string, []string, string), in PRCardInput) {
	esc := html.EscapeString
	shortID := shortCardLabel(in.WorkflowID)
	statusBadge := "🟡 <b>正在自动审计</b>"
	switch in.State {
	case "DISCOVERED":
		statusBadge = "🔎 <b>已发现新合并请求</b>"
	case "AWAITING_TG_ANSWER":
		statusBadge = "💬 <b>等待你回复确认</b>"
	case "AWAITING_TG_DECISION":
		statusBadge = "🟢 <b>待你拍板</b>"
	case "PREPARING_WORKTREE", "PRE_GATE_CHECK", "AUDITING":
		statusBadge = "🟡 <b>正在自动审计</b>"
	case "REFINING":
		statusBadge = "🟡 <b>正在按意见复审</b>"
	case "APPROVED_QUEUED", "MERGING", "RELEASING", "DEPLOYING":
		statusBadge = "🚀 <b>正在合入与上线</b>"
	case "DEPLOYED":
		statusBadge = "🚀 <b>已上线部署</b>"
	case "BLOCKED_PROTECTED_PATH":
		statusBadge = "🔴 <b>已拦截·触碰受保护文件</b>"
	case "BLOCKED":
		statusBadge = "⛔ <b>已中止 / 阻塞</b>"
	case "REJECTED":
		statusBadge = "🗑 <b>已拒绝</b>"
	case "CLOSED_UPSTREAM":
		statusBadge = "🔕 <b>上游已关闭</b>"
	case "COMPLETED":
		statusBadge = "✅ <b>已完成</b>"
	case "FAILED":
		statusBadge = "❌ <b>执行失败</b>"
	}
	appendPlain(fmt.Sprintf("%s · <code>%s</code>（第 %d 版）\n", statusBadge, esc(shortID), in.Rev))
	authorTag := ""
	if in.IsExternal {
		authorTag = "（外部贡献者）"
	}
	appendPlain(fmt.Sprintf("📦 仓库 <code>%s</code> · PR #%d · 提交者 <code>%s</code>%s\n",
		esc(in.RepoName), in.PRNumber, esc(in.PRAuthor), authorTag))
	appendText("🔖 <b>标题：</b>", in.PRTitle, "\n", 160)
	appendPlain(fmt.Sprintf("🌿 提交 <code>%s</code> · 风险档位 <code>%s</code>",
		esc(truncateRunes(in.HeadSHA, 12)), esc(prCardTierZH(in.GateTier))))
	if prCardShowsProposedSemver(in.State) {
		appendPlain(fmt.Sprintf(" · 拟发版本 <code>%s</code>", esc(prCardSemverZH(in.ProposedSemver))))
	}
	if in.CostUSDMicros > 0 {
		appendPlain(fmt.Sprintf(" · 本次费用 <code>$%.4f</code>", float64(in.CostUSDMicros)/1_000_000.0))
	}
	appendPlain("\n")

	if summary := strings.TrimSpace(in.ExecutiveSummary); summary != "" {
		appendText("📝 <b>白话说明与建议</b>\n", summary, "\n\n", 700)
	}
	if in.ParseError {
		appendPlain("\n⛔ <b>审计报告无法解析（已自动按最保守方式拦截）</b>\n")
	}
	if len(in.ProtectedPathsHit) > 0 {
		appendText("\n🛡 <b>触碰的受保护文件：</b>", strings.Join(in.ProtectedPathsHit, "、"), "\n", 260)
	}
	if in.GoEvidenceSummary != "" {
		appendText("\n🔬 <b>自动化体检：</b>", in.GoEvidenceSummary, "\n", 500)
	}
	if in.ReviewerVerdict != "" {
		appendText("🧑‍🔬 <b>审查员：</b>", prCardVerdictZH(in.ReviewerVerdict), "\n", 300)
	}
	if in.OracleVerdict != "" {
		appendText("🔮 <b>红队复核：</b>", prCardVerdictZH(in.OracleVerdict), "\n", 300)
	}
	if visual := strings.TrimSpace(in.VisualSummary); visual != "" {
		appendText("🖼 <b>可视化预览：</b>", visual, "\n", 160)
	}
	writeChecklist("⛔ 必须先修（阻断合并）", in.MustFix, "MF")
	writeChecklist("⚠️ 非修故障改动（需确认是否接受）", in.NonBugfix, "NB")
	writeChecklist("🛠 建议优化", in.ShouldFix, "SF")
	writeChecklist("📥 后续备忘", in.ConsiderInbox, "C")
}

// buildPRDecisionKeyboard uses an explicit state whitelist. Any state outside the whitelist,
// including future states, renders NO buttons at all (fail-closed).
func buildPRDecisionKeyboard(in PRCardInput) map[string]any {
	cb := func(act, label string) TelegramInlineButton {
		return TelegramInlineButton{
			Text:         label,
			CallbackData: EncodeCompactCallback(act, in.WorkflowID, in.Rev),
		}
	}
	switch in.State {
	case "AWAITING_TG_DECISION":
		if in.ParseError || len(in.ProtectedPathsHit) > 0 {
			return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("px", "❌ 拒绝 / 忽略")}}}
		}
		if len(in.MustFix) > 0 {
			return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("pr", "✏️ 提修改意见"), cb("px", "❌ 拒绝")}}}
		}
		semver := prCardSemverZH(in.ProposedSemver)
		if len(in.NonBugfix) > 0 || len(in.ShouldFix) > 0 || len(in.ConsiderInbox) > 0 {
			// Waiver lists present: NO pa (Approve, Release & Deploy) button.
			return map[string]any{"inline_keyboard": [][]TelegramInlineButton{
				{cb("pw", "✅ 接受上述改动并上线"), cb("pm", "✅ 接受改动·仅合入")},
				{cb("pb", "🏷️ 版本："+semver), cb("pr", "✏️ 提修改意见"), cb("px", "❌ 拒绝")},
			}}
		}
		return map[string]any{"inline_keyboard": [][]TelegramInlineButton{
			{cb("pa", "🚀 批准并上线发版"), cb("pm", "🔀 仅合并代码"), cb("pb", "🏷️ 版本："+semver)},
			{cb("pr", "✏️ 提修改意见"), cb("px", "❌ 拒绝")},
		}}
	case "BLOCKED_PROTECTED_PATH":
		return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("px", "❌ 拒绝 / 忽略")}}}
	case "DEPLOYED":
		return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("pd", "⏪ 紧急回滚到旧版")}}}
	case "BLOCKED":
		if in.CanEmergencyRollback {
			return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("pd", "⏪ 紧急回滚到旧版")}}}
		}
		return nil
	case "PREPARING_WORKTREE", "PRE_GATE_CHECK", "AUDITING", "REFINING":
		return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("pk", "🛑 中止本次审计")}}}
	default:
		return nil
	}
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}
