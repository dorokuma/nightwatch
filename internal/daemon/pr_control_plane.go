package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/watcher"
)

// --- watcher.PRDiscoveryCallbacks implementation ---

func (s *Supervisor) OnPRDiscovered(ctx context.Context, pr watcher.DiscoveredPR) {
	nowMs := time.Now().UnixMilli()
	// "auto" stays empty here so UpsertPRWorkflow defaults to C until Phase 2B auto-tiering.
	gateTier := ""
	if repo, ok := s.cfg.RepoByID(pr.RepoID); ok {
		switch repo.Audit.GateTier {
		case "A", "B", "C":
			gateTier = repo.Audit.GateTier
		}
	}
	wf, drifted, err := s.store.UpsertPRWorkflow(store.PRWorkflow{
		RepoID:        pr.RepoID,
		PRNumber:      pr.PRNumber,
		RemoteRepo:    pr.RemoteRepo,
		PRTitle:       pr.PRTitle,
		PRAuthor:      pr.PRAuthor,
		PRAuthorAssoc: pr.PRAuthorAssoc,
		IsExternal:    pr.IsExternal,
		BaseBranch:    pr.BaseBranch,
		BaseSHA:       pr.BaseSHA,
		HeadBranch:    pr.HeadBranch,
		PRHeadSHA:     pr.HeadSHA,
		State:         store.PRStateDiscovered,
		GateTier:      gateTier,
	}, nowMs)
	if err != nil {
		return
	}
	if drifted {
		s.onPRHeadDrifted(ctx, wf)
		return
	}
	if wf.State == store.PRStateDiscovered && wf.TGThreadID == 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		s.ensurePRForumTopic(ctx, wf)
	}
}

func (s *Supervisor) OnPRClosedUpstream(_ context.Context, repoID string, prNumber int) {
	nowMs := time.Now().UnixMilli()
	wf, err := s.store.GetPRWorkflowByRepoPR(repoID, prNumber)
	if err != nil {
		return
	}
	// Only pre-ship open workflows may transition to CLOSED_UPSTREAM. Once a PR has entered
	// MERGING/RELEASING/DEPLOYING/DEPLOYED or post-ship BLOCKED, an upstream GitHub close
	// MUST NEVER overwrite it into terminal CLOSED_UPSTREAM, invalidate in-flight ship fencing,
	// or strip the operator's `pd` emergency rollback entry.
	canCloseUpstream := func(cur store.PRWorkflow) error {
		switch cur.State {
		case store.PRStateDiscovered,
			store.PRStatePreparingWorktree,
			store.PRStatePreGateCheck,
			store.PRStateAuditing,
			store.PRStateAwaitingTGAnswer,
			store.PRStateAwaitingTGDecision,
			store.PRStateRefining,
			store.PRStateApprovedQueued,
			store.PRStateBlockedProtected:
			return nil
		default:
			return fmt.Errorf("ignoring upstream PR close for state %s", cur.State)
		}
	}
	if _, err := s.store.ApplyPRDecisionCASWithGuard(wf.WorkflowID, wf.Rev, wf.PRHeadSHA,
		store.PRStateClosedUpstream, "", "", "", nowMs, canCloseUpstream); err != nil {
		return
	}
	s.schedulePRTopicClose(wf.WorkflowID, nowMs)
	if tc := s.telegramChannel(); tc != nil && wf.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		_ = tc.CloseForumTopic(context.Background(), tc.ChatID, wf.TGThreadID)
	}
}

func (s *Supervisor) onPRHeadDrifted(ctx context.Context, wf store.PRWorkflow) {
	_ = ctx
	if tc := s.telegramChannel(); tc != nil && wf.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		_ = tc.ReopenForumTopic(ctx, tc.ChatID, wf.TGThreadID)
		_, _ = tc.SendHTMLInThread(ctx, tc.ChatID, wf.TGThreadID,
			fmt.Sprintf("🔁 <b>Head-Drift detected</b> — PR #%d advanced to <code>%s</code>. Previous approvals and pending prompts were invalidated (rev %d).",
				wf.PRNumber, html.EscapeString(shortPRSHA(wf.PRHeadSHA)), wf.Rev), nil, true)
		s.sendCurrentPRCard(ctx, wf.WorkflowID, wf.TGThreadID)
	}
}

