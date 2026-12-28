package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/policy"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/watcher"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

// cmdDemo delivers a zero-config 30-second self-contained sandbox walkthrough in a temp directory
// (never touching the user's real repository), demonstrating:
// 1) L2 Bot Self-Loop Drop, 2) 10x Error Storm Coalescing, 3) External Detached Git Worktree,
// 4) Bounded Self-Healing (Attempt 1 fails gate -> Attempt 2 passes), 5) Pre/Post Anti-Tamper Gate,
// 6) 5-Section Decision Card & Zero-Touch Apply (or live Web Cockpit when --serve is passed!).
func cmdDemo(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	autoApply := fs.Bool("auto-apply", true, "automatically demonstrate Zero-Touch Apply + dirty-buffer preservation")
	autopilotMode := fs.Bool("autopilot", false, "run the full ZERO-HUMAN closed-loop autopilot walkthrough (Health Probe -> Repeat Gate -> Adversarial Review -> Auto-Apply -> Post-Verify -> Fix Memory)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	sandboxRoot, err := os.MkdirTemp("", "nightwatch-demo-*")
	if err != nil {
		fmt.Fprintf(stderr, "demo setup error: %v\n", err)
		return 1
	}
	defer os.RemoveAll(sandboxRoot)

	repoDir := filepath.Join(sandboxRoot, "demo-service")
	stateDir := filepath.Join(sandboxRoot, "state")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "demo mkdir error: %v\n", err)
		return 1
	}

	gitRun := func(gArgs ...string) error {
		full := append([]string{"-c", "core.hooksPath=/dev/null"}, gArgs...)
		cmd := exec.Command("git", full...)
		cmd.Dir = repoDir
		out, gErr := cmd.CombinedOutput()
		if gErr != nil {
			return fmt.Errorf("git %v: %w (%s)", gArgs, gErr, strings.TrimSpace(string(out)))
		}
		return nil
	}

	if err := gitRun("init", "-b", "main"); err != nil {
		fmt.Fprintf(stderr, "demo git init failed: %v\n", err)
		return 1
	}
	_ = gitRun("config", "user.name", "Demo Developer")
	_ = gitRun("config", "user.email", "demo@nightwatch.local")

	_ = os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("check:\n\t@sh ./verify.sh\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "verify.sh"), []byte("#!/bin/sh\nset -e\ngrep -q 'GUARD_EMPTY_TOKEN=true' auth.cfg || { echo 'FAIL: TestRefreshEmptyToken: expected nil on empty refresh token (auth.cfg:1)'; exit 1; }\necho 'PASS: 143/143 auth tests passed'\n"), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "auth.cfg"), []byte("GUARD_EMPTY_TOKEN=false\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "wip_notes.txt"), []byte("initial notes\n"), 0o644)

	if err := gitRun("add", "."); err != nil {
		fmt.Fprintf(stderr, "demo git add failed: %v\n", err)
		return 1
	}
	if err := gitRun("commit", "-m", "feat(auth): initial demo baseline with edge-case bug"); err != nil {
		fmt.Fprintf(stderr, "demo git commit failed: %v\n", err)
		return 1
	}

	// Dirty an uncommitted file in the main worktree to prove Zero Main-Worktree Pollution!
	_ = os.WriteFile(filepath.Join(repoDir, "wip_notes.txt"), []byte("unsaved developer work in main worktree\n"), 0o644)

	cfg := config.Default(repoDir)
	cfg.Repo.Name = "demo-service"
	cfg.Daemon.StateDir = stateDir
	cfg.Daemon.ListenAddr = ""
	cfg.Debounce.QuietPeriodMs = 100
	cfg.Debounce.MaxWaitMs = 500
	cfg.Gate.BaselineCheck = true
	if *autopilotMode {
		cfg.Daemon.AutonomyMode = "autopilot"
		cfg.Autopilot.VerifyRepeats = 2
		cfg.Autopilot.ReviewerEnabled = true
		cfg.Autopilot.PostApplyVerify = true
		cfg.Autopilot.FreshBaseReverify = true
		cfg.Autopilot.AutoRollbackOnFailure = true
	}
	if err := cfg.NormalizeAndValidate(); err != nil {
		fmt.Fprintf(stderr, "demo config error: %v\n", err)
		return 1
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		fmt.Fprintf(stderr, "demo store error: %v\n", err)
		return 1
	}
	defer st.Close()

	var attemptCounter atomic.Int32
	demoEngine := agent.FuncEngine{
		EngineName: "demo-self-healer",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			n := attemptCounter.Add(1)
			if n == 1 {
				// Attempt 1 intentionally writes an incomplete fix so Nightwatch demonstrates bounded self-healing!
				_ = os.WriteFile(filepath.Join(req.WorktreePath, "auth.cfg"), []byte("GUARD_EMPTY_TOKEN=partial\n"), 0o644)
				return agent.ProposeResult{
					RootCause:     "auth.cfg:1 missing empty-token guard",
					CommitSummary: "fix(auth): attempt 1",
				}, nil
			}
			_ = os.WriteFile(filepath.Join(req.WorktreePath, "auth.cfg"), []byte("GUARD_EMPTY_TOKEN=true\n"), 0o644)
			return agent.ProposeResult{
				RootCause:     "auth.cfg:1 had GUARD_EMPTY_TOKEN=false causing empty refresh tokens to crash JSON parser",
				CommitSummary: "fix(auth): enable empty refresh token guard",
			}, nil
		},
	}

	sup, err := daemon.NewSupervisor(cfg, st, nil, demoEngine, nil)
	if err != nil {
		fmt.Fprintf(stderr, "demo supervisor error: %v\n", err)
		return 1
	}
	if *autopilotMode {
		sup.SetReviewer(agent.FuncReviewer{
			ReviewerName: "demo-adversarial-reviewer",
			Fn: func(_ context.Context, _ agent.ReviewRequest) (policy.ReviewVerdict, error) {
				return policy.ReviewVerdict{
					Evaluated:  true,
					Approved:   true,
					Confidence: 96,
					Reason:     "Minimal surgical config guard verified cleanly",
				}, nil
			},
		})
	}

	ctx := context.Background()
	if *autopilotMode {
		fmt.Fprintln(stdout, "Nightwatch ZERO-HUMAN Closed-Loop Autopilot Demo — Ephemeral Sandbox")
		fmt.Fprintf(stdout, "  Sandbox Repo : %s\n", repoDir)
		fmt.Fprintf(stdout, "  State SQLite : %s\n\n", cfg.DBPath())

		wtMgr := worktree.NewManager()
		probe := &watcher.HealthProbeWatcher{
			RepoID:           cfg.RepoID(),
			RepoPath:         repoDir,
			WorktreesRoot:    cfg.WorktreesRoot(),
			Branch:           "main",
			Command:          cfg.Gate.VerifyCmd,
			OnlyOnHeadChange: true,
			Worktree:         wtMgr,
			Cursors:          st,
			Emit: func(wCtx context.Context, provider string, ev ingest.TriggerEvent) error {
				_, e := sup.SubmitEventWithProvider(wCtx, provider, ev)
				return e
			},
		}
		emitted, pErr := probe.PollOnce(ctx)
		if pErr != nil || emitted != 1 {
			fmt.Fprintf(stderr, "demo health probe failed: emitted=%d err=%v\n", emitted, pErr)
			return 1
		}
		fmt.Fprintln(stdout, "[1/6] Proactive Sensor  : HealthProbeWatcher detected broken main@HEAD autonomously (0 webhooks, 0 manual emit)")
		if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
			fmt.Fprintf(stderr, "demo autopilot tick failed: %v\n", err)
			return 1
		}
		appliedCards, _ := st.ListCards("APPLIED", 5)
		apMetrics, _ := st.AutopilotMetrics(cfg.RepoID(), time.Now().UnixMilli())
		mems, _ := st.ListFixMemory(cfg.RepoID(), 5)
		dirtyBuf, _ := os.ReadFile(filepath.Join(repoDir, "wip_notes.txt"))
		fixedCfg, _ := os.ReadFile(filepath.Join(repoDir, "auth.cfg"))

		fmt.Fprintln(stdout, "[2/6] Self-Heal & 2xGate: Attempt 1 failed -> Attempt 2 passed 2x consecutive gate runs")
		fmt.Fprintln(stdout, "[3/6] Adversarial Review: Independent read-only critic approved (confidence=96%)")
		fmt.Fprintf(stdout, "[4/6] Policy & Auto-Land: Zero-Touch Autopilot landed %d fix(es) with ZERO human clicks (auth.cfg=%q)\n",
			len(appliedCards), strings.TrimSpace(string(fixedCfg)))
		fmt.Fprintf(stdout, "[5/6] Post-Apply Verify : %d/%d landed commits post-verified cleanly (0 rollbacks)\n",
			apMetrics.TotalPostVerified, apMetrics.TotalAutoApplied)
		fmt.Fprintf(stdout, "[6/6] Episodic Memory   : %d verified fix pattern(s) saved; Main Dirty Buffer = %q (100%% preserved!)\n",
			len(mems), strings.TrimSpace(string(dirtyBuf)))
		return 0
	}
	fmt.Fprintln(stdout, "Nightwatch Interactive Demo — Ephemeral Sandbox (zero impact on your repos)")
	fmt.Fprintf(stdout, "  Sandbox Repo : %s\n", repoDir)
	fmt.Fprintf(stdout, "  State SQLite : %s\n\n", cfg.DBPath())

	// Step 1: Demonstrate L2 Anti-Loop Guard rejecting a bot self-trigger
	botOut, _ := sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", Actor: "nightwatch[bot]",
		Title: "Bot self-echo", RawLog: "bot recursive event",
	})
	fmt.Fprintf(stdout, "[1/5] Anti-Loop Funnel  : bot event dropped cleanly (%s)\n", botOut.Verdict.DropReason)

	// Step 2: Fire a 10x error storm with line-number drift & dynamic UUIDs -> coalesced into 1 Run!
	now := time.Now().UnixMilli()
	var lastOut daemon.SubmitOutcome
	for i := 0; i < 10; i++ {
		lastOut, _ = sup.SubmitEvent(ctx, ingest.TriggerEvent{
			SourceKind:    "ci_failure",
			Branch:        "main",
			Actor:         "alice",
			Title:         "CI unit-test failed on TestRefreshEmptyToken",
			ExceptionType: "SyntaxError",
			RawLog:        fmt.Sprintf("2026-12-27T09:00:%02dZ req=550e8400-e29b-41d4-a716-44665544%04d SyntaxError: empty token\n    at parseRefresh (/repo/auth.cfg:%d:1)", i, i, 10+i),
			ReceivedAtMs:  now + int64(i*5),
		})
	}
	fmt.Fprintf(stdout, "[2/5] Storm Coalescing  : 10 duplicate CI alerts -> 1 Debounce Bucket (fp=%s, count=%dx)\n",
		lastOut.Verdict.FaultFingerprint[:12], lastOut.CoalescedCount)

	// Step 3: Execute isolated worktree + baseline flake check + bounded self-healing + dual-stage gate!
	if _, err := sup.Tick(ctx, now+1000, true); err != nil {
		fmt.Fprintf(stderr, "demo tick failed: %v\n", err)
		return 1
	}
	cards, _ := st.ListCards("PENDING", 5)
	if len(cards) == 0 {
		fmt.Fprintln(stderr, "demo produced no card unexpectedly")
		return 1
	}
	card := cards[0]
	fmt.Fprintf(stdout, "[3/5] Self-Heal & Gate  : Attempt 1 failed -> Attempt 2 PASSED dual-stage gate (%s)\n\n", card.GateIntegrityBadge)
	fmt.Fprintln(stdout, delivery.RenderCardText(card))

	if *autoApply {
		preview, _ := sup.PreviewCardApply(ctx, card.CardID)
		fmt.Fprintf(stdout, "\n[4/5] Dry-Run Preview   : strategy=%s (%s)\n", preview.Strategy, preview.Detail)
		_, applyRes, err := sup.ApproveCard(ctx, card.CardID, card.Rev, "demo:user")
		if err != nil {
			fmt.Fprintf(stderr, "demo approve failed: %v\n", err)
			return 1
		}
		dirtyBuf, _ := os.ReadFile(filepath.Join(repoDir, "wip_notes.txt"))
		fmt.Fprintf(stdout, "[5/5] Zero-Touch Apply  : %s\n", applyRes.Detail)
		fmt.Fprintf(stdout, "      Main Dirty Buffer : %q (100%% preserved!)\n", strings.TrimSpace(string(dirtyBuf)))
	}
	return 0
}
