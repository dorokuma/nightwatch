package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const MicrosPerUSD int64 = 1_000_000

type Config struct {
	Repo      RepoConfig      `toml:"repo"`
	Daemon    DaemonConfig    `toml:"daemon"`
	Debounce  DebounceConfig  `toml:"debounce"`
	Budget    BudgetConfig    `toml:"budget"`
	Worktree  WorktreeConfig  `toml:"worktree"`
	Gate      GateConfig      `toml:"gate"`
	Agent     AgentConfig     `toml:"agent"`
	Autopilot AutopilotConfig `toml:"autopilot"`
	Watchers  WatchersConfig  `toml:"watchers"`
	Delivery  DeliveryConfig  `toml:"delivery"`
}

type RepoConfig struct {
	Name          string `toml:"name"`
	Path          string `toml:"path"`
	DefaultBranch string `toml:"default_branch"`
	RemoteRepo    string `toml:"remote_repo"`
	PlaybooksDir  string `toml:"playbooks_dir"`
}

type DaemonConfig struct {
	StateDir            string `toml:"state_dir"`
	ListenAddr          string `toml:"listen_addr"`
	AutonomyMode        string `toml:"autonomy_mode"` // "autopilot" | "propose" | "diagnose" | "shadow"
	WebhookSecret       string `toml:"webhook_secret"`
	GitHubWebhookSecret string `toml:"github_webhook_secret"`
	SentryClientSecret  string `toml:"sentry_client_secret"`
	GitLabWebhookToken  string `toml:"gitlab_webhook_token"`
	InsecureDevWebhooks bool   `toml:"insecure_dev_webhooks"` // Explicit opt-in for unsigned local dev webhooks (default false = fail-closed)
	WorkerConcurrency   int    `toml:"worker_concurrency"`
	LeaseTTLSec         int    `toml:"lease_ttl_sec"`
	PollIntervalMs      int    `toml:"poll_interval_ms"`
}

type DebounceConfig struct {
	QuietPeriodMs     int64 `toml:"quiet_period_ms"`
	MaxWaitMs         int64 `toml:"max_wait_ms"`
	CooldownSec       int64 `toml:"cooldown_sec"`
	MaxAutonomousHops int   `toml:"max_autonomous_hops"`
}

type BudgetConfig struct {
	MaxTurnsPerRun          int     `toml:"max_turns_per_run"`
	MaxSelfHealAttempts     int     `toml:"max_self_heal_attempts"`
	MaxRunCostUSD           float64 `toml:"max_run_cost_usd"`
	RunWallTimeoutSec       int     `toml:"run_wall_timeout_sec"`
	MaxHourlyRunsPerRepo    int     `toml:"max_hourly_runs_per_repo"`
	MaxHourlyCostUSD        float64 `toml:"max_hourly_cost_usd"`
	MaxDailyCostUSD         float64 `toml:"max_daily_cost_usd"`
	CircuitFailureThreshold int     `toml:"circuit_failure_threshold"`
	CircuitBaseBackoffSec   int     `toml:"circuit_base_backoff_sec"`
}

type WorktreeConfig struct {
	MaxConcurrentPerRepo int      `toml:"max_concurrent_per_repo"`
	SetupCmd             string   `toml:"setup_cmd"`
	PassthroughEnv       []string `toml:"passthrough_env"` // Explicit allowlist of extra host env vars for setup_cmd/verify_cmd (never NIGHTWATCH_* or SSH_AUTH_SOCK)
	ApprovalTTLHours     int      `toml:"approval_ttl_hours"`
	PostmortemTTLHours   int      `toml:"postmortem_ttl_hours"`
}

type GateConfig struct {
	VerifyCmd       string   `toml:"verify_cmd"`
	BaselineCheck   bool     `toml:"baseline_check"`
	TimeoutSec      int      `toml:"timeout_sec"`
	MaxChangedFiles int      `toml:"max_changed_files"`
	MaxChangedLines int      `toml:"max_changed_lines"`
	ProtectedPaths  []string `toml:"protected_paths"`
}

