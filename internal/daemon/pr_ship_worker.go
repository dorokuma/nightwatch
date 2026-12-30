package daemon

import (
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/deploy"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/release"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

// shipHeartbeatInterval optionally overrides leaseTTL/3 for deterministic heartbeat tests.
var shipHeartbeatInterval time.Duration

// releaseWorktreeOrphanMinAge prevents orphan GC from racing with recently created or finishing worktrees.
var releaseWorktreeOrphanMinAge = 2 * time.Minute

func effectiveHeartbeatInterval(leaseTTL time.Duration) time.Duration {
	if shipHeartbeatInterval > 0 {
		return shipHeartbeatInterval
	}
	iv := leaseTTL / 3
	if iv < 10*time.Millisecond {
		iv = 10 * time.Millisecond
	}
	return iv
}

// releaseEngineFactory and deployEngineFactory are injectable for deterministic daemon tests.
var releaseEngineFactory = func(s *Supervisor) *release.Engine {
	return &release.Engine{
		Cfg:   s.cfg,
		Store: s.store,
	}
}

var deployEngineFactory = func(s *Supervisor) *deploy.Deployer {
	return &deploy.Deployer{
		Cfg:   s.cfg,
		Store: s.store,
	}
}

// ProcessNextApprovedPR claims one APPROVED_QUEUED PR workflow, acquires the per-repo exclusive
// lock, and executes the local-first merge -> release -> transactional deploy -> TG receipt pipeline.
func (s *Supervisor) ProcessNextApprovedPR(ctx context.Context) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	leaseTTL := s.cfg.LeaseTTL()
	if leaseTTL < 30*time.Second {
		leaseTTL = 5 * time.Minute
	}
	owner := s.leaseOwner("pr-ship")
	wf, ok, err := s.store.ClaimNextShippablePRWorkflow(owner, leaseTTL, time.Now().UnixMilli())
	if err != nil || !ok {
		return false, err
	}
	repo, repoOK := s.cfg.RepoByID(wf.RepoID)
	if !repoOK {
		if _, tErr := s.store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken,
			store.PRStateBlocked, "repository not configured for shipping", 0); tErr != nil {
			return true, tErr
		}
		s.notifyPRShipResult(ctx, wf, "⚠️ Ship blocked: repository not configured", true)
		return true, nil
	}

	// Acquire per-repo exclusive mutex with a unique per-invocation holder ID so neither
	// a concurrent pd emergency rollback nor a second ship worker can re-enter this lock.
	shipHolder := s.bootUUID + ":" + store.NewID("ship")
	lockToken, lockErr := s.store.AcquireRepoExclusiveLock(wf.RepoID, wf.WorkflowID, "ship", shipHolder, leaseTTL, time.Now().UnixMilli())
	if lockErr != nil {
		// Another ship/rollback holds this repo lock; release workflow lease so it retries cleanly.
		_ = s.store.ReleasePRWorkflowLease(wf.WorkflowID, wf.FencingToken)
		if errors.Is(lockErr, store.ErrRepoLockHeld) {
			return false, nil
		}
		return false, lockErr
	}
	lockReleased := false
	releaseLock := func() {
		if !lockReleased {
			lockReleased = true
			_ = s.store.ReleaseRepoExclusiveLock(wf.RepoID, wf.WorkflowID, lockToken)
		}
	}
	defer releaseLock()

	// Re-verify approval SHA invariant under fencing before mutating state.
	if strings.TrimSpace(wf.ApprovedHeadSHA) == "" || strings.TrimSpace(wf.ApprovedHeadSHA) != strings.TrimSpace(wf.PRHeadSHA) {
		if _, tErr := s.store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken,
			store.PRStateBlocked, "approved_head_sha drifted before ship", 0); tErr != nil {
			return true, tErr
		}
		releaseLock()
		s.notifyPRShipResult(ctx, wf, "⚠️ Ship aborted: PR head SHA drifted from approved SHA", true)
		return true, nil
	}

	// Transition APPROVED_QUEUED -> MERGING (locks pr_head_sha against Head-Drift mutation).
	wf, err = s.store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken, store.PRStateMerging, "", 0)
	if err != nil {
		return true, err
	}
	if wf.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		s.sendCurrentPRCard(ctx, wf.WorkflowID, wf.TGThreadID)
	}

	// Capture immutable identifiers BEFORE spawning heartbeat goroutine (prevents data race on wf).
	wfID := wf.WorkflowID
	repoID := wf.RepoID
	wfFencingToken := wf.FencingToken

	// Heartbeat both the workflow lease and the per-repo exclusive lock until shipping completes.
	hbCtx, hbCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tk := time.NewTicker(effectiveHeartbeatInterval(leaseTTL))
		defer tk.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-tk.C:
				_ = s.store.HeartbeatPRWorkflow(wfID, wfFencingToken, leaseTTL, 0)
				_ = s.store.HeartbeatRepoExclusiveLock(repoID, wfID, lockToken, leaseTTL, 0)
			}
		}
	}()
	stopHeartbeat := func() {
		hbCancel()
		<-done
	}
	defer stopHeartbeat()

	writeToken := s.cfg.ResolveGitHubWriteToken()
	keepCheckout := repo.Deploy.Enabled && strings.ToLower(strings.TrimSpace(repo.Deploy.Strategy)) != "archive_install"
	relEngine := releaseEngineFactory(s)
	relRes, relErr := relEngine.Execute(ctx, wf, repo, writeToken, release.Options{
		KeepReleaseWorktree: keepCheckout,
		OnBeforePush: func() error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// ALWAYS transition MERGING -> RELEASING right before ANY remote git push
			// (including merge-only / skip_release) so a crash after push is parked in
			// BLOCKED with an urgent alert rather than mis-requeued to APPROVED_QUEUED.
			updated, tErr := s.store.TransitionPRWorkflowFenced(wfID, wfFencingToken, store.PRStateReleasing, "", 0)
			if tErr != nil {
				return tErr
			}
			wf = updated
			return nil
		},
	})
	relCleaned := false
	cleanupRel := func() {
		if !relCleaned {
			relCleaned = true
			if relRes.Cleanup != nil {
				relRes.Cleanup()
			}
		}
	}
	// Registered AFTER defer releaseLock() so LIFO ALWAYS cleans up the release worktree
	// BEFORE releasing the per-repo exclusive lock (preventing concurrent git worktree GC races).
	defer cleanupRel()

	if relErr != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(relErr, store.ErrFencingTokenMismatch) {
			return true, relErr
		}
		scrubbed := gate.ScrubSecrets(relErr.Error(), s.cfg.CollectSecretValues())
		if _, tErr := s.store.TransitionPRWorkflowFenced(wfID, wfFencingToken, store.PRStateBlocked, scrubbed, 0); tErr != nil {
			return true, fmt.Errorf("release failed (%w) and block transition failed: %v", relErr, tErr)
		}
		cleanupRel()
		stopHeartbeat()
		releaseLock()
		s.notifyPRShipResult(ctx, wf, fmt.Sprintf("⛔ <b>Merge / Release Aborted</b>\n<code>%s</code>", html.EscapeString(scrubbed)), true)
		return true, relErr
	}

	// If merge-only (skip_release) or deploy disabled, finish cleanly in COMPLETED and schedule 24h Topic close.
	if relRes.SkippedRelease || !repo.Deploy.Enabled {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if _, tErr := s.store.TransitionPRWorkflowFenced(wfID, wfFencingToken, store.PRStateCompleted, "", 0); tErr != nil {
			cleanupRel()
			stopHeartbeat()
			releaseLock()
			s.notifyPRShipResult(ctx, wf, fmt.Sprintf("🚨 <b>Ship State Transition Failed</b>\nMerge pushed but COMPLETED transition failed: <code>%s</code>",
				html.EscapeString(gate.ScrubSecrets(tErr.Error(), s.cfg.CollectSecretValues()))), true)
			return true, tErr
		}
		s.schedulePRTopicClose(wfID, time.Now().UnixMilli())
		cleanupRel()
		stopHeartbeat()
		releaseLock()
		msg := formatShipSuccessHTML(wf, repo, relRes, nil)
		s.notifyPRShipResult(ctx, wf, msg, false)
		return true, nil
	}

	// Transition RELEASING -> DEPLOYING and execute transactional deployment with health/soak/auto-rollback.
	wf, err = s.store.TransitionPRWorkflowFenced(wfID, wfFencingToken, store.PRStateDeploying, "", 0)
	if err != nil {
		return true, err
	}
	if wf.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		s.sendCurrentPRCard(ctx, wfID, wf.TGThreadID)
	}

	deploySourceDir := relRes.ReleaseWorktreeDir
	if strings.TrimSpace(deploySourceDir) == "" {
		deploySourceDir = repo.Path
	}
	deployer := deployEngineFactory(s)
	depRes, depErr := deployer.Deploy(ctx, deploy.Request{
		WorkflowID:      wfID,
		ReleaseID:       relRes.ReleaseID,
		Repo:            repo,
		PreDeployRefSHA: wf.BaseSHA,
		TargetRefSHA:    relRes.ReleaseCommitSHA,
		PrevVersion:     relRes.PrevVersion,
		ExpectedVersion: relRes.NextVersion,
		StagedAssetsDir: relRes.StagedAssetsDir,
		SourceDir:       deploySourceDir,
	})
	if depErr != nil {
		// Graceful shutdown cancellation: if deploy never swapped or cleanly auto-rolled back,
		// avoid writing a false "Deploy Failed" BLOCKED alert; return ctx.Err() cleanly.
		if ctx.Err() != nil && (depRes.Snapshot.State == "" || depRes.Snapshot.State == store.PRDeployStateRolledBack) {
			return false, ctx.Err()
		}
		scrubbed := gate.ScrubSecrets(depErr.Error(), s.cfg.CollectSecretValues())
		var blockWarn string
		if _, tErr := s.store.TransitionPRWorkflowFenced(wfID, wfFencingToken, store.PRStateBlocked, scrubbed, 0); tErr != nil {
			blockWarn = "\nWorkflow state transition error: <code>" + html.EscapeString(gate.ScrubSecrets(tErr.Error(), s.cfg.CollectSecretValues())) + "</code>"
		}
		cleanupRel()
		stopHeartbeat()
		releaseLock()
		prefix := "⏪ <b>Deploy Failed — Auto-Rolled Back &amp; Verified Healthy</b>"
		if errors.Is(depErr, deploy.ErrRollbackFailedManual) {
			prefix = "🚨 <b>CRITICAL: ROLLBACK_FAILED_MANUAL — Immediate Operator Action Required</b>"
		}
		alert := fmt.Sprintf("%s\nRepo: <code>%s</code> PR #%d\nSnapshot: <code>%s</code>\nDetail: <code>%s</code>%s",
			prefix, html.EscapeString(repo.RepoID()), wf.PRNumber, html.EscapeString(depRes.Snapshot.SnapshotID), html.EscapeString(scrubbed), blockWarn)
		s.notifyPRShipResult(ctx, wf, alert, true)
		return true, depErr
	}

	// Deploy succeeded -> PRStateDeployed. Clean up release worktree and release repo lock BEFORE
	// rendering the TG card (which displays the Emergency Rollback `pd` button) so neither GC nor
	// an immediate `pd` tap can ever race!
	if _, tErr := s.store.TransitionPRWorkflowFenced(wfID, wfFencingToken, store.PRStateDeployed, "", 0); tErr != nil {
		cleanupRel()
		stopHeartbeat()
		releaseLock()
		alert := fmt.Sprintf("🚨 <b>Deploy Succeeded But State Transition Failed</b>\nRepo: <code>%s</code> PR #%d\nSnapshot: <code>%s</code>\nError: <code>%s</code>",
			html.EscapeString(repo.RepoID()), wf.PRNumber, html.EscapeString(depRes.Snapshot.SnapshotID),
			html.EscapeString(gate.ScrubSecrets(tErr.Error(), s.cfg.CollectSecretValues())))
		s.notifyPRShipResult(ctx, wf, alert, true)
		return true, tErr
	}
	s.schedulePRTopicClose(wfID, time.Now().UnixMilli())
	cleanupRel()
	stopHeartbeat()
	releaseLock()
	msg := formatShipSuccessHTML(wf, repo, relRes, &depRes)
	s.notifyPRShipResult(ctx, wf, msg, false)
	return true, nil
}

