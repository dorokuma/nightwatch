package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/playbook"
	"github.com/dorokuma/nightwatch/internal/policy"
	"github.com/dorokuma/nightwatch/internal/sandbox"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/watcher"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

type SubmitOutcome struct {
	Verdict          ingest.Verdict `json:"verdict"`
	CoalescedCount   int            `json:"coalesced_count"`
	SupersededRunIDs []string       `json:"superseded_run_ids,omitempty"`
}

type Supervisor struct {
	cfg         config.Config
	store       *store.Store
	worktree    *worktree.Manager
	engine      agent.Engine
	reviewer    agent.Reviewer
	prPublisher worktree.PRPublisher
	channels    []delivery.Channel
	bootUUID    string

	mu          sync.Mutex
	cancels     map[string]context.CancelFunc
	recoverOnce sync.Once

	// prCardLockMu guards lazy creation of prCardLocks; each PR workflow gets its own mutex
	// so sendCurrentPRCard calls for the same workflow are strictly serialized.
	prCardLockMu sync.Mutex
	prCardLocks  map[string]*sync.Mutex

	reviewersMu sync.Mutex
	reviewers   map[string]agent.Reviewer

	tgHTTPOnce   sync.Once
	tgHTTPClient *http.Client

	prSandbox *sandbox.Runner
}

func NewSupervisor(cfg config.Config, st *store.Store, wt *worktree.Manager, eng agent.Engine, channels []delivery.Channel) (*Supervisor, error) {
	if err := cfg.NormalizeAndValidate(); err != nil {
		return nil, err
	}
	if st == nil {
		return nil, errors.New("store is required")
	}
	if wt == nil {
		wt = worktree.NewManager()
	}
	if eng == nil {
		var err error
		eng, err = agent.NewFromConfigWithFailover(cfg.Agent)
		if err != nil {
			return nil, err
		}
	}
	rev, err := agent.NewReviewerFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	if channels == nil {
		channels = delivery.BuildChannels(cfg)
	}
	return &Supervisor{
		cfg:         cfg,
		store:       st,
		worktree:    wt,
		engine:      eng,
		reviewer:    rev,
		prPublisher: worktree.GHPRPublisher{},
		channels:    channels,
		bootUUID:    store.NewID("boot"),
		cancels:     make(map[string]context.CancelFunc),
		reviewers:   make(map[string]agent.Reviewer),
		prSandbox:   sandbox.NewRunner(cfg.Sandbox),
	}, nil
}

func (s *Supervisor) IsPaused() bool {
	v, ok := s.store.GetMeta("autonomy_paused")
	return ok && v == "true"
}

func (s *Supervisor) SetPaused(paused bool) error {
	val := "false"
	if paused {
		val = "true"
	}
	return s.store.SetMeta("autonomy_paused", val, time.Now().UnixMilli())
}

func (s *Supervisor) EffectiveAutonomyMode() string {
	if v, ok := s.store.GetMeta("autonomy_mode"); ok {
		switch v {
		case "autopilot", "propose", "diagnose", "shadow":
			return v
		}
	}
	return s.cfg.Daemon.AutonomyMode
}

func (s *Supervisor) SetAutonomyMode(mode string) error {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case "autopilot", "propose", "diagnose", "shadow":
	default:
		return fmt.Errorf("invalid autonomy mode %q (expected autopilot, propose, diagnose, or shadow)", mode)
	}
	return s.store.SetMeta("autonomy_mode", m, time.Now().UnixMilli())
}

// BootRecover performs startup orphan Run recovery (via boot_uuid) and reconciles any zombie git worktrees for every effective repo.
func (s *Supervisor) BootRecover(ctx context.Context) error {
	if _, _, err := s.store.RecoverOrphans(s.bootUUID, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("recover orphan runs: %w", err)
	}
	if _, err := s.store.RecoverOrphanPRWorkflows(s.bootUUID, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("recover orphan pr workflows: %w", err)
	}
	for _, repo := range s.cfg.EffectiveRepos() {
		repoID := repo.RepoID()
		activeIDs, err := s.store.ActiveRunIDs(repoID)
		if err != nil {
			continue
		}
		_, _ = s.worktree.ReconcileOrphans(ctx, repo.Path, s.cfg.WorktreesRootFor(repoID), activeIDs)
		_ = s.ReconcilePRWorktreeOrphans(ctx, repo)
		_ = s.ReconcileReleaseWorktreeOrphans(ctx, repo)
	}
	if _, blockedShip, err := s.store.RecoverStuckShippingPRWorkflows(s.bootUUID, time.Now().UnixMilli()); err == nil && len(blockedShip) > 0 {
		const maxLines = 10
		var lines []string
		for i, wf := range blockedShip {
			if i >= maxLines {
				lines = append(lines, fmt.Sprintf("… and %d more interrupted shipping workflows", len(blockedShip)-maxLines))
				break
			}
			lines = append(lines, fmt.Sprintf("- PR #%d repo=<code>%s</code>: %s",
				wf.PRNumber, html.EscapeString(wf.RepoID), html.EscapeString(wf.FailureReason)))
			if wf.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
				s.notifyPRShipResult(ctx, wf, "🚨 <b>Boot Recovery</b>: "+html.EscapeString(wf.FailureReason), true)
			}
		}
		alert := "🚨 <b>Boot Recovery Alert: Interrupted Release/Deploy Workflows Parked</b>\n" +
			strings.Join(lines, "\n")
		if r := []rune(alert); len(r) > 3500 {
			alert = string(r[:3500]) + "…"
		}
		_ = s.sendGeneralMessage(ctx, alert, false, nil)
	}
	if incomplete, err := s.store.ListIncompleteDeploySnapshots(50); err == nil && len(incomplete) > 0 {
		const maxLines = 10
		var lines []string
		for i, snap := range incomplete {
			if i >= maxLines {
				lines = append(lines, fmt.Sprintf("… and %d more incomplete deploy snapshots", len(incomplete)-maxLines))
				break
			}
			lines = append(lines, fmt.Sprintf("- <code>%s</code> repo=<code>%s</code> state=<b>%s</b> target=<code>%s</code>",
				html.EscapeString(snap.SnapshotID), html.EscapeString(snap.RepoID),
				html.EscapeString(snap.State), html.EscapeString(snap.ExpectedVersion)))
		}
		alert := "🚨 <b>Boot Recovery Alert: Incomplete Deploy Snapshots Detected</b>\n" +
			strings.Join(lines, "\n") + "\nManual verification or rollback recommended."
		if r := []rune(alert); len(r) > 3500 {
			alert = string(r[:3500]) + "…"
		}
		_ = s.sendGeneralMessage(ctx, alert, false, nil)
	}
	return nil
}

// configForRepo resolves the effective single-repo runtime config for repoID (merging per-repo overrides).
// A non-empty repoID that is not an enabled repository is an explicit error: never fall back to the first repo.
func (s *Supervisor) configForRepo(repoID string) (config.Config, error) {
	if strings.TrimSpace(repoID) != "" {
		return s.cfg.RuntimeConfigForRepo(repoID)
	}
	if !s.cfg.IsMultiRepo() {
		return s.cfg.RuntimeConfigForRepo(s.cfg.RepoID())
	}
	return config.Config{}, errors.New("repo_id is required to resolve per-repo runtime config in multi-repo mode")
}

