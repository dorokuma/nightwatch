package delivery

import (
	"fmt"
	"html"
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
}

const prCardRuneLimit = 3700
const prCardTruncationNote = "\n\n… [truncated; full details in .md attachment]"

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
	writeChecklist := func(label string, items []string, prefix string) {
		if len(items) == 0 {
			return
		}
		if !appendPlain(fmt.Sprintf("\n<b>%s (%d)</b>\n", label, len(items))) {
			return
		}
		max := len(items)
		if max > 8 {
			max = 8
		}
		for i := 0; i < max; i++ {
			if !appendText(fmt.Sprintf("• <code>%s%d</code> ", prefix, i+1), items[i], "\n", 180) {
				return
			}
		}
		if len(items) > max {
			appendPlain(fmt.Sprintf("… +%d more (see .md attachment)\n", len(items)-max))
		}
	}
	renderBody(appendPlain, appendText, writeChecklist, in)
	return b.String(), dropped
}

func renderBody(appendPlain func(string) bool, appendText func(string, string, string, int) bool,
	writeChecklist func(string, []string, string), in PRCardInput) {
	esc := html.EscapeString
	shortID := shortCardLabel(in.WorkflowID)
	statusBadge := "🟡 <b>PR AUDIT</b>"
	switch in.State {
	case "AWAITING_TG_DECISION":
		statusBadge = "🟢 <b>PR READY FOR DECISION</b>"
	case "BLOCKED_PROTECTED_PATH":
		statusBadge = "🔴 <b>BLOCKED · PROTECTED PATH</b>"
	case "REJECTED":
		statusBadge = "🗑 <b>REJECTED</b>"
	case "CLOSED_UPSTREAM":
		statusBadge = "🔕 <b>CLOSED UPSTREAM</b>"
	case "COMPLETED":
		statusBadge = "✅ <b>COMPLETED</b>"
	}
	appendPlain(fmt.Sprintf("%s · <code>%s</code> (rev %d)\n", statusBadge, esc(shortID), in.Rev))
	appendPlain(fmt.Sprintf("📦 <code>%s</code> · PR #%d · Author <code>%s</code>", esc(in.RepoName), in.PRNumber, esc(in.PRAuthor)))
	if in.IsExternal {
		appendPlain(" · <b>EXTERNAL</b>")
	}
	appendPlain("\n")
	appendText("🔖 <b>Title:</b> ", in.PRTitle, "\n", 160)
	appendPlain(fmt.Sprintf("🌿 <code>%s</code> · Gate <code>%s</code> · Semver <code>%s</code> · Cost <code>$%.4f</code>\n",
		esc(truncateRunes(in.HeadSHA, 12)), esc(in.GateTier), esc(in.ProposedSemver), float64(in.CostUSDMicros)/1_000_000.0))
	if in.ParseError {
		appendPlain("\n⛔ <b>AUDIT REPORT UNPARSEABLE (FAIL-CLOSED)</b>\n")
	}
	if len(in.ProtectedPathsHit) > 0 {
		appendText("\n🛡 <b>Protected Paths Hit:</b> ", strings.Join(in.ProtectedPathsHit, ", "), "\n", 260)
	}
	if in.GoEvidenceSummary != "" {
		appendText("\n🔬 <b>Go Gate:</b> ", in.GoEvidenceSummary, "\n", 500)
	}
	if in.ReviewerVerdict != "" {
		appendText("🧑‍🔬 <b>Reviewer:</b> ", in.ReviewerVerdict, "\n", 300)
	}
	if in.OracleVerdict != "" {
		appendText("🔮 <b>Oracle:</b> ", in.OracleVerdict, "\n", 300)
	}
	writeChecklist("⛔ Must Fix", in.MustFix, "MF")
	writeChecklist("⚠️ Non-Bugfix / Scope", in.NonBugfix, "NB")
	writeChecklist("🛠 Should Fix", in.ShouldFix, "SF")
	writeChecklist("📥 Consider Inbox", in.ConsiderInbox, "C")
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
			return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("px", "❌ Reject / Ignore")}}}
		}
		if len(in.MustFix) > 0 {
			return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("pr", "✏️ Refine"), cb("px", "❌ Reject")}}}
		}
		semver := strings.TrimSpace(in.ProposedSemver)
		if semver == "" {
			semver = "patch"
		}
		if len(in.NonBugfix) > 0 || len(in.ShouldFix) > 0 || len(in.ConsiderInbox) > 0 {
			// Waiver lists present: NO pa (Approve, Release & Deploy) button.
			return map[string]any{"inline_keyboard": [][]TelegramInlineButton{
				{cb("pw", "✅ Accept Listed Items & Ship"), cb("pm", "✅ Accept Listed & Merge Only")},
				{cb("pb", "🏷️ Bump: "+semver), cb("pr", "✏️ Refine"), cb("px", "❌ Reject")},
			}}
		}
		return map[string]any{"inline_keyboard": [][]TelegramInlineButton{
			{cb("pa", "🚀 Approve, Release & Deploy"), cb("pm", "🔀 Merge Only"), cb("pb", "🏷️ Bump: "+semver)},
			{cb("pr", "✏️ Refine"), cb("px", "❌ Reject")},
		}}
	case "BLOCKED_PROTECTED_PATH":
		return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("px", "❌ Reject / Ignore")}}}
	case "DEPLOYED":
		return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("pd", "⏪ Emergency Rollback (pd)")}}}
	case "BLOCKED":
		if in.CanEmergencyRollback {
			return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("pd", "⏪ Emergency Rollback (pd)")}}}
		}
		return nil
	case "PREPARING_WORKTREE", "PRE_GATE_CHECK", "AUDITING", "REFINING":
		return map[string]any{"inline_keyboard": [][]TelegramInlineButton{{cb("pk", "🛑 Abort Audit")}}}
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
