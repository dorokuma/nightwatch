package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/doctor"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/netutil"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/watcher"
)

// version is injected at build time via `-ldflags "-X main.version=<semver>"`.
var version = "0.1.0"

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

func runCLI(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(stdout)
		return 0
	}
	if args[0] == "-V" || args[0] == "--version" || args[0] == "version" {
		fmt.Fprintf(stdout, "nightwatch v%s\n", strings.TrimPrefix(version, "v"))
		return 0
	}

	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "init":
		return cmdInit(subArgs, stdout, stderr)
	case "doctor":
		return cmdDoctor(subArgs, stdout, stderr)
	case "demo":
		return cmdDemo(subArgs, stdout, stderr)
	case "emit":
		return cmdEmit(subArgs, stdout, stderr)
	case "run-once":
		return cmdRunOnce(subArgs, stdout, stderr)
	case "daemon":
		return cmdDaemon(subArgs, stdout, stderr)
	case "telegram":
		return cmdTelegram(subArgs, stdout, stderr)
	case "status":
		return cmdStatus(subArgs, stdout, stderr)
	case "mode":
		return cmdMode(subArgs, stdout, stderr)
	case "memory":
		return cmdMemory(subArgs, stdout, stderr)
	case "trace":
		return cmdTrace(subArgs, stdout, stderr)
	case "cards":
		return cmdCards(subArgs, stdout, stderr)
	case "show":
		return cmdShow(subArgs, stdout, stderr)
	case "approve":
		return cmdApprove(subArgs, stdout, stderr)
	case "undo":
		return cmdUndo(subArgs, stdout, stderr)
	case "reject":
		return cmdReject(subArgs, stdout, stderr)
	case "refine":
		return cmdRefine(subArgs, stdout, stderr)
	case "cancel":
		return cmdCancel(subArgs, stdout, stderr)
	case "takeover":
		return cmdTakeover(subArgs, stdout, stderr)
	case "circuit-reset":
		return cmdCircuitReset(subArgs, stdout, stderr)
	case "_internal-uds-relay":
		return cmdInternalUDSRelay(subArgs, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown subcommand %q\n\n", sub)
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintf(w, "nightwatch — Event-Driven Dev Autopilot Daemon (v%s)\n\n", strings.TrimPrefix(version, "v"))
	fmt.Fprintln(w, `Usage:
  nightwatch <command> [flags]

Commands:
  init            Smart-probe repo & generate nightwatch.toml + starter playbook
  doctor          Verify Git >= 2.38, agy/pig engines, gate, WAL isolation & playbooks
  demo            Run a 30s zero-config sandbox walkthrough (with optional Telegram card preview)
  daemon          Run headless autopilot daemon, native webhooks & Zero-NAT Telegram Bot
  telegram test   Verify Telegram bot_token/chat_id, register /commands & send live ping
  run-once        Flush pending debounce buckets and execute queued runs once
  emit            Submit a CI failure, runtime error log, or custom trigger event
  status          Inspect daemon health, autopilot closed-loop stats & budget usage
  mode [m]        View or switch autonomy mode (autopilot | propose | diagnose | shadow)
  memory          Inspect verified episodic fix memory (winning patterns & rollback warnings)
  trace           Audit inbound event funnel verdicts (why events triggered or were dropped)
  cards           List Decision Cards in the local SQLite WAL inbox
  show <id>       Display a full 5-section Decision Card with Trust Header
  approve <id>    Verify CAS & zero-touch apply a VERIFIED_READY Decision Card
  undo <id>       Safely revert an applied Decision Card back to pre-apply SHA
  reject <id>     Reject/dismiss a Decision Card (optionally --mute 24h)
  refine <id>     Send human feedback (-m) to resume refinement in the warm worktree
  cancel <run-id> Hard-stop an active Run (-PGID) and clean up its isolated worktree
  takeover <id>   Print or prepare the isolated git worktree path for terminal takeover
  circuit-reset   Reset OPEN per-fingerprint failure circuit breakers`)
}