// resolveRepoForEvent routes an inbound event to its owning repository: ev.RepoID -> ev.RepoRoot -> RemoteRepo slug.
// Explicit repository identifiers that do not match an enabled repo are rejected (never fall back to eff[0]).
// Only an event carrying no repository identifier in true v0.1 single-repo mode falls back to the sole repo.
func (s *Supervisor) resolveRepoForEvent(ev ingest.TriggerEvent) (config.RepoTargetConfig, error) {
	eff := s.cfg.EffectiveRepos()
	if len(eff) == 0 {
		return config.RepoTargetConfig{}, errors.New("no enabled repository configured")
	}
	explicitID := strings.TrimSpace(ev.RepoID)
	explicitRoot := strings.TrimSpace(ev.RepoRoot)
	if explicitID != "" {
		if r, ok := s.cfg.RepoByID(explicitID); ok {
			return r, nil
		}
		if r, ok := s.cfg.RepoBySlug(explicitID); ok {
			return r, nil
		}
		if r, ok := s.cfg.RepoByName(explicitID); ok {
			return r, nil
		}
		return config.RepoTargetConfig{}, fmt.Errorf("unknown or disabled repository repo_id=%q", explicitID)
	}
	if explicitRoot != "" {
		cleaned := filepath.Clean(explicitRoot)
		for _, r := range eff {
			if filepath.Clean(r.Path) == cleaned {
				return r, nil
			}
		}
		if r, ok := s.cfg.RepoBySlug(explicitRoot); ok {
			return r, nil
		}
		return config.RepoTargetConfig{}, fmt.Errorf("unknown or disabled repository repo_root=%q", explicitRoot)
	}
	if !s.cfg.IsMultiRepo() && len(eff) == 1 {
		return eff[0], nil
	}
	return config.RepoTargetConfig{}, fmt.Errorf("unable to route event to a monitored repository (repo_id=%q repo_root=%q); specify a valid --repo or @<repo>", ev.RepoID, ev.RepoRoot)
}

// SubmitEvent submits a CLI or programmatic TriggerEvent into the 5-Layer Anti-Loop Funnel & Debounce pipeline.
func (s *Supervisor) SubmitEvent(ctx context.Context, ev ingest.TriggerEvent) (SubmitOutcome, error) {
	return s.SubmitEventWithProvider(ctx, "cli", ev)
}

func (s *Supervisor) SubmitEventWithProvider(_ context.Context, provider string, ev ingest.TriggerEvent) (SubmitOutcome, error) {
	if ev.EventID == "" {
		ev.EventID = store.NewID("evt")
	}
	targetRepo, err := s.resolveRepoForEvent(ev)
	if err != nil {
		return SubmitOutcome{}, err
	}
	ev.RepoID = targetRepo.RepoID()
	ev.RepoRoot = targetRepo.Path
	if ev.Branch == "" {
		ev.Branch = targetRepo.DefaultBranch
	}
	if ev.ReceivedAtMs <= 0 {
		ev.ReceivedAtMs = time.Now().UnixMilli()
	}

	// Enrich missing CommitSHA / CommitMessage from local git so L2/L3/L4 anti-loop catches
	// Nightwatch-authored commits even when emitted by LogTailWatcher, HealthProbeWatcher, or check_run.
	if strings.TrimSpace(ev.CommitSHA) == "" && s.worktree != nil {
		if headSHA, hErr := s.worktree.ResolveHeadSHA(context.Background(), targetRepo.Path, ev.Branch); hErr == nil && headSHA != "" {
			ev.CommitSHA = headSHA
		}
	}
	if strings.TrimSpace(ev.CommitSHA) != "" && strings.TrimSpace(ev.CommitMessage) == "" && s.worktree != nil {
		if author, msg, mErr := s.worktree.ReadCommitMeta(context.Background(), targetRepo.Path, ev.CommitSHA); mErr == nil {
			ev.CommitMessage = msg
			if author != "" && (strings.TrimSpace(ev.Actor) == "" || strings.HasPrefix(ev.Actor, "system:")) {
				if strings.Contains(strings.ToLower(author), "nightwatch") || strings.HasSuffix(strings.ToLower(author), "[bot]") {
					ev.Actor = author
				}
			}
		}
	}
	ev.RawLog = gate.ScrubSecrets(ev.RawLog, s.collectExplicitSecrets())

	verdict := ingest.EvaluateInbound(ev, ingest.Policy{
		MaxAutonomousHops: s.cfg.Debounce.MaxAutonomousHops,
	}, s.store)

	if !verdict.Allowed {
		_ = s.store.RecordDroppedEvent(verdict.DropReason, ev.ReceivedAtMs)
		_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
			EventID:          ev.EventID,
			Provider:         provider,
			SourceKind:       ev.SourceKind,
			RepoID:           ev.RepoID,
			Branch:           ev.Branch,
			FaultFingerprint: verdict.FaultFingerprint,
			Verdict:          "DROPPED",
			Reason:           string(verdict.DropReason),
			Detail:           verdict.DropDetail,
			CreatedAtMs:      ev.ReceivedAtMs,
		})
		return SubmitOutcome{Verdict: verdict}, nil
	}

	count, superseded, err := s.store.IngestToDebounce(
		ev,
		verdict,
		s.cfg.Debounce.QuietPeriodMs,
		s.cfg.Debounce.MaxWaitMs,
	)
	if err != nil {
		return SubmitOutcome{}, err
	}
	s.cancelSupersededRuns(superseded)
	_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
		EventID:          ev.EventID,
		Provider:         provider,
		SourceKind:       ev.SourceKind,
		RepoID:           ev.RepoID,
		Branch:           ev.Branch,
		FaultFingerprint: verdict.FaultFingerprint,
		Verdict:          "ALLOWED",
		Reason:           fmt.Sprintf("COALESCED_%dx", count),
		Detail:           verdict.SanitizedTitle,
		CreatedAtMs:      ev.ReceivedAtMs,
	})
	return SubmitOutcome{
		Verdict:          verdict,
		CoalescedCount:   count,
		SupersededRunIDs: superseded,
	}, nil
}

// Tick flushes mature debounce buckets (or all buckets if forceFlushAll is true) and executes
// queued Runs up to WorkerConcurrency (respecting the Global Pause Kill-Switch).
// Note: Tick only recovers expired leases (never steals a live daemon's active runs via bootUUID).
func (s *Supervisor) Tick(ctx context.Context, nowMs int64, forceFlushAll bool) (processedRuns int, err error) {
	if s.IsPaused() {
		return 0, nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	flushTime := nowMs
	if forceFlushAll {
		flushTime = nowMs + s.cfg.Debounce.MaxWaitMs + 1000
	}

	headSHAByRepo := make(map[string]string)
	for _, repo := range s.cfg.EffectiveRepos() {
		if sha, shaErr := s.worktree.ResolveHeadSHA(ctx, repo.Path, repo.DefaultBranch); shaErr == nil && sha != "" {
			headSHAByRepo[repo.RepoID()] = sha
		}
	}
	flushed, err := s.store.FlushDueBucketsForRepos(flushTime, headSHAByRepo, 3)
	if err != nil {
		return 0, err
	}
	s.cancelSupersededRuns(flushed.SupersededRunIDs)
	for _, skip := range flushed.CircuitSkipped {
		_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
			EventID:          store.NewID("cb"),
			Provider:         "circuit_breaker",
			SourceKind:       "scheduler",
			RepoID:           skip.RepoID,
			Branch:           skip.Branch,
			FaultFingerprint: skip.Fingerprint,
			Verdict:          "DROPPED",
			Reason:           "FINGERPRINT_CIRCUIT_OPEN",
			Detail:           "skipped run while per-fingerprint circuit is OPEN",
			CreatedAtMs:      nowMs,
		})
	}
	if len(flushed.CircuitSkipped) == 0 {
		for _, skippedFP := range flushed.CircuitSkippedFPs {
			_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
				EventID:          store.NewID("cb"),
				Provider:         "circuit_breaker",
				SourceKind:       "scheduler",
				RepoID:           s.cfg.RepoID(),
				Branch:           s.cfg.Repo.DefaultBranch,
				FaultFingerprint: skippedFP,
				Verdict:          "DROPPED",
				Reason:           "FINGERPRINT_CIRCUIT_OPEN",
				Detail:           "skipped run while per-fingerprint circuit is OPEN",
				CreatedAtMs:      nowMs,
			})
		}
	}

	_, _, _ = s.store.RecoverOrphans("", nowMs)

	concurrency := s.cfg.Daemon.WorkerConcurrency
	if concurrency <= 0 {
		concurrency = 1
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error

	for slot := 0; slot < concurrency; slot++ {
		owner := fmt.Sprintf("%d:%s:w%d", os.Getpid(), s.bootUUID, slot)
		run, claimErr := s.store.ClaimNextQueuedRun(owner, s.cfg.LeaseTTL(), time.Now().UnixMilli())
		if claimErr != nil {
			return processedRuns, claimErr
		}
		if run == nil {
			break
		}
		processedRuns++
		wg.Add(1)
		go func(claimed *store.Run) {
			defer wg.Done()
			if runErr := s.executeClaimedRun(ctx, claimed); runErr != nil && !errors.Is(runErr, context.Canceled) && !errors.Is(runErr, store.ErrFencingTokenMismatch) {
				mu.Lock()
				if firstErr == nil {
					firstErr = runErr
				}
				mu.Unlock()
			}
		}(run)
	}
	wg.Wait()
	return processedRuns, firstErr
}