type AgentConfig struct {
	Engine                     string   `toml:"engine"`
	Model                      string   `toml:"model"`
	Effort                     string   `toml:"effort"`
	Command                    string   `toml:"command"`
	Args                       []string `toml:"args"`
	FallbackEngine             string   `toml:"fallback_engine"`
	FallbackModel              string   `toml:"fallback_model"`
	FallbackCommand            string   `toml:"fallback_command"`
	EstimatedCostPerAttemptUSD float64  `toml:"estimated_cost_per_attempt_usd"`
}

// AutopilotConfig governs deterministic zero-human-intervention closed-loop landing,
// risk-scored policy gating, Bors-style fresh-base re-verification, and Argo-style post-apply auto-rollback.
type AutopilotConfig struct {
	MaxRiskLevel               string   `toml:"max_risk_level"` // "LOW" | "MEDIUM"
	MaxRiskScore               int      `toml:"max_risk_score"` // 0..100 ceiling (default 35)
	MaxChangedFiles            int      `toml:"max_changed_files"`
	MaxChangedLines            int      `toml:"max_changed_lines"`
	VerifyRepeats              int      `toml:"verify_repeats"` // Run verify_cmd N consecutive times to defeat flaky passes
	RequireFailToPass          bool     `toml:"require_fail_to_pass"`
	DenyPaths                  []string `toml:"deny_paths"`
	AllowPaths                 []string `toml:"allow_paths"`
	MaxHourlyAutoApplies       int      `toml:"max_hourly_auto_applies"`
	MaxDailyAutoApplies        int      `toml:"max_daily_auto_applies"`
	FreshBaseReverify          bool     `toml:"fresh_base_reverify"`
	PostApplyVerify            bool     `toml:"post_apply_verify"`
	PostApplyCmd               string   `toml:"post_apply_cmd"`
	SoakSeconds                int      `toml:"soak_seconds"`
	AutoRollbackOnFailure      bool     `toml:"auto_rollback_on_failure"`
	AutoPush                   bool     `toml:"auto_push"`
	AutoPushRemote             string   `toml:"auto_push_remote"`
	PRMode                     bool     `toml:"pr_mode"`                  // Open a Pull Request on a branch instead of advancing target_branch directly (for branch-protected repos)
	PRDraft                    bool     `toml:"pr_draft"`                 // Open PRs as drafts when pr_mode = true
	PRAutoMerge                bool     `toml:"pr_auto_merge"`            // Enable `gh pr merge --auto --squash` when pr_mode = true
	AllowUnsandboxedEngine     bool     `toml:"allow_unsandboxed_engine"` // Explicit opt-in to run unsandboxed write engines (e.g. pig without bwrap) in autopilot
	ReviewerEnabled            bool     `toml:"reviewer_enabled"`
	ReviewerEngine             string   `toml:"reviewer_engine"`
	ReviewerModel              string   `toml:"reviewer_model"`
	ReviewerCommand            string   `toml:"reviewer_command"`
	MinReviewConfidence        int      `toml:"min_review_confidence"`
	NotifyMode                 string   `toml:"notify_mode"` // "silent_receipt" | "digest_only" | "always"
	DigestIntervalMinutes      int      `toml:"digest_interval_minutes"`
	MaintenanceIntervalMinutes int      `toml:"maintenance_interval_minutes"`
}

type WatchersConfig struct {
	HealthProbe   HealthProbeWatcherConfig   `toml:"health_probe"`
	LogTail       LogTailWatcherConfig       `toml:"log_tail"`
	GitHubActions GitHubActionsWatcherConfig `toml:"github_actions"`
}

type HealthProbeWatcherConfig struct {
	Enabled          bool   `toml:"enabled"`
	IntervalSec      int    `toml:"interval_sec"`
	Command          string `toml:"command"`
	Branch           string `toml:"branch"`
	OnlyOnHeadChange bool   `toml:"only_on_head_change"`
}

type LogTailWatcherConfig struct {
	Enabled      bool     `toml:"enabled"`
	IntervalSec  int      `toml:"interval_sec"`
	Paths        []string `toml:"paths"`
	ErrorPattern string   `toml:"error_pattern"`
	Branch       string   `toml:"branch"`
}

type GitHubActionsWatcherConfig struct {
	Enabled     bool   `toml:"enabled"`
	IntervalSec int    `toml:"interval_sec"`
	Repo        string `toml:"repo"`
	Branch      string `toml:"branch"`
	Token       string `toml:"token"`
	APIBaseURL  string `toml:"api_base_url"`
}