// schedulePRTopicClose sets the auto-close deadline ONLY after a PR enters a final/deployed state.
func (s *Supervisor) schedulePRTopicClose(wfID string, nowMs int64) {
	closeHours := s.cfg.Delivery.Telegram.CloseTopicAfterHours
	if closeHours <= 0 {
		closeHours = 24
	}
	dueMs := nowMs + int64(closeHours)*int64(time.Hour/time.Millisecond)
	_ = s.store.UpdatePRWorkflowTG(wfID, store.PRWorkflowTGUpdate{
		TopicCloseDueMs: &dueMs,
	}, nowMs)
}

func (s *Supervisor) ensurePRForumTopic(ctx context.Context, wf store.PRWorkflow) {
	tc := s.telegramChannel()
	if tc == nil || strings.TrimSpace(tc.ChatID) == "" {
		return
	}
	name := fmt.Sprintf("PR #%d %s", wf.PRNumber, truncateRunes(wf.PRTitle, 90))
	threadID, err := tc.CreateForumTopic(ctx, tc.ChatID, name)
	if err != nil {
		return
	}
	// DISCOVERED topics MUST NOT be scheduled for 24h auto-close.
	_ = s.store.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGChatID:   ptrInt64(parseChatID(tc.ChatID)),
		TGThreadID: &threadID,
	}, time.Now().UnixMilli())
	s.sendCurrentPRCard(ctx, wf.WorkflowID, threadID)
}

func (s *Supervisor) currentPRCardInput(wf store.PRWorkflow) delivery.PRCardInput {
	card := delivery.PRCardInput{
		WorkflowID:     wf.WorkflowID,
		Rev:            wf.Rev,
		PRNumber:       wf.PRNumber,
		PRTitle:        wf.PRTitle,
		PRAuthor:       wf.PRAuthor,
		IsExternal:     wf.IsExternal,
		HeadSHA:        wf.PRHeadSHA,
		GateTier:       wf.GateTier,
		State:          wf.State,
		ProposedSemver: wf.ProposedSemver,
		CostUSDMicros:  wf.CostUSDMicros,
	}
	repoName := wf.RepoID
	if repo, ok := s.cfg.RepoByID(wf.RepoID); ok {
		repoName = repo.Name
	}
	card.RepoName = repoName
	applyPRGateEvidence(&card, wf)
	if wf.State == store.PRStateBlocked {
		card.CanEmergencyRollback = s.hasLatestRestorableDeploySnapshot(wf)
	}
	return card
}

// applyPRGateEvidence parses AuditReportJSON and GoGateEvidenceJSON (the deterministic Go gate
// evidence source of truth) into a PRCardInput. Any non-empty but malformed JSON or field type
// mismatch is treated as FAIL-CLOSED, never as a clean card.
func applyPRGateEvidence(card *delivery.PRCardInput, wf store.PRWorkflow) {
	appendUnique := func(dst []string, items ...string) []string {
		for _, item := range items {
			if item == "" {
				continue
			}
			found := false
			for _, existing := range dst {
				if existing == item {
					found = true
					break
				}
			}
			if !found {
				dst = append(dst, item)
			}
		}
		return dst
	}
	if strings.TrimSpace(wf.AuditReportJSON) != "" {
		var report struct {
			GoEvidenceSummary string   `json:"go_evidence_summary"`
			ReviewerVerdict   string   `json:"reviewer_verdict"`
			OracleVerdict     string   `json:"oracle_verdict"`
			MustFix           []string `json:"must_fix"`
			NonBugfix         []string `json:"non_bugfix"`
			ShouldFix         []string `json:"should_fix"`
			ConsiderInbox     []string `json:"consider_inbox"`
			ProtectedPathsHit []string `json:"protected_paths_hit"`
		}
		if err := json.Unmarshal([]byte(wf.AuditReportJSON), &report); err != nil {
			card.ParseError = true
			card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, "audit report unparseable (fail-closed)")
		} else {
			card.MustFix = appendUnique(card.MustFix, report.MustFix...)
			card.NonBugfix = appendUnique(card.NonBugfix, report.NonBugfix...)
			card.ShouldFix = appendUnique(card.ShouldFix, report.ShouldFix...)
			card.ConsiderInbox = appendUnique(card.ConsiderInbox, report.ConsiderInbox...)
			card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, report.ProtectedPathsHit...)
			card.GoEvidenceSummary = report.GoEvidenceSummary
			card.ReviewerVerdict = report.ReviewerVerdict
			card.OracleVerdict = report.OracleVerdict
		}
	}
	if strings.TrimSpace(wf.GoGateEvidenceJSON) != "" {
		var evidence struct {
			ProtectedPathsHit []string `json:"protected_paths_hit"`
			VerifyPassed      *bool    `json:"verify_passed"`
			Summary           string   `json:"summary"`
		}
		if err := json.Unmarshal([]byte(wf.GoGateEvidenceJSON), &evidence); err != nil {
			card.ParseError = true
			card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, "go gate evidence unparseable (fail-closed)")
		} else {
			card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, evidence.ProtectedPathsHit...)
			if evidence.VerifyPassed != nil && !*evidence.VerifyPassed {
				card.MustFix = appendUnique(card.MustFix, "go gate verify_passed=false (fail-closed)")
			}
			if evidence.Summary != "" {
				if card.GoEvidenceSummary != "" {
					card.GoEvidenceSummary += " · " + evidence.Summary
				} else {
					card.GoEvidenceSummary = evidence.Summary
				}
			}
		}
	}
	if wf.State == store.PRStateBlockedProtected && len(card.ProtectedPathsHit) == 0 {
		card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, "protected control-plane path (fail-closed)")
	}
}