// RunDaemon starts the headless webhook server, polling scheduler, and Zero-NAT bidirectional Telegram Bot.
func (s *Supervisor) RunDaemon(ctx context.Context) error {
	if err := s.BootRecover(ctx); err != nil {
		return err
	}

	var srv *http.Server
	errCh := make(chan error, 1)
	if addr := strings.TrimSpace(s.cfg.Daemon.ListenAddr); addr != "" {
		srv = &http.Server{
			Addr:              addr,
			Handler:           s.Handler(),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      30 * time.Second,
			IdleTimeout:       60 * time.Second,
		}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	if s.cfg.Delivery.Telegram.Enabled && s.cfg.Delivery.Telegram.LongPolling && strings.TrimSpace(s.cfg.Delivery.Telegram.BotToken) != "" {
		poller := &delivery.TelegramPoller{
			BotToken:       strings.TrimSpace(s.cfg.Delivery.Telegram.BotToken),
			AllowedUserIDs: s.cfg.Delivery.Telegram.AllowedUserIDs,
			APIBaseURL:     s.cfg.Delivery.Telegram.APIBaseURL,
			PollTimeoutSec: s.cfg.Delivery.Telegram.PollTimeoutSec,
			Client:         s.telegramPollerHTTPClient(),
			Channel:        s.telegramChannel(),
			Callbacks:      s,
			LoadOffset: func() int64 {
				if v, ok := s.store.GetMeta("telegram_update_offset"); ok {
					if n, err := strconv.ParseInt(v, 10, 64); err == nil {
						return n
					}
				}
				return 0
			},
			SaveOffset: func(offset int64) {
				_ = s.store.SetMeta("telegram_update_offset", strconv.FormatInt(offset, 10), time.Now().UnixMilli())
			},
		}
		go func() { _ = poller.Run(ctx) }()
	}

	// Start proactive zero-human Watchers (HealthProbe / LogTail / GitHubActions)
	watchers := watcher.BuildFromConfig(s.cfg, s.worktree, s.store, func(wCtx context.Context, provider string, ev ingest.TriggerEvent) error {
		if s.IsPaused() {
			return nil
		}
		_, err := s.SubmitEventWithProvider(wCtx, provider, ev)
		return err
	})
	for _, w := range watchers {
		go watcher.RunLoop(ctx, w)
	}

	// Start Phase 2A GitHub PR discovery pollers + 24h Topic auto-close loop (Head-Drift is event-driven).
	prWatchers := watcher.BuildPRPollers(s.cfg, s.store, s, func(repoID string) ([]int, error) {
		return s.store.ListOpenPRNumbers(repoID)
	})
	for _, w := range prWatchers {
		go watcher.RunLoop(ctx, w)
	}
	s.startPRTopicCloseLoop(ctx)
	go s.RunPRAuditLoop(ctx)
	go s.RunPRShipLoop(ctx)

	// Start autonomous background maintenance GC (orphan worktrees + WAL checkpoint)
	if s.cfg.Autopilot.MaintenanceIntervalMinutes > 0 {
		maintDur := time.Duration(s.cfg.Autopilot.MaintenanceIntervalMinutes) * time.Minute
		go func() {
			mt := time.NewTicker(maintDur)
			defer mt.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-mt.C:
					_ = s.RunMaintenance(ctx)
				}
			}
		}()
	}

	// Start optional periodic calm Telegram rollup digest
	if s.cfg.Autopilot.DigestIntervalMinutes > 0 && s.cfg.Delivery.Telegram.Enabled {
		digDur := time.Duration(s.cfg.Autopilot.DigestIntervalMinutes) * time.Minute
		go func() {
			dt := time.NewTicker(digDur)
			defer dt.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-dt.C:
					s.sendGeneralMessage(ctx, s.FormatDigestHTML(ctx), true, nil)
				}
			}
		}()
	}

	pollDur := time.Duration(s.cfg.Daemon.PollIntervalMs) * time.Millisecond
	if pollDur < 25*time.Millisecond {
		pollDur = 100 * time.Millisecond
	}
	ticker := time.NewTicker(pollDur)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if srv != nil {
				shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = srv.Shutdown(shutCtx)
				cancel()
			}
			if client := s.cachedTelegramHTTPClient(); client != nil {
				client.CloseIdleConnections()
			}
			return nil
		case srvErr := <-errCh:
			return srvErr
		case <-ticker.C:
			_, _ = s.Tick(ctx, time.Now().UnixMilli(), false)
		}
	}
}

func (s *Supervisor) recordActivity(runID, kind, title, detail string, plan []store.PlanStep) {
	_, _ = s.store.AppendActivity(store.RunActivity{
		RunID:       runID,
		Kind:        kind,
		Title:       title,
		Detail:      detail,
		Plan:        plan,
		CreatedAtMs: time.Now().UnixMilli(),
	})
}

func makePlan(worktreeSt, baselineSt, agentSt, gateSt, cardSt string) []store.PlanStep {
	return []store.PlanStep{
		{Name: "Worktree", Status: worktreeSt},
		{Name: "Baseline Flake Check", Status: baselineSt},
		{Name: "Agent Propose", Status: agentSt},
		{Name: "Dual-Stage Gate", Status: gateSt},
		{Name: "Decision Card", Status: cardSt},
	}
}

