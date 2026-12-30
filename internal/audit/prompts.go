package audit

import (
	"encoding/json"
	"strings"

	"github.com/dorokuma/nightwatch/internal/gate"
)

// FallbackReviewerContract is used when /root/.pig/agent/agents/reviewer.md is absent.
const FallbackReviewerContract = `You are Nightwatch's read-only PR reviewer. Inspect the staged worktree under /work.
Return a compact structured assessment:
- verdict: APPROVE | CHANGES_REQUESTED
- must_fix: concrete correctness/regression/security defects (empty if none)
- should_fix: non-blocking improvements
- consider_inbox: observations worth recording
- non_bugfix: new features/UI/style/layout/refactor/performance items requiring human waiver
Never modify files. Never claim a verification gate passed unless you observed its exit code 0.`

// FallbackOracleContract is used when /root/.pig/agent/agents/oracle.md is absent.
const FallbackOracleContract = `You are Nightwatch's read-only adversarial PR oracle for high-risk (Tier C) changes.
Scrutinize the staged worktree under /work for security boundaries, concurrency races,
credential leakage, protected-path tampering, and behavioral regressions.
Return structured findings: must_fix, should_fix, consider_inbox, non_bugfix, verdict.
Treat deterministic Go gate evidence as authoritative; never override a failing gate.`

// ReviewerPrompt builds the role prompt with the host role contract when available.
func ReviewerPrompt(contract string, tier, title, diff string) string {
	if contract == "" {
		contract = FallbackReviewerContract
	}
	return contract + "\n\n[AUDIT_TIER] " + tier + "\n[PR_TITLE] " + title + "\n[UNIFIED_DIFF]\n" + truncateAudit(diff, 16000) +
		"\n\nJSON response keys: verdict, must_fix, should_fix, consider_inbox, non_bugfix."
}

// OraclePrompt builds the Tier C adversarial role prompt.
func OraclePrompt(contract string, tier, title, diff string) string {
	if contract == "" {
		contract = FallbackOracleContract
	}
	return contract + "\n\n[AUDIT_TIER] " + tier + "\n[PR_TITLE] " + title + "\n[UNIFIED_DIFF]\n" + truncateAudit(diff, 16000) +
		"\n\nJSON response keys: verdict, must_fix, should_fix, consider_inbox, non_bugfix."
}

func truncateAudit(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "\n...[TRUNCATED]..."
}

// FormatRefineNotes renders scrubbed, bounded operator refine notes from wf.MessagesJSON.
func FormatRefineNotes(messagesJSON string, secrets []string) string {
	raw := strings.TrimSpace(messagesJSON)
	if raw == "" || raw == "[]" {
		return ""
	}
	var entries []map[string]any
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return ""
	}
	var lines []string
	for _, e := range entries {
		text, _ := e["text"].(string)
		text = strings.TrimSpace(gate.ScrubSecrets(text, secrets))
		if text == "" {
			continue
		}
		lines = append(lines, "- "+text)
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n[OPERATOR_REFINE_NOTES]\n" + truncateAudit(strings.Join(lines, "\n"), 2000)
}

// LoadRoleContract reads a host-side role contract file, returning "" when absent.
func LoadRoleContract(role string) string {
	path := "/root/.pig/agent/agents/" + role + ".md"
	data, err := readHostFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}