// prApprovalGuardError returns the fail-closed gate error for approval decisions (pa/pw/pm),
// or nil when every gate is satisfied. Used both for rendering and inside the CAS transaction.
func prApprovalGuardError(card delivery.PRCardInput, action string) error {
	if card.ParseError || card.State == store.PRStateBlockedProtected || len(card.ProtectedPathsHit) > 0 {
		return store.ErrPRWorkflowProtectedPathLocked
	}
	if len(card.MustFix) > 0 {
		return errors.New("must-fix findings block approval; use Refine (pr) or Reject (px)")
	}
	if action == "pa" && (len(card.NonBugfix) > 0 || len(card.ShouldFix) > 0 || len(card.ConsiderInbox) > 0) {
		return errors.New("listed waiver items require pw (Accept Listed Items & Ship), not pa")
	}
	return nil
}

// prApprovalStateGuard is executed inside ApplyPRDecisionCASWithGuard's single writer transaction,
// re-deriving all gate findings from the freshly-read workflow state to close the TOCTOU window.
func (s *Supervisor) prApprovalStateGuard(action string) func(cur store.PRWorkflow) error {
	return func(cur store.PRWorkflow) error {
		if cur.State != store.PRStateAwaitingTGDecision {
			return fmt.Errorf("PR workflow is in state %s (expected %s)", cur.State, store.PRStateAwaitingTGDecision)
		}
		card := s.currentPRCardInput(cur)
		return prApprovalGuardError(card, action)
	}
}

// prSemverChangeGuard blocks modifying proposed_semver when gate findings are unresolved.
func prSemverChangeGuard(cur store.PRWorkflow) error {
	if cur.State != store.PRStateAwaitingTGDecision {
		return fmt.Errorf("semver change requires %s (current: %s)", store.PRStateAwaitingTGDecision, cur.State)
	}
	card := delivery.PRCardInput{}
	applyPRGateEvidence(&card, cur)
	if card.ParseError || len(card.ProtectedPathsHit) > 0 || len(card.MustFix) > 0 {
		return errors.New("must-fix, protected-path or unparseable audit findings block semver changes; use Refine (pr) or Reject (px)")
	}
	return nil
}

// renderPRReportMarkdown turns an audit report JSON into a readable .md attachment.
// A dedicated markdown_report field always takes precedence over the structured JSON.
func renderPRReportMarkdown(report string) string {
	var payload map[string]any
	if err := json.Unmarshal([]byte(report), &payload); err != nil {
		return report
	}
	if md, ok := payload["markdown_report"].(string); ok && strings.TrimSpace(md) != "" {
		return md
	}
	var b strings.Builder
	for k, v := range payload {
		if k == "markdown_report" {
			continue
		}
		fmt.Fprintf(&b, "## %s\n", k)
		switch typed := v.(type) {
		case string:
			b.WriteString(strings.TrimSpace(typed) + "\n\n")
		case []any:
			for _, item := range typed {
				fmt.Fprintf(&b, "- %v\n", item)
			}
			b.WriteByte('\n')
		default:
			encoded, _ := json.MarshalIndent(v, "", "  ")
			b.WriteString(string(encoded) + "\n\n")
		}
	}
	return b.String()
}