func (s *Supervisor) executeClaimedRun(parentCtx context.Context, run *store.Run) error {
	rc, err := s.configForRepo(run.RepoID)
	if err != nil {
		return err
	}
	wallTimeout := time.Duration(s.cfg.Budget.RunWallTimeoutSec) * time.Second
	if wallTimeout <= 0 {
		wallTimeout = 10 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(parentCtx, wallTimeout)
	s.registerCancel(run.RunID, cancel)
	defer func() {
		s.unregisterCancel(run.RunID)
		cancel()
	}()

	// Background lease heartbeat tied to run.FencingToken (stopped explicitly BEFORE ParkRunWithCard!)
	hbStop := make(chan struct{})
	var hbOnce sync.Once
	stopHeartbeat := func() {
		hbOnce.Do(func() { close(hbStop) })
	}
	defer stopHeartbeat()
	go func() {
		interval := s.cfg.LeaseTTL() / 3
		if interval < 500*time.Millisecond {
			interval = 500 * time.Millisecond
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-hbStop:
				return
			case <-runCtx.Done():
				return
			case <-t.C:
				if hbErr := s.store.HeartbeatRun(run.RunID, run.FencingToken, s.cfg.LeaseTTL(), time.Now().UnixMilli()); errors.Is(hbErr, store.ErrFencingTokenMismatch) {
					cancel()
					return
				}
			}
		}
	}()

	s.recordActivity(run.RunID, "plan", "Claimed Run and preparing isolated git worktree",
		fmt.Sprintf("branch=%s base=%s coalesced=%dx", run.Branch, run.BaseCommitSHA, run.CoalescedCount),
		makePlan("in_progress", "pending", "pending", "pending", "pending"))

	hostCfgCopy := rc
	hostCfgCopy.Daemon.AutonomyMode = s.EffectiveAutonomyMode()
	var matchedPB *playbook.Playbook
	if pbs, pbErr := playbook.LoadDir(rc.Repo.Path, rc.Repo.PlaybooksDir); pbErr == nil && len(pbs) > 0 {
		sampleLog := ""
		if len(run.Samples) > 0 {
			sampleLog = run.Samples[0].Log
		}
		matchedPB = playbook.Match(pbs, ingest.TriggerEvent{
			SourceKind: run.SourceKind,
			Branch:     run.Branch,
			Title:      run.Title,
			RawLog:     sampleLog,
		})
	}
	eff := playbook.ApplyHostFirewall(hostCfgCopy, matchedPB)
	tgProg := s.startTelegramProgress(runCtx, run, eff.AutonomyMode)

	if eff.PlaybookName != "" {
		s.recordActivity(run.RunID, "thought", "Matched repo playbook "+eff.PlaybookName,
			fmt.Sprintf("effective autonomy_mode=%s max_files=%d max_lines=%d", eff.AutonomyMode, eff.MaxChangedFiles, eff.MaxChangedLines),
			makePlan("in_progress", "pending", "pending", "pending", "pending"))
	}

	isRefine := strings.TrimSpace(run.RefineFeedback) != ""
	ws, err := s.worktree.Prepare(runCtx, worktree.PrepareSpec{
		RepoPath:       rc.Repo.Path,
		WorktreesRoot:  rc.WorktreesRoot(),
		RunID:          run.RunID,
		Branch:         run.Branch,
		BaseCommitSHA:  run.BaseCommitSHA,
		SetupCmd:       rc.Worktree.SetupCmd,
		PassthroughEnv: rc.Worktree.PassthroughEnv,
		ReuseIfPresent: isRefine,
	})
	if err != nil {
		s.recordActivity(run.RunID, "error", "Failed to prepare isolated worktree", err.Error(),
			makePlan("failed", "canceled", "canceled", "canceled", "canceled"))
		tgProg.FinishWithText(context.Background(), "❌ <b>Worktree Error:</b> "+html.EscapeString(err.Error()))
		return s.store.SetRunStatusFenced(run.RunID, run.FencingToken, store.RunFailedRetryable, "", "", err.Error(), time.Now().UnixMilli())
	}
	if err := s.store.SetRunStatusFenced(run.RunID, run.FencingToken, store.RunLeasedRunning, ws.WorktreePath, "", "", time.Now().UnixMilli()); err != nil {
		return err
	}

	if strings.TrimSpace(eff.PreCommand) != "" && !isRefine {
		preRes, _ := worktree.ExecInProcessGroup(runCtx, ws.WorktreePath, worktree.IsolatedEnv(os.Environ(), ws.TmpDir, nil, rc.Worktree.PassthroughEnv...), eff.PreCommand)
		if preRes.ExitCode != 0 {
			s.recordActivity(run.RunID, "response", "Playbook pre_command returned non-zero (skipped LLM at $0)", gate.ScrubSecrets(preRes.Combined, s.collectExplicitSecrets()),
				makePlan("completed", "completed", "canceled", "canceled", "canceled"))
			tgProg.FinishWithText(context.Background(), "⏭ <b>Playbook Pre-Command Skipped</b> ($0 LLM spend)")
			stopHeartbeat()
			_ = s.store.SetRunStatusFenced(run.RunID, run.FencingToken, store.RunFlakySkipped, ws.WorktreePath, "", "playbook pre_command skipped", time.Now().UnixMilli())
			_ = s.worktree.Teardown(context.Background(), rc.Repo.Path, run.RunID, ws.WorktreePath, true)
			return nil
		}
	}

	baselineFailed := false
	if rc.Gate.BaselineCheck && !isRefine {
		tgProg.Update(runCtx, "Running baseline Flake Shield check ("+eff.VerifyCmd+")...")
		s.recordActivity(run.RunID, "action", "Running Pre-Agent Baseline Reproduction Check", eff.VerifyCmd,
			makePlan("completed", "in_progress", "pending", "pending", "pending"))
		baseCtx, baseCancel := context.WithTimeout(runCtx, time.Duration(rc.Gate.TimeoutSec)*time.Second)
		baseRes, _ := worktree.ExecInProcessGroup(baseCtx, ws.WorktreePath, worktree.IsolatedEnv(os.Environ(), ws.TmpDir, nil, rc.Worktree.PassthroughEnv...), eff.VerifyCmd)
		baseCancel()
		if baseRes.ExitCode == 0 {
			s.recordActivity(run.RunID, "response", "Flake Shield: baseline already passes verification gate ($0 LLM spent)",
				fmt.Sprintf("%s exited 0 in %dms on clean base %s", eff.VerifyCmd, baseRes.DurationMs, ws.BaseCommitSHA),
				makePlan("completed", "completed", "canceled", "canceled", "canceled"))
			tgProg.FinishWithText(context.Background(), "🛡 <b>Flake Shield</b>: baseline already passes <code>"+html.EscapeString(eff.VerifyCmd)+"</code> ($0 LLM spent)")
			stopHeartbeat()
			_ = s.store.SetRunStatusFenced(run.RunID, run.FencingToken, store.RunFlakySkipped, ws.WorktreePath, "", "non-reproducible flake: baseline check already green", time.Now().UnixMilli())
			_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
				EventID:          run.RunID,
				Provider:         "flake_shield",
				SourceKind:       run.SourceKind,
				RepoID:           run.RepoID,
				Branch:           run.Branch,
				FaultFingerprint: run.FaultFingerprint,
				Verdict:          "FLAKY_SKIPPED",
				Reason:           "NON_REPRODUCIBLE_FLAKY",
				Detail:           "baseline verify_cmd exited 0 without edits ($0 LLM spend)",
				CreatedAtMs:      time.Now().UnixMilli(),
			})
			_ = s.worktree.Teardown(context.Background(), rc.Repo.Path, run.RunID, ws.WorktreePath, true)
			return nil
		}
		baselineFailed = true
	}

	budgetLimits := store.BudgetLimits{
		MaxTurnsPerRun:       s.cfg.Budget.MaxTurnsPerRun,
		MaxRunCostMicros:     config.USDToMicros(eff.MaxRunCostUSD),
		MaxHourlyRunsPerRepo: s.cfg.Budget.MaxHourlyRunsPerRepo,
		MaxHourlyCostMicros:  config.USDToMicros(s.cfg.Budget.MaxHourlyCostUSD),
		MaxDailyCostMicros:   config.USDToMicros(s.cfg.Budget.MaxDailyCostUSD),
	}
	verifyRepeats := 1
	if eff.AutonomyMode == "autopilot" && rc.Autopilot.VerifyRepeats > 1 {
		verifyRepeats = rc.Autopilot.VerifyRepeats
	}
	gateLimits := gate.Limits{
		VerifyCmd:       eff.VerifyCmd,
		Timeout:         time.Duration(rc.Gate.TimeoutSec) * time.Second,
		MaxChangedFiles: eff.MaxChangedFiles,
		MaxChangedLines: eff.MaxChangedLines,
		ProtectedPaths:  rc.Gate.ProtectedPaths,
		ExplicitSecrets: s.collectExplicitSecrets(),
		PassthroughEnv:  rc.Worktree.PassthroughEnv,
		VerifyRepeats:   verifyRepeats,
	}

	sampleTexts := make([]string, 0, len(run.Samples))
	for _, smp := range run.Samples {
		sampleTexts = append(sampleTexts, smp.Log)
	}
	recentCommits := s.worktree.RecentCommitContext(runCtx, ws.WorktreePath, ws.BaseCommitSHA, 5)
	fixMemoryHints := s.buildFixMemoryHints(run.RepoID, run.FaultFingerprint)

	maxAttempts := 1 + eff.MaxSelfHealAttempts
	if eff.AutonomyMode == "diagnose" {
		maxAttempts = 1
	}
	estCostMicros := config.USDToMicros(s.cfg.Agent.EstimatedCostPerAttemptUSD)

	var (
		history           []gate.AttemptHistory
		priorGateFeedback string
		lastPropose       agent.ProposeResult
		lastGate          gate.Report
		blockReason       string
	)

	// Stable DBOS step epoch so crash recovery replays completed steps instead of re-charging LLM!
	stepEpoch := "initial"
	if isRefine {
		stepEpoch = fmt.Sprintf("refine_%d", len(run.RefineFeedback))
	}

	// Ensure FallbackEngine resets any partial edits left by a failed primary attempt before running Secondary.
	if fbEng, ok := s.engine.(*agent.FallbackEngine); ok {
		fbEng.OnBeforeFallback = func(rCtx context.Context, _ agent.ProposeRequest) error {
			return s.worktree.ResetToBase(rCtx, ws)
		}
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if runCtx.Err() != nil {
			return runCtx.Err()
		}

		tgProg.Update(runCtx, fmt.Sprintf("Running %s engine (attempt %d/%d)...", s.engine.Name(), attempt, maxAttempts))
		s.recordActivity(run.RunID, "action", fmt.Sprintf("Invoking Agent Engine (%s) — attempt %d/%d", s.engine.Name(), attempt, maxAttempts),
			fmt.Sprintf("autonomy_mode=%s", eff.AutonomyMode),
			makePlan("completed", "completed", "in_progress", "pending", "pending"))

		proposeStepKey := fmt.Sprintf("%s_propose_%d", stepEpoch, attempt)
		stepRec, existed, err := s.store.BeginOrGetStep(run.RunID, proposeStepKey, time.Now().UnixMilli())
		if err != nil {
			return err
		}

		if existed && stepRec.Phase == store.StepCompleted && stepRec.OutputJSON != "" {
			_ = json.Unmarshal([]byte(stepRec.OutputJSON), &lastPropose)
		} else {
			selfHealDelta := 0
			if attempt > 1 {
				selfHealDelta = 1
			}
			if bErr := s.store.CheckAndChargeBudget(run.RunID, run.FencingToken, 1, selfHealDelta, estCostMicros, budgetLimits, time.Now().UnixMilli()); bErr != nil {
				s.recordActivity(run.RunID, "error", "Budget circuit breaker tripped", bErr.Error(),
					makePlan("completed", "completed", "failed", "canceled", "canceled"))
				tgProg.FinishWithText(context.Background(), "🛑 <b>Budget Circuit Tripped:</b> "+html.EscapeString(bErr.Error()))
				stopHeartbeat()
				_ = s.worktree.ResetToBase(context.Background(), ws)
				return nil
			}

			propRes, propErr := s.engine.Propose(runCtx, agent.ProposeRequest{
				RunID:                run.RunID,
				Attempt:              attempt,
				WorktreePath:         ws.WorktreePath,
				TmpDir:               ws.TmpDir,
				Branch:               run.Branch,
				BaseCommitSHA:        ws.BaseCommitSHA,
				Title:                run.Title,
				ExceptionType:        run.ExceptionType,
				CoalescedCount:       run.CoalescedCount,
				EventSamples:         sampleTexts,
				RecentCommits:        recentCommits,
				FixMemoryHints:       fixMemoryHints,
				PlaybookInstructions: eff.Instructions,
				PriorGateFeedback:    priorGateFeedback,
				HumanRefineFeedback:  run.RefineFeedback,
				VerifyCmd:            eff.VerifyCmd,
				ProtectedPaths:       rc.Gate.ProtectedPaths,
				ReadOnly:             eff.AutonomyMode == "diagnose",
			})
			lastPropose = propRes
			if propErr != nil && runCtx.Err() != nil {
				return runCtx.Err()
			}
			// Reconcile actual reported LLM turns/cost above static estimate
			if propRes.TurnsUsed > 1 || propRes.CostUSDMicros > estCostMicros {
				extraTurns := propRes.TurnsUsed - 1
				if extraTurns < 0 {
					extraTurns = 0
				}
				extraCost := propRes.CostUSDMicros - estCostMicros
				if extraCost < 0 {
					extraCost = 0
				}
				_ = s.store.RecordActualUsageDelta(run.RunID, extraTurns, extraCost, time.Now().UnixMilli())
			}
			if propErr == nil {
				rawOut, _ := json.Marshal(propRes)
				_ = s.store.CompleteStep(run.RunID, proposeStepKey, "", string(rawOut), time.Now().UnixMilli())
			} else {
				_ = s.worktree.ResetToBase(runCtx, ws)
				priorGateFeedback = "Agent engine invocation error: " + propErr.Error()
				blockReason = priorGateFeedback
				continue
			}
		}

		if eff.AutonomyMode == "diagnose" {
			_ = s.worktree.ResetToBase(context.Background(), ws)
			stopHeartbeat()
			diagCard, parkErr := s.store.ParkRunWithCard(
				run.RunID,
				run.FencingToken,
				store.RunAwaitingApproval,
				store.DecisionCard{
					CardKind:           store.CardDiagnosedOnly,
					RiskLevel:          "LOW",
					BaseCommitSHA:      ws.BaseCommitSHA,
					TriggerSummary:     s.formatTriggerSummary(run),
					RootCause:          nonEmpty(lastPropose.RootCause, "Root cause diagnosed in read-only mode"),
					GateIntegrityBadge: "READ_ONLY_DIAGNOSE_MODE",
					GateCommand:        eff.VerifyCmd,
					GateExitCode:       0,
					GateOutputExcerpt:  "Autonomy mode is 'diagnose' (Stopping Point: Root Cause Only; zero code mutations proposed).",
					WorktreePath:       ws.WorktreePath,
				},
				s.cfg.Budget.CircuitFailureThreshold,
				s.cfg.Budget.CircuitBaseBackoffSec,
				s.cfg.Debounce.CooldownSec,
				time.Now().UnixMilli(),
			)
			if parkErr != nil {
				return parkErr
			}
			s.recordActivity(run.RunID, "response", "Completed read-only diagnosis (diagnose mode)", diagCard.RootCause,
				makePlan("completed", "completed", "completed", "completed", "completed"))
			s.deliverCardWithProgress(context.Background(), diagCard, tgProg)
			return nil
		}

		if err := s.store.SetRunStatusFenced(run.RunID, run.FencingToken, store.RunVerifyingGate, ws.WorktreePath, "", "", time.Now().UnixMilli()); err != nil {
			return err
		}
		tgProg.Update(runCtx, fmt.Sprintf("Running Dual-Stage Gate (%s, attempt %d)...", eff.VerifyCmd, attempt))
		s.recordActivity(run.RunID, "action", fmt.Sprintf("Running Dual-Stage Verification Gate (attempt %d)", attempt), eff.VerifyCmd,
			makePlan("completed", "completed", "completed", "in_progress", "pending"))

		gateRep, gateErr := gate.VerifyWorkspace(runCtx, s.worktree, ws, attempt, gateLimits)
		if gateErr != nil {
			if runCtx.Err() != nil {
				return runCtx.Err()
			}
			return gateErr
		}
		lastGate = gateRep

		if gateRep.Passed {
			// Commit the verified candidate FIRST so the immutable commit object is anchored BEFORE
			// running any optional read-only Adversarial Diff Reviewer (prevents post-gate worktree tampering!).
			snap, commitErr := s.worktree.CommitVerifiedCandidate(runCtx, ws, worktree.CommitMeta{
				RunID:         run.RunID,
				CorrelationID: run.CorrelationID,
				HopCount:      run.HopCount,
				Summary:       gate.ScrubSecrets(lastPropose.CommitSummary, s.collectExplicitSecrets()),
			})
			if commitErr != nil {
				blockReason = commitErr.Error()
				break
			}

			// Optional independent read-only Adversarial Diff Review in autopilot mode:
			// charged against budget; if critic rejects and attempts remain, reset worktree & auto-iterate!
			var reviewVerdict policy.ReviewVerdict
			if eff.AutonomyMode == "autopilot" && rc.Autopilot.ReviewerEnabled {
				if rev := s.getReviewerForRepo(rc); rev != nil {
					if bErr := s.store.CheckAndChargeBudget(run.RunID, run.FencingToken, 1, 0, estCostMicros, budgetLimits, time.Now().UnixMilli()); bErr != nil {
						reviewVerdict = policy.ReviewVerdict{Evaluated: true, Approved: false, Engine: rev.Name(), Reason: "budget exceeded before adversarial review: " + bErr.Error()}
					} else {
						tgProg.Update(runCtx, fmt.Sprintf("Running independent adversarial diff review (%s)...", rev.Name()))
						s.recordActivity(run.RunID, "action", "Running independent read-only Adversarial Diff Review", rev.Name(),
							makePlan("completed", "completed", "completed", "in_progress", "pending"))
						rv, rvErr := rev.Review(runCtx, agent.ReviewRequest{
							RunID:              run.RunID,
							WorktreePath:       ws.WorktreePath,
							TmpDir:             ws.TmpDir,
							Branch:             run.Branch,
							RootCause:          gate.ScrubSecrets(lastPropose.RootCause, s.collectExplicitSecrets()),
							UnifiedDiff:        gate.ScrubSecrets(snap.UnifiedDiff, s.collectExplicitSecrets()),
							TouchedPaths:       snap.Stats.TouchedPaths,
							GateCommand:        eff.VerifyCmd,
							GateIntegrityBadge: gateRep.GateIntegrityBadge,
							GateOutputExcerpt:  gateRep.TailExcerpt,
						})
						if rvErr != nil && !rv.Evaluated {
							rv = policy.ReviewVerdict{Evaluated: true, Approved: false, Engine: rev.Name(), Reason: rvErr.Error()}
						}
						reviewVerdict = rv
						minConf := rc.Autopilot.MinReviewConfidence
						if minConf <= 0 {
							minConf = 75
						}
						if (!rv.Approved || rv.Confidence < minConf) && attempt < maxAttempts {
							s.recordActivity(run.RunID, "thought",
								fmt.Sprintf("Adversarial reviewer rejected (conf=%d%%) — auto-iterating attempt %d", rv.Confidence, attempt+1),
								rv.Reason,
								makePlan("completed", "completed", "in_progress", "completed", "pending"))
							_ = s.worktree.ResetToBase(runCtx, ws)
							priorGateFeedback = fmt.Sprintf(
								"Independent Adversarial Code Review rejected your previous patch (confidence=%d%%, flags=%v): %s. Fix these concerns cleanly while keeping %s green.",
								rv.Confidence, rv.RiskFlags, rv.Reason, eff.VerifyCmd,
							)
							continue
						}
					}
				}
			}

			cardKind := store.CardVerifiedReady
			if eff.AutonomyMode == "shadow" {
				cardKind = store.CardShadowVerified
			}

			// CRITICAL: Stop lease heartbeat BEFORE ParkRunWithCard transitions status to AWAITING_APPROVAL
			// so the heartbeat goroutine NEVER cancels Autopilot's Bors/Apply/Soak context!
			stopHeartbeat()

			card, parkErr := s.store.ParkRunWithCard(
				run.RunID,
				run.FencingToken,
				store.RunAwaitingApproval,
				store.DecisionCard{
					CardKind:           cardKind,
					RiskLevel:          gateRep.RiskLevel,
					BaseCommitSHA:      ws.BaseCommitSHA,
					PatchCommitSHA:     snap.CommitSHA,
					PatchSHA256:        snap.PatchSHA256,
					PatchDiff:          gate.ScrubSecrets(snap.UnifiedDiff, s.collectExplicitSecrets()),
					ChangedFiles:       snap.Stats.ChangedFiles,
					AddedLines:         snap.Stats.AddedLines,
					DeletedLines:       snap.Stats.DeletedLines,
					TriggerSummary:     s.formatTriggerSummary(run),
					RootCause:          gate.ScrubSecrets(nonEmpty(lastPropose.RootCause, "Resolved fault verified by deterministic gate"), s.collectExplicitSecrets()),
					GateIntegrityBadge: gateRep.GateIntegrityBadge,
					GateCommand:        eff.VerifyCmd,
					GateExitCode:       gateRep.ExitCode,
					GateDurationMs:     gateRep.DurationMs,
					GateOutputExcerpt:  gateRep.TailExcerpt,
					WorktreePath:       ws.WorktreePath,
				},
				s.cfg.Budget.CircuitFailureThreshold,
				s.cfg.Budget.CircuitBaseBackoffSec,
				s.cfg.Debounce.CooldownSec,
				time.Now().UnixMilli(),
			)
			if parkErr != nil {
				return parkErr
			}

			// Zero-Touch Closed-Loop Autopilot Path (Policy Gate -> Bors Fresh-Base -> Apply -> Post-Verify/Auto-Rollback)
			// Uses a fresh timeout context derived from parentCtx (isolated from the stopped lease heartbeat).
			if eff.AutonomyMode == "autopilot" && card.CardKind == store.CardVerifiedReady {
				apCtx, apCancel := context.WithTimeout(parentCtx, wallTimeout)
				handled, escReason, apErr := s.tryAutopilotZeroTouchLand(apCtx, run, card, gateRep, snap, baselineFailed, reviewVerdict, eff, rc, tgProg)
				apCancel()
				if apErr != nil {
					return apErr
				}
				if handled {
					return nil
				}
				// Gracefully escalated to human sign-off with exact policy blocker reason!
				s.deliverCardWithProgressAndNote(context.Background(), card, tgProg, escReason)
				return nil
			}

			s.recordActivity(run.RunID, "elicitation", fmt.Sprintf("Verification Gate PASSED (%s) — awaiting human decision", cardKind),
				fmt.Sprintf("%s · +%d/-%d across %d files", gateRep.GateIntegrityBadge, snap.Stats.AddedLines, snap.Stats.DeletedLines, snap.Stats.ChangedFiles),
				makePlan("completed", "completed", "completed", "completed", "completed"))

			if eff.AutonomyMode != "shadow" {
				s.deliverCardWithProgress(context.Background(), card, tgProg)
			}
			return nil
		}

		s.recordActivity(run.RunID, "thought", fmt.Sprintf("Gate attempt %d rejected (%s, exit=%d)", attempt, gateRep.Stage, gateRep.ExitCode),
			gateRep.TailExcerpt,
			makePlan("completed", "completed", "completed", "failed", "pending"))

		if stop, reason := gate.DetectThrashing(history, gateRep, gateLimits); stop {
			blockReason = "Early-stop thrashing guard: " + reason
			break
		}
		if gateRep.Stage == gate.StagePostGateTamper {
			_ = s.worktree.ResetToBase(runCtx, ws)
		}

		history = append(history, gate.AttemptHistory{
			Attempt:           attempt,
			ErrorFingerprint:  gateRep.ErrorFingerprint,
			DiffSHA256:        gateRep.DiffSHA256,
			FailingTestsCount: gateRep.FailingTestsCount,
			ChangedFiles:      gateRep.Stats.ChangedFiles,
			ChangedLines:      gateRep.Stats.AddedLines + gateRep.Stats.DeletedLines,
		})
		priorGateFeedback = gateRep.TailExcerpt
		if attempt == maxAttempts {
			blockReason = fmt.Sprintf("exhausted %d verification gate attempts", maxAttempts)
		}
	}

	_ = s.worktree.ResetToBase(context.Background(), ws)
	stopHeartbeat()
	rootCause := strings.TrimSpace(lastPropose.RootCause)
	if rootCause == "" {
		rootCause = "Auto-fix halted before passing verification gate."
	}
	if blockReason != "" {
		rootCause = fmt.Sprintf("%s [Auto-fix halted: %s]", rootCause, blockReason)
	}

	blockedCard, parkErr := s.store.ParkRunWithCard(
		run.RunID,
		run.FencingToken,
		store.RunDiagnosedBlocked,
		store.DecisionCard{
			CardKind:           store.CardDiagnosedBlocked,
			RiskLevel:          nonEmpty(lastGate.RiskLevel, "MEDIUM"),
			BaseCommitSHA:      ws.BaseCommitSHA,
			TriggerSummary:     s.formatTriggerSummary(run),
			RootCause:          rootCause,
			GateIntegrityBadge: nonEmpty(lastGate.GateIntegrityBadge, "BLOCKED"),
			GateCommand:        eff.VerifyCmd,
			GateExitCode:       lastGate.ExitCode,
			GateDurationMs:     lastGate.DurationMs,
			GateOutputExcerpt:  nonEmpty(lastGate.TailExcerpt, blockReason),
			WorktreePath:       ws.WorktreePath,
		},
		s.cfg.Budget.CircuitFailureThreshold,
		s.cfg.Budget.CircuitBaseBackoffSec,
		0,
		time.Now().UnixMilli(),
	)
	if parkErr != nil {
		return parkErr
	}
	_ = s.store.RecordFixMemory(store.FixMemoryEntry{
		RepoID:           run.RepoID,
		FaultFingerprint: run.FaultFingerprint,
		Outcome:          "DIAGNOSED_BLOCKED",
		TouchedPaths:     strings.Join(lastGate.Stats.TouchedPaths, ", "),
		RootCause:        rootCause,
		Lesson:           fmt.Sprintf("Blocked after gate failure (%s): %s", lastGate.Stage, singleLineClip(blockReason, 200)),
		RunID:            run.RunID,
	})
	s.recordActivity(run.RunID, "error", "Escalated cleanly to DIAGNOSED_BLOCKED (unverified edits reset)", blockReason,
		makePlan("completed", "completed", "completed", "failed", "completed"))
	if eff.AutonomyMode != "shadow" {
		s.deliverCardWithProgress(context.Background(), blockedCard, tgProg)
	}
	return nil
}

