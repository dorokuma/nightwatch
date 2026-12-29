package worktree_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dorokuma/nightwatch/internal/worktree"
)

func envValue(env []string, key string) (string, bool) {
	for _, kv := range env {
		if idx := strings.IndexByte(kv, '='); idx > 0 && kv[:idx] == key {
			return kv[idx+1:], true
		}
	}
	return "", false
}

func TestIsolatedGitEnv_ScrubsHostConfigAndAskpassCleanup(t *testing.T) {
	base := []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_GLOBAL=/root/.gitconfig",
		"GIT_CONFIG_SYSTEM=/etc/gitconfig",
		"GIT_CONFIG_COUNT=99",
		"GIT_TERMINAL_PROMPT=1",
		"GH_CONFIG_DIR=/root/.config/gh",
		"GH_TOKEN=host-gh-token",
		"GIT_ASKPASS=/host/askpass",
	}
	env, cleanup, err := worktree.IsolatedGitEnv(base, "ghp_test_read_only_token", true)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	for key, want := range map[string]string{
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_SYSTEM":   "/dev/null",
		"GIT_CONFIG_COUNT":    "0",
		"GIT_TERMINAL_PROMPT": "0",
		"GH_TOKEN":            "ghp_test_read_only_token",
	} {
		got, ok := envValue(env, key)
		if !ok || got != want {
			t.Fatalf("%s=%q (ok=%v), want %q", key, got, ok, want)
		}
	}
	ghDir, ok := envValue(env, "GH_CONFIG_DIR")
	if !ok || ghDir == "/root/.config/gh" {
		t.Fatalf("GH_CONFIG_DIR not isolated: %q", ghDir)
	}
	info, err := os.Stat(ghDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("GH_CONFIG_DIR must be 0700 dir: %+v err=%v", info, err)
	}
	entries, err := os.ReadDir(ghDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "git-askpass.sh" {
		t.Fatalf("expected single askpass script in isolated dir, got %v err=%v", entries, err)
	}
	askpass, ok := envValue(env, "GIT_ASKPASS")
	if !ok || askpass != filepath.Join(ghDir, "git-askpass.sh") {
		t.Fatalf("GIT_ASKPASS=%q", askpass)
	}
	st, err := os.Stat(askpass)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("GIT_ASKPASS must be 0700: %+v err=%v", st, err)
	}

	// Execute the askpass script to verify username & password output.
	userOut, err := exec.Command(askpass, "Username").CombinedOutput()
	if err != nil || strings.TrimSpace(string(userOut)) != "x-access-token" {
		t.Fatalf("askpass Username got %q err=%v", userOut, err)
	}
	passOut, err := exec.Command(askpass, "Password").CombinedOutput()
	if err != nil || strings.TrimSpace(string(passOut)) != "ghp_test_read_only_token" {
		t.Fatalf("askpass Password got %q err=%v", passOut, err)
	}

	cleanup()
	if _, err := os.Stat(ghDir); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove isolated dir %s (err=%v)", ghDir, err)
	}

	// includeGHToken=false but token present (plain git fetch/push): GIT_ASKPASS MUST be set,
	// while GH_TOKEN stays cleared so the gh CLI cannot pick up the token.
	env2, cleanup2, err := worktree.IsolatedGitEnv(base, "ghp_git_only_token", false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if v, ok := envValue(env2, "GH_TOKEN"); ok {
		t.Fatalf("GH_TOKEN must not exist when includeGHToken=false, got %q", v)
	}
	askpass2, ok := envValue(env2, "GIT_ASKPASS")
	if !ok || askpass2 == "" || askpass2 == "/host/askpass" {
		t.Fatalf("GIT_ASKPASS must be set for includeGHToken=false + token, got %q", askpass2)
	}
	passOut2, err := exec.Command(askpass2, "Password").CombinedOutput()
	if err != nil || strings.TrimSpace(string(passOut2)) != "ghp_git_only_token" {
		t.Fatalf("askpass2 Password got %q err=%v", passOut2, err)
	}
	env3, cleanup3, err := worktree.IsolatedGitEnv(base, "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup3()
	if v, _ := envValue(env3, "GH_TOKEN"); v != "" {
		t.Fatalf("GH_TOKEN must be empty for empty token, got %q", v)
	}
	if v, _ := envValue(env3, "GIT_ASKPASS"); v != "" {
		t.Fatalf("GIT_ASKPASS must be empty for empty token, got %q", v)
	}
}

func TestIsolatedGitEnv_CaseInsensitiveCredentialAndRedirectScrub(t *testing.T) {
	base := []string{
		"PATH=" + os.Getenv("PATH"),
		"GH_HOST=github.corp.internal",
		"GH_ENTERPRISE_TOKEN=ghe-secret",
		"GIT_SSH_COMMAND=ssh -i /host/id_rsa",
		"SSH_AUTH_SOCK=/tmp/host-agent.sock",
		"GIT_DIR=/host/repo/.git",
		"GIT_WORK_TREE=/host/repo",
		"GIT_INDEX_FILE=/host/repo/.git/index",
		"GIT_OBJECT_DIRECTORY=/host/objects",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=/host/alternates",
		"GIT_COMMON_DIR=/host/common",
		"GIT_SSH=/host/ssh-wrapper",
		"GIT_CREDENTIAL_HELPER=manager-core",
		"GIT_CONFIG_PARAMETERS='credential.helper=store'",
		"GIT_CONFIG_GLOBAL=/host/.gitconfig",
		"GitHub_Token=ghp_case_variant_secret",
		"gItHuB_ToKeN=ghp_case_variant_secret2",
		"GITHUB_API_URL=https://evil.example",
		"gh_config_dir=/host/gh",
		"ssh_private_key=/host/key",
		"CUSTOM_SAFE_VAR=keep-me",
	}
	env, cleanup, err := worktree.IsolatedGitEnv(base, "ghp_isolated_read_token", false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	for _, key := range []string{
		"GH_HOST", "GH_ENTERPRISE_TOKEN", "GIT_SSH_COMMAND", "SSH_AUTH_SOCK",
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_COMMON_DIR", "GIT_SSH",
		"GIT_CREDENTIAL_HELPER", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_GLOBAL",
		"GitHub_Token", "gItHuB_ToKeN", "GITHUB_API_URL", "gh_config_dir", "ssh_private_key",
		"GH_TOKEN",
	} {
		for _, kv := range env {
			idx := strings.IndexByte(kv, '=')
			if idx > 0 && strings.EqualFold(kv[:idx], key) {
				if key == "GIT_CONFIG_GLOBAL" && kv[idx+1:] == "/dev/null" {
					continue
				}
				if key == "gh_config_dir" && kv[idx+1:] != "/host/gh" {
					continue
				}
				t.Fatalf("host credential/redirect var %s leaked: %q", key, kv)
			}
		}
	}
	if v, ok := envValue(env, "CUSTOM_SAFE_VAR"); !ok || v != "keep-me" {
		t.Fatalf("unrelated env var must be preserved, got %q ok=%v", v, ok)
	}
	if v, ok := envValue(env, "GIT_CONFIG_GLOBAL"); !ok || v != "/dev/null" {
		t.Fatalf("GIT_CONFIG_GLOBAL forced value missing: %q", v)
	}
	if v, ok := envValue(env, "GIT_TERMINAL_PROMPT"); !ok || v != "0" {
		t.Fatalf("GIT_TERMINAL_PROMPT forced value missing: %q", v)
	}
	if v, ok := envValue(env, "GIT_ASKPASS"); !ok || v == "/host/askpass" {
		t.Fatalf("GIT_ASKPASS must be isolated script, got %q", v)
	}
	if v, ok := envValue(env, "GH_TOKEN"); ok {
		t.Fatalf("GH_TOKEN must not be present when includeGHToken=false, got %q", v)
	}
	for _, secret := range []string{"ghp_case_variant_secret", "ghp_case_variant_secret2", "ghe-secret"} {
		for _, kv := range env {
			if strings.Contains(kv, secret) && !strings.Contains(kv, "GIT_ASKPASS=") {
				t.Fatalf("host secret %q leaked in env: %q", secret, kv)
			}
		}
	}
	if runtime.GOOS == "windows" {
		if _, _, err := worktree.IsolatedGitEnv(base, "ghp_token", true); err == nil ||
			!strings.Contains(err.Error(), "isolated GIT_ASKPASS script is unsupported on windows") {
			t.Fatalf("windows with token must fail explicitly, got %v", err)
		}
	}
}
