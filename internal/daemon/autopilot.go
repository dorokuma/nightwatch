package daemon

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/playbook"
	"github.com/dorokuma/nightwatch/internal/policy"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

// SetReviewer injects a custom independent read-only Adversarial Diff Reviewer (useful for tests or custom critics).
func (s *Supervisor) SetReviewer(r agent.Reviewer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviewer = r
}

func (s *Supervisor) getReviewer() agent.Reviewer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reviewer
}

// getReviewerForRepo returns a reviewer appropriate for rc. If a custom reviewer was injected via
// SetReviewer it is honored; otherwise a per-repo reviewer is lazily created and cached by repoID
// so per-repo reviewer_enabled=true works even when global reviewer_enabled=false.
func (s *Supervisor) getReviewerForRepo(rc config.Config) agent.Reviewer {
	s.reviewersMu.Lock()
	defer s.reviewersMu.Unlock()
	if !rc.Autopilot.ReviewerEnabled {
		return nil
	}
	if s.reviewer != nil {
		return s.reviewer
	}
	repoID := rc.RepoID()
	if rev, ok := s.reviewers[repoID]; ok {
		return rev
	}
	rev, err := agent.NewReviewerFromConfig(rc)
	if err != nil || rev == nil {
		return s.reviewer
	}
	if s.reviewers == nil {
		s.reviewers = make(map[string]agent.Reviewer)
	}
	s.reviewers[repoID] = rev
	return rev
}

// SetPRPublisher injects a custom PRPublisher (defaults to worktree.GHPRPublisher using `gh pr create`).
func (s *Supervisor) SetPRPublisher(p worktree.PRPublisher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prPublisher = p
}

func (s *Supervisor) getPRPublisher() worktree.PRPublisher {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prPublisher != nil {
		return s.prPublisher
	}
	return worktree.GHPRPublisher{}
}

// buildFixMemoryHints retrieves verified episodic fix memory (positive patterns + high-priority rollback warnings)
// from SQLite so autonomous runs learn across sessions without memory drift.
func (s *Supervisor) buildFixMemoryHints(repoID, faultFP string) string {
	entries, err := s.store.QueryFixMemory(repoID, faultFP, 5)
	if err != nil || len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	for _, e := range entries {
		tag := "[VERIFIED PATTERN]"
		if e.Outcome == "AUTO_ROLLED_BACK" {
			tag = "[ROLLBACK WARNING - DO NOT REPEAT]"
		} else if e.Outcome == "DIAGNOSED_BLOCKED" {
			tag = "[PRIOR BLOCKED ATTEMPT]"
		}
		fmt.Fprintf(&b, "- %s", tag)
		if e.TouchedPaths != "" {
			fmt.Fprintf(&b, " (%s)", e.TouchedPaths)
		}
		fmt.Fprintf(&b, ": %s\n", strings.TrimSpace(e.Lesson))
	}
	return b.String()
}