func (s *Supervisor) PreviewCardApply(ctx context.Context, cardIDOrPrefix string) (worktree.ApplyPreview, error) {
	card, err := s.store.GetCard(cardIDOrPrefix)
	if err != nil {
		return worktree.ApplyPreview{}, err
	}
	rc, err := s.configForRepo(card.RepoID)
	if err != nil {
		return worktree.ApplyPreview{}, err
	}
	return s.worktree.PreviewApplyZeroTouch(ctx, worktree.ApplySpec{
		RepoPath:       rc.Repo.Path,
		TargetBranch:   card.Branch,
		BaseCommitSHA:  card.BaseCommitSHA,
		PatchCommitSHA: card.PatchCommitSHA,
		PatchDiff:      card.PatchDiff,
		RunID:          card.RunID,
	})
}

func (s *Supervisor) ApproveCard(ctx context.Context, cardIDOrPrefix string, expectedRev int, actor string) (store.DecisionCard, worktree.ApplyResult, error) {
	return s.applyCardInternal(ctx, cardIDOrPrefix, expectedRev, actor, "", "", false)
}

func (s *Supervisor) applyCardInternal(ctx context.Context, cardIDOrPrefix string, expectedRev int, actor, overridePatchSHA, expectedTargetSHA string, suppressNotify bool) (store.DecisionCard, worktree.ApplyResult, error) {
	found, err := s.store.GetCard(cardIDOrPrefix)
	if err != nil {
		return store.DecisionCard{}, worktree.ApplyResult{}, err
	}
	applyingCard, err := s.store.BeginCardApplyCAS(found.CardID, expectedRev, actor, time.Now().UnixMilli())
	if err != nil {
		return store.DecisionCard{}, worktree.ApplyResult{}, err
	}

	run, err := s.store.GetRun(applyingCard.RunID)
	if err != nil {
		_ = s.store.RevertCardApplyOnError(applyingCard.CardID, err.Error(), time.Now().UnixMilli())
		return store.DecisionCard{}, worktree.ApplyResult{}, err
	}
	repoID := applyingCard.RepoID
	if strings.TrimSpace(repoID) == "" {
		repoID = run.RepoID
	}
	rc, err := s.configForRepo(repoID)
	if err != nil {
		_ = s.store.RevertCardApplyOnError(applyingCard.CardID, err.Error(), time.Now().UnixMilli())
		return store.DecisionCard{}, worktree.ApplyResult{}, err
	}

	patchSHA := applyingCard.PatchCommitSHA
	if strings.TrimSpace(overridePatchSHA) != "" {
		patchSHA = strings.TrimSpace(overridePatchSHA)
	}

	applyRes, err := s.worktree.ApplyZeroTouch(ctx, worktree.ApplySpec{
		RepoPath:          rc.Repo.Path,
		TargetBranch:      applyingCard.Branch,
		BaseCommitSHA:     applyingCard.BaseCommitSHA,
		ExpectedTargetSHA: expectedTargetSHA,
		PatchCommitSHA:    patchSHA,
		PatchDiff:         applyingCard.PatchDiff,
		RunID:             applyingCard.RunID,
		Summary:           applyingCard.RootCause,
		CorrelationID:     run.CorrelationID,
		HopCount:          run.HopCount,
	})
	if err != nil {
		_ = s.store.RevertCardApplyOnError(applyingCard.CardID, err.Error(), time.Now().UnixMilli())
		return store.DecisionCard{}, worktree.ApplyResult{}, err
	}

	// Use applyRes.PreApplyRefSHA captured INSIDE worktree.Manager.lockRepo (prevents concurrent-commit rollback wipe!)
	_ = s.store.RecordApplyUndo(store.ApplyUndoRecord{
		CardID:           applyingCard.CardID,
		RepoPath:         rc.Repo.Path,
		TargetBranch:     applyingCard.Branch,
		PreApplyRefSHA:   applyRes.PreApplyRefSHA,
		AppliedCommitSHA: applyRes.AppliedCommit,
		Strategy:         applyRes.Strategy,
		FallbackBranch:   applyRes.FallbackBranch,
		AppliedAtMs:      time.Now().UnixMilli(),
	})

	artifactKey := "commit:" + applyRes.AppliedCommit
	if applyRes.FallbackBranch != "" {
		artifactKey = "branch:" + applyRes.FallbackBranch
		_ = s.store.RecordAutonomousArtifact(run.RepoID, "commit:"+applyRes.AppliedCommit, run.RunID, run.CorrelationID, run.HopCount, time.Now().UnixMilli())
	}

	finalCard, err := s.store.CompleteCardApply(applyingCard.CardID, applyRes.Detail, artifactKey, time.Now().UnixMilli())
	if err != nil {
		return store.DecisionCard{}, applyRes, err
	}

	_ = s.worktree.Teardown(ctx, rc.Repo.Path, applyingCard.RunID, applyingCard.WorktreePath, true)
	if !suppressNotify {
		// Skip duplicating Telegram message if the user already triggered Approve inside Telegram (poller edits in-place!)
		s.deliverCardIdempotent(ctx, finalCard, strings.HasPrefix(actor, "telegram:"))
	}
	return finalCard, applyRes, nil
}

