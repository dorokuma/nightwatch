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

	"github.com/dorokuma/nightwatch/internal/netutil"
)

const MicrosPerUSD int64 = 1_000_000

type Config struct {
	Repo        RepoConfig         `toml:"repo"`
	Repos       []RepoTargetConfig `toml:"repos"`
	Daemon      DaemonConfig       `toml:"daemon"`
	Debounce    DebounceConfig     `toml:"debounce"`
	Budget      BudgetConfig       `toml:"budget"`
	Worktree    WorktreeConfig     `toml:"worktree"`
	Gate        GateConfig         `toml:"gate"`
	Agent       AgentConfig        `toml:"agent"`
	Autopilot   AutopilotConfig    `toml:"autopilot"`
	Watchers    WatchersConfig     `toml:"watchers"`
	Delivery    DeliveryConfig     `toml:"delivery"`
	Network     NetworkConfig      `toml:"network"`
	Credentials CredentialsConfig  `toml:"credentials"`
	Sandbox     SandboxConfig      `toml:"sandbox"`

	// multiRepo is true when the configuration was loaded from a [[repos]] TOML definition
	// (even if only one target is enabled). Never infer single-repo mode from len(EffectiveRepos()) == 1.
	multiRepo bool
}

// IsMultiRepo reports whether this configuration uses the v0.2 [[repos]] multi-repository mode
// (as opposed to the legacy v0.1 single [repo] mode).
func (c Config) IsMultiRepo() bool {
	return c.multiRepo || len(c.Repos) > 1
}

// NetworkConfig configures the ordered proxy fallback network layer (with mandatory loopback bypass).
type NetworkConfig struct {
	ProxyFallbackChain []string `toml:"proxy_fallback_chain"`
	DialTimeoutSec     int      `toml:"dial_timeout_sec"`
	ProbeCacheSec      int      `toml:"probe_cache_sec"`
}

func (n NetworkConfig) ProxyConfig() netutil.ProxyConfig {
	return netutil.ProxyConfig{
		ProxyFallbackChain: n.ProxyFallbackChain,
		DialTimeoutSec:     n.DialTimeoutSec,
		ProbeCacheSec:      n.ProbeCacheSec,
	}
}

// CredentialsConfig configures dual-PAT credential separation for release/deploy write operations.
type CredentialsConfig struct {
	GitHubReadTokenEnv     string `toml:"github_read_token_env"`
	GitHubWriteTokenEnv    string `toml:"github_write_token_env"`
	EnforceTokenSeparation bool   `toml:"enforce_token_separation"`
}

// ResolveSecretEnv resolves the trimmed value of an environment variable named by envName.
// envName itself is trimmed first so whitespace around an env name never silently breaks lookup.
func ResolveSecretEnv(envName string) string {
	return strings.TrimSpace(os.Getenv(strings.TrimSpace(envName)))
}

// ResolveGitHubReadToken resolves the read-only PAT for PR polling (per-repo override first,
// global github_read_token_env fallback). It NEVER falls back to the write token.
func (c Config) ResolveGitHubReadToken(repo RepoTargetConfig) string {
	if tok := ResolveSecretEnv(repo.PRPoll.TokenEnv); tok != "" {
		return tok
	}
	return ResolveSecretEnv(c.Credentials.GitHubReadTokenEnv)
}

// ResolveGitHubWriteToken resolves the write PAT used exclusively by release/deploy operations.
func (c Config) ResolveGitHubWriteToken() string {
	return ResolveSecretEnv(c.Credentials.GitHubWriteTokenEnv)
}

// CollectSecretValues gathers all explicit secret values from config plus resolved PAT env values
// for daemon log/evidence scrubbing. Values are trimmed, non-empty, and de-duplicated.
func (c Config) CollectSecretValues() []string {
	seen := make(map[string]bool)
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	add(c.Daemon.WebhookSecret)
	add(c.Daemon.GitHubWebhookSecret)
	add(c.Daemon.SentryClientSecret)
	add(c.Daemon.GitLabWebhookToken)
	add(c.Delivery.Webhook.Secret)
	add(c.Delivery.Telegram.BotToken)
	add(c.Watchers.GitHubActions.Token)
	add(ResolveSecretEnv(c.Credentials.GitHubReadTokenEnv))
	add(ResolveSecretEnv(c.Credentials.GitHubWriteTokenEnv))
	for _, repo := range c.Repos {
		if repo.Watchers != nil {
			add(repo.Watchers.GitHubActions.Token)
		}
		add(ResolveSecretEnv(repo.PRPoll.TokenEnv))
	}
	return out
}

// SandboxConfig configures the non-root hardened bwrap sandbox used by Phase 2 evidence planes.
type SandboxConfig struct {
	Driver         string   `toml:"driver"`
	BwrapPath      string   `toml:"bwrap_path"`
	FailClosed     bool     `toml:"fail_closed"`
	UnshareNetwork bool     `toml:"unshare_network"`
	TmpfsSizeMB    int      `toml:"tmpfs_size_mb"`
	ROBindPaths    []string `toml:"ro_bind_paths"`
	ROCacheMounts  []string `toml:"ro_cache_mounts"`
	AllowedTools   []string `toml:"allowed_tools"`
}

// RepoTargetConfig is one entry of the v0.2 [[repos]] multi-repository configuration.
// It embeds the legacy RepoConfig fields inline (name/path/default_branch/remote_repo/playbooks_dir).
type RepoTargetConfig struct {
	RepoConfig
	Enabled     *bool                    `toml:"enabled"`
	PRPoll      PRPollConfig             `toml:"pr_poll"`
	Audit       PRAuditConfig            `toml:"audit"`
	Release     PRReleaseConfig          `toml:"release"`
	Deploy      PRDeployConfig           `toml:"deploy"`
	Healthcheck HealthcheckConfig        `toml:"healthcheck"`
	Worktree    *WorktreeConfig          `toml:"worktree"`
	Gate        *GateOverrideConfig      `toml:"gate"`
	Autopilot   *AutopilotOverrideConfig `toml:"autopilot"`
	Watchers    *WatchersOverrideConfig  `toml:"watchers"`
}