// cmdInternalUDSRelay is a hidden internal subcommand executed ONLY inside the --unshare-all
// bwrap sandbox. It bridges the sandbox-private 127.0.0.1:<port> listener to the bind-mounted
// host UDS (/run/nw-llm.sock) with pure Go HTTP forwarding -- zero socat, zero external network,
// zero host credentials inside the sandbox.
func cmdInternalUDSRelay(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("_internal-uds-relay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	uds := fs.String("uds", "", "bind-mounted host UDS socket path")
	listen := fs.String("listen", "", "sandbox-private 127.0.0.1:<port> listen address")
	readyFile := fs.String("ready-file", "", "optional file written once the listener is ready")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*uds) == "" || strings.TrimSpace(*listen) == "" {
		fmt.Fprintln(stderr, "_internal-uds-relay requires --uds and --listen")
		return 2
	}
	if !strings.HasPrefix(*listen, "127.0.0.1:") {
		fmt.Fprintln(stderr, "_internal-uds-relay --listen must be on 127.0.0.1 only")
		return 2
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", *uds)
			},
			MaxIdleConns:    8,
			IdleConnTimeout: 30 * time.Second,
		},
		Timeout: 120 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 4*1024*1024+1))
		if err != nil || int64(len(body)) > 4*1024*1024 {
			http.Error(w, "relay body too large or unreadable", http.StatusRequestEntityTooLarge)
			return
		}
		upURL := "http://host-uds" + r.URL.RequestURI()
		upReq, err := http.NewRequestWithContext(r.Context(), r.Method, upURL, bytes.NewReader(body))
		if err != nil {
			http.Error(w, "invalid relay request", http.StatusBadRequest)
			return
		}
		upReq.Header.Set("Content-Type", r.Header.Get("Content-Type"))
		upReq.Header.Set("Accept", r.Header.Get("Accept"))
		// Never forward client Authorization into the relay; the host UDS proxy injects it.
		resp, err := client.Do(upReq)
		if err != nil {
			http.Error(w, "host UDS unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 16*1024*1024))
	})
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		fmt.Fprintf(stderr, "_internal-uds-relay listen %s: %v\n", *listen, err)
		return 1
	}
	defer ln.Close()
	if strings.TrimSpace(*readyFile) != "" {
		if err := os.WriteFile(*readyFile, []byte("ready\n"), 0o666); err != nil {
			fmt.Fprintf(stderr, "_internal-uds-relay ready-file: %v\n", err)
			return 1
		}
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(stderr, "_internal-uds-relay serve: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(stdout, "uds-relay stopped")
	return 0
}

func loadConfig(configFlag string) (config.Config, error) {
	path := strings.TrimSpace(configFlag)
	if path == "" {
		if _, err := os.Stat("nightwatch.toml"); err == nil {
			path = "nightwatch.toml"
		}
	}
	if path != "" {
		return config.LoadFile(path)
	}
	cfg := config.Default(".")
	err := cfg.NormalizeAndValidate()
	return cfg, err
}

func openRuntime(configFlag string) (config.Config, *store.Store, *daemon.Supervisor, error) {
	cfg, err := loadConfig(configFlag)
	if err != nil {
		return config.Config{}, nil, nil, err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return config.Config{}, nil, nil, err
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, nil, nil)
	if err != nil {
		_ = st.Close()
		return config.Config{}, nil, nil, err
	}
	return cfg, st, sup, nil
}

func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	targetDir := fs.String("path", ".", "repository path")
	force := fs.Bool("force", false, "overwrite existing nightwatch.toml")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	outPath := filepath.Join(*targetDir, "nightwatch.toml")
	if !*force {
		if _, err := os.Stat(outPath); err == nil {
			fmt.Fprintf(stderr, "error: %s already exists (use --force to overwrite)\n", outPath)
			return 1
		}
	}
	absDir, _ := filepath.Abs(*targetDir)
	repoName := filepath.Base(absDir)
	probe := doctor.ProbeRepo(context.Background(), absDir)

	engine := "agy"
	if len(probe.DetectedEngines) > 0 {
		engine = probe.DetectedEngines[0]
	}

	template := fmt.Sprintf(`[repo]
name = %q
path = "."
default_branch = "main"
remote_repo = %q
playbooks_dir = ".nightwatch/playbooks"

[daemon]
listen_addr = "127.0.0.1:7420"
autonomy_mode = "propose"  # "shadow" | "diagnose" | "propose" | "autopilot" (zero-human closed loop)
worker_concurrency = 2

[debounce]
quiet_period_ms = 5000
max_wait_ms = 30000
cooldown_sec = 300
max_autonomous_hops = 1

[budget]
max_turns_per_run = 15
max_self_heal_attempts = 2
max_run_cost_usd = 1.50
max_daily_cost_usd = 15.00

[worktree]
setup_cmd = %q

[gate]
verify_cmd = %q
baseline_check = true
max_changed_files = 5
max_changed_lines = 150

[agent]
# Supported native engines: "agy" | "pig" | "pi" | "claude" | "codex" | "exec"
engine = %q
model = ""
effort = ""
# Optional automatic cross-engine failover (e.g., fallback_engine = "pig" when primary is "agy")
fallback_engine = ""

[autopilot]
# Active when daemon.autonomy_mode = "autopilot" (deterministic zero-human closed loop):
max_risk_level = "LOW"           # "LOW" | "MEDIUM" (HIGH always escalates to human)
max_risk_score = 35              # 0..100 deterministic risk score cap
max_changed_files = 3
max_changed_lines = 80
verify_repeats = 2               # consecutive passing runs required to defeat flaky fixes
fresh_base_reverify = true       # Bors-NG rule: re-verify combined tree if target branch drifted
post_apply_verify = true         # Argo Rollouts rule: verify landed commit in isolated worktree
auto_rollback_on_failure = true  # instant UndoZeroTouchApply + circuit trip on post-apply regression
max_hourly_auto_applies = 3
max_daily_auto_applies = 12
notify_mode = "silent_receipt"   # "silent_receipt" | "digest_only" | "always"

[watchers.health_probe]
enabled = false                  # enable for zero-webhook continuous HEAD health monitoring
interval_sec = 120
only_on_head_change = true
`, repoName, probe.RemoteRepoSlug, probe.RecommendedSetup, probe.RecommendedGate, engine)
	if err := os.WriteFile(outPath, []byte(template), 0o644); err != nil {
		fmt.Fprintf(stderr, "error writing %s: %v\n", outPath, err)
		return 1
	}

	// Create starter host-firewalled Playbook if absent
	pbPath := filepath.Join(absDir, ".nightwatch", "playbooks", "ci-fix.md")
	if _, err := os.Stat(pbPath); os.IsNotExist(err) {
		_ = os.MkdirAll(filepath.Dir(pbPath), 0o755)
		starterPB := `---
name: ci-fix
source_kinds: [ci_failure, runtime_log]
branch_glob: "*"
max_changed_files: 4
max_changed_lines: 120
---
Investigate the root cause using the failing stacktrace and recent commits.
Produce the smallest surgical code fix plus a targeted regression test without modifying unrelated modules.
`
		_ = os.WriteFile(pbPath, []byte(starterPB), 0o644)
	}

	fmt.Fprintf(stdout, "Initialized %s (detected stack=%s, gate=%q, engine=%q)\n", outPath, probe.Stack, probe.RecommendedGate, engine)
	return 0
}