func (s *Supervisor) UndoCardApply(ctx context.Context, cardIDOrPrefix, actor string) (store.DecisionCard, string, error) {
	found, err := s.store.GetCard(cardIDOrPrefix)
	if err != nil {
		return store.DecisionCard{}, "", err
	}
	if found.Status != store.CardApplied {
		return store.DecisionCard{}, "", fmt.Errorf("card %s is in status %s (only APPLIED cards can be undone)", found.CardID, found.Status)
	}
	undoRec, err := s.store.GetApplyUndo(found.CardID)
	if err != nil {
		return store.DecisionCard{}, "", err
	}
	detail, err := s.worktree.UndoZeroTouchApply(ctx, undoRec.RepoPath, undoRec.TargetBranch, undoRec.PreApplyRefSHA, undoRec.AppliedCommitSHA, undoRec.FallbackBranch)
	if err != nil {
		return store.DecisionCard{}, "", err
	}
	undoneCard, err := s.store.MarkCardUndone(found.CardID, actor, detail, time.Now().UnixMilli())
	if err != nil {
		return store.DecisionCard{}, detail, err
	}
	s.deliverCardIdempotent(ctx, undoneCard, strings.HasPrefix(actor, "telegram:"))
	return undoneCard, detail, nil
}

func (s *Supervisor) RejectCard(ctx context.Context, cardIDOrPrefix string, expectedRev int, actor string, muteDuration time.Duration, reason string) (store.DecisionCard, error) {
	found, err := s.store.GetCard(cardIDOrPrefix)
	if err != nil {
		return store.DecisionCard{}, err
	}
	rejected, err := s.store.RejectCardCAS(found.CardID, expectedRev, actor, muteDuration, reason, time.Now().UnixMilli())
	if err != nil {
		return store.DecisionCard{}, err
	}
	rc, err := s.configForRepo(rejected.RepoID)
	if err != nil {
		return store.DecisionCard{}, err
	}
	_ = s.worktree.Teardown(ctx, rc.Repo.Path, rejected.RunID, rejected.WorktreePath, true)
	s.deliverCardIdempotent(ctx, rejected, strings.HasPrefix(actor, "telegram:"))
	return rejected, nil
}

