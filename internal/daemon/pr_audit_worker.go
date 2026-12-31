package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/audit"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

// prWorktreeOrphanMinAge is the grace window before maintenance GC removes an untracked
// PR worktree directory, providing defense-in-depth alongside pre-checkout DB registration.
var prWorktreeOrphanMinAge = 2 * time.Minute

// auditOrchestratorFactory is injectable for deterministic daemon tests.
var auditOrchestratorFactory = func(s *Supervisor) *audit.Orchestrator {
	return &audit.Orchestrator{
		Cfg:     s.cfg,
		Store:   s.store,
		Sandbox: s.prSandbox,
	}
}

// ProcessNextPRWorkflow claims one eligible PR audit workflow and runs the full Phase 2B pipeline.
// It returns (true, nil) when one workflow was processed, (false, nil) when none was claimable.
func (s *Supervisor) ProcessNextPRWorkflow(ctx context.Context) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	leaseTTL := s.cfg.LeaseTTL()
	if leaseTTL < 30*time.Second {
		leaseTTL = 5 * time.Minute
	}
	owner := s.leaseOwner("pr-audit")
	wf, ok, err := s.store.ClaimNextPRWorkflow(
		[]string{store.PRStateDiscovered, store.PRStateRefining}, owner, leaseTTL, time.Now().UnixMilli())
	if err != nil || !ok {
		return false, err
	}
	repo, repoOK := s.cfg.RepoByID(wf.RepoID)
	if !repoOK {
		// Park in non-final PRStateBlocked (can be rejected or auto-closed) rather than immutable FAILED.
		if _, tErr := s.store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken,
			store.PRStateBlocked, "repository not configured", 0); tErr != nil {
			return true, tErr
		}
		if latest, lErr := s.store.GetPRWorkflowByID(wf.WorkflowID); lErr == nil &&
			latest.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
			s.sendCurrentPRCard(ctx, latest.WorkflowID, latest.TGThreadID)
		}
		return true, nil
	}
	if !repo.Audit.Enabled {
		// Respect explicit [repos.audit].enabled = false without running sandbox or LLM.
		if _, tErr := s.store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken,
			store.PRStateBlocked, "PR audit disabled for repository", 0); tErr != nil {
			return true, tErr
		}
		if latest, lErr := s.store.GetPRWorkflowByID(wf.WorkflowID); lErr == nil &&
			latest.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
			s.sendCurrentPRCard(ctx, latest.WorkflowID, latest.TGThreadID)
		}
		return true, nil
	}
	readToken := s.cfg.ResolveGitHubReadToken(repo)

	// Transition immediately into PRStateAuditing so /pk abort, the Telegram Abort button,
	// and boot-time RecoverOrphanPRWorkflows are active throughout the entire audit window.
	wf, err = s.store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken, store.PRStateAuditing, "", 0)
	if err != nil {
		return true, err
	}
	if wf.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		s.sendCurrentPRCard(ctx, wf.WorkflowID, wf.TGThreadID)
	}

	// Heartbeat goroutine renews the lease until this audit finishes or ctx cancels.
	hbCtx, hbCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(leaseTTL / 3)
		defer tk.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-tk.C:
				_ = s.store.HeartbeatPRWorkflow(wf.WorkflowID, wf.FencingToken, leaseTTL, 0)
			}
		}
	}()

	orch := auditOrchestratorFactory(s)
	outcome, runErr := orch.Run(ctx, wf, repo, readToken)
	hbCancel()
	<-done

	// Head-Drift / pk abort: cleanly exit without touching the stale workflow state.
	if errors.Is(runErr, store.ErrFencingTokenMismatch) {
		return true, runErr
	}
	// Graceful daemon shutdown: leave workflow untouched so lease expiry or RecoverOrphanPRWorkflows
	// re-runs it cleanly on restart rather than persisting a false MustFix.
	if runErr != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	if runErr != nil {
		// Fail-Closed recoverable error: record MustFix (locks pa/pw) and park in AWAITING_TG_DECISION
		// rather than immutable PRStateFailed, so operator can inspect/retry (pr) or reject (px),
		// and Head-Drift on a new PR commit automatically resets and re-audits.
		scrubbed := gate.ScrubSecrets(runErr.Error(), s.cfg.CollectSecretValues())
		mustFix := "审计流程异常（已自动拦截）：" + scrubbed
		summary := "审计流程异常（已自动拦截）：本次 PR 审计未能正常完成，已自动阻止直接合入，请点击「提修改意见」重试或点击「拒绝」。"
		ev := audit.GoGateEvidence{
			VerifyPassed: false,
			ExitCode:     -1,
			Tier:         "C",
			Summary:      summary,
			MustFix:      []string{mustFix},
		}
		rep := audit.AuditReport{
			Tier:              "C",
			Summary:           summary,
			MustFix:           []string{mustFix},
			GoEvidenceSummary: summary,
			ReviewerVerdict:   "DEGRADED",
			MarkdownReport:    "# PR 审计异常报告\n\n" + summary + "\n\n- " + mustFix + "\n",
		}
		evB, _ := json.Marshal(ev)
		repB, _ := json.Marshal(rep)
		evStr, repStr, tierC := string(evB), string(repB), "C"
		// Fail-Closed: NEVER transition to AWAITING_TG_DECISION unless the MustFix report persisted.
		if uErr := s.store.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, store.PRWorkflowAuditPatch{
			GateTier:           &tierC,
			GoGateEvidenceJSON: &evStr,
			AuditReportJSON:    &repStr,
		}, 0); uErr != nil {
			return true, fmt.Errorf("audit failed (%w) and artifact persist failed: %v", runErr, uErr)
		}
		if _, tErr := s.store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken,
			store.PRStateAwaitingTGDecision, scrubbed, 0); tErr != nil {
			return true, fmt.Errorf("audit failed (%w) and state transition failed: %v", runErr, tErr)
		}
		if latest, lErr := s.store.GetPRWorkflowByID(wf.WorkflowID); lErr == nil &&
			latest.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
			s.sendCurrentPRCard(ctx, latest.WorkflowID, latest.TGThreadID)
		}
		return true, runErr
	}

	// Refresh the TG Forum Topic card + .md attachment for the new terminal/decision state.
	latest, err := s.store.GetPRWorkflowByID(outcome.WorkflowID)
	if err == nil && latest.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		s.sendCurrentPRCard(ctx, latest.WorkflowID, latest.TGThreadID)
	}
	return true, nil
}

