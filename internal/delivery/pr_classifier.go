package delivery

import (
	"regexp"
	"strings"
)

var (
	// Explicit bump phrases that are never matched as loose substrings.
	bumpSkipPhraseRe = regexp.MustCompile(`(?i)(?:skip[_ ]release|no[_ ]release|不发版|不发布|跳过发版)`)
	// Standalone whole-word bump tokens (major/minor/patch) or explicit version phrases.
	bumpWholeWordRe = regexp.MustCompile(`(?i)(?:\b(?:major|minor|patch)\b|major[_ ]version|minor[_ ]version|patch[_ ]version|大版本|次版本|补丁版本)`)
	// Word-boundary REFINED terms to prevent "unchanged" from matching "change".
	refineWordRe   = regexp.MustCompile(`(?i)(\b(?:refine|revise|change|rework)\b|fix this|返修|修改|重做|改一下)`)
	questionWordRe = regexp.MustCompile(`(?i)(\b(?:why|what|how|explain|detail|should|could|would)\b|吗|么|呢|什么|为什么|怎么|是否|如何|要不要|能不能|可不可以|行不行)`)
)

// PRClassifierInput is the ONLY context visible to the PR natural-language intent classifier.
// By construction it contains NO PR title/body/diff/author fields: untrusted PR content can
// never reach the intent decision path (isolation boundary against prompt injection).
type PRClassifierInput struct {
	UserText           string
	WorkflowRev        int
	ProposedSemver     string
	HasMustFix         bool
	HasListedWaivers   bool
	IsBlockedProtected bool
	State              string
}

// PRIntent is one of the deterministic natural-language intents recognized from allowed-user text.
type PRIntent string

const (
	PRIntentApproveRelease PRIntent = "APPROVE_RELEASE"
	PRIntentMergeOnly      PRIntent = "MERGE_ONLY"
	PRIntentBump           PRIntent = "BUMP"
	PRIntentReject         PRIntent = "REJECT"
	PRIntentRefine         PRIntent = "REFINE"
	PRIntentAsk            PRIntent = "ASK"
	PRIntentUnknown        PRIntent = "UNKNOWN"
)

// PRIntentClassifier maps allowed-user free text to a gated PR control-plane intent.
type PRIntentClassifier interface {
	Classify(in PRClassifierInput) PRIntent
}

// RulePRIntentClassifier is the deterministic zero-LLM default implementation.
// It supports Chinese and English natural language without ever reading PR content.
type RulePRIntentClassifier struct{}

func (RulePRIntentClassifier) Classify(in PRClassifierInput) PRIntent {
	text := strings.ToLower(strings.TrimSpace(in.UserText))
	if text == "" {
		return PRIntentUnknown
	}
	has := func(terms ...string) bool {
		for _, term := range terms {
			if strings.Contains(text, term) {
				return true
			}
		}
		return false
	}
	// Questions take precedence over loose keyword matches (e.g. "should I bump major?"
	// or "这个 patch 需要批准吗?" must be ASK, never BUMP:major or an approval intent).
	// Only line-start-anchored explicit commands may override a question.
	isExplicitCommand := strings.HasPrefix(text, "/") ||
		strings.HasPrefix(text, "bump ") || strings.HasPrefix(text, "bump:") ||
		strings.HasPrefix(text, "skip_release") || strings.HasPrefix(text, "skip release") ||
		strings.HasPrefix(text, "不发版") || strings.HasPrefix(text, "不发布") || strings.HasPrefix(text, "跳过发版")
	isQuestion := strings.ContainsAny(text, "?？") || questionWordRe.MatchString(text)
	if isQuestion && !isExplicitCommand {
		return PRIntentAsk
	}
	// Explicit version bump / skip release phrases or standalone whole-word bump tokens.
	switch {
	case bumpSkipPhraseRe.MatchString(text):
		return bumpIntent("skip_release")
	case bumpWholeWordRe.MatchString(text):
		switch {
		case containsWholeWord(text, "major"), has("大版本"):
			return bumpIntent("major")
		case containsWholeWord(text, "minor"), has("次版本"):
			return bumpIntent("minor")
		case containsWholeWord(text, "patch"), has("补丁版本"):
			return bumpIntent("patch")
		}
	}
	if has("reject", "ignore", "close", "abort", "deny", "拒绝", "忽略", "关闭", "不要", "驳回") {
		return PRIntentReject
	}
	if refineWordRe.MatchString(text) {
		return PRIntentRefine
	}
	if has("merge only", "just merge", "merge without", "只合并", "仅合并", "只合入", "仅合入") {
		return PRIntentMergeOnly
	}
	if has("approve", "release", "deploy", "ship", "lgtm", "批准", "通过", "合入发版", "发布", "放行", "合入并发布", "同意") {
		return PRIntentApproveRelease
	}
	if isQuestion {
		return PRIntentAsk
	}
	return PRIntentUnknown
}

// containsWholeWord matches an ASCII word only at independent word boundaries so
// "unchanged" or "dispatcher" can never match "change" or "patch".
// pos is an absolute offset into text and always advances strictly monotonically.
func containsWholeWord(text, word string) bool {
	if word == "" {
		return false
	}
	for pos := 0; pos < len(text); {
		rel := strings.Index(text[pos:], word)
		if rel < 0 {
			return false
		}
		idx := pos + rel
		end := idx + len(word)
		leftOK := idx == 0 || !isASCIIWordByte(text[idx-1])
		rightOK := end == len(text) || !isASCIIWordByte(text[end])
		if leftOK && rightOK {
			return true
		}
		pos = idx + 1
	}
	return false
}

func isASCIIWordByte(b byte) bool {
	return b < 0x80 && ((b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_')
}

func bumpIntent(target string) PRIntent {
	return PRIntent("BUMP:" + target)
}

// BuildConfirmApproveButton converts an approval intent into a prefilled 1-tap Inline confirmation
// button. It NEVER mutates workflow state; the user must tap the callback to trigger CAS transition.
func BuildConfirmApproveButton(wfID string, rev int, proposedSemver string, hasWaivers bool, mergeOnly bool) (string, map[string]any) {
	semver := strings.TrimSpace(proposedSemver)
	if semver == "" {
		semver = "patch"
	}
	act := "pa"
	label := "🚀 Confirm Approve, Release & Deploy (" + semver + ")"
	if mergeOnly {
		act = "pm"
		if hasWaivers {
			label = "✅ Confirm Accept Listed & Merge Only"
		} else {
			label = "🔀 Confirm Merge Only"
		}
	} else if hasWaivers {
		act = "pw"
		label = "✅ Confirm Accept Listed Items & Ship (" + semver + ")"
	}
	text := "⚠️ <b>Confirm PR decision</b> (rev <code>" + itoa(rev) + "</code>) — tap the prefilled button below to apply."
	return text, map[string]any{"inline_keyboard": [][]TelegramInlineButton{
		{{Text: label, CallbackData: EncodeCompactCallback(act, wfID, rev)}},
	}}
}

// BuildConfirmRejectButton converts a natural-language reject intent into a 1-tap
// confirmation button so free text can never permanently reject a PR by accident.
func BuildConfirmRejectButton(wfID string, rev int) (string, map[string]any) {
	text := "⚠️ <b>Confirm PR rejection</b> (rev <code>" + itoa(rev) + "</code>) — tap the prefilled button below to reject this PR."
	return text, map[string]any{"inline_keyboard": [][]TelegramInlineButton{
		{{Text: "❌ Confirm Reject PR", CallbackData: EncodeCompactCallback("px", wfID, rev)}},
	}}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