func cmdDoctor(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "config error: %v\n", err)
		return 1
	}
	rep := doctor.Run(context.Background(), cfg)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		fmt.Fprint(stdout, doctor.RenderText(rep))
	}
	if !rep.OverallOK {
		return 1
	}
	return 0
}

func cmdEmit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("emit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	repoFlag := fs.String("repo", "", "optional repository name for multi-repo configs")
	source := fs.String("source", "ci_failure", "event source kind (ci_failure, runtime_log, pr_review, local_check)")
	branch := fs.String("branch", "", "target git branch")
	commitSHA := fs.String("commit", "", "commit SHA")
	actor := fs.String("actor", "", "event actor")
	commitMsg := fs.String("commit-msg", "", "commit message")
	title := fs.String("title", "", "short fault title")
	excType := fs.String("exception", "", "exception or error type")
	rawLog := fs.String("log", "", "error log or stacktrace (use '-' to read stdin)")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	logData := *rawLog
	if logData == "-" {
		b, readErr := io.ReadAll(os.Stdin)
		if readErr != nil {
			fmt.Fprintf(stderr, "error reading stdin: %v\n", readErr)
			return 1
		}
		logData = string(b)
	}

	ev := ingest.TriggerEvent{
		SourceKind:    *source,
		Branch:        *branch,
		CommitSHA:     *commitSHA,
		Actor:         *actor,
		CommitMessage: *commitMsg,
		Title:         *title,
		ExceptionType: *excType,
		RawLog:        logData,
	}
	if strings.TrimSpace(*repoFlag) != "" {
		r, rErr := resolveCLIRepo(cfg, *repoFlag)
		if rErr != nil {
			fmt.Fprintf(stderr, "error: %v\n", rErr)
			return 1
		}
		ev.RepoID = r.RepoID()
		ev.RepoRoot = r.Path
		if strings.TrimSpace(ev.Branch) == "" {
			ev.Branch = r.DefaultBranch
		}
	}
	out, err := sup.SubmitEvent(context.Background(), ev)
	if err != nil {
		fmt.Fprintf(stderr, "error submitting event: %v\n", err)
		return 1
	}
	if !out.Verdict.Allowed {
		fmt.Fprintf(stdout, "Event dropped by anti-loop guard [%s]: %s\n", out.Verdict.DropReason, out.Verdict.DropDetail)
		return 0
	}
	fmt.Fprintf(stdout, "Event coalesced (fingerprint=%s, bucket_count=%d)\n", out.Verdict.FaultFingerprint, out.CoalescedCount)
	return 0
}