func (s *Supervisor) RefineCard(_ context.Context, cardIDOrPrefix string, expectedRev int, actor, feedback string) (store.Run, error) {
	found, err := s.store.GetCard(cardIDOrPrefix)
	if err != nil {
		return store.Run{}, err
	}
	return s.store.RefineCardCAS(found.CardID, expectedRev, actor, feedback, time.Now().UnixMilli())
}

func (s *Supervisor) CancelRun(ctx context.Context, runID, reason string) error {
	s.cancelSupersededRuns([]string{runID})
	if err := s.store.CancelRun(runID, reason, time.Now().UnixMilli()); err != nil {
		return err
	}
	if run, err := s.store.GetRun(runID); err == nil && run.WorktreePath != "" {
		rc, rcErr := s.configForRepo(run.RepoID)
		if rcErr != nil {
			return rcErr
		}
		_ = s.worktree.Teardown(ctx, rc.Repo.Path, run.RunID, run.WorktreePath, true)
	}
	s.recordActivity(runID, "error", "Run canceled by user (-PGID)", reason,
		makePlan("canceled", "canceled", "canceled", "canceled", "canceled"))
	return nil
}

func (s *Supervisor) TakeoverCard(ctx context.Context, cardIDOrPrefix string) (string, error) {
	card, err := s.store.GetCard(cardIDOrPrefix)
	if err != nil {
		return "", err
	}
	if card.WorktreePath != "" {
		if info, statErr := os.Stat(card.WorktreePath); statErr == nil && info.IsDir() {
			return card.WorktreePath, nil
		}
	}
	targetSHA := card.BaseCommitSHA
	if card.PatchCommitSHA != "" {
		targetSHA = card.PatchCommitSHA
	}
	rc, err := s.configForRepo(card.RepoID)
	if err != nil {
		return "", err
	}
	ws, err := s.worktree.Prepare(ctx, worktree.PrepareSpec{
		RepoPath:      rc.Repo.Path,
		WorktreesRoot: rc.WorktreesRoot(),
		RunID:         card.RunID,
		Branch:        card.Branch,
		BaseCommitSHA: targetSHA,
		SetupCmd:      rc.Worktree.SetupCmd,
	})
	if err != nil {
		return "", err
	}
	return ws.WorktreePath, nil
}