// GateOverrideConfig is the per-repo [repos.gate] override layer. Pointer booleans distinguish
// "unset" from an explicit false so overrides can flip global booleans in either direction.
type GateOverrideConfig struct {
	VerifyCmd       string   `toml:"verify_cmd"`
	BaselineCheck   *bool    `toml:"baseline_check"`
	TimeoutSec      int      `toml:"timeout_sec"`
	MaxChangedFiles int      `toml:"max_changed_files"`
	MaxChangedLines int      `toml:"max_changed_lines"`
	ProtectedPaths  []string `toml:"protected_paths"`
}

// AutopilotOverrideConfig is the per-repo [repos.autopilot] override layer.
type AutopilotOverrideConfig struct {
	MaxRiskLevel               string   `toml:"max_risk_level"`
	MaxRiskScore               int      `toml:"max_risk_score"`
	MaxChangedFiles            int      `toml:"max_changed_files"`
	MaxChangedLines            int      `toml:"max_changed_lines"`
	VerifyRepeats              int      `toml:"verify_repeats"`
	RequireFailToPass          *bool    `toml:"require_fail_to_pass"`
	DenyPaths                  []string `toml:"deny_paths"`
	AllowPaths                 []string `toml:"allow_paths"`
	MaxHourlyAutoApplies       int      `toml:"max_hourly_auto_applies"`
	MaxDailyAutoApplies        int      `toml:"max_daily_auto_applies"`
	FreshBaseReverify          *bool    `toml:"fresh_base_reverify"`
	PostApplyVerify            *bool    `toml:"post_apply_verify"`
	PostApplyCmd               string   `toml:"post_apply_cmd"`
	SoakSeconds                int      `toml:"soak_seconds"`
	AutoRollbackOnFailure      *bool    `toml:"auto_rollback_on_failure"`
	AutoPush                   *bool    `toml:"auto_push"`
	AutoPushRemote             string   `toml:"auto_push_remote"`
	PRMode                     *bool    `toml:"pr_mode"`
	PRDraft                    *bool    `toml:"pr_draft"`
	PRAutoMerge                *bool    `toml:"pr_auto_merge"`
	AllowUnsandboxedEngine     *bool    `toml:"allow_unsandboxed_engine"`
	ReviewerEnabled            *bool    `toml:"reviewer_enabled"`
	ReviewerEngine             string   `toml:"reviewer_engine"`
	ReviewerModel              string   `toml:"reviewer_model"`
	ReviewerCommand            string   `toml:"reviewer_command"`
	MinReviewConfidence        int      `toml:"min_review_confidence"`
	NotifyMode                 string   `toml:"notify_mode"`
	DigestIntervalMinutes      int      `toml:"digest_interval_minutes"`
	MaintenanceIntervalMinutes int      `toml:"maintenance_interval_minutes"`
}

// WatchersOverrideConfig is the per-repo [repos.watchers] override layer.
type WatchersOverrideConfig struct {
	HealthProbe   HealthProbeWatcherOverrideConfig   `toml:"health_probe"`
	LogTail       LogTailWatcherOverrideConfig       `toml:"log_tail"`
	GitHubActions GitHubActionsWatcherOverrideConfig `toml:"github_actions"`
}

type HealthProbeWatcherOverrideConfig struct {
	Enabled          *bool  `toml:"enabled"`
	IntervalSec      int    `toml:"interval_sec"`
	Command          string `toml:"command"`
	Branch           string `toml:"branch"`
	OnlyOnHeadChange *bool  `toml:"only_on_head_change"`
}

type LogTailWatcherOverrideConfig struct {
	Enabled      *bool    `toml:"enabled"`
	IntervalSec  int      `toml:"interval_sec"`
	Paths        []string `toml:"paths"`
	ErrorPattern string   `toml:"error_pattern"`
	Branch       string   `toml:"branch"`
}

type GitHubActionsWatcherOverrideConfig struct {
	Enabled     *bool  `toml:"enabled"`
	IntervalSec int    `toml:"interval_sec"`
	Repo        string `toml:"repo"`
	Branch      string `toml:"branch"`
	Token       string `toml:"token"`
	APIBaseURL  string `toml:"api_base_url"`
}

// IsEnabled reports whether this repo target participates in autonomous processing (default true).
func (r RepoTargetConfig) IsEnabled() bool {
	return r.Enabled == nil || *r.Enabled
}

// PRPollConfig configures PR discovery polling for one repository.
type PRPollConfig struct {
	Enabled       bool     `toml:"enabled"`
	IntervalSec   int      `toml:"interval_sec"`
	TokenEnv      string   `toml:"token_env"`
	IncludeDrafts bool     `toml:"include_drafts"`
	Labels        []string `toml:"labels"`
	APIBaseURL    string   `toml:"api_base_url"`
}

// PRAuditConfig configures zero-trust PR auditing for one repository.
type PRAuditConfig struct {
	Enabled         bool     `toml:"enabled"`
	GateTier        string   `toml:"gate_tier"`
	VerifyCmd       string   `toml:"verify_cmd"`
	MaxChangedFiles int      `toml:"max_changed_files"`
	MaxChangedLines int      `toml:"max_changed_lines"`
	ProtectedPaths  []string `toml:"protected_paths"`
	// RoleTimeoutSec bounds one sandboxed LLM audit role (default 900s, clamped to [60, 3600]).
	RoleTimeoutSec int `toml:"role_timeout_sec"`
	// VisualPreview enables automatic visual evidence generation (nil defaults to true).
	VisualPreview *bool `toml:"visual_preview"`
	// PreviewCmd is an optional host-configured real-device capture command executed inside
	// the offline unprivileged bwrap sandbox (outputs into $NIGHTWATCH_PREVIEW_DIR).
	PreviewCmd string `toml:"preview_cmd"`
}