type DeliveryConfig struct {
	JSONL    JSONLDeliveryConfig    `toml:"jsonl"`
	Webhook  WebhookDeliveryConfig  `toml:"webhook"`
	Telegram TelegramDeliveryConfig `toml:"telegram"`
}

type JSONLDeliveryConfig struct {
	Enabled bool   `toml:"enabled"`
	Path    string `toml:"path"`
}

type WebhookDeliveryConfig struct {
	Enabled bool   `toml:"enabled"`
	URL     string `toml:"url"`
	Secret  string `toml:"secret"`
}

type TelegramDeliveryConfig struct {
	Enabled        bool     `toml:"enabled"`
	BotToken       string   `toml:"bot_token"`
	ChatID         string   `toml:"chat_id"`
	AllowedUserIDs []string `toml:"allowed_user_ids"`
	APIBaseURL     string   `toml:"api_base_url"`
	LongPolling    bool     `toml:"long_polling"`
	PollTimeoutSec int      `toml:"poll_timeout_sec"`
	LiveProgress   bool     `toml:"live_progress"`
}

func DefaultProtectedPaths() []string {
	return []string{
		"Makefile",
		"makefile",
		"GNUmakefile",
		"Taskfile.yml",
		"justfile",
		".github/**",
		".gitlab-ci.yml",
		"nightwatch.toml",
		".nightwatch/**",
		".pig/**",
		".gemini/**",
		"AGENTS.md",
		"CLAUDE.md",
		".env*",
		".gitmodules",
		".golangci.yml",
		".eslintrc*",
		"eslint.config.*",
		"biome.json",
		"tsconfig*.json",
		"ruff.toml",
		"mypy.ini",
	}
}

func DefaultAutopilotDenyPaths() []string {
	return []string{
		"**/migrations/**",
		"**/migration/**",
		"**/auth/**",
		"**/security/**",
		"go.mod",
		"go.sum",
		"package.json",
		"package-lock.json",
		"pnpm-lock.yaml",
		"yarn.lock",
		"Cargo.toml",
		"Cargo.lock",
		"Dockerfile*",
		"docker-compose*",
	}
}

func Default(repoPath string) Config {
	if strings.TrimSpace(repoPath) == "" {
		repoPath = "."
	}
	absRepo, err := filepath.Abs(repoPath)
	if err == nil {
		repoPath = absRepo
	}
	name := filepath.Base(repoPath)
	if name == "" || name == "." || name == "/" {
		name = "default-repo"
	}

	return Config{
		Repo: RepoConfig{
			Name:          name,
			Path:          repoPath,
			DefaultBranch: "main",
			PlaybooksDir:  ".nightwatch/playbooks",
		},
		Daemon: DaemonConfig{
			StateDir:          defaultStateDir(),
			ListenAddr:        "127.0.0.1:7420",
			AutonomyMode:      "propose",
			WorkerConcurrency: 2,
			LeaseTTLSec:       45,
			PollIntervalMs:    250,
		},
		Debounce: DebounceConfig{
			QuietPeriodMs:     5000,
			MaxWaitMs:         30000,
			CooldownSec:       300,
			MaxAutonomousHops: 1,
		},
		Budget: BudgetConfig{
			MaxTurnsPerRun:          15,
			MaxSelfHealAttempts:     2,
			MaxRunCostUSD:           1.50,
			RunWallTimeoutSec:       600,
			MaxHourlyRunsPerRepo:    6,
			MaxHourlyCostUSD:        5.00,
			MaxDailyCostUSD:         15.00,
			CircuitFailureThreshold: 3,
			CircuitBaseBackoffSec:   300,
		},
		Worktree: WorktreeConfig{
			MaxConcurrentPerRepo: 2,
			ApprovalTTLHours:     72,
			PostmortemTTLHours:   12,
		},
		Gate: GateConfig{
			VerifyCmd:       "make check",
			TimeoutSec:      300,
			MaxChangedFiles: 5,
			MaxChangedLines: 150,
			ProtectedPaths:  DefaultProtectedPaths(),
		},
		Agent: AgentConfig{
			Engine:                     "agy",
			EstimatedCostPerAttemptUSD: 0.15,
		},
		Autopilot: AutopilotConfig{
			MaxRiskLevel:               "LOW",
			MaxRiskScore:               35,
			MaxChangedFiles:            3,
			MaxChangedLines:            80,
			VerifyRepeats:              1,
			DenyPaths:                  DefaultAutopilotDenyPaths(),
			MaxHourlyAutoApplies:       3,
			MaxDailyAutoApplies:        12,
			FreshBaseReverify:          true,
			PostApplyVerify:            true,
			AutoRollbackOnFailure:      true,
			AutoPushRemote:             "origin",
			MinReviewConfidence:        75,
			NotifyMode:                 "silent_receipt",
			MaintenanceIntervalMinutes: 30,
		},
		Watchers: WatchersConfig{
			HealthProbe: HealthProbeWatcherConfig{
				IntervalSec:      120,
				OnlyOnHeadChange: true,
			},
			LogTail: LogTailWatcherConfig{
				IntervalSec:  10,
				ErrorPattern: `(?i)(panic:|fatal:|exception|traceback|\bERROR\b|\bFAIL\b)`,
			},
			GitHubActions: GitHubActionsWatcherConfig{
				IntervalSec: 60,
				APIBaseURL:  "https://api.github.com",
			},
		},
		Delivery: DeliveryConfig{
			JSONL: JSONLDeliveryConfig{
				Enabled: true,
			},
			Telegram: TelegramDeliveryConfig{
				LongPolling:    true,
				PollTimeoutSec: 15,
				LiveProgress:   true,
			},
		},
	}
}