func (s *Supervisor) deliverCardWithProgress(ctx context.Context, card store.DecisionCard, tgProg *tgProgressTracker) {
	s.deliverCardWithProgressAndNote(ctx, card, tgProg, "")
}

func (s *Supervisor) deliverCardWithProgressAndNote(ctx context.Context, card store.DecisionCard, tgProg *tgProgressTracker, note string) {
	skipTelegram := false
	if tgProg != nil {
		preview := note
		if preview == "" {
			preview = s.PreviewCardStrategy(ctx, card.CardID)
		}
		if tgProg.FinishWithCard(ctx, card, preview) {
			skipTelegram = true
			stepKey := fmt.Sprintf("deliver_telegram_rev_%d_status_%s", card.Rev, card.Status)
			_, _, _ = s.store.BeginOrGetStep(card.RunID, stepKey, time.Now().UnixMilli())
			_ = s.store.CompleteStep(card.RunID, stepKey, fmt.Sprintf("tg:edited:%d", tgProg.msgID), "", time.Now().UnixMilli())
		}
	}
	s.deliverCardIdempotent(ctx, card, skipTelegram)
}

func (s *Supervisor) deliverCardIdempotent(ctx context.Context, card store.DecisionCard, skipTelegram bool) {
	for _, ch := range s.channels {
		if skipTelegram && ch.Name() == "telegram" {
			continue
		}
		stepKey := fmt.Sprintf("deliver_%s_rev_%d_status_%s", ch.Name(), card.Rev, card.Status)
		rec, existed, err := s.store.BeginOrGetStep(card.RunID, stepKey, time.Now().UnixMilli())
		if err != nil {
			continue
		}
		if existed && rec.Phase == store.StepCompleted {
			continue
		}
		extRef, dErr := ch.Deliver(ctx, card)
		if dErr == nil {
			_ = s.store.CompleteStep(card.RunID, stepKey, extRef, "", time.Now().UnixMilli())
		}
	}
}

func (s *Supervisor) registerCancel(runID string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancels[runID] = cancel
}

func (s *Supervisor) unregisterCancel(runID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cancels, runID)
}

func (s *Supervisor) cancelSupersededRuns(runIDs []string) {
	if len(runIDs) == 0 {
		return
	}
	s.mu.Lock()
	var toCancel []context.CancelFunc
	for _, id := range runIDs {
		if fn, ok := s.cancels[id]; ok {
			toCancel = append(toCancel, fn)
		}
	}
	s.mu.Unlock()
	for _, fn := range toCancel {
		fn()
	}
}

func (s *Supervisor) collectExplicitSecrets() []string {
	var secrets []string
	for _, v := range []string{
		s.cfg.Daemon.WebhookSecret,
		s.cfg.Daemon.GitHubWebhookSecret,
		s.cfg.Daemon.SentryClientSecret,
		s.cfg.Daemon.GitLabWebhookToken,
		s.cfg.Delivery.Webhook.Secret,
		s.cfg.Delivery.Telegram.BotToken,
		s.cfg.Watchers.GitHubActions.Token,
	} {
		if strings.TrimSpace(v) != "" {
			secrets = append(secrets, v)
		}
	}
	return secrets
}

func (s *Supervisor) formatTriggerSummary(r *store.Run) string {
	if r.Title != "" {
		return fmt.Sprintf("%s: %s", r.SourceKind, r.Title)
	}
	if r.ExceptionType != "" {
		return fmt.Sprintf("%s (%s)", r.SourceKind, r.ExceptionType)
	}
	return r.SourceKind
}

func nonEmpty(a, fallback string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