const (
	defaultRoleTimeoutSec = 900
	minRoleTimeoutSec     = 60
	maxRoleTimeoutSec     = 3600
)

// EffectiveRoleTimeout resolves the per-role audit timeout with safe bounds: unset or <= 0
// defaults to 15 minutes, values below 60s clamp to 60s, and values above 3600s clamp to 3600s.
func (a PRAuditConfig) EffectiveRoleTimeout() time.Duration {
	sec := a.RoleTimeoutSec
	if sec <= 0 {
		sec = defaultRoleTimeoutSec
	}
	if sec < minRoleTimeoutSec {
		sec = minRoleTimeoutSec
	}
	if sec > maxRoleTimeoutSec {
		sec = maxRoleTimeoutSec
	}
	return time.Duration(sec) * time.Second
}

// VisualPreviewEnabled reports whether automatic visual previews are enabled (default true;
// only an explicit false disables them).
func (a PRAuditConfig) VisualPreviewEnabled() bool {
	if a.VisualPreview == nil {
		return true
	}
	return *a.VisualPreview
}

// PRReleaseConfig configures the local-first release engine for one repository.
type PRReleaseConfig struct {
	Enabled         bool     `toml:"enabled"`
	AdapterMode     string   `toml:"adapter_mode"`
	ReleaseCheckCmd string   `toml:"release_check_cmd"`
	AssetsGlob      []string `toml:"assets_glob"`
	TagPrefix       string   `toml:"tag_prefix"`
}

// PRDeployConfig configures transactional deployment for one repository.
type PRDeployConfig struct {
	Enabled     bool     `toml:"enabled"`
	Strategy    string   `toml:"strategy"`
	InstallCmd  string   `toml:"install_cmd"`
	TargetPaths []string `toml:"target_paths"`
	SystemdUnit string   `toml:"systemd_unit"`
	SoakSec     int      `toml:"soak_sec"`
	RollbackCmd string   `toml:"rollback_cmd"`
}