func LoadFile(configPath string) (Config, error) {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return Config{}, fmt.Errorf("read config %s: %w", configPath, err)
	}
	baseDir := filepath.Dir(configPath)
	return Parse(string(data), baseDir)
}

func Parse(rawTOML string, baseDir string) (Config, error) {
	cfg := Default(baseDir)
	meta, err := toml.Decode(rawTOML, &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("parse nightwatch config: %w", err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return Config{}, fmt.Errorf("unknown config keys: %s", strings.Join(keys, ", "))
	}
	if !filepath.IsAbs(cfg.Repo.Path) && baseDir != "" {
		cfg.Repo.Path = filepath.Join(baseDir, cfg.Repo.Path)
	}
	if err := cfg.NormalizeAndValidate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c *Config) NormalizeAndValidate() error {
	if strings.TrimSpace(c.Repo.Path) == "" {
		return errors.New("repo.path must not be empty")
	}
	absRepo, err := filepath.Abs(c.Repo.Path)
	if err != nil {
		return fmt.Errorf("resolve repo.path: %w", err)
	}
	c.Repo.Path = filepath.Clean(absRepo)

	if strings.TrimSpace(c.Repo.Name) == "" {
		c.Repo.Name = filepath.Base(c.Repo.Path)
	}
	if strings.TrimSpace(c.Repo.DefaultBranch) == "" {
		c.Repo.DefaultBranch = "main"
	}
	if strings.TrimSpace(c.Repo.PlaybooksDir) == "" {
		c.Repo.PlaybooksDir = ".nightwatch/playbooks"
	}
	mode := strings.ToLower(strings.TrimSpace(c.Daemon.AutonomyMode))
	if mode == "" {
		mode = "propose"
	}
	switch mode {
	case "autopilot", "propose", "diagnose", "shadow":
		c.Daemon.AutonomyMode = mode
	default:
		return fmt.Errorf("daemon.autonomy_mode %q must be one of: autopilot, propose, diagnose, shadow", c.Daemon.AutonomyMode)
	}

	if strings.TrimSpace(c.Daemon.StateDir) == "" {
		c.Daemon.StateDir = defaultStateDir()
	}
	absState, err := filepath.Abs(c.Daemon.StateDir)
	if err != nil {
		return fmt.Errorf("resolve daemon.state_dir: %w", err)
	}
	c.Daemon.StateDir = filepath.Clean(absState)

	// Invariant 1 & Anti-Loop L1: state_dir (SQLite WAL + isolated worktrees) MUST NOT sit inside repo.path.
	if isSubpathOrEqual(c.Repo.Path, c.Daemon.StateDir) {
		return fmt.Errorf("daemon.state_dir (%s) must be outside repo.path (%s) to prevent file-watcher self-excitation and main-worktree pollution", c.Daemon.StateDir, c.Repo.Path)
	}

	if c.Daemon.WorkerConcurrency <= 0 {
		c.Daemon.WorkerConcurrency = 1
	}
	if c.Daemon.LeaseTTLSec < 5 {
		c.Daemon.LeaseTTLSec = 5
	}
	if c.Daemon.PollIntervalMs <= 0 {
		c.Daemon.PollIntervalMs = 250
	}
	if c.Debounce.QuietPeriodMs < 0 {
		return errors.New("debounce.quiet_period_ms must be >= 0")
	}
	if c.Debounce.MaxWaitMs < c.Debounce.QuietPeriodMs {
		c.Debounce.MaxWaitMs = c.Debounce.QuietPeriodMs
	}
	if c.Debounce.MaxAutonomousHops <= 0 {
		c.Debounce.MaxAutonomousHops = 1
	}
	if c.Budget.MaxSelfHealAttempts < 0 {
		return errors.New("budget.max_self_heal_attempts must be >= 0")
	}
	if c.Budget.MaxRunCostUSD <= 0 || c.Budget.MaxDailyCostUSD <= 0 {
		return errors.New("budget cost ceilings must be > 0")
	}
	if c.Budget.MaxRunCostUSD > c.Budget.MaxDailyCostUSD {
		return errors.New("budget.max_run_cost_usd cannot exceed budget.max_daily_cost_usd")
	}
	if strings.TrimSpace(c.Gate.VerifyCmd) == "" {
		return errors.New("gate.verify_cmd must not be empty")
	}
	if c.Gate.MaxChangedFiles <= 0 {
		c.Gate.MaxChangedFiles = 5
	}
	if c.Gate.MaxChangedLines <= 0 {
		c.Gate.MaxChangedLines = 150
	}
	if len(c.Gate.ProtectedPaths) == 0 {
		c.Gate.ProtectedPaths = DefaultProtectedPaths()
	}

	// Normalize Autopilot defaults & invariants
	if strings.TrimSpace(c.Autopilot.MaxRiskLevel) == "" {
		c.Autopilot.MaxRiskLevel = "LOW"
	} else {
		lvl := strings.ToUpper(strings.TrimSpace(c.Autopilot.MaxRiskLevel))
		if lvl != "LOW" && lvl != "MEDIUM" {
			return fmt.Errorf("autopilot.max_risk_level %q must be LOW or MEDIUM (HIGH risk always requires human sign-off)", c.Autopilot.MaxRiskLevel)
		}
		c.Autopilot.MaxRiskLevel = lvl
	}
	if c.Autopilot.MaxRiskScore <= 0 {
		c.Autopilot.MaxRiskScore = 35
	}
	if c.Autopilot.MaxRiskScore > 100 {
		c.Autopilot.MaxRiskScore = 100
	}
	if c.Autopilot.MaxChangedFiles <= 0 {
		c.Autopilot.MaxChangedFiles = 3
	}
	if c.Autopilot.MaxChangedLines <= 0 {
		c.Autopilot.MaxChangedLines = 80
	}
	if c.Autopilot.VerifyRepeats < 1 {
		c.Autopilot.VerifyRepeats = 1
	}
	if c.Autopilot.VerifyRepeats > 5 {
		c.Autopilot.VerifyRepeats = 5
	}
	if len(c.Autopilot.DenyPaths) == 0 {
		c.Autopilot.DenyPaths = DefaultAutopilotDenyPaths()
	}
	if c.Autopilot.MaxHourlyAutoApplies <= 0 {
		c.Autopilot.MaxHourlyAutoApplies = 3
	}
	if c.Autopilot.MaxDailyAutoApplies <= 0 {
		c.Autopilot.MaxDailyAutoApplies = 12
	}
	if c.Autopilot.MinReviewConfidence <= 0 {
		c.Autopilot.MinReviewConfidence = 75
	}
	if strings.TrimSpace(c.Autopilot.AutoPushRemote) == "" {
		c.Autopilot.AutoPushRemote = "origin"
	}
	nm := strings.ToLower(strings.TrimSpace(c.Autopilot.NotifyMode))
	if nm == "" {
		nm = "silent_receipt"
	}
	switch nm {
	case "silent_receipt", "digest_only", "always":
		c.Autopilot.NotifyMode = nm
	default:
		return fmt.Errorf("autopilot.notify_mode %q must be silent_receipt, digest_only, or always", c.Autopilot.NotifyMode)
	}
	if c.Autopilot.MaintenanceIntervalMinutes < 0 {
		c.Autopilot.MaintenanceIntervalMinutes = 0
	}

	// Watcher defaults & GitHub token env fallback
	if c.Watchers.HealthProbe.IntervalSec <= 0 {
		c.Watchers.HealthProbe.IntervalSec = 120
	}
	if c.Watchers.LogTail.IntervalSec <= 0 {
		c.Watchers.LogTail.IntervalSec = 10
	}
	if strings.TrimSpace(c.Watchers.LogTail.ErrorPattern) == "" {
		c.Watchers.LogTail.ErrorPattern = `(?i)(panic:|fatal:|exception|traceback|\bERROR\b|\bFAIL\b)`
	}
	if c.Watchers.GitHubActions.IntervalSec <= 0 {
		c.Watchers.GitHubActions.IntervalSec = 60
	}
	if strings.TrimSpace(c.Watchers.GitHubActions.APIBaseURL) == "" {
		c.Watchers.GitHubActions.APIBaseURL = "https://api.github.com"
	}
	if strings.TrimSpace(c.Watchers.GitHubActions.Token) == "" {
		if tok := strings.TrimSpace(os.Getenv("NIGHTWATCH_GITHUB_TOKEN")); tok != "" {
			c.Watchers.GitHubActions.Token = tok
		} else if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
			c.Watchers.GitHubActions.Token = tok
		}
	}
	// Support env var injection so Telegram secrets never need to be committed into nightwatch.toml
	if strings.TrimSpace(c.Delivery.Telegram.BotToken) == "" {
		if tok := strings.TrimSpace(os.Getenv("NIGHTWATCH_TELEGRAM_BOT_TOKEN")); tok != "" {
			c.Delivery.Telegram.BotToken = tok
		}
	}
	if strings.TrimSpace(c.Delivery.Telegram.ChatID) == "" {
		if envChat := strings.TrimSpace(os.Getenv("NIGHTWATCH_TELEGRAM_CHAT_ID")); envChat != "" {
			c.Delivery.Telegram.ChatID = envChat
		}
	}
	return nil
}