// RunPRShipLoop runs the background worker draining APPROVED_QUEUED PR workflows.
func (s *Supervisor) RunPRShipLoop(ctx context.Context) {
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
			processed, err := s.ProcessNextApprovedPR(ctx)
			if !processed || err != nil {
				continue
			}
			for {
				if ctx.Err() != nil {
					return
				}
				more, mErr := s.ProcessNextApprovedPR(ctx)
				if !more || mErr != nil {
					break
				}
			}
		}
	}
}

// EmergencyRollbackPR executes an operator-triggered emergency rollback (Telegram `pd`) for a deployed
// or BootRecover-blocked post-swap PR. Enforces per-repo exclusivity AND a strict cross-generation guard
// so an older PR's `pd` button can NEVER overwrite a newer deployment generation.
func (s *Supervisor) EmergencyRollbackPR(_ context.Context, wf store.PRWorkflow, actor string) (string, error) {
	repo, ok := s.cfg.RepoByID(wf.RepoID)
	if !ok {
		return "", fmt.Errorf("repository %q not configured for rollback", wf.RepoID)
	}
	leaseTTL := s.cfg.LeaseTTL()
	if leaseTTL < 30*time.Second {
		leaseTTL = 5 * time.Minute
	}
	// Acquire per-repo exclusive lock BEFORE reading generation state to eliminate TOCTOU races
	// with concurrent deployments or duplicate `pd` taps.
	rbHolder := s.bootUUID + ":" + store.NewID("rb")
	lockToken, err := s.store.AcquireRepoExclusiveLock(wf.RepoID, wf.WorkflowID, "rollback", rbHolder, leaseTTL, time.Now().UnixMilli())
	if err != nil {
		return "", fmt.Errorf("acquire repo lock for rollback: %w", err)
	}
	rbLockReleased := false
	releaseRBLock := func() {
		if !rbLockReleased {
			rbLockReleased = true
			_ = s.store.ReleaseRepoExclusiveLock(wf.RepoID, wf.WorkflowID, lockToken)
		}
	}
	defer releaseRBLock()

	// Heartbeat the repo exclusive lock during rollback so slow rollback_cmd/probes never lose exclusivity.
	rbHbCtx, rbHbCancel := context.WithCancel(context.Background())
	rbHbDone := make(chan struct{})
	wfID, repoID := wf.WorkflowID, wf.RepoID
	go func() {
		defer close(rbHbDone)
		tk := time.NewTicker(effectiveHeartbeatInterval(leaseTTL))
		defer tk.Stop()
		for {
			select {
			case <-rbHbCtx.Done():
				return
			case <-tk.C:
				_ = s.store.HeartbeatRepoExclusiveLock(repoID, wfID, lockToken, leaseTTL, 0)
			}
		}
	}()
	stopRBHeartbeat := func() {
		rbHbCancel()
		<-rbHbDone
	}
	defer stopRBHeartbeat()

	// Re-read workflow under repo lock to close any TOCTOU window on rev/state before mutating host.
	freshWF, gErr := s.store.GetPRWorkflowByID(wf.WorkflowID)
	if gErr != nil {
		return "", gErr
	}
	if freshWF.Rev != wf.Rev || freshWF.FencingToken != wf.FencingToken {
		return "", store.ErrRevMismatch
	}
	wf = freshWF

	// Locate the restorable deploy snapshot for this workflow (SUCCEEDED, or post-swap incomplete/failed-rollback
	// for BootRecover-blocked workflows).
	var snap store.DeploySnapshot
	if wf.State == store.PRStateBlocked {
		snap, err = s.store.GetLatestRestorableDeploySnapshotByWorkflow(wf.WorkflowID)
	} else {
		snap, err = s.store.GetLatestDeploySnapshotByWorkflow(wf.WorkflowID, store.PRDeployStateSucceeded)
	}
	if err != nil {
		return "", fmt.Errorf("no restorable deploy snapshot found for PR #%d: %w", wf.PRNumber, err)
	}

	// Cross-generation guard (fail-closed): refuse on ANY lookup error OR if this repository
	// has a newer active/succeeded deployment generation on disk so stale PR cards can never
	// clobber a newer release!
	latestRepoSnap, lErr := s.store.GetLatestActiveOrSucceededDeploySnapshotByRepo(wf.RepoID)
	if lErr != nil {
		return "", fmt.Errorf("verify latest deploy generation for repo %s (fail-closed): %w", repo.RepoID(), lErr)
	}
	if latestRepoSnap.SnapshotID != snap.SnapshotID {
		return "", fmt.Errorf("refusing stale-generation emergency rollback for PR #%d (snapshot %s): repository %s has a newer active/succeeded deployment (snapshot %s, version %s)",
			wf.PRNumber, snap.SnapshotID, repo.RepoID(), latestRepoSnap.SnapshotID, latestRepoSnap.ExpectedVersion)
	}

	// Use a dedicated bounded background context for rollback + final receipt so daemon SIGTERM
	// mid-pd never aborts rollback_cmd, health re-verification, or workflow convergence.
	rbOpCtx, rbOpCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer rbOpCancel()

	deployer := deployEngineFactory(s)
	rbRes, rbErr := deployer.RollbackSnapshot(rbOpCtx, snap.SnapshotID, repo)
	if rbErr != nil {
		stopRBHeartbeat()
		releaseRBLock()
		scrubbed := gate.ScrubSecrets(rbErr.Error(), s.cfg.CollectSecretValues())
		alert := fmt.Sprintf("🚨 <b>ROLLBACK_FAILED_MANUAL</b> · PR #%d (<code>%s</code>)\nActor: %s\nSnapshot: <code>%s</code>\nError: <code>%s</code>",
			wf.PRNumber, html.EscapeString(repo.RepoID()), html.EscapeString(actor), html.EscapeString(snap.SnapshotID), html.EscapeString(scrubbed))
		s.notifyPRShipResult(rbOpCtx, wf, alert, true)
		return "", rbErr
	}
	// Mark workflow BLOCKED (bumping rev/fencing) after verified rollback so stale pd buttons expire.
	if _, tErr := s.store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken, store.PRStateBlocked, "emergency rollback by "+actor, 0); tErr != nil {
		return "", fmt.Errorf("rollback succeeded (snapshot %s) but workflow transition failed: %w", snap.SnapshotID, tErr)
	}
	stopRBHeartbeat()
	releaseRBLock()
	receipt := fmt.Sprintf("⏪ <b>Emergency Rollback Complete</b> · PR #%d (<code>%s</code>)\nActor: %s\nSnapshot: <code>%s</code>\nOld version health re-verified: ✅",
		wf.PRNumber, html.EscapeString(repo.RepoID()), html.EscapeString(actor), html.EscapeString(rbRes.Snapshot.SnapshotID))
	s.notifyPRShipResult(rbOpCtx, wf, receipt, true)
	return fmt.Sprintf("⏪ Rolled back PR #%d (snapshot %s); restored previous version verified healthy", wf.PRNumber, snap.SnapshotID), nil
}