// RunPRAuditLoop runs the background PR audit worker loop until ctx is cancelled.
func (s *Supervisor) RunPRAuditLoop(ctx context.Context) {
	interval := time.Duration(s.cfg.Daemon.PollIntervalMs) * time.Millisecond
	if interval < 100*time.Millisecond {
		interval = time.Second
	}
	tk := time.NewTicker(interval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			if s.IsPaused() {
				continue
			}
			processed, err := s.ProcessNextPRWorkflow(ctx)
			if err != nil && errors.Is(err, store.ErrFencingTokenMismatch) {
				// Head-Drift preempted this worker: stop this iteration safely.
				continue
			}
			if !processed || err != nil {
				continue
			}
			// Drain any immediately claimable workflows without waiting for the next tick.
			for {
				if ctx.Err() != nil {
					return
				}
				more, mErr := s.ProcessNextPRWorkflow(ctx)
				if !more || mErr != nil {
					break
				}
			}
		}
	}
}

// ReconcilePRWorktreeOrphans safely prunes orphaned PR audit worktree directories under
// cfg.PRWorktreesRootFor(repoID) without touching active workflows or refs/nightwatch/runs/.
func (s *Supervisor) ReconcilePRWorktreeOrphans(ctx context.Context, repo config.RepoTargetConfig) error {
	root := s.cfg.PRWorktreesRootFor(repo.RepoID())
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	active, err := s.store.ListActivePRWorktreeBasenames(repo.RepoID())
	if err != nil {
		return err
	}
	refPrefix := "refs/nightwatch/pr-audit/"
	gitEnv, cleanup, err := worktree.IsolatedGitEnv(os.Environ(), "", false)
	if err != nil {
		return err
	}
	defer cleanup()
	now := time.Now()
	for _, entry := range entries {
		if !entry.IsDir() || active[entry.Name()] {
			continue
		}
		if prWorktreeOrphanMinAge > 0 {
			if info, statErr := entry.Info(); statErr == nil && now.Sub(info.ModTime()) < prWorktreeOrphanMinAge {
				continue
			}
		}
		dir := filepath.Join(root, entry.Name())
		// Calculate the hidden ref suffix from the directory name to remove only our own ref.
		ref := refPrefix + strings.TrimPrefix(entry.Name(), "pr-")
		_ = runGitForGC(ctx, repo.Path, gitEnv, "worktree", "unlock", dir)
		_ = runGitForGC(ctx, repo.Path, gitEnv, "worktree", "remove", "--force", "--force", dir)
		_ = os.RemoveAll(dir)
		_ = runGitForGC(ctx, repo.Path, gitEnv, "update-ref", "-d", ref)
		_ = runGitForGC(ctx, repo.Path, gitEnv, "worktree", "prune")
	}
	return nil
}

// sendGeneralMessage routes General/system notifications through GeneralThreadID when Forum Topics are enabled.
func (s *Supervisor) sendGeneralMessage(ctx context.Context, htmlText string, silent bool, markup any) bool {
	tc := s.telegramChannel()
	if tc == nil || strings.TrimSpace(tc.ChatID) == "" {
		return false
	}
	if s.cfg.Delivery.Telegram.ForumTopicsEnabled && s.cfg.Delivery.Telegram.GeneralThreadID > 0 {
		_, err := tc.SendHTMLInThread(ctx, tc.ChatID, s.cfg.Delivery.Telegram.GeneralThreadID, htmlText, markup, silent)
		return err == nil
	}
	_, err := tc.SendHTML(ctx, tc.ChatID, htmlText, markup, silent)
	return err == nil
}

func runGitForGC(ctx context.Context, dir string, env []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (s *Supervisor) leaseOwner(prefix string) string {
	return fmt.Sprintf("%s:%s:worker", prefix, s.bootUUID)
}