// tryAutopilotZeroTouchLand executes Stages 5-7 of the Zero-Touch Closed Loop:
//  1. Deterministic Risk-Scored Policy Gate (`internal/policy`)
//  2. Bors-NG Fresh-Base Pre-Land Re-Verification (if target branch moved during Run)
//  3. Atomic Zero-Touch Apply (zero main-worktree pollution)
//  4. Post-Apply Canary / Soak Verification + Instant Auto-Rollback on Regression
//  5. Verified Episodic Memory Writeback + Optional Auto-Push + Calm Receipt
//
// Returns handled=true if Autopilot completed the lifecycle (landed or auto-rolled back).
// Returns handled=false (with escalationReason) if policy/Bors safely escalated the card to human approval.
func (s *Supervisor) tryAutopilotZeroTouchLand(
	ctx context.Context,
	run *store.Run,
	card store.DecisionCard,
	gateRep gate.Report,
	snap worktree.CandidateSnapshot,
	baselineFailed bool,
	reviewVerdict policy.ReviewVerdict,
	eff playbook.EffectivePolicy,
	rc config.Config,
	tgProg *tgProgressTracker,
) (handled bool, escalationReason string, err error) {
	nowMs := time.Now().UnixMilli()

	// Fail-Closed sandbox check for autopilot write engines (e.g., pig/pi without bwrap)
	if !agent.HasKernelSandbox(s.engine) && !rc.Autopilot.AllowUnsandboxedEngine {
		reason := fmt.Sprintf("engine %q has no kernel sandbox (install bwrap or set autopilot.allow_unsandboxed_engine=true)", s.engine.Name())
		s.recordActivity(run.RunID, "elicitation", "Autopilot escalated: unsandboxed write engine", reason,
			makePlan("completed", "completed", "completed", "completed", "completed"))
		return false, reason, nil
	}

	preview, prevErr := s.PreviewCardApply(ctx, card.CardID)
	if prevErr != nil {
		return false, "apply preview failed: " + prevErr.Error(), nil
	}
	metricsRepoID := run.RepoID
	if strings.TrimSpace(metricsRepoID) == "" {
		metricsRepoID = rc.RepoID()
	}
	metrics, _ := s.store.AutopilotMetrics(metricsRepoID, nowMs)

	cand := policy.Candidate{
		AutonomyMode:       eff.AutonomyMode,
		GatePassed:         gateRep.Passed,
		GateIntegrityBadge: gateRep.GateIntegrityBadge,
		RiskLevel:          gateRep.RiskLevel,
		ChangedFiles:       snap.Stats.ChangedFiles,
		AddedLines:         snap.Stats.AddedLines,
		DeletedLines:       snap.Stats.DeletedLines,
		TouchedPaths:       snap.Stats.TouchedPaths,
		HasTestChanges:     gateRep.AddedTestLines > 0,
		BaselineFailed:     baselineFailed,
		VerifyRepeatsDone:  gateRep.VerifyRepeatsDone,
		ApplyStrategy:      preview.Strategy,
		ApplySafeDirect:    preview.SafeDirect,
		ApplyDetail:        preview.Detail,
		HourlyAutoApplies:  metrics.HourlyAutoApplies,
		DailyAutoApplies:   metrics.DailyAutoApplies,
		Review:             reviewVerdict,
	}

	dec := policy.Evaluate(cand, rc.Autopilot)
	if !dec.AllowAutoApply {
		s.recordActivity(run.RunID, "elicitation", "Autopilot Policy Gate escalated to human approval", dec.Summary,
			makePlan("completed", "completed", "completed", "completed", "completed"))
		_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
			EventID:          run.RunID,
			Provider:         "autopilot_policy",
			SourceKind:       run.SourceKind,
			RepoID:           run.RepoID,
			Branch:           run.Branch,
			FaultFingerprint: run.FaultFingerprint,
			Verdict:          "ESCALATED_TO_HUMAN",
			Reason:           fmt.Sprintf("RISK_%d_%s", dec.RiskScore, dec.RiskTier),
			Detail:           dec.Summary,
			CreatedAtMs:      nowMs,
		})
		return false, dec.Summary, nil
	}

	// Stage 6a: Bors-NG "Not Rocket Science Rule" — if target branch moved while Run executed,
	// merge in memory onto fresh HEAD and re-verify the combined tree in an ephemeral worktree BEFORE landing!
	// Capture exact expectedTargetSHA so ApplyZeroTouch rejects any concurrent drift (eliminates TOCTOU!).
	overridePatchSHA := ""
	expectedTargetSHA := preview.PreApplyRefSHA
	if rc.Autopilot.FreshBaseReverify {
		freshSHA, borsTargetSHA, drifted, driftErr := s.worktree.ComputeFreshMergedCommit(ctx, worktree.ApplySpec{
			RepoPath:       rc.Repo.Path,
			TargetBranch:   card.Branch,
			BaseCommitSHA:  card.BaseCommitSHA,
			PatchCommitSHA: card.PatchCommitSHA,
			RunID:          run.RunID,
			Summary:        card.RootCause,
			CorrelationID:  run.CorrelationID,
			HopCount:       run.HopCount,
		})
		if driftErr != nil {
			reason := "Bors fresh-base conflict (escalated safely): " + driftErr.Error()
			s.recordActivity(run.RunID, "elicitation", "Bors fresh-base check detected merge conflict", reason,
				makePlan("completed", "completed", "completed", "completed", "completed"))
			return false, reason, nil
		}
		expectedTargetSHA = borsTargetSHA
		if drifted {
			tgProg.Update(ctx, "Bors fresh-base re-verification on drifted HEAD...")
			s.recordActivity(run.RunID, "action", "Target branch moved — re-verifying combined tree (Bors rule)",
				fmt.Sprintf("re-running %s on merged commit %s", eff.VerifyCmd, shortSHA(freshSHA)),
				makePlan("completed", "completed", "completed", "in_progress", "pending"))
			reverifyRes, revErr := s.worktree.VerifyCommitInEphemeralWorktree(
				ctx, rc.Repo.Path, rc.WorktreesRoot(), "bors-"+run.RunID,
				freshSHA, rc.Worktree.SetupCmd, eff.VerifyCmd,
				time.Duration(rc.Gate.TimeoutSec)*time.Second, rc.Worktree.PassthroughEnv...,
			)
			if revErr != nil || reverifyRes.ExitCode != 0 {
				reason := fmt.Sprintf("Bors fresh-base re-verification failed on drifted %s (exit=%d); kept main green and escalated", card.Branch, reverifyRes.ExitCode)
				s.recordActivity(run.RunID, "error", "Bors fresh-base re-verification failed", reason,
					makePlan("completed", "completed", "completed", "failed", "completed"))
				return false, reason, nil
			}
			overridePatchSHA = freshSHA
		}
	}

	// Stage 6b: Auto-PR Mode (for branch-protected repos where direct push to main is forbidden)
	if rc.Autopilot.PRMode {
		commitSHA := card.PatchCommitSHA
		if overridePatchSHA != "" {
			commitSHA = overridePatchSHA
		}
		shortID := strings.TrimPrefix(run.RunID, "nw_")
		if len(shortID) > 12 {
			shortID = shortID[len(shortID)-12:]
		}
		headBranch := "nightwatch/auto-" + strings.ReplaceAll(shortID, "_", "-")

		tgProg.Update(ctx, fmt.Sprintf("Autopilot PR Mode — materializing %s & opening Pull Request...", headBranch))
		if matErr := s.worktree.MaterializeBranch(ctx, rc.Repo.Path, headBranch, commitSHA); matErr != nil {
			return false, "materialize PR branch failed: " + matErr.Error(), nil
		}

		prBody := fmt.Sprintf(
			"<!-- nightwatch:meta run_id=%s hop=%d -->\n"+
				"## Nightwatch Autonomous Fix (Verified)\n\n"+
				"- **Root Cause:** %s\n"+
				"- **Gate Integrity:** `%s` (`%s`, exit=%d, %dms)\n"+
				"- **Risk Score:** `%d/100` (`%s`) · **Blast Radius:** `+%d/-%d` across %d file(s)\n"+
				"- **Storm Coalesced:** `%dx -> 1`\n\n"+
				"### Minimal Diff\n```diff\n%s\n```\n",
			run.RunID, run.HopCount,
			card.RootCause,
			card.GateIntegrityBadge, card.GateCommand, card.GateExitCode, card.GateDurationMs,
			dec.RiskScore, dec.RiskTier, card.AddedLines, card.DeletedLines, card.ChangedFiles,
			card.CoalescedCount,
			card.PatchDiff,
		)
		prTitle := singleLineClip(card.RootCause, 70)
		if !strings.Contains(prTitle, ":") {
			prTitle = "fix: " + prTitle
		}
		prRes, prErr := s.getPRPublisher().PublishPR(ctx, worktree.PRSpec{
			RepoPath:     rc.Repo.Path,
			Remote:       rc.Autopilot.AutoPushRemote,
			BaseBranch:   card.Branch,
			HeadBranch:   headBranch,
			CommitSHA:    commitSHA,
			Title:        prTitle,
			BodyMarkdown: prBody,
			Draft:        rc.Autopilot.PRDraft,
			AutoMerge:    rc.Autopilot.PRAutoMerge,
		})
		if prErr != nil {
			_, _ = s.worktree.UndoZeroTouchApply(context.Background(), rc.Repo.Path, card.Branch, "", commitSHA, headBranch)
			return false, "auto-PR publish failed (escalated safely): " + prErr.Error(), nil
		}

		applyingCard, casErr := s.store.BeginCardApplyCAS(card.CardID, card.Rev, "autopilot:pr-mode", time.Now().UnixMilli())
		if casErr != nil {
			return false, "card CAS conflict during PR publish: " + casErr.Error(), nil
		}
		_ = s.store.RecordApplyUndo(store.ApplyUndoRecord{
			CardID:           applyingCard.CardID,
			RepoPath:         rc.Repo.Path,
			TargetBranch:     applyingCard.Branch,
			PreApplyRefSHA:   expectedTargetSHA,
			AppliedCommitSHA: commitSHA,
			Strategy:         "pr_mode",
			FallbackBranch:   headBranch,
			AppliedAtMs:      time.Now().UnixMilli(),
		})
		_ = s.store.RecordAutonomousArtifact(run.RepoID, "commit:"+commitSHA, run.RunID, run.CorrelationID, run.HopCount, time.Now().UnixMilli())
		finalCard, compErr := s.store.CompleteCardApply(applyingCard.CardID, prRes.Detail, "branch:"+headBranch, time.Now().UnixMilli())
		if compErr != nil {
			return false, "complete PR card failed: " + compErr.Error(), nil
		}
		_ = s.worktree.Teardown(context.Background(), rc.Repo.Path, applyingCard.RunID, applyingCard.WorktreePath, true)
		_ = s.store.RecordAutoApply(store.AutoApplyRecord{
			CardID:          finalCard.CardID,
			RunID:           run.RunID,
			RepoID:          run.RepoID,
			Branch:          finalCard.Branch,
			RiskScore:       dec.RiskScore,
			RiskTier:        dec.RiskTier,
			ReviewScore:     reviewVerdict.Confidence,
			Strategy:        "pr_mode",
			AppliedCommit:   commitSHA,
			PostVerifyState: "PASSED",
			PostVerifyNote:  prRes.Detail,
			CreatedAtMs:     nowMs,
			UpdatedAtMs:     time.Now().UnixMilli(),
		})
		_ = s.store.RecordFixMemory(store.FixMemoryEntry{
			RepoID:           run.RepoID,
			FaultFingerprint: run.FaultFingerprint,
			Outcome:          "VERIFIED_LANDED",
			TouchedPaths:     strings.Join(snap.Stats.TouchedPaths, ", "),
			RootCause:        finalCard.RootCause,
			Lesson:           fmt.Sprintf("Verified & published PR (%s): %s", prRes.PRURL, singleLineClip(finalCard.RootCause, 180)),
			RunID:            run.RunID,
		})
		s.recordActivity(run.RunID, "response", "Autopilot Auto-PR Published", prRes.Detail,
			makePlan("completed", "completed", "completed", "completed", "completed"))
		s.deliverAutopilotOutcome(context.Background(), finalCard, "🤖 "+prRes.Detail, tgProg, false)
		return true, "", nil
	}

	// Stage 6c: Zero-Touch Atomic Apply with ExpectedTargetSHA CAS guard (zero main-worktree pollution)
	tgProg.Update(ctx, fmt.Sprintf("Autopilot Policy PASS (risk=%d/100) — landing via Zero-Touch Apply...", dec.RiskScore))
	appliedCard, applyRes, applyErr := s.applyCardInternal(ctx, card.CardID, card.Rev, "autopilot:zero-touch", overridePatchSHA, expectedTargetSHA, true)
	if applyErr != nil {
		return false, "zero-touch apply error: " + applyErr.Error(), nil
	}

	// If ApplyZeroTouch degraded to a fallback branch (e.g. concurrent dirty edit), target branch did NOT advance:
	// do NOT record VERIFIED_LANDED or consume positive fix_memory; notify operator clearly!
	if applyRes.FallbackBranch != "" {
		note := fmt.Sprintf("⚠️ Autopilot materialized fallback branch %s (%s) — target branch %s untouched", applyRes.FallbackBranch, applyRes.Strategy, appliedCard.Branch)
		s.recordActivity(run.RunID, "elicitation", "Autopilot degraded to fallback branch", note,
			makePlan("completed", "completed", "completed", "completed", "completed"))
		s.deliverAutopilotOutcome(context.Background(), appliedCard, note, tgProg, true)
		return true, "", nil
	}

	_ = s.store.RecordAutoApply(store.AutoApplyRecord{
		CardID:          appliedCard.CardID,
		RunID:           run.RunID,
		RepoID:          run.RepoID,
		Branch:          appliedCard.Branch,
		RiskScore:       dec.RiskScore,
		RiskTier:        dec.RiskTier,
		ReviewScore:     reviewVerdict.Confidence,
		Strategy:        applyRes.Strategy,
		AppliedCommit:   applyRes.AppliedCommit,
		PostVerifyState: "PENDING",
		CreatedAtMs:     nowMs,
		UpdatedAtMs:     nowMs,
	})

	touchedJoined := strings.Join(snap.Stats.TouchedPaths, ", ")

	// Stage 7: Post-Apply Canary / Soak Verification + Instant Auto-Rollback (Argo Rollouts pattern)
	if rc.Autopilot.PostApplyVerify {
		if rc.Autopilot.SoakSeconds > 0 {
			tgProg.Update(ctx, fmt.Sprintf("Soaking %ds before post-apply health check...", rc.Autopilot.SoakSeconds))
			select {
			case <-ctx.Done():
			case <-time.After(time.Duration(rc.Autopilot.SoakSeconds) * time.Second):
			}
		}

		postCmd := strings.TrimSpace(rc.Autopilot.PostApplyCmd)
		if postCmd == "" {
			postCmd = eff.VerifyCmd
		}
		tgProg.Update(ctx, fmt.Sprintf("Running post-apply health verification (%s)...", postCmd))
		s.recordActivity(run.RunID, "action", "Running Post-Apply Verification on landed commit",
			fmt.Sprintf("commit=%s cmd=%s", shortSHA(applyRes.AppliedCommit), postCmd),
			makePlan("completed", "completed", "completed", "in_progress", "in_progress"))

		postRes, postErr := s.worktree.VerifyCommitInEphemeralWorktree(
			context.Background(), rc.Repo.Path, rc.WorktreesRoot(), "postverify-"+run.RunID,
			applyRes.AppliedCommit, rc.Worktree.SetupCmd, postCmd,
			time.Duration(rc.Gate.TimeoutSec)*time.Second, rc.Worktree.PassthroughEnv...,
		)

		if postErr != nil || postRes.ExitCode != 0 {
			excerpt := gate.ExtractTailFirstExcerpt(gate.ScrubSecrets(postRes.Combined, s.collectExplicitSecrets()), "", 1200)
			if excerpt == "" && postErr != nil {
				excerpt = postErr.Error()
			}
			rolledBackOK := false
			rollbackDetail := fmt.Sprintf("post-apply check failed (exit=%d); auto_rollback_on_failure=false — MANUAL ACTION REQUIRED", postRes.ExitCode)
			if rc.Autopilot.AutoRollbackOnFailure {
				undoRec, uErr := s.store.GetApplyUndo(appliedCard.CardID)
				if uErr != nil {
					rollbackDetail = fmt.Sprintf("post-apply failed (exit=%d); ROLLBACK FAILED (missing undo record: %v) — MANUAL ACTION REQUIRED", postRes.ExitCode, uErr)
				} else if detail, undoErr := s.worktree.UndoZeroTouchApply(
					context.Background(), undoRec.RepoPath, undoRec.TargetBranch,
					undoRec.PreApplyRefSHA, undoRec.AppliedCommitSHA, undoRec.FallbackBranch,
				); undoErr == nil {
					rolledBackOK = true
					rollbackDetail = fmt.Sprintf("AUTO-ROLLED BACK after post-apply failure (exit=%d): %s", postRes.ExitCode, detail)
				} else {
					rollbackDetail = fmt.Sprintf("post-apply failed (exit=%d); ROLLBACK FAILED (%v) — MANUAL ACTION REQUIRED", postRes.ExitCode, undoErr)
				}
			}

			if rolledBackOK {
				rolledCard, _ := s.store.MarkCardAutoRolledBack(
					appliedCard.CardID, "autopilot:auto-rollback", rollbackDetail,
					s.cfg.Budget.CircuitBaseBackoffSec, time.Now().UnixMilli(),
				)
				_ = s.store.RecordFixMemory(store.FixMemoryEntry{
					RepoID:           run.RepoID,
					FaultFingerprint: run.FaultFingerprint,
					Outcome:          "AUTO_ROLLED_BACK",
					TouchedPaths:     touchedJoined,
					RootCause:        appliedCard.RootCause,
					Lesson:           fmt.Sprintf("Patch touching [%s] passed isolated gate but FAILED post-apply (%s) and was AUTO-ROLLED BACK. Avoid repeating this approach. Failure: %s", touchedJoined, postCmd, singleLineClip(excerpt, 220)),
					RunID:            run.RunID,
				})
				s.recordActivity(run.RunID, "error", "Post-Apply Verification FAILED — Auto-Rolled Back", rollbackDetail+"\n"+excerpt,
					makePlan("completed", "completed", "completed", "failed", "completed"))
				s.deliverAutopilotOutcome(context.Background(), rolledCard, fmt.Sprintf("🚨 AUTO-ROLLED BACK (post-apply exit=%d)", postRes.ExitCode), tgProg, true)
			} else {
				// NEVER falsely mark AUTO_ROLLED_BACK when rollback failed or was disabled — keep card APPLIED so human can /undo!
				_ = s.store.UpdateAutoApplyPostVerify(appliedCard.CardID, "ROLLBACK_FAILED", rollbackDetail, time.Now().UnixMilli())
				s.recordActivity(run.RunID, "error", "Post-Apply Verification FAILED — ROLLBACK DID NOT COMPLETE", rollbackDetail+"\n"+excerpt,
					makePlan("completed", "completed", "completed", "failed", "completed"))
				s.deliverAutopilotOutcome(context.Background(), appliedCard, "🚨 "+rollbackDetail, tgProg, true)
			}
			return true, "", nil
		}

		_ = s.store.UpdateAutoApplyPostVerify(appliedCard.CardID, "PASSED", fmt.Sprintf("%s exited 0 in %dms", postCmd, postRes.DurationMs), time.Now().UnixMilli())
	} else {
		_ = s.store.UpdateAutoApplyPostVerify(appliedCard.CardID, "SKIPPED", "post_apply_verify=false", time.Now().UnixMilli())
	}

	// Optional explicit opt-in Auto-Push after post-apply verification passes
	pushNote := ""
	if rc.Autopilot.AutoPush && applyRes.FallbackBranch == "" {
		if _, pErr := s.worktree.PushBranch(context.Background(), rc.Repo.Path, rc.Autopilot.AutoPushRemote, appliedCard.Branch); pErr != nil {
			pushNote = fmt.Sprintf(" (auto_push failed: %v)", pErr)
		} else {
			pushNote = fmt.Sprintf(" · pushed to %s/%s", rc.Autopilot.AutoPushRemote, appliedCard.Branch)
		}
	}

	// Verified Episodic Fix Memory Writeback (ONLY after post-apply verification succeeds!)
	_ = s.store.RecordFixMemory(store.FixMemoryEntry{
		RepoID:           run.RepoID,
		FaultFingerprint: run.FaultFingerprint,
		Outcome:          "VERIFIED_LANDED",
		TouchedPaths:     touchedJoined,
		RootCause:        appliedCard.RootCause,
		Lesson:           fmt.Sprintf("Verified & auto-landed on %s (risk=%d/100): %s", appliedCard.Branch, dec.RiskScore, singleLineClip(appliedCard.RootCause, 200)),
		RunID:            run.RunID,
	})

	s.recordActivity(run.RunID, "response", "Autopilot Zero-Touch Closed Loop COMPLETE (Verified & Landed)",
		fmt.Sprintf("%s (risk=%d/100 %s)%s", applyRes.Detail, dec.RiskScore, dec.RiskTier, pushNote),
		makePlan("completed", "completed", "completed", "completed", "completed"))

	receiptNote := fmt.Sprintf("🤖 Zero-Touch Autopilot Verified & Landed (risk=%d/100 %s)%s", dec.RiskScore, dec.RiskTier, pushNote)
	s.deliverAutopilotOutcome(context.Background(), appliedCard, receiptNote, tgProg, false)
	return true, "", nil
}