// hasLatestRestorableDeploySnapshot reports whether wf owns the latest restorable deploy snapshot
// for its repository (used to render `pd` on BootRecover-blocked post-swap PR cards).
func (s *Supervisor) hasLatestRestorableDeploySnapshot(wf store.PRWorkflow) bool {
	snap, err := s.store.GetLatestRestorableDeploySnapshotByWorkflow(wf.WorkflowID)
	if err != nil {
		return false
	}
	latest, err := s.store.GetLatestActiveOrSucceededDeploySnapshotByRepo(wf.RepoID)
	if err != nil {
		return false
	}
	return latest.SnapshotID == snap.SnapshotID
}

// ReconcileReleaseWorktreeOrphans prunes orphaned release worktrees under stateDir/release-worktrees/<repo>
// while holding a heartbeated repository exclusive lock (eliminating TOCTOU and lease-expiry races with
// concurrent ship/pd workers) and honoring releaseWorktreeOrphanMinAge fail-closed.
func (s *Supervisor) ReconcileReleaseWorktreeOrphans(ctx context.Context, repo config.RepoTargetConfig) error {
	now := time.Now()
	const gcLockTTL = 30 * time.Second
	repoID := repo.RepoID()
	gcHolder := s.bootUUID + ":" + store.NewID("gc")
	lockToken, lockErr := s.store.AcquireRepoExclusiveLock(repoID, "gc-release-wt", "gc", gcHolder, gcLockTTL, now.UnixMilli())
	if lockErr != nil {
		if errors.Is(lockErr, store.ErrRepoLockHeld) {
			return nil
		}
		return lockErr
	}
	defer func() {
		_ = s.store.ReleaseRepoExclusiveLock(repoID, "gc-release-wt", lockToken)
	}()

	// Keep the GC lock heartbeated across slow `git worktree remove` calls so a ship worker
	// cannot acquire the repo lock mid-prune.
	gcHbCtx, gcHbCancel := context.WithCancel(context.Background())
	gcHbDone := make(chan struct{})
	go func() {
		defer close(gcHbDone)
		tk := time.NewTicker(effectiveHeartbeatInterval(gcLockTTL))
		defer tk.Stop()
		for {
			select {
			case <-gcHbCtx.Done():
				return
			case <-tk.C:
				_ = s.store.HeartbeatRepoExclusiveLock(repoID, "gc-release-wt", lockToken, gcLockTTL, 0)
			}
		}
	}()
	defer func() {
		gcHbCancel()
		<-gcHbDone
	}()

	root := release.WorktreesDirForRepo(s.cfg.Daemon.StateDir, repoID)
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	gitEnv, cleanup, err := worktree.IsolatedGitEnv(os.Environ(), "", false)
	if err != nil {
		return err
	}
	defer cleanup()
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "rel-") {
			continue
		}
		if releaseWorktreeOrphanMinAge > 0 {
			info, statErr := entry.Info()
			if statErr != nil || time.Since(info.ModTime()) < releaseWorktreeOrphanMinAge {
				// Fail-safe: skip if stat fails or directory is younger than min age.
				continue
			}
		}
		// Re-verify our lock fencing token is still valid immediately before mutating git worktree state.
		if hbErr := s.store.HeartbeatRepoExclusiveLock(repoID, "gc-release-wt", lockToken, gcLockTTL, 0); hbErr != nil {
			return hbErr
		}
		dir := filepath.Join(root, entry.Name())
		_ = runGitForGC(ctx, repo.Path, gitEnv, "worktree", "unlock", dir)
		_ = runGitForGC(ctx, repo.Path, gitEnv, "worktree", "remove", "--force", "--force", dir)
		_ = os.RemoveAll(dir)
	}
	if hbErr := s.store.HeartbeatRepoExclusiveLock(repoID, "gc-release-wt", lockToken, gcLockTTL, 0); hbErr != nil {
		return hbErr
	}
	_ = runGitForGC(ctx, repo.Path, gitEnv, "worktree", "prune")
	return nil
}