func (s *Supervisor) sendCurrentPRCard(ctx context.Context, wfID string, threadID int64) {
	wf, err := s.store.GetPRWorkflowByID(wfID)
	if err != nil {
		return
	}
	tc := s.telegramChannel()
	if tc == nil || strings.TrimSpace(tc.ChatID) == "" {
		return
	}
	cardHTML, markup := delivery.FormatPRDecisionCardHTML(s.currentPRCardInput(wf))
	nowMs := time.Now().UnixMilli()
	var msgID int64
	if wf.TGDecisionMsgID > 0 {
		if err := tc.EditHTML(ctx, tc.ChatID, wf.TGDecisionMsgID, cardHTML, markup); err == nil {
			msgID = wf.TGDecisionMsgID
		}
	}
	if msgID == 0 {
		msgID, err = tc.SendHTMLInThread(ctx, tc.ChatID, threadID, cardHTML, markup, false)
		if err == nil && msgID > 0 {
			_ = s.store.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
				TGDecisionMsgID: &msgID,
			}, nowMs)
		}
	}
	if wf.TGReportDocMsgID == 0 && len(strings.TrimSpace(wf.AuditReportJSON)) > 200 {
		filename := fmt.Sprintf("pr-%d-%s-audit.md", wf.PRNumber, shortPRSHA(wf.PRHeadSHA))
		docID, err := tc.SendDocumentInThread(ctx, tc.ChatID, threadID, filename,
			[]byte(renderPRReportMarkdown(wf.AuditReportJSON)),
			fmt.Sprintf("📄 Full audit report for PR #%d", wf.PRNumber), true)
		if err == nil && docID > 0 {
			_ = s.store.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
				TGReportDocMsgID: &docID,
			}, nowMs)
		}
	}
}

// --- delivery.TelegramPRBotCallbacks implementation ---

func nextPRSemver(current string) string {
	switch strings.TrimSpace(current) {
	case "":
		// Empty proposed semver is treated as patch, so the next bump is minor.
		return "minor"
	case "patch":
		return "minor"
	case "minor":
		return "major"
	case "major":
		return "skip_release"
	default:
		return "patch"
	}
}

// buildPRWaiverDecisionJSON builds the accepted waiver decision record stored in waiver_decision_json.
func buildPRWaiverDecisionJSON(card delivery.PRCardInput, actor, action string, nowMs int64) string {
	softwareNow := nowMs
	if softwareNow <= 0 {
		softwareNow = time.Now().UnixMilli()
	}
	rec := map[string]any{
		"actor":          actor,
		"action":         action,
		"rev":            card.Rev,
		"head_sha":       card.HeadSHA,
		"non_bugfix":     card.NonBugfix,
		"should_fix":     card.ShouldFix,
		"consider_inbox": card.ConsiderInbox,
		"accepted_at_ms": softwareNow,
	}
	encoded, _ := json.Marshal(rec)
	return string(encoded)
}