func (s *Supervisor) deliverAutopilotOutcome(ctx context.Context, card store.DecisionCard, note string, tgProg *tgProgressTracker, urgent bool) {
	rc := s.cfg
	if resolved, err := s.configForRepo(card.RepoID); err == nil {
		rc = resolved
	}
	notifyMode := strings.ToLower(strings.TrimSpace(rc.Autopilot.NotifyMode))
	if notifyMode == "" {
		notifyMode = "silent_receipt"
	}

	// Always deliver to non-Telegram sinks (JSONL audit log + Standard Webhooks)
	s.deliverCardIdempotent(ctx, card, true)

	tc := s.telegramChannel()
	if tc == nil || strings.TrimSpace(tc.ChatID) == "" {
		return
	}
	if !urgent && notifyMode == "digest_only" {
		if tgProg != nil && tgProg.msgID > 0 {
			tgProg.FinishWithText(ctx, fmt.Sprintf("🤖 <b>Auto-Landed Quietly</b> · <code>%s</code> (%s)", html.EscapeString(card.CardID), html.EscapeString(note)))
		}
		return
	}

	if tgProg != nil && tgProg.msgID > 0 && tgProg.FinishWithCard(ctx, card, note) {
		return
	}
	kb := delivery.BuildTelegramCardKeyboard(card)
	var markup any
	if len(kb) > 0 {
		markup = map[string]any{"inline_keyboard": kb}
	}
	silent := !urgent && notifyMode == "silent_receipt"
	_ = s.sendGeneralMessage(ctx, delivery.RenderTelegramCardHTML(card, note), silent, markup)
}