// PruneOldDeploySnapshots removes backup directories on disk for terminal (SUCCEEDED/ROLLED_BACK)
// deploy snapshots beyond the newest keepPerRepo retained per repository. Incomplete snapshots
// and each repository's newest SUCCEEDED snapshot are never deleted.
func (s *Supervisor) PruneOldDeploySnapshots(keepPerRepo int) error {
	if strings.TrimSpace(s.cfg.Daemon.StateDir) == "" {
		return nil
	}
	prunable, err := s.store.ListPrunableDeploySnapshots(keepPerRepo)
	if err != nil {
		return err
	}
	snapRoot := filepath.Clean(filepath.Join(s.cfg.Daemon.StateDir, "deploy-snapshots"))
	for _, snap := range prunable {
		if strings.TrimSpace(snap.SnapshotID) == "" {
			continue
		}
		dir := filepath.Clean(filepath.Join(snapRoot, filepath.Base(snap.SnapshotID)))
		if strings.HasPrefix(dir, snapRoot+string(filepath.Separator)) {
			_ = os.RemoveAll(dir)
		}
		if preMatches, gErr := filepath.Glob(filepath.Join(snapRoot, "pre-rb-"+filepath.Base(snap.SnapshotID)+"-*")); gErr == nil {
			for _, m := range preMatches {
				cleanM := filepath.Clean(m)
				if strings.HasPrefix(cleanM, snapRoot+string(filepath.Separator)) {
					_ = os.RemoveAll(cleanM)
				}
			}
		}
	}
	return nil
}