func (s *Supervisor) PRDecisionFromTelegram(ctx context.Context, action, wfSuffix string, rev int, actor string) (string, error) {
	wf, err := s.store.GetPRWorkflowBySuffix(wfSuffix)
	if err != nil {
		return "", err
	}
	nowMs := time.Now().UnixMilli()
	switch action {
	case "pa", "pw", "pm":
		// Pre-check for clear error messages; the authoritative gate re-runs inside the
		// single writer transaction via ApplyPRDecisionCASWithGuard to close TOCTOU.
		card := s.currentPRCardInput(wf)
		if err := prApprovalGuardError(card, action); err != nil {
			return "", err
		}
		waiverJSON := ""
		proposedSemver := ""
		if action == "pw" || (action == "pm" && (len(card.NonBugfix) > 0 || len(card.ShouldFix) > 0 || len(card.ConsiderInbox) > 0)) {
			waiverJSON = buildPRWaiverDecisionJSON(card, actor, action, nowMs)
		}
		if action == "pm" {
			proposedSemver = "skip_release"
		}
		updated, err := s.store.ApplyPRDecisionCASWithGuard(wf.WorkflowID, rev, wf.PRHeadSHA,
			store.PRStateApprovedQueued, wf.PRHeadSHA, waiverJSON, proposedSemver, nowMs,
			s.prApprovalStateGuard(action))
		if err != nil {
			return "", err
		}
		// APPROVED_QUEUED is NOT a terminal/deployed state: never schedule 24h topic close here.
		if err := s.store.UpdatePRWorkflowTG(updated.WorkflowID, store.PRWorkflowTGUpdate{
			TopicCloseDueMs: ptrInt64(0),
		}, nowMs); err != nil {
			return "", err
		}
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		if action == "pa" || action == "pw" {
			return fmt.Sprintf("✅ Approved PR #%d (rev %d) for merge, release & deploy by %s", updated.PRNumber, updated.Rev, actor), nil
		}
		return fmt.Sprintf("🔀 Approved PR #%d (rev %d) merge-only by %s", updated.PRNumber, updated.Rev, actor), nil

	case "pb":
		if err := prSemverChangeGuard(wf); err != nil {
			return "", err
		}
		wantSemver := nextPRSemver(wf.ProposedSemver)
		updated, err := s.store.ApplyPRDecisionCASWithGuard(wf.WorkflowID, rev, wf.PRHeadSHA,
			wf.State, wf.ApprovedHeadSHA, "", wantSemver, nowMs, prSemverChangeGuard)
		if err != nil {
			return "", err
		}
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		return fmt.Sprintf("🏷️ Semver bump confirmed for PR #%d (rev %d)", updated.PRNumber, updated.Rev), nil

	case "px":
		updated, err := s.store.ApplyPRDecisionCAS(wf.WorkflowID, rev, wf.PRHeadSHA, store.PRStateRejected, "", "", "", nowMs)
		if err != nil {
			return "", err
		}
		_, _ = s.store.SupersedePromptsForTarget("pr_workflow", updated.WorkflowID, nowMs)
		s.schedulePRTopicClose(updated.WorkflowID, nowMs)
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		return fmt.Sprintf("❌ Rejected PR #%d (rev %d) by %s", updated.PRNumber, updated.Rev, actor), nil

	case "pk":
		switch wf.State {
		case store.PRStatePreparingWorktree, store.PRStatePreGateCheck, store.PRStateAuditing, store.PRStateRefining:
		default:
			return "", fmt.Errorf("abort active PR audit is only valid in active audit states (current: %s)", wf.State)
		}
		updated, err := s.store.ApplyPRDecisionCAS(wf.WorkflowID, rev, wf.PRHeadSHA, store.PRStateBlocked, "", "", "", nowMs)
		if err != nil {
			return "", err
		}
		_, _ = s.store.SupersedePromptsForTarget("pr_workflow", updated.WorkflowID, nowMs)
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		return fmt.Sprintf("🛑 Aborted active PR audit for PR #%d (rev %d) by %s", updated.PRNumber, updated.Rev, actor), nil

	case "pd":
		switch wf.State {
		case store.PRStateDeployed, store.PRStateBlocked:
		default:
			return "", fmt.Errorf("emergency rollback is only valid for DEPLOYED or post-swap BLOCKED workflows (current: %s)", wf.State)
		}
		if rev != wf.Rev {
			return "", store.ErrRevMismatch
		}
		_, _ = s.store.SupersedePromptsForTarget("pr_workflow", wf.WorkflowID, nowMs)
		return s.EmergencyRollbackPR(ctx, wf, actor)

	case "pr":
		if wf.State != store.PRStateAwaitingTGDecision {
			return "", fmt.Errorf("refine (pr) requires %s (current: %s)", store.PRStateAwaitingTGDecision, wf.State)
		}
		if rev != wf.Rev {
			return "", store.ErrRevMismatch
		}
		return s.promptPRRefine(ctx, wf, rev, actor, "")
	default:
		return "", fmt.Errorf("unsupported PR action %q", action)
	}
}

func (s *Supervisor) applyPRBump(ctx context.Context, wf store.PRWorkflow, target string, nowMs int64) (string, error) {
	want := strings.ToLower(strings.TrimSpace(target))
	switch want {
	case "patch", "minor", "major", "skip_release":
		if err := prSemverChangeGuard(wf); err != nil {
			return "⚠️ " + err.Error(), nil
		}
		updated, err := s.store.ApplyPRDecisionCASWithGuard(wf.WorkflowID, wf.Rev, wf.PRHeadSHA,
			wf.State, wf.ApprovedHeadSHA, "", want, nowMs, prSemverChangeGuard)
		if err != nil {
			return "", err
		}
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		return fmt.Sprintf("🏷️ Bumped to <code>%s</code> (rev %d)", html.EscapeString(want), updated.Rev), nil
	default:
		return "Usage: <code>/bump patch|minor|major|skip_release</code>", nil
	}
}