func (c Config) RepoID() string {
	sum := sha256.Sum256([]byte(c.Repo.Path))
	return fmt.Sprintf("%s-%s", sanitizeSlug(c.Repo.Name), hex.EncodeToString(sum[:])[:8])
}

func (c Config) DBPath() string {
	return filepath.Join(c.Daemon.StateDir, "state.db")
}

func (c Config) WorktreesRoot() string {
	return filepath.Join(c.Daemon.StateDir, "worktrees", c.RepoID())
}

func (c Config) ArtifactsRoot() string {
	return filepath.Join(c.Daemon.StateDir, "artifacts", c.RepoID())
}

func (c Config) CardsJSONLPath() string {
	if strings.TrimSpace(c.Delivery.JSONL.Path) != "" {
		return c.Delivery.JSONL.Path
	}
	return filepath.Join(c.Daemon.StateDir, "events", "cards.jsonl")
}

func (c Config) LeaseTTL() time.Duration {
	return time.Duration(c.Daemon.LeaseTTLSec) * time.Second
}

func USDToMicros(usd float64) int64 {
	if usd <= 0 {
		return 0
	}
	return int64(usd*float64(MicrosPerUSD) + 0.5)
}

func MicrosToUSD(micros int64) float64 {
	return float64(micros) / float64(MicrosPerUSD)
}

func defaultStateDir() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "nightwatch")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "nightwatch-state")
	}
	return filepath.Join(home, ".local", "share", "nightwatch")
}

func isSubpathOrEqual(parent, target string) bool {
	rel, err := filepath.Rel(parent, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func sanitizeSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if b.Len() > 0 {
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-")
	if res == "" {
		return "repo"
	}
	return res
}