func cmdRunOnce(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("run-once", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	respectQuiet := fs.Bool("respect-debounce", false, "only flush buckets whose debounce timer has already expired")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	_, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	total := 0
	for {
		n, tickErr := sup.Tick(ctx, time.Now().UnixMilli(), !*respectQuiet && total == 0)
		if tickErr != nil {
			fmt.Fprintf(stderr, "run-once error: %v\n", tickErr)
			return 1
		}
		total += n
		if n == 0 {
			break
		}
	}
	fmt.Fprintf(stdout, "Processed %d run(s).\n", total)
	return 0
}

func cmdDaemon(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	addrOverride := fs.String("addr", "", "optional listen address override")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if strings.TrimSpace(*addrOverride) != "" {
		cfg.Daemon.ListenAddr = strings.TrimSpace(*addrOverride)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()
	sup, err := daemon.NewSupervisor(cfg, st, nil, nil, nil)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	effRepos := cfg.EffectiveRepos()
	repoNames := make([]string, 0, len(effRepos))
	for _, r := range effRepos {
		repoNames = append(repoNames, r.Name)
	}
	fmt.Fprintf(stdout, "Nightwatch daemon started (repos=%d [%s], engine=%s, mode=%s, db=%s)\n",
		len(effRepos), strings.Join(repoNames, ", "), cfg.Agent.Engine, sup.EffectiveAutonomyMode(), cfg.DBPath())
	if cfg.Delivery.Telegram.Enabled && cfg.Delivery.Telegram.LongPolling {
		fmt.Fprintf(stdout, "  Telegram Control  : ENABLED (Zero-NAT long polling, slash commands auto-registered)\n")
	}
	seenWatcher := make(map[string]bool)
	var enabledWatchers []string
	for _, w := range watcher.BuildFromConfig(cfg, nil, st, nil) {
		if !seenWatcher[w.Name()] {
			seenWatcher[w.Name()] = true
			enabledWatchers = append(enabledWatchers, w.Name())
		}
	}
	if len(watcher.EnabledPRPollerRepos(cfg)) > 0 && !seenWatcher["github_prs"] {
		seenWatcher["github_prs"] = true
		enabledWatchers = append(enabledWatchers, "github_prs")
	}
	if len(enabledWatchers) > 0 {
		fmt.Fprintf(stdout, "  Proactive Watchers: %s\n", strings.Join(enabledWatchers, ", "))
	}
	if cfg.Daemon.ListenAddr != "" {
		fmt.Fprintf(stdout, "  Webhook Ingress   : http://%s (/webhooks/github | /webhooks/sentry | /webhooks/gitlab | /v1/events)\n", cfg.Daemon.ListenAddr)
	}
	if err := sup.RunDaemon(ctx); err != nil {
		fmt.Fprintf(stderr, "daemon stopped with error: %v\n", err)
		return 1
	}
	return 0
}

func cmdTelegram(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "test" {
		fmt.Fprintln(stderr, "usage: nightwatch telegram test [--config path]")
		return 2
	}
	fs := flag.NewFlagSet("telegram test", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if strings.TrimSpace(cfg.Delivery.Telegram.BotToken) == "" || strings.TrimSpace(cfg.Delivery.Telegram.ChatID) == "" {
		fmt.Fprintln(stderr, "error: configure [delivery.telegram] bot_token & chat_id (or set NIGHTWATCH_TELEGRAM_BOT_TOKEN & NIGHTWATCH_TELEGRAM_CHAT_ID)")
		return 1
	}
	tc := &delivery.TelegramChannel{
		BotToken:   cfg.Delivery.Telegram.BotToken,
		ChatID:     cfg.Delivery.Telegram.ChatID,
		APIBaseURL: cfg.Delivery.Telegram.APIBaseURL,
	}
	if len(cfg.Network.ProxyFallbackChain) > 0 {
		tc.Client = netutil.NewHTTPClient(cfg.Network.ProxyConfig(), 12*time.Second)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = tc.RegisterCommands(ctx)
	msgID, err := tc.SendTestPing(ctx, cfg.Repo.Name, cfg.Agent.Engine, cfg.Daemon.AutonomyMode)
	if err != nil {
		fmt.Fprintf(stderr, "telegram test failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Telegram Bot connected! Registered /commands and sent test message (message_id=%d).\n", msgID)
	return 0
}

func cmdStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	repoFlag := fs.String("repo", "", "optional repository name for multi-repo configs")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	nowMs := time.Now().UnixMilli()
	stats, err := st.Stats(nowMs)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	scorecard, _ := st.ShadowScorecard()
	selectedName := cfg.Repo.Name
	selectedPath := cfg.Repo.Path
	metricsRepoID := cfg.RepoID()
	multi := len(cfg.Repos) > 0
	if multi {
		metricsRepoID = ""
	}
	if strings.TrimSpace(*repoFlag) != "" {
		r, rErr := resolveCLIRepo(cfg, *repoFlag)
		if rErr != nil {
			fmt.Fprintf(stderr, "error: %v\n", rErr)
			return 1
		}
		selectedName = r.Name
		selectedPath = r.Path
		metricsRepoID = r.RepoID()
	}
	apMetrics, _ := st.AutopilotMetrics(metricsRepoID, nowMs)
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"repo":              selectedName,
			"stats":             stats,
			"shadow_scorecard":  scorecard,
			"autopilot_metrics": apMetrics,
			"autonomy_mode":     sup.EffectiveAutonomyMode(),
			"paused":            sup.IsPaused(),
		})
		return 0
	}
	fmt.Fprintf(stdout, "Nightwatch Status — %s (%s)\n", selectedName, selectedPath)
	if multi && strings.TrimSpace(*repoFlag) == "" {
		for _, r := range cfg.EffectiveRepos() {
			rm, _ := st.AutopilotMetrics(r.RepoID(), nowMs)
			fmt.Fprintf(stdout, "  Repo %-18s : %d landed, %d rolled back, %d memories\n", r.Name, rm.TotalAutoApplied, rm.TotalRolledBack, rm.PositiveMemories+rm.NegativeMemories)
		}
	}
	fmt.Fprintf(stdout, "  Autonomy Mode      : %s (paused=%v)\n", sup.EffectiveAutonomyMode(), sup.IsPaused())
	fmt.Fprintf(stdout, "  State DB           : %s\n", cfg.DBPath())
	fmt.Fprintf(stdout, "  Debounce Buckets   : %d\n", stats.ActiveBuckets)
	fmt.Fprintf(stdout, "  Queued / Running   : %d queued, %d running\n", stats.QueuedRuns, stats.RunningRuns)
	fmt.Fprintf(stdout, "  Autopilot Closed   : %d auto-landed (%d post-verified, %d auto-rolled back) | caps %d/%d hr, %d/%d day\n",
		apMetrics.TotalAutoApplied, apMetrics.TotalPostVerified, apMetrics.TotalRolledBack,
		apMetrics.HourlyAutoApplies, cfg.Autopilot.MaxHourlyAutoApplies,
		apMetrics.DailyAutoApplies, cfg.Autopilot.MaxDailyAutoApplies)
	fmt.Fprintf(stdout, "  Episodic Memory    : %d verified winning patterns, %d negative warnings\n",
		apMetrics.PositiveMemories, apMetrics.NegativeMemories)
	fmt.Fprintf(stdout, "  Pending Approval   : %d ready, %d blocked, %d total pending cards\n",
		stats.AwaitingApproval, stats.DiagnosedBlocked, stats.PendingCards)
	fmt.Fprintf(stdout, "  Shadow / Flake     : %d shadow verified, %d diagnosed-only, %d flaky runs saved ($0)\n",
		scorecard.ShadowVerified, scorecard.DiagnosedOnly, scorecard.FlakySavedRuns)
	fmt.Fprintf(stdout, "  Anti-Loop Dropped  : %d events suppressed\n", stats.DroppedEventsTotal)
	fmt.Fprintf(stdout, "  24h Budget Spend   : $%.4f / $%.2f (%d open fingerprint circuits)\n",
		config.MicrosToUSD(stats.Rolling24hCostMicro), cfg.Budget.MaxDailyCostUSD, stats.OpenCircuits)
	return 0
}

func cmdMode(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("mode", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	_, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()
	if fs.NArg() > 0 {
		nextMode := fs.Arg(0)
		if err := sup.SetAutonomyMode(nextMode); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Autonomy mode switched to: %s\n", sup.EffectiveAutonomyMode())
		return 0
	}
	fmt.Fprintf(stdout, "Current autonomy mode: %s (options: autopilot | propose | diagnose | shadow)\n", sup.EffectiveAutonomyMode())
	return 0
}

func resolveCLIRepo(cfg config.Config, repoName string) (config.RepoTargetConfig, error) {
	name := strings.TrimSpace(repoName)
	if name == "" {
		eff := cfg.EffectiveRepos()
		if len(eff) == 1 {
			return eff[0], nil
		}
		if len(eff) == 0 {
			return config.RepoTargetConfig{}, errors.New("no enabled repositories configured")
		}
		return config.RepoTargetConfig{}, errors.New("multiple repositories configured; pass --repo <name>")
	}
	if r, ok := cfg.RepoByName(name); ok {
		return r, nil
	}
	if r, ok := cfg.RepoByID(name); ok {
		return r, nil
	}
	if r, ok := cfg.RepoBySlug(name); ok {
		return r, nil
	}
	return config.RepoTargetConfig{}, fmt.Errorf("unknown repo %q", name)
}

func cmdMemory(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("memory", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	repoFlag := fs.String("repo", "", "optional repository name for multi-repo configs")
	limit := fs.Int("limit", 15, "max episodic memory entries")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, st, _, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()
	repoID := cfg.RepoID()
	if len(cfg.Repos) > 0 {
		repoID = ""
	}
	if strings.TrimSpace(*repoFlag) != "" {
		r, rErr := resolveCLIRepo(cfg, *repoFlag)
		if rErr != nil {
			fmt.Fprintf(stderr, "error: %v\n", rErr)
			return 1
		}
		repoID = r.RepoID()
	}
	entries, err := st.ListFixMemory(repoID, *limit)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(entries)
		return 0
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "No verified episodic fix memories recorded yet.")
		return 0
	}
	for _, e := range entries {
		ts := time.UnixMilli(e.CreatedAtMs).Format("2006-01-02 15:04:05")
		fmt.Fprintf(stdout, "[%s] %-17s paths=%q\n  %s\n", ts, e.Outcome, e.TouchedPaths, e.Lesson)
	}
	return 0
}

func cmdTrace(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("trace", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	limit := fs.Int("limit", 30, "max recent audit events")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	_, st, _, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()
	entries, err := st.ListIngestAudit(*limit)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(entries)
		return 0
	}
	if len(entries) == 0 {
		fmt.Fprintln(stdout, "No inbound trigger events recorded yet.")
		return 0
	}
	fmt.Fprintf(stdout, "%-20s %-14s %-12s %-14s %s\n", "TIMESTAMP", "PROVIDER", "BRANCH", "VERDICT", "REASON / DETAIL")
	fmt.Fprintln(stdout, strings.Repeat("-", 96))
	for _, e := range entries {
		ts := time.UnixMilli(e.CreatedAtMs).Format("2006-01-02 15:04:05")
		fmt.Fprintf(stdout, "%-20s %-14s %-12s %-14s %s %s\n", ts, e.Provider, e.Branch, e.Verdict, e.Reason, e.Detail)
	}
	return 0
}

func cmdCards(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cards", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	repoFlag := fs.String("repo", "", "optional repository name filter")
	status := fs.String("status", "PENDING", "filter card status (PENDING or ALL)")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, st, _, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	repoID := ""
	if strings.TrimSpace(*repoFlag) != "" {
		r, rErr := resolveCLIRepo(cfg, *repoFlag)
		if rErr != nil {
			fmt.Fprintf(stderr, "error: %v\n", rErr)
			return 1
		}
		repoID = r.RepoID()
	}
	cards, err := st.ListCardsForRepo(repoID, strings.ToUpper(*status), 50)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(cards)
		return 0
	}
	fmt.Fprintln(stdout, delivery.RenderCardsTable(cards))
	return 0
}