func (s *Supervisor) promptPRRefine(ctx context.Context, wf store.PRWorkflow, rev int, actor, feedback string) (string, error) {
	nowMs := time.Now().UnixMilli()
	if feedback != "" {
		// NEVER overwrite AuditReportJSON (would erase MustFix/ProtectedPathsHit and bypass gates).
		// Append a structured message to MessagesJSON instead, and transition to REFINING.
		var messages []map[string]any
		if strings.TrimSpace(wf.MessagesJSON) != "" {
			_ = json.Unmarshal([]byte(wf.MessagesJSON), &messages)
		}
		messages = append(messages, map[string]any{
			"role":  "user",
			"actor": actor,
			"text":  feedback,
			"ts_ms": nowMs,
		})
		encoded, err := json.Marshal(messages)
		if err != nil {
			return "", err
		}
		patch := store.PRWorkflowAuditPatch{MessagesJSON: ptrString(string(encoded))}
		if err := s.store.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, patch, nowMs); err != nil {
			return "", err
		}
		finalRev := rev
		if wf.State == store.PRStateAwaitingTGDecision {
			updated, err := s.store.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, wf.PRHeadSHA, store.PRStateRefining, "", "", "", nowMs)
			if err != nil {
				return "", err
			}
			finalRev = updated.Rev
			// Invalidate the old card's decision buttons immediately by refreshing in place.
			s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		}
		// Guidance was recorded immediately: do NOT create a stale pending prompt with the old rev.
		return fmt.Sprintf("✏️ Refinement guidance recorded for PR #%d (rev %d)", wf.PRNumber, finalRev), nil
	}
	tc := s.telegramChannel()
	chatID := ""
	if tc != nil {
		chatID = tc.ChatID
	}
	var promptMsgID int64
	if tc != nil && wf.TGThreadID > 0 {
		// Send the ForceReply prompt first so the persisted prompt_msg_id matches the real
		// Telegram message_id; Reply-to-message routing then hits this exact prompt.
		id, sendErr := tc.SendHTMLInThread(ctx, tc.ChatID, wf.TGThreadID,
			fmt.Sprintf("✏️ <b>Refine requested</b> for PR #%d (rev %d). Reply in this topic with your guidance.", wf.PRNumber, rev),
			map[string]any{"force_reply": true}, false)
		if sendErr != nil {
			return "", fmt.Errorf("send refine prompt: %w", sendErr)
		}
		if id > 0 {
			promptMsgID = id
		}
	}
	_, err := s.store.CreatePendingPrompt(store.PendingPrompt{
		TGChatID:        parseChatID(chatID),
		TGThreadID:      wf.TGThreadID,
		TGUserID:        parseActorID(actor),
		PromptMsgID:     promptMsgID,
		TargetKind:      "pr_workflow",
		TargetID:        wf.WorkflowID,
		ExpectedRev:     rev,
		ExpectedHeadSHA: wf.PRHeadSHA,
		Status:          store.PRPromptStatusPending,
		ExpiresAtMs:     nowMs + 30*int64(time.Minute/time.Millisecond),
		CreatedAtMs:     nowMs,
	}, nowMs)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("✏️ Pending refinement prompt saved for PR #%d (rev %d)", wf.PRNumber, rev), nil
}