func (s *Supervisor) notifyPRShipResult(ctx context.Context, wf store.PRWorkflow, htmlBody string, urgent bool) {
	latest, err := s.store.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil {
		latest = wf
	}
	if latest.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		s.sendCurrentPRCard(ctx, latest.WorkflowID, latest.TGThreadID)
		if tc := s.telegramChannel(); tc != nil && strings.TrimSpace(tc.ChatID) != "" {
			_, _ = tc.SendHTMLInThread(ctx, tc.ChatID, latest.TGThreadID, htmlBody, nil, !urgent)
		}
	}
	if urgent || s.cfg.Delivery.Telegram.GeneralThreadID > 0 {
		_ = s.sendGeneralMessage(ctx, htmlBody, !urgent, nil)
	}
}

func formatShipSuccessHTML(wf store.PRWorkflow, repo config.RepoTargetConfig, rel release.Result, dep *deploy.Result) string {
	var b strings.Builder
	if dep != nil {
		b.WriteString("🚀 <b>PR Shipped, Released &amp; Deployed</b>\n")
	} else if !rel.SkippedRelease {
		b.WriteString("🎉 <b>PR Merged &amp; Released</b>\n")
	} else {
		b.WriteString("🔀 <b>PR Merged (Skip Release)</b>\n")
	}
	fmt.Fprintf(&b, "Repo: <code>%s</code> · PR #%d\n", html.EscapeString(repo.RepoID()), wf.PRNumber)
	if rel.MergeCommitSHA != "" {
		short := rel.MergeCommitSHA
		if len(short) > 12 {
			short = short[:12]
		}
		fmt.Fprintf(&b, "Merge SHA: <code>%s</code>\n", html.EscapeString(short))
	}
	if rel.TagName != "" {
		fmt.Fprintf(&b, "Release: <code>%s</code>", html.EscapeString(rel.TagName))
		if rel.ReleaseURL != "" {
			fmt.Fprintf(&b, " · <a href=\"%s\">GitHub Release</a>", html.EscapeString(rel.ReleaseURL))
		}
		b.WriteByte('\n')
	}
	if dep != nil {
		fmt.Fprintf(&b, "Deploy: <code>%s</code> · Snapshot: <code>%s</code> · Checks: %d (soak %ds) ✅\n",
			html.EscapeString(dep.Snapshot.Strategy), html.EscapeString(dep.Snapshot.SnapshotID),
			dep.HealthReport.SoakChecks, dep.HealthReport.SoakElapsedSec)
	}
	if rel.HostSyncWarning != "" {
		fmt.Fprintf(&b, "⚠️ Host branch sync skipped: <code>%s</code>\n", html.EscapeString(rel.HostSyncWarning))
	}
	b.WriteString("Topic auto-archives in 24h.")
	return b.String()
}