// HealthcheckConfig declares the mandatory post-deploy health probe and soak window.
type HealthcheckConfig struct {
	HTTPURL      string `toml:"http_url"`
	ProbeCmd     string `toml:"probe_cmd"`
	IntervalSec  int    `toml:"interval_sec"`
	TimeoutSec   int    `toml:"timeout_sec"`
	SoakSec      int    `toml:"soak_sec"`
	ExpectStatus int    `toml:"expect_status"`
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
	Enabled              bool     `toml:"enabled"`
	BotToken             string   `toml:"bot_token"`
	ChatID               string   `toml:"chat_id"`
	AllowedUserIDs       []string `toml:"allowed_user_ids"`
	APIBaseURL           string   `toml:"api_base_url"`
	LongPolling          bool     `toml:"long_polling"`
	PollTimeoutSec       int      `toml:"poll_timeout_sec"`
	LiveProgress         bool     `toml:"live_progress"`
	ForumTopicsEnabled   bool     `toml:"forum_topics_enabled"`
	GeneralThreadID      int64    `toml:"general_thread_id"`
	CloseTopicAfterHours int      `toml:"close_topic_after_hours"`
	MaxMsgsPerMinute     int      `toml:"max_msgs_per_minute"`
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
				LongPolling:          true,
				PollTimeoutSec:       15,
				LiveProgress:         true,
				CloseTopicAfterHours: 24,
				MaxMsgsPerMinute:     20,
			},
		},
		Network: NetworkConfig{
			ProxyFallbackChain: netutil.DefaultProxyFallbackChain(),
			DialTimeoutSec:     2,
			ProbeCacheSec:      60,
		},
		Credentials: CredentialsConfig{
			GitHubReadTokenEnv:     "NIGHTWATCH_GITHUB_READ_TOKEN",
			GitHubWriteTokenEnv:    "NIGHTWATCH_GITHUB_WRITE_TOKEN",
			EnforceTokenSeparation: true,
		},
		Sandbox: SandboxConfig{
			Driver:         "bwrap",
			BwrapPath:      "bwrap",
			FailClosed:     true,
			UnshareNetwork: true,
			TmpfsSizeMB:    512,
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
	// Fail-closed ambiguity guard: [repo] (v0.1 single repo) and [[repos]] (v0.2 multi repo) are mutually exclusive.
	if meta.IsDefined("repo") && len(cfg.Repos) > 0 {
		return Config{}, errors.New("config must not define both [repo] and [[repos]]; use [[repos]] for multi-repo or [repo] for single-repo")
	}
	if len(cfg.Repos) > 0 {
		cfg.multiRepo = true
	}
	if !filepath.IsAbs(cfg.Repo.Path) && baseDir != "" {
		cfg.Repo.Path = filepath.Join(baseDir, cfg.Repo.Path)
	}
	for i := range cfg.Repos {
		if !filepath.IsAbs(cfg.Repos[i].Path) && baseDir != "" && strings.TrimSpace(cfg.Repos[i].Path) != "" {
			cfg.Repos[i].Path = filepath.Join(baseDir, cfg.Repos[i].Path)
		}
	}
	if err := cfg.NormalizeAndValidate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func normalizeRepoConfig(rc *RepoConfig) error {
	if strings.TrimSpace(rc.Path) == "" {
		return errors.New("repo.path must not be empty")
	}
	absRepo, err := filepath.Abs(rc.Path)
	if err != nil {
		return fmt.Errorf("resolve repo.path: %w", err)
	}
	rc.Path = filepath.Clean(absRepo)
	if strings.TrimSpace(rc.Name) == "" {
		rc.Name = filepath.Base(rc.Path)
	} else {
		rc.Name = strings.TrimSpace(rc.Name)
	}
	if strings.TrimSpace(rc.DefaultBranch) == "" {
		rc.DefaultBranch = "main"
	}
	if strings.TrimSpace(rc.PlaybooksDir) == "" {
		rc.PlaybooksDir = ".nightwatch/playbooks"
	}
	return nil
}

// worktreeStagingRoot is the shared agent worktree staging area; daemon state must never sit inside it.
const worktreeStagingRoot = "/root/workspace/.wt"

func (c *Config) NormalizeAndValidate() error {
	// Repository definitions: legacy single [repo] OR v0.2 multi-repo [[repos]].
	if len(c.Repos) == 0 {
		if err := normalizeRepoConfig(&c.Repo); err != nil {
			return err
		}
	} else {
		seenRepoIDs := make(map[string]bool, len(c.Repos))
		seenRepoNames := make(map[string]bool, len(c.Repos))
		var firstEnabled *RepoConfig
		for i := range c.Repos {
			if err := normalizeRepoConfig(&c.Repos[i].RepoConfig); err != nil {
				return fmt.Errorf("repos[%d]: %w", i, err)
			}
			id := c.Repos[i].RepoID()
			if seenRepoIDs[id] {
				return fmt.Errorf("repos[%d]: duplicate RepoID %q (name/path collision)", i, id)
			}
			seenRepoIDs[id] = true
			nameKey := strings.ToLower(strings.TrimSpace(c.Repos[i].Name))
			if seenRepoNames[nameKey] {
				return fmt.Errorf("repos[%d]: duplicate repo name %q (case-insensitive)", i, c.Repos[i].Name)
			}
			seenRepoNames[nameKey] = true
			if firstEnabled == nil && c.Repos[i].IsEnabled() {
				rc := c.Repos[i].RepoConfig
				firstEnabled = &rc
			}
		}
		// Backfill legacy c.Repo from the first enabled repo for v0.1 callers.
		if firstEnabled != nil {
			c.Repo = *firstEnabled
		} else if len(c.Repos) > 0 {
			c.Repo = c.Repos[0].RepoConfig
		}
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

	// Invariant 1 & Anti-Loop L1: state_dir (SQLite WAL + isolated worktrees) MUST NOT sit inside any repo.path
	// (including disabled repos) after resolving symlinks to their real paths.
	realStateDir, err := resolveRealPathOrAncestor(c.Daemon.StateDir)
	if err != nil {
		return fmt.Errorf("resolve daemon.state_dir real path: %w", err)
	}
	realStagingRoot, err := resolveRealPathOrAncestor(worktreeStagingRoot)
	if err != nil {
		return fmt.Errorf("resolve %s real path: %w", worktreeStagingRoot, err)
	}
	checkRepoStateIsolation := func(repoPath string) error {
		realRepo, rErr := resolveRealPathOrAncestor(repoPath)
		if rErr != nil {
			return fmt.Errorf("resolve repo.path real path (%s): %w", repoPath, rErr)
		}
		if isSubpathOrEqual(realRepo, realStateDir) {
			return fmt.Errorf("daemon.state_dir (%s) must be outside repo.path (%s) to prevent file-watcher self-excitation and main-worktree pollution", c.Daemon.StateDir, repoPath)
		}
		return nil
	}
	if len(c.Repos) == 0 {
		if err := checkRepoStateIsolation(c.Repo.Path); err != nil {
			return err
		}
	} else {
		for _, repo := range c.Repos {
			if err := checkRepoStateIsolation(repo.Path); err != nil {
				return err
			}
		}
	}
	if isSubpathOrEqual(realStagingRoot, realStateDir) {
		return fmt.Errorf("daemon.state_dir (%s) must not sit inside %s (shared worktree staging area)", c.Daemon.StateDir, worktreeStagingRoot)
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
	if c.Delivery.Telegram.CloseTopicAfterHours <= 0 {
		c.Delivery.Telegram.CloseTopicAfterHours = 24
	}
	if c.Delivery.Telegram.MaxMsgsPerMinute <= 0 {
		c.Delivery.Telegram.MaxMsgsPerMinute = 20
	}

	// [network] ordered proxy fallback defaults & validation
	if len(c.Network.ProxyFallbackChain) == 0 {
		c.Network.ProxyFallbackChain = netutil.DefaultProxyFallbackChain()
	}
	if err := netutil.ValidateProxyFallbackChain(c.Network.ProxyFallbackChain); err != nil {
		return err
	}
	if c.Network.DialTimeoutSec <= 0 {
		c.Network.DialTimeoutSec = 2
	}
	if c.Network.ProbeCacheSec <= 0 {
		c.Network.ProbeCacheSec = 60
	}

	// [credentials] dual-PAT env name defaults
	if strings.TrimSpace(c.Credentials.GitHubReadTokenEnv) == "" {
		c.Credentials.GitHubReadTokenEnv = "NIGHTWATCH_GITHUB_READ_TOKEN"
	}
	if strings.TrimSpace(c.Credentials.GitHubWriteTokenEnv) == "" {
		c.Credentials.GitHubWriteTokenEnv = "NIGHTWATCH_GITHUB_WRITE_TOKEN"
	}

	// [sandbox] hardened bwrap defaults
	if strings.TrimSpace(c.Sandbox.Driver) == "" {
		c.Sandbox.Driver = "bwrap"
	}
	switch strings.ToLower(strings.TrimSpace(c.Sandbox.Driver)) {
	case "bwrap", "none":
		c.Sandbox.Driver = strings.ToLower(strings.TrimSpace(c.Sandbox.Driver))
	default:
		return fmt.Errorf("sandbox.driver %q must be one of: bwrap, none", c.Sandbox.Driver)
	}
	if strings.TrimSpace(c.Sandbox.BwrapPath) == "" {
		c.Sandbox.BwrapPath = "bwrap"
	}
	if c.Sandbox.TmpfsSizeMB <= 0 {
		c.Sandbox.TmpfsSizeMB = 512
	}

	// v0.2 Phase 2A per-repo PR polling & audit defaults / Fail-Closed validation.
	for i := range c.Repos {
		repo := &c.Repos[i]
		if repo.PRPoll.IntervalSec <= 0 {
			repo.PRPoll.IntervalSec = 60
		}
		if strings.TrimSpace(repo.PRPoll.APIBaseURL) == "" {
			repo.PRPoll.APIBaseURL = "https://api.github.com"
		}
		if strings.TrimSpace(repo.PRPoll.TokenEnv) == "" {
			repo.PRPoll.TokenEnv = c.Credentials.GitHubReadTokenEnv
		}
		if repo.PRPoll.Enabled && repo.IsEnabled() {
			if repo.PRPoll.IntervalSec < 5 {
				return fmt.Errorf("repos[%d]: pr_poll.interval_sec must be >= 5 when enabled (got %d)", i, repo.PRPoll.IntervalSec)
			}
			if strings.TrimSpace(repo.RemoteRepo) == "" {
				return fmt.Errorf("repos[%d]: pr_poll.enabled=true requires a non-empty remote_repo (fail-closed)", i)
			}
			if c.Delivery.Telegram.Enabled && !c.Delivery.Telegram.ForumTopicsEnabled {
				return fmt.Errorf("repos[%d]: pr_poll.enabled=true with delivery.telegram.enabled=true requires delivery.telegram.forum_topics_enabled=true (fail-closed)", i)
			}
		}

		tier := strings.ToUpper(strings.TrimSpace(repo.Audit.GateTier))
		if tier == "" {
			tier = "AUTO"
		}
		switch tier {
		case "AUTO", "A", "B", "C":
		default:
			return fmt.Errorf("repos[%d]: audit.gate_tier %q must be one of: auto, A, B, C", i, repo.Audit.GateTier)
		}
		if tier == "AUTO" {
			tier = "auto"
		}
		repo.Audit.GateTier = tier
		if repo.Audit.MaxChangedFiles <= 0 {
			repo.Audit.MaxChangedFiles = 80
		}
		if repo.Audit.MaxChangedLines <= 0 {
			repo.Audit.MaxChangedLines = 2500
		}
		// Monotonic safety: per-repo audit protected paths are additive only.
		repo.Audit.ProtectedPaths = unionUniquePaths(DefaultProtectedPaths(), c.Gate.ProtectedPaths, repo.Audit.ProtectedPaths)
	}

	if err := c.validateRepoAdmissions(); err != nil {
		return err
	}
	for _, repo := range c.EffectiveRepos() {
		rc, rErr := c.RuntimeConfigForRepo(repo.RepoID())
		if rErr != nil {
			return fmt.Errorf("repo %q: %w", repo.Name, rErr)
		}
		if vErr := validateMergedRepoConfig(rc, repo); vErr != nil {
			return vErr
		}
	}
	return nil
}

// validateMergedRepoConfig enforces numeric/policy bounds on the merged per-repo runtime config
// so [[repos.*]] overrides cannot push one repository outside the global safety envelope.
func validateMergedRepoConfig(rc Config, repo RepoTargetConfig) error {
	repoName := repo.Name
	if strings.TrimSpace(rc.Gate.VerifyCmd) == "" {
		return fmt.Errorf("repo %q: gate.verify_cmd must not be empty", repoName)
	}
	if rc.Gate.TimeoutSec <= 0 {
		return fmt.Errorf("repo %q: gate.timeout_sec must be > 0", repoName)
	}
	if rc.Gate.MaxChangedFiles <= 0 || rc.Gate.MaxChangedLines <= 0 {
		return fmt.Errorf("repo %q: gate.max_changed_files and max_changed_lines must be > 0", repoName)
	}
	if lvl := strings.ToUpper(strings.TrimSpace(rc.Autopilot.MaxRiskLevel)); lvl != "LOW" && lvl != "MEDIUM" {
		return fmt.Errorf("repo %q: autopilot.max_risk_level %q must be LOW or MEDIUM", repoName, rc.Autopilot.MaxRiskLevel)
	}
	if rc.Autopilot.MaxRiskScore < 1 || rc.Autopilot.MaxRiskScore > 100 {
		return fmt.Errorf("repo %q: autopilot.max_risk_score %d must be within 1..100", repoName, rc.Autopilot.MaxRiskScore)
	}
	if rc.Autopilot.MaxChangedFiles <= 0 || rc.Autopilot.MaxChangedLines <= 0 {
		return fmt.Errorf("repo %q: autopilot.max_changed_files and max_changed_lines must be > 0", repoName)
	}
	if rc.Autopilot.VerifyRepeats < 1 || rc.Autopilot.VerifyRepeats > 5 {
		return fmt.Errorf("repo %q: autopilot.verify_repeats %d must be within 1..5", repoName, rc.Autopilot.VerifyRepeats)
	}
	if rc.Autopilot.MaxHourlyAutoApplies <= 0 || rc.Autopilot.MaxDailyAutoApplies <= 0 {
		return fmt.Errorf("repo %q: autopilot velocity caps must be > 0", repoName)
	}
	if rc.Autopilot.MinReviewConfidence < 1 || rc.Autopilot.MinReviewConfidence > 100 {
		return fmt.Errorf("repo %q: autopilot.min_review_confidence %d must be within 1..100", repoName, rc.Autopilot.MinReviewConfidence)
	}
	switch strings.ToLower(strings.TrimSpace(rc.Autopilot.NotifyMode)) {
	case "silent_receipt", "digest_only", "always":
	default:
		return fmt.Errorf("repo %q: autopilot.notify_mode %q must be silent_receipt, digest_only, or always", repoName, rc.Autopilot.NotifyMode)
	}
	return nil
}

// validateRepoAdmissions enforces Fail-Closed release/deploy admission rules across all effective repos.
func (c *Config) validateRepoAdmissions() error {
	anyReleaseOrDeploy := false
	for _, r := range c.EffectiveRepos() {
		if r.Release.Enabled || r.Deploy.Enabled {
			anyReleaseOrDeploy = true
		}
		if r.Deploy.Enabled {
			hc := r.Healthcheck
			if strings.TrimSpace(hc.HTTPURL) == "" && strings.TrimSpace(hc.ProbeCmd) == "" {
				return fmt.Errorf("repo %q: deploy.enabled=true requires a non-empty healthcheck.http_url or healthcheck.probe_cmd (fail-closed)", r.RepoID())
			}
			if strings.TrimSpace(r.Deploy.SystemdUnit) != "" {
				soak := hc.SoakSec
				if r.Deploy.SoakSec > soak {
					soak = r.Deploy.SoakSec
				}
				if soak < 10 {
					return fmt.Errorf("repo %q: deploy.systemd_unit requires soak_sec >= 10 (got %d)", r.RepoID(), soak)
				}
			}
			if !r.Release.Enabled {
				return fmt.Errorf("repo %q: deploy.enabled=true requires release.enabled=true (fail-closed; disable deploy or enable release)", r.RepoID())
			}
		}
	}
	if c.Credentials.EnforceTokenSeparation && anyReleaseOrDeploy {
		readEnv := strings.TrimSpace(c.Credentials.GitHubReadTokenEnv)
		writeEnv := strings.TrimSpace(c.Credentials.GitHubWriteTokenEnv)
		if readEnv == "" || writeEnv == "" {
			return fmt.Errorf("credentials.enforce_token_separation: github_read_token_env and github_write_token_env must both be non-empty when release/deploy is enabled")
		}
		if readEnv == writeEnv {
			return fmt.Errorf("credentials.enforce_token_separation: %s and %s must name distinct environment variables", readEnv, writeEnv)
		}
		rv := strings.TrimSpace(os.Getenv(readEnv))
		wv := strings.TrimSpace(os.Getenv(writeEnv))
		if rv == "" || wv == "" {
			return fmt.Errorf("credentials.enforce_token_separation: %s and %s must both resolve to non-empty token values (fail-closed)", readEnv, writeEnv)
		}
		if rv == wv {
			return fmt.Errorf("credentials.enforce_token_separation: %s and %s resolve to the same token value; read/write PATs must be distinct", readEnv, writeEnv)
		}
	}
	return nil
}

func repoIDFor(rc RepoConfig) string {
	sum := sha256.Sum256([]byte(rc.Path))
	return fmt.Sprintf("%s-%s", sanitizeSlug(rc.Name), hex.EncodeToString(sum[:])[:8])
}

func (c Config) RepoID() string {
	return repoIDFor(c.Repo)
}

// RepoID returns the deterministic repository identifier for one [[repos]] target.
func (r RepoTargetConfig) RepoID() string {
	return repoIDFor(r.RepoConfig)
}

// EffectiveRepos returns enabled repository targets (or a single-element view of legacy [repo]).
func (c Config) EffectiveRepos() []RepoTargetConfig {
	if len(c.Repos) == 0 {
		enabled := true
		return []RepoTargetConfig{{RepoConfig: c.Repo, Enabled: &enabled}}
	}
	out := make([]RepoTargetConfig, 0, len(c.Repos))
	for _, r := range c.Repos {
		if r.IsEnabled() {
			out = append(out, r)
		}
	}
	return out
}

// RepoByID resolves an enabled repository target by its deterministic RepoID.
func (c Config) RepoByID(id string) (RepoTargetConfig, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return RepoTargetConfig{}, false
	}
	for _, r := range c.EffectiveRepos() {
		if r.RepoID() == id {
			return r, true
		}
	}
	return RepoTargetConfig{}, false
}

func normalizeRepoSlug(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return ""
	}
	switch {
	case strings.HasPrefix(s, "https://"), strings.HasPrefix(s, "http://"):
		if idx := strings.Index(s, "://"); idx >= 0 {
			rest := s[idx+3:]
			if slash := strings.Index(rest, "/"); slash >= 0 {
				s = rest[slash+1:]
			} else {
				s = rest
			}
		}
	case strings.HasPrefix(s, "ssh://"):
		rest := strings.TrimPrefix(s, "ssh://")
		if at := strings.Index(rest, "@"); at >= 0 {
			rest = rest[at+1:]
		}
		if slash := strings.Index(rest, "/"); slash >= 0 {
			s = rest[slash+1:]
		} else {
			s = ""
		}
	case strings.HasPrefix(s, "git@"):
		rest := strings.TrimPrefix(s, "git@")
		if colon := strings.Index(rest, ":"); colon >= 0 {
			s = rest[colon+1:]
		}
	}
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	return strings.Trim(s, "/")
}

// RepoBySlug resolves an enabled repository target by its remote repo slug (owner/repo).
func (c Config) RepoBySlug(slug string) (RepoTargetConfig, bool) {
	want := normalizeRepoSlug(slug)
	if want == "" {
		return RepoTargetConfig{}, false
	}
	for _, r := range c.EffectiveRepos() {
		if normalizeRepoSlug(r.RemoteRepo) == want {
			return r, true
		}
	}
	return RepoTargetConfig{}, false
}

// RepoByName resolves an enabled repository target by its configured name.
func (c Config) RepoByName(name string) (RepoTargetConfig, bool) {
	want := strings.TrimSpace(name)
	if want == "" {
		return RepoTargetConfig{}, false
	}
	for _, r := range c.EffectiveRepos() {
		if strings.EqualFold(strings.TrimSpace(r.Name), want) {
			return r, true
		}
	}
	return RepoTargetConfig{}, false
}

// RuntimeConfigForRepo returns a Config copy whose repo-scoped sections (Repo, Worktree, Gate,
// Autopilot, Watchers) are merged from global defaults plus per-repo [[repos]] overrides.
func (c Config) RuntimeConfigForRepo(repoID string) (Config, error) {
	repo, ok := c.RepoByID(repoID)
	if !ok {
		return Config{}, fmt.Errorf("unknown repo id %q", repoID)
	}
	enabled := true
	repo.Enabled = &enabled
	out := c
	out.Repo = repo.RepoConfig
	if repo.Worktree != nil {
		out.Worktree = mergeWorktreeConfig(c.Worktree, *repo.Worktree)
	}
	if repo.Gate != nil {
		out.Gate = mergeGateConfig(c.Gate, *repo.Gate)
	}
	if repo.Autopilot != nil {
		out.Autopilot = mergeAutopilotConfig(c.Autopilot, *repo.Autopilot)
	}
	if repo.Watchers != nil {
		out.Watchers = mergeWatchersConfig(c.Watchers, *repo.Watchers)
	}
	out.Repos = []RepoTargetConfig{repo}
	return out, nil
}

func mergeWorktreeConfig(base, ov WorktreeConfig) WorktreeConfig {
	out := base
	if ov.MaxConcurrentPerRepo > 0 {
		out.MaxConcurrentPerRepo = ov.MaxConcurrentPerRepo
	}
	if strings.TrimSpace(ov.SetupCmd) != "" {
		out.SetupCmd = ov.SetupCmd
	}
	if len(ov.PassthroughEnv) > 0 {
		out.PassthroughEnv = ov.PassthroughEnv
	}
	if ov.ApprovalTTLHours > 0 {
		out.ApprovalTTLHours = ov.ApprovalTTLHours
	}
	if ov.PostmortemTTLHours > 0 {
		out.PostmortemTTLHours = ov.PostmortemTTLHours
	}
	return out
}

func mergeGateConfig(base GateConfig, ov GateOverrideConfig) GateConfig {
	out := base
	if strings.TrimSpace(ov.VerifyCmd) != "" {
		out.VerifyCmd = ov.VerifyCmd
	}
	if ov.BaselineCheck != nil {
		out.BaselineCheck = *ov.BaselineCheck
	}
	if ov.TimeoutSec > 0 {
		out.TimeoutSec = ov.TimeoutSec
	}
	if ov.MaxChangedFiles > 0 {
		out.MaxChangedFiles = ov.MaxChangedFiles
	}
	if ov.MaxChangedLines > 0 {
		out.MaxChangedLines = ov.MaxChangedLines
	}
	// Monotonic safety: per-repo protected paths are additive only and never drop defaults.
	out.ProtectedPaths = unionUniquePaths(out.ProtectedPaths, DefaultProtectedPaths(), ov.ProtectedPaths)
	return out
}

func mergeAutopilotConfig(base AutopilotConfig, ov AutopilotOverrideConfig) AutopilotConfig {
	out := base
	if strings.TrimSpace(ov.MaxRiskLevel) != "" {
		out.MaxRiskLevel = ov.MaxRiskLevel
	}
	if ov.MaxRiskScore > 0 {
		out.MaxRiskScore = ov.MaxRiskScore
	}
	if ov.MaxChangedFiles > 0 {
		out.MaxChangedFiles = ov.MaxChangedFiles
	}
	if ov.MaxChangedLines > 0 {
		out.MaxChangedLines = ov.MaxChangedLines
	}
	if ov.VerifyRepeats > 0 {
		out.VerifyRepeats = ov.VerifyRepeats
	}
	if ov.RequireFailToPass != nil {
		out.RequireFailToPass = *ov.RequireFailToPass
	}
	// Monotonic safety: per-repo deny paths are additive only and never drop global deny rules.
	out.DenyPaths = unionUniquePaths(out.DenyPaths, ov.DenyPaths)
	if len(ov.AllowPaths) > 0 {
		out.AllowPaths = ov.AllowPaths
	}
	if ov.MaxHourlyAutoApplies > 0 {
		out.MaxHourlyAutoApplies = ov.MaxHourlyAutoApplies
	}
	if ov.MaxDailyAutoApplies > 0 {
		out.MaxDailyAutoApplies = ov.MaxDailyAutoApplies
	}
	if ov.FreshBaseReverify != nil {
		out.FreshBaseReverify = *ov.FreshBaseReverify
	}
	if ov.PostApplyVerify != nil {
		out.PostApplyVerify = *ov.PostApplyVerify
	}
	if strings.TrimSpace(ov.PostApplyCmd) != "" {
		out.PostApplyCmd = ov.PostApplyCmd
	}
	if ov.SoakSeconds > 0 {
		out.SoakSeconds = ov.SoakSeconds
	}
	if ov.AutoRollbackOnFailure != nil {
		out.AutoRollbackOnFailure = *ov.AutoRollbackOnFailure
	}
	if ov.AutoPush != nil {
		out.AutoPush = *ov.AutoPush
	}
	if strings.TrimSpace(ov.AutoPushRemote) != "" {
		out.AutoPushRemote = ov.AutoPushRemote
	}
	if ov.PRMode != nil {
		out.PRMode = *ov.PRMode
	}
	if ov.PRDraft != nil {
		out.PRDraft = *ov.PRDraft
	}
	if ov.PRAutoMerge != nil {
		out.PRAutoMerge = *ov.PRAutoMerge
	}
	if ov.AllowUnsandboxedEngine != nil {
		out.AllowUnsandboxedEngine = *ov.AllowUnsandboxedEngine
	}
	if ov.ReviewerEnabled != nil {
		out.ReviewerEnabled = *ov.ReviewerEnabled
	}
	if strings.TrimSpace(ov.ReviewerEngine) != "" {
		out.ReviewerEngine = ov.ReviewerEngine
	}
	if strings.TrimSpace(ov.ReviewerModel) != "" {
		out.ReviewerModel = ov.ReviewerModel
	}
	if strings.TrimSpace(ov.ReviewerCommand) != "" {
		out.ReviewerCommand = ov.ReviewerCommand
	}
	if ov.MinReviewConfidence > 0 {
		out.MinReviewConfidence = ov.MinReviewConfidence
	}
	if strings.TrimSpace(ov.NotifyMode) != "" {
		out.NotifyMode = ov.NotifyMode
	}
	if ov.DigestIntervalMinutes > 0 {
		out.DigestIntervalMinutes = ov.DigestIntervalMinutes
	}
	if ov.MaintenanceIntervalMinutes > 0 {
		out.MaintenanceIntervalMinutes = ov.MaintenanceIntervalMinutes
	}
	return out
}

func mergeWatchersConfig(base WatchersConfig, ov WatchersOverrideConfig) WatchersConfig {
	out := base
	if ov.HealthProbe.Enabled != nil {
		out.HealthProbe.Enabled = *ov.HealthProbe.Enabled
	}
	if ov.HealthProbe.IntervalSec > 0 {
		out.HealthProbe.IntervalSec = ov.HealthProbe.IntervalSec
	}
	if strings.TrimSpace(ov.HealthProbe.Command) != "" {
		out.HealthProbe.Command = ov.HealthProbe.Command
	}
	if strings.TrimSpace(ov.HealthProbe.Branch) != "" {
		out.HealthProbe.Branch = ov.HealthProbe.Branch
	}
	if ov.HealthProbe.OnlyOnHeadChange != nil {
		out.HealthProbe.OnlyOnHeadChange = *ov.HealthProbe.OnlyOnHeadChange
	}
	if ov.LogTail.Enabled != nil {
		out.LogTail.Enabled = *ov.LogTail.Enabled
	}
	if ov.LogTail.IntervalSec > 0 {
		out.LogTail.IntervalSec = ov.LogTail.IntervalSec
	}
	if len(ov.LogTail.Paths) > 0 {
		out.LogTail.Paths = ov.LogTail.Paths
	}
	if strings.TrimSpace(ov.LogTail.ErrorPattern) != "" {
		out.LogTail.ErrorPattern = ov.LogTail.ErrorPattern
	}
	if strings.TrimSpace(ov.LogTail.Branch) != "" {
		out.LogTail.Branch = ov.LogTail.Branch
	}
	if ov.GitHubActions.Enabled != nil {
		out.GitHubActions.Enabled = *ov.GitHubActions.Enabled
	}
	if ov.GitHubActions.IntervalSec > 0 {
		out.GitHubActions.IntervalSec = ov.GitHubActions.IntervalSec
	}
	if strings.TrimSpace(ov.GitHubActions.Repo) != "" {
		out.GitHubActions.Repo = ov.GitHubActions.Repo
	}
	if strings.TrimSpace(ov.GitHubActions.Branch) != "" {
		out.GitHubActions.Branch = ov.GitHubActions.Branch
	}
	if strings.TrimSpace(ov.GitHubActions.Token) != "" {
		out.GitHubActions.Token = ov.GitHubActions.Token
	}
	if strings.TrimSpace(ov.GitHubActions.APIBaseURL) != "" {
		out.GitHubActions.APIBaseURL = ov.GitHubActions.APIBaseURL
	}
	return out
}

// unionUniquePaths merges path-pattern groups into a stable de-duplicated union.
func unionUniquePaths(groups ...[]string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, g := range groups {
		for _, v := range g {
			if v == "" || seen[v] {
				continue
			}
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func (c Config) DBPath() string {
	return filepath.Join(c.Daemon.StateDir, "state.db")
}

func (c Config) WorktreesRootFor(repoID string) string {
	return filepath.Join(c.Daemon.StateDir, "worktrees", repoID)
}

func (c Config) PRWorktreesRootFor(repoID string) string {
	return filepath.Join(c.Daemon.StateDir, "pr-worktrees", repoID)
}

func (c Config) ArtifactsRootFor(repoID string) string {
	return filepath.Join(c.Daemon.StateDir, "artifacts", repoID)
}

// PRVisualsDirFor returns the per-workflow visual artifact directory under
// <StateDir>/visuals/<sanitizedWorkflowID>. Only [a-zA-Z0-9_-] is kept; empty IDs,
// path separators, and traversal sequences are rejected by returning "".
func (c Config) PRVisualsDirFor(workflowID string) string {
	raw := strings.TrimSpace(workflowID)
	if raw == "" || raw == "." || raw == ".." || strings.Contains(raw, "..") ||
		strings.ContainsAny(raw, "/\\\x00") {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return filepath.Join(c.Daemon.StateDir, "visuals", b.String())
}

// PRVisualsGenDirFor returns the fencing-token-scoped visual artifact directory
// <PRVisualsDirFor(workflowID)>/f<fencingToken> (clamping fencingToken <= 0 to f0).
// Empty or traversal workflow IDs return "".
func (c Config) PRVisualsGenDirFor(workflowID string, fencingToken int64) string {
	base := c.PRVisualsDirFor(workflowID)
	if base == "" {
		return ""
	}
	if fencingToken <= 0 {
		fencingToken = 0
	}
	return filepath.Join(base, fmt.Sprintf("f%d", fencingToken))
}

func (c Config) WorktreesRoot() string {
	return c.WorktreesRootFor(c.RepoID())
}

func (c Config) ArtifactsRoot() string {
	return c.ArtifactsRootFor(c.RepoID())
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

// resolveRealPathOrAncestor resolves symlinks along the path, walking up to the deepest existing
// ancestor when the full path (or trailing segments) does not exist yet, then re-appends the suffix.
func resolveRealPathOrAncestor(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)
	cur := abs
	var suffix []string
	for steps := 0; steps < 64; steps++ {
		resolved, evalErr := filepath.EvalSymlinks(cur)
		if evalErr == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !os.IsNotExist(evalErr) {
			return "", evalErr
		}
		// Resolve dangling symlinks lexically so containment checks still catch them.
		if info, lerr := os.Lstat(cur); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			if target, rerr := os.Readlink(cur); rerr == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cur), target)
				}
				for i := len(suffix) - 1; i >= 0; i-- {
					target = filepath.Join(target, suffix[i])
				}
				abs = filepath.Clean(target)
				cur = abs
				suffix = nil
				continue
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
	return abs, nil
}

func isSubpathOrEqual(parent, target string) bool {
	rel, err := filepath.Rel(parent, target)
	if err != nil {
		// Fail-closed: if containment cannot be determined, treat it as unsafe.
		return true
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