func (s *Supervisor) PRListFromTelegram(_ context.Context, _ string, _ int64, _ string) (string, error) {
	wfs, err := s.store.ListPRWorkflows("ALL", 20)
	if err != nil {
		return "", err
	}
	if len(wfs) == 0 {
		return "✨ <b>No PR workflows yet.</b>", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📋 <b>Active PR Workflows (%d)</b>\n", len(wfs))
	for _, wf := range wfs {
		fmt.Fprintf(&b, "• PR #%d <code>%s</code> · <code>%s</code> · rev %d · %s\n",
			wf.PRNumber, html.EscapeString(shortCardLabel(wf.WorkflowID)),
			html.EscapeString(truncateRunes(wf.PRTitle, 60)), wf.Rev, html.EscapeString(wf.State))
	}
	return b.String(), nil
}

func (s *Supervisor) PRTextFromTelegram(ctx context.Context, chatID string, threadID int64, userID int64, actor, text string, replyToMsgID int64) (string, error) {
	nowMs := time.Now().UnixMilli()
	// 1. SQLite-backed pending prompts survive daemon restarts (ForceReply recovery).
	// Slash commands always take precedence and are NEVER consumed as refinement guidance.
	var prompt store.PendingPrompt
	var pErr error
	if !strings.HasPrefix(strings.TrimSpace(text), "/") {
		if replyToMsgID > 0 {
			prompt, pErr = s.store.FindActivePendingPromptByReply(chatID, userID, replyToMsgID, nowMs)
		} else {
			prompt, pErr = s.store.FindActivePendingPromptByThread(chatID, userID, threadID, nowMs)
		}
		if pErr == nil {
			wf, wfErr := s.store.GetPRWorkflowByID(prompt.TargetID)
			if wfErr == nil && wf.Rev == prompt.ExpectedRev && wf.PRHeadSHA == prompt.ExpectedHeadSHA {
				_, _ = s.store.ConsumePendingPrompt(prompt.PromptID, nowMs)
				return s.promptPRRefine(ctx, wf, wf.Rev, actor, strings.TrimSpace(text))
			}
		}
	}

	wf, err := s.store.GetPRWorkflowByThread(parseChatID(chatID), threadID)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return "", nil
	}
	cmd := strings.ToLower(fields[0])
	rest := ""
	if len(fields) > 1 {
		rest = strings.TrimSpace(strings.Join(fields[1:], " "))
	}
	switch cmd {
	case "/approve":
		wantRev, pErr := strconv.Atoi(rest)
		if rest == "" || pErr != nil || wantRev < 0 {
			return "Usage: /approve <rev>", nil
		}
		cardForApprove := s.currentPRCardInput(wf)
		if cardForApprove.ParseError || len(cardForApprove.ProtectedPathsHit) > 0 || len(cardForApprove.MustFix) > 0 ||
			len(cardForApprove.NonBugfix) > 0 || len(cardForApprove.ShouldFix) > 0 || len(cardForApprove.ConsiderInbox) > 0 {
			return "⚠️ Approval blocked by gate findings or waiver list; use the card's corresponding button instead.", nil
		}
		return s.PRDecisionFromTelegram(ctx, "pa", wf.WorkflowID, wantRev, actor)
	case "/reject":
		return s.PRDecisionFromTelegram(ctx, "px", wf.WorkflowID, wf.Rev, actor)
	case "/bump":
		return s.applyPRBump(ctx, wf, rest, nowMs)
	case "/prs":
		return s.PRListFromTelegram(ctx, chatID, threadID, actor)
	}

	// 2. Isolated natural-language intent classification (NO PR title/body/diff/author fields).
	card := s.currentPRCardInput(wf)
	intent := delivery.RulePRIntentClassifier{}.Classify(delivery.PRClassifierInput{
		UserText:           text,
		WorkflowRev:        wf.Rev,
		ProposedSemver:     wf.ProposedSemver,
		HasMustFix:         len(card.MustFix) > 0,
		HasListedWaivers:   len(card.NonBugfix) > 0 || len(card.ShouldFix) > 0 || len(card.ConsiderInbox) > 0,
		IsBlockedProtected: len(card.ProtectedPathsHit) > 0 || wf.State == store.PRStateBlockedProtected,
		State:              wf.State,
	})
	wfSuffix := wf.WorkflowID
	hasWaivers := len(card.NonBugfix) > 0 || len(card.ShouldFix) > 0 || len(card.ConsiderInbox) > 0
	switch {
	case intent == delivery.PRIntentApproveRelease || intent == delivery.PRIntentMergeOnly:
		if card.ParseError || len(card.ProtectedPathsHit) > 0 || wf.State == store.PRStateBlockedProtected || len(card.MustFix) > 0 {
			return "⛔ Approval blocked by protected-path or must-fix findings; use the card's buttons instead.", nil
		}
		// Approval intent NEVER transitions state directly: emit a prefilled 1-tap confirmation button.
		text, markup := delivery.BuildConfirmApproveButton(wfSuffix, wf.Rev, wf.ProposedSemver,
			hasWaivers, intent == delivery.PRIntentMergeOnly)
		if tc := s.telegramChannel(); tc != nil && wf.TGThreadID > 0 {
			_, _ = tc.SendHTMLInThread(ctx, tc.ChatID, wf.TGThreadID, text, markup, false)
		}
		return text, nil
	case strings.HasPrefix(string(intent), "BUMP:"):
		return s.applyPRBump(ctx, wf, strings.TrimPrefix(string(intent), "BUMP:"), nowMs)
	case intent == delivery.PRIntentReject:
		text, markup := delivery.BuildConfirmRejectButton(wfSuffix, wf.Rev)
		if tc := s.telegramChannel(); tc != nil && wf.TGThreadID > 0 {
			_, _ = tc.SendHTMLInThread(ctx, tc.ChatID, wf.TGThreadID, text, markup, false)
		}
		return text, nil
	case intent == delivery.PRIntentAsk:
		// Strictly read-only: NEVER write MessagesJSON, NEVER transition to REFINING,
		// NEVER bump rev or invalidate existing card buttons.
		return fmt.Sprintf("ℹ️ <b>PR #%d</b> · state <code>%s</code> · gate <code>%s</code> · rev <code>%d</code> · must-fix %d · protected %d · waiver items %d. Use the card buttons to decide.",
			wf.PRNumber, html.EscapeString(wf.State), html.EscapeString(wf.GateTier), wf.Rev,
			len(card.MustFix), len(card.ProtectedPathsHit), len(card.NonBugfix)+len(card.ShouldFix)+len(card.ConsiderInbox)), nil
	case intent == delivery.PRIntentRefine:
		return s.promptPRRefine(ctx, wf, wf.Rev, actor, text)
	default:
		return "🤔 Could not classify that as a PR action. Use /approve, /reject, /bump, or reply to a refinement prompt.", nil
	}
}