// RunMaintenance executes autonomous background hygiene (orphan worktree GC + SQLite log compaction + WAL checkpoint).
func (s *Supervisor) RunMaintenance(ctx context.Context) error {
	nowMs := time.Now().UnixMilli()
	for _, repo := range s.cfg.EffectiveRepos() {
		repoID := repo.RepoID()
		if activeIDs, err := s.store.ActiveRunIDs(repoID); err == nil {
			_, _ = s.worktree.ReconcileOrphans(ctx, repo.Path, s.cfg.WorktreesRootFor(repoID), activeIDs)
		}
		_ = s.ReconcilePRWorktreeOrphans(ctx, repo)
		_ = s.ReconcileReleaseWorktreeOrphans(ctx, repo)
	}
	_ = s.PruneOldDeploySnapshots(5)
	s.cleanupPRVisuals(ctx)
	return s.store.RunMaintenance(nowMs)
}

func (s *Supervisor) FormatDigestHTML(_ context.Context) string {
	nowMs := time.Now().UnixMilli()
	stats, _ := s.store.Stats(nowMs)
	sc, _ := s.store.ShadowScorecard()
	if s.cfg.IsMultiRepo() {
		eff := s.cfg.EffectiveRepos()
		var b strings.Builder
		fmt.Fprintf(&b, "📊 <b>Nightwatch Autopilot Digest</b>\n\n"+
			"<b>Mode:</b> <code>%s</code> · <b>Repos:</b> %d enabled\n\n",
			html.EscapeString(s.EffectiveAutonomyMode()), len(eff))
		for _, r := range eff {
			ap, _ := s.store.AutopilotMetrics(r.RepoID(), nowMs)
			rc, err := s.configForRepo(r.RepoID())
			if err != nil {
				rc = s.cfg
			}
			fmt.Fprintf(&b, "• <b>%s</b> · landed <b>%d</b> (%d post-verified, %d rolled back) · <code>%d/%d</code> hourly · <code>%d/%d</code> daily\n",
				html.EscapeString(r.Name), ap.TotalAutoApplied, ap.TotalPostVerified, ap.TotalRolledBack,
				ap.HourlyAutoApplies, rc.Autopilot.MaxHourlyAutoApplies,
				ap.DailyAutoApplies, rc.Autopilot.MaxDailyAutoApplies)
		}
		fmt.Fprintf(&b, "\n<b>Noise Shield:</b> <code>%d</code> anti-loop dropped · <code>%d</code> flaky CI skipped ($0)\n"+
			"<b>Pending Human Review:</b> <b>%d</b> card(s) · <b>Open Circuits:</b> <b>%d</b>\n"+
			"<b>24h Cost:</b> <code>$%.4f / $%.2f</code>",
			stats.DroppedEventsTotal, sc.FlakySavedRuns,
			stats.PendingCards, stats.OpenCircuits,
			config.MicrosToUSD(stats.Rolling24hCostMicro), s.cfg.Budget.MaxDailyCostUSD)
		return b.String()
	}
	ap, _ := s.store.AutopilotMetrics(s.cfg.RepoID(), nowMs)
	return fmt.Sprintf(
		"📊 <b>Nightwatch Autopilot Digest</b>\n\n"+
			"<b>Repo:</b> <code>%s</code> · <b>Mode:</b> <code>%s</code>\n"+
			"<b>Zero-Touch Landed:</b> <b>%d</b> total (<b>%d</b> post-verified, <b>%d</b> auto-rolled back)\n"+
			"<b>Velocity Caps:</b> <code>%d/%d</code> hourly · <code>%d/%d</code> daily\n"+
			"<b>Noise Shield:</b> <code>%d</code> anti-loop dropped · <code>%d</code> flaky CI skipped ($0)\n"+
			"<b>Pending Human Review:</b> <b>%d</b> card(s) · <b>Open Circuits:</b> <b>%d</b>\n"+
			"<b>Episodic Fix Memory:</b> <code>%d</code> verified patterns · <code>%d</code> warnings\n"+
			"<b>24h Cost:</b> <code>$%.4f / $%.2f</code>",
		html.EscapeString(s.cfg.Repo.Name),
		html.EscapeString(s.EffectiveAutonomyMode()),
		ap.TotalAutoApplied, ap.TotalPostVerified, ap.TotalRolledBack,
		ap.HourlyAutoApplies, s.cfg.Autopilot.MaxHourlyAutoApplies,
		ap.DailyAutoApplies, s.cfg.Autopilot.MaxDailyAutoApplies,
		stats.DroppedEventsTotal, sc.FlakySavedRuns,
		stats.PendingCards, stats.OpenCircuits,
		ap.PositiveMemories, ap.NegativeMemories,
		config.MicrosToUSD(stats.Rolling24hCostMicro), s.cfg.Budget.MaxDailyCostUSD,
	)
}

