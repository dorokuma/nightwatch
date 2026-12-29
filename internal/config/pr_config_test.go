package config_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/dorokuma/nightwatch/internal/config"
)

func TestPRConfig_DefaultsAuditGateTierAndProtectedPathsUnion(t *testing.T) {
	repoDir := t.TempDir()
	stateDir := t.TempDir()
	cfg, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoDir+`"
remote_repo = "acme/alpha"
[repos.pr_poll]
enabled = true
[repos.audit]
enabled = true
gate_tier = " b "
[daemon]
state_dir = "`+stateDir+`"
[gate]
protected_paths = ["custom/**"]
`, repoDir)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	r := cfg.Repos[0]
	if r.PRPoll.IntervalSec != 60 || r.PRPoll.APIBaseURL != "https://api.github.com" ||
		r.PRPoll.TokenEnv != cfg.Credentials.GitHubReadTokenEnv {
		t.Fatalf("unexpected pr_poll defaults: %+v", r.PRPoll)
	}
	if r.Audit.GateTier != "B" || r.Audit.MaxChangedFiles != 80 || r.Audit.MaxChangedLines != 2500 {
		t.Fatalf("unexpected audit defaults: %+v", r.Audit)
	}
	for _, want := range []string{"Makefile", ".github/**", "AGENTS.md", "custom/**"} {
		if !containsPath(r.Audit.ProtectedPaths, want) {
			t.Fatalf("audit.protected_paths missing monotonic union entry %q", want)
		}
	}
	for _, valid := range []string{"auto", "A", "b", "C"} {
		c, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoDir+`"
[repos.audit]
gate_tier = "`+valid+`"
[daemon]
state_dir = "`+stateDir+`"
`, repoDir)
		if err != nil {
			t.Fatalf("gate_tier %q rejected: %v", valid, err)
		}
		want := strings.ToUpper(valid)
		if valid == "auto" || valid == "AUTO" {
			want = "auto"
		}
		if c.Repos[0].Audit.GateTier != want {
			t.Fatalf("gate_tier %q normalized to %q, want %q", valid, c.Repos[0].Audit.GateTier, want)
		}
	}
}

func TestPRConfig_FailClosedPollValidationAndSecretResolution(t *testing.T) {
	repoDir := t.TempDir()
	stateDir := t.TempDir()
	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "interval below 5",
			toml: `[repos.pr_poll]` + "\n" + `enabled = true` + "\n" + `interval_sec = 4`,
			want: "interval_sec must be >= 5",
		},
		{
			name: "missing remote_repo",
			toml: `[repos.pr_poll]` + "\n" + `enabled = true`,
			want: "requires a non-empty remote_repo",
		},
		{
			name: "invalid gate tier",
			toml: `[repos.audit]` + "\n" + `gate_tier = "D"`,
			want: "audit.gate_tier",
		},
		{
			name: "pr_poll with telegram but without forum topics",
			toml: `remote_repo = "acme/alpha"` + "\n" +
				`[repos.pr_poll]` + "\n" + `enabled = true` +
				"\n" + `[delivery.telegram]` + "\n" + `enabled = true` + "\n" + `forum_topics_enabled = false`,
			want: "forum_topics_enabled=true",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoDir+`"
`+tc.toml+`
[daemon]
state_dir = "`+stateDir+`"
`, repoDir)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}

	t.Setenv("NW_TEST_READ_TOKEN", "  read-pat-123  ")
	t.Setenv("NW_TEST_WRITE_TOKEN", "write-pat-456")
	t.Setenv("NW_TEST_REPO_READ_TOKEN", " repo-read-789 ")
	cfg := config.Default(repoDir)
	cfg.Credentials.GitHubReadTokenEnv = "NW_TEST_READ_TOKEN"
	cfg.Credentials.GitHubWriteTokenEnv = "NW_TEST_WRITE_TOKEN"
	cfg.Delivery.Telegram.BotToken = "tg-secret"
	cfg.Watchers.GitHubActions.Token = "gha-token"
	cfg.Repos = []config.RepoTargetConfig{{
		RepoConfig: config.RepoConfig{Name: "alpha", Path: filepath.Join(repoDir, "alpha")},
		PRPoll:     config.PRPollConfig{TokenEnv: "NW_TEST_REPO_READ_TOKEN"},
		Watchers:   &config.WatchersOverrideConfig{},
	}}
	cfg.Repos[0].Watchers.GitHubActions.Token = "repo-gha-token"

	if got := config.ResolveSecretEnv(" NW_TEST_READ_TOKEN "); got != "read-pat-123" {
		t.Fatalf("ResolveSecretEnv got %q", got)
	}
	if got := cfg.ResolveGitHubReadToken(cfg.Repos[0]); got != "repo-read-789" {
		t.Fatalf("per-repo read token got %q", got)
	}
	cfg.Repos[0].PRPoll.TokenEnv = "NW_TEST_REPO_READ_TOKEN"
	secrets := cfg.CollectSecretValues()
	for _, want := range []string{"tg-secret", "gha-token", "repo-gha-token", "read-pat-123", "write-pat-456", "repo-read-789"} {
		if !containsSecret(secrets, want) {
			t.Fatalf("CollectSecretValues missing %q: %v", want, secrets)
		}
	}
	if len(secrets) != 6 {
		t.Fatalf("expected deduplicated 6 secrets, got %d: %v", len(secrets), secrets)
	}
	cfg.Repos[0].PRPoll.TokenEnv = ""
	if got := cfg.ResolveGitHubReadToken(cfg.Repos[0]); got != "read-pat-123" {
		t.Fatalf("global read token fallback got %q", got)
	}
	// Never fall back to the write token when read token env is unset.
	t.Setenv("NW_TEST_READ_TOKEN", "")
	if got := cfg.ResolveGitHubReadToken(cfg.Repos[0]); got != "" {
		t.Fatalf("read token must NEVER fall back to write token, got %q", got)
	}
	if got := cfg.ResolveGitHubWriteToken(); got != "write-pat-456" {
		t.Fatalf("ResolveGitHubWriteToken got %q", got)
	}
	// Positive case: forum_topics_enabled=true resolves the same pr_poll+telegram config.
	cfg.Delivery.Telegram.Enabled = true
	cfg.Delivery.Telegram.ForumTopicsEnabled = true
	cfg.Repos[0].RemoteRepo = "acme/alpha"
	cfg.Repos[0].PRPoll.Enabled = true
	if err := cfg.NormalizeAndValidate(); err != nil {
		t.Fatalf("pr_poll + telegram + forum_topics_enabled=true must be valid: %v", err)
	}
	cfg.Delivery.Telegram.ForumTopicsEnabled = false
	if err := cfg.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "forum_topics_enabled=true") {
		t.Fatalf("pr_poll + telegram + !forum_topics_enabled must fail closed, got %v", err)
	}
}

func containsPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

func containsSecret(vals []string, want string) bool {
	for _, v := range vals {
		if v == want {
			return true
		}
	}
	return false
}