func cmdShow(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	cardID, flagArgs, err := extractPositionalFirst(args)
	if err != nil {
		fmt.Fprintln(stderr, "usage: nightwatch show <card-id> [--config path]")
		return 2
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}

	_, st, _, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	card, err := st.GetCard(cardID)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, delivery.RenderCardText(card))
	return 0
}

func cmdApprove(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("approve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	rev := fs.Int("rev", 0, "optional expected card revision for strict CAS")
	dryRun := fs.Bool("dry-run", false, "preview exact Zero-Touch Apply strategy without modifying git refs")
	cardID, flagArgs, err := extractPositionalFirst(args)
	if err != nil {
		fmt.Fprintln(stderr, "usage: nightwatch approve <card-id> [--rev N] [--dry-run] [--config path]")
		return 2
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}

	_, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	if *dryRun {
		prev, err := sup.PreviewCardApply(context.Background(), cardID)
		if err != nil {
			fmt.Fprintf(stderr, "preview failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Dry-Run Preview (%s): %s\n", prev.Strategy, prev.Detail)
		return 0
	}

	card, res, err := sup.ApproveCard(context.Background(), cardID, *rev, "cli:local")
	if err != nil {
		fmt.Fprintf(stderr, "approve failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Approved %s (%s): %s\n", card.CardID, res.Strategy, res.Detail)
	return 0
}

func cmdUndo(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("undo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	cardID, flagArgs, err := extractPositionalFirst(args)
	if err != nil {
		fmt.Fprintln(stderr, "usage: nightwatch undo <card-id> [--config path]")
		return 2
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}

	_, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	card, detail, err := sup.UndoCardApply(context.Background(), cardID, "cli:local")
	if err != nil {
		fmt.Fprintf(stderr, "undo failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Undone %s: %s\n", card.CardID, detail)
	return 0
}

func cmdReject(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reject", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	rev := fs.Int("rev", 0, "optional expected card revision")
	mute := fs.Duration("mute", 0, "optional fingerprint mute duration (e.g. 24h)")
	reason := fs.String("reason", "rejected via CLI", "rejection reason")
	cardID, flagArgs, err := extractPositionalFirst(args)
	if err != nil {
		fmt.Fprintln(stderr, "usage: nightwatch reject <card-id> [--mute 24h] [--reason text]")
		return 2
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}

	_, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	card, err := sup.RejectCard(context.Background(), cardID, *rev, "cli:local", *mute, *reason)
	if err != nil {
		fmt.Fprintf(stderr, "reject failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Rejected %s (worktree cleaned up)\n", card.CardID)
	return 0
}

func cmdRefine(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("refine", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	rev := fs.Int("rev", 0, "optional expected card revision")
	msg := fs.String("m", "", "refinement feedback instruction")
	runNow := fs.Bool("run-now", false, "immediately execute the refined run synchronously")
	cardID, flagArgs, err := extractPositionalFirst(args)
	if err != nil {
		fmt.Fprintln(stderr, "usage: nightwatch refine <card-id> -m \"feedback\" [--run-now]")
		return 2
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}

	_, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	run, err := sup.RefineCard(context.Background(), cardID, *rev, "cli:local", *msg)
	if err != nil {
		fmt.Fprintf(stderr, "refine failed: %v\n", err)
		return 1
	}
	if *runNow {
		if _, err := sup.Tick(context.Background(), time.Now().UnixMilli(), false); err != nil {
			fmt.Fprintf(stderr, "refine execution failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Refined and re-verified run %s.\n", run.RunID)
		return 0
	}
	fmt.Fprintf(stdout, "Re-queued run %s with human feedback.\n", run.RunID)
	return 0
}

func cmdCancel(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cancel", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	reason := fs.String("reason", "canceled via CLI", "cancellation reason")
	runID, flagArgs, err := extractPositionalFirst(args)
	if err != nil {
		fmt.Fprintln(stderr, "usage: nightwatch cancel <run-id> [--reason text]")
		return 2
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}

	_, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	if err := sup.CancelRun(context.Background(), runID, *reason); err != nil {
		fmt.Fprintf(stderr, "cancel failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Canceled run %s.\n", runID)
	return 0
}

func cmdTakeover(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("takeover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	printPath := fs.Bool("print-path", false, "print only the raw worktree path")
	cardID, flagArgs, err := extractPositionalFirst(args)
	if err != nil {
		fmt.Fprintln(stderr, "usage: nightwatch takeover <card-id> [--print-path]")
		return 2
	}
	if err := fs.Parse(flagArgs); err != nil {
		return 2
	}

	_, st, sup, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()

	wtPath, err := sup.TakeoverCard(context.Background(), cardID)
	if err != nil {
		fmt.Fprintf(stderr, "takeover failed: %v\n", err)
		return 1
	}
	if *printPath {
		fmt.Fprintln(stdout, wtPath)
	} else {
		fmt.Fprintf(stdout, "Isolated worktree ready for terminal takeover:\n  cd %s\n", wtPath)
	}
	return 0
}

func cmdCircuitReset(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("circuit-reset", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "path to nightwatch.toml")
	repoFlag := fs.String("repo", "", "optional repository name filter")
	allFlag := fs.Bool("all", false, "reset circuits for all enabled repositories (required in multi-repo mode without --repo)")
	fp := fs.String("fingerprint", "", "optional specific fault fingerprint (empty resets all for repo)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, st, _, err := openRuntime(*cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer st.Close()
	nowMs := time.Now().UnixMilli()
	if strings.TrimSpace(*repoFlag) != "" {
		r, rErr := resolveCLIRepo(cfg, *repoFlag)
		if rErr != nil {
			fmt.Fprintf(stderr, "error: %v\n", rErr)
			return 1
		}
		if err := st.ResetCircuit(r.RepoID(), *fp, nowMs); err != nil {
			fmt.Fprintf(stderr, "error: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, "Reset fingerprint circuit breaker(s).")
		return 0
	}
	if cfg.IsMultiRepo() && !*allFlag {
		fmt.Fprintln(stderr, "error: multi-repo circuit-reset requires --repo <name> or --all")
		return 1
	}
	if cfg.IsMultiRepo() || *allFlag {
		for _, r := range cfg.EffectiveRepos() {
			if err := st.ResetCircuit(r.RepoID(), *fp, nowMs); err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
		}
		fmt.Fprintln(stdout, "Reset fingerprint circuit breaker(s).")
		return 0
	}
	if err := st.ResetCircuit(cfg.RepoID(), *fp, nowMs); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "Reset fingerprint circuit breaker(s).")
	return 0
}

func extractPositionalFirst(args []string) (string, []string, error) {
	var pos string
	var rest []string
	valueFlags := map[string]bool{
		"--config": true, "-config": true,
		"--rev": true, "-rev": true,
		"--mute": true, "-mute": true,
		"--reason": true, "-reason": true,
		"-m": true, "--m": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			rest = append(rest, a)
			if !strings.Contains(a, "=") && valueFlags[a] && i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			}
			continue
		}
		if pos == "" {
			pos = a
		} else {
			rest = append(rest, a)
		}
	}
	if pos == "" {
		return "", nil, errors.New("missing positional argument")
	}
	return pos, rest, nil
}