func (s *Supervisor) FormatFixMemoryHTML(limit int) string {
	repoID := s.cfg.RepoID()
	if len(s.cfg.Repos) > 0 {
		repoID = ""
	}
	entries, err := s.store.ListFixMemory(repoID, limit)
	if err != nil || len(entries) == 0 {
		return "🧠 <b>Episodic Fix Memory</b>\nNo verified fix memories recorded yet."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "🧠 <b>Episodic Fix Memory (%d)</b>\n\n", len(entries))
	for _, e := range entries {
		icon := "✅"
		if e.Outcome == "AUTO_ROLLED_BACK" {
			icon = "🚨"
		} else if e.Outcome == "DIAGNOSED_BLOCKED" {
			icon = "🟡"
		}
		fmt.Fprintf(&b, "%s <b>%s</b>", icon, html.EscapeString(e.Outcome))
		if e.TouchedPaths != "" {
			fmt.Fprintf(&b, " [<code>%s</code>]", html.EscapeString(e.TouchedPaths))
		}
		fmt.Fprintf(&b, "\n   %s\n", html.EscapeString(singleLineClip(e.Lesson, 140)))
	}
	return b.String()
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func singleLineClip(s string, max int) string {
	clean := strings.Join(strings.Fields(s), " ")
	if len(clean) <= max {
		return clean
	}
	return clean[:max-3] + "..."
}