// HasPRContextInThread reports whether a Forum Topic owns a PR workflow or an active
// refinement prompt for this user. Topics without PR context fall through to v0.1 routing.
func (s *Supervisor) HasPRContextInThread(chatID string, threadID int64, userID int64, replyToMsgID int64) bool {
	if threadID <= 0 {
		return false
	}
	if _, err := s.store.GetPRWorkflowByThread(parseChatID(chatID), threadID); err == nil {
		return true
	}
	nowMs := time.Now().UnixMilli()
	var p store.PendingPrompt
	var err error
	if replyToMsgID > 0 {
		p, err = s.store.FindActivePendingPromptByReply(chatID, userID, replyToMsgID, nowMs)
	} else {
		p, err = s.store.FindActivePendingPromptByThread(chatID, userID, threadID, nowMs)
	}
	return err == nil && p.TargetKind == "pr_workflow"
}

// startPRTopicCloseLoop performs 24h Forum Topic auto-close sweeps every 5 minutes
// until ctx cancellation. Head-Drift is handled event-driven by OnPRDiscovered, not by this loop.
func (s *Supervisor) startPRTopicCloseLoop(ctx context.Context) {
	period := 5 * time.Minute
	go func() {
		t := time.NewTicker(period)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.SweepPRTopicClose(ctx)
			}
		}
	}()
}

// SweepPRTopicClose closes Forum Topics whose 24h deadline has elapsed.
func (s *Supervisor) SweepPRTopicClose(ctx context.Context) {
	nowMs := time.Now().UnixMilli()
	due, err := s.store.ListPRWorkflowsDueForTopicClose(nowMs, 50)
	if err == nil {
		tc := s.telegramChannel()
		for _, wf := range due {
			if tc != nil && s.cfg.Delivery.Telegram.ForumTopicsEnabled && wf.TGThreadID > 0 {
				_ = tc.CloseForumTopic(ctx, tc.ChatID, wf.TGThreadID)
			}
			_ = s.store.MarkPRWorkflowTopicClosed(wf.WorkflowID, nowMs)
		}
	}
}

func parseChatID(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func parseActorID(actor string) int64 {
	parts := strings.Split(strings.TrimSpace(actor), ":")
	if len(parts) == 0 {
		return 0
	}
	n, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	return n
}

func ptrInt64(v int64) *int64    { return &v }
func ptrString(v string) *string { return &v }

func shortPRSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func shortCardLabel(id string) string {
	if len(id) > 16 {
		return id[len(id)-16:]
	}
	return id
}

func truncateRunes(s string, max int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max])
}
