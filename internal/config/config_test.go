package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
)

func TestParse_RejectsStateDirInsideMonitoredRepo(t *testing.T) {
	repoDir := t.TempDir()
	nestedState := filepath.Join(repoDir, ".nightwatch", "state")

	raw := `
[repo]
path = "` + repoDir + `"

[daemon]
state_dir = "` + nestedState + `"
`
	_, err := config.Parse(raw, repoDir)
	if err == nil {
		t.Fatalf("expected error when daemon.state_dir sits inside repo.path, got nil")
	}
	if !strings.Contains(err.Error(), "outside repo.path") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestParse_RejectsUnknownKeysAndValidatesBudgets(t *testing.T) {
	repoDir := t.TempDir()
	stateDir := t.TempDir()

	_, err := config.Parse(`
[repo]
path = "`+repoDir+`"
unknown_field = true
[daemon]
state_dir = "`+stateDir+`"
`, repoDir)
	if err == nil || !strings.Contains(err.Error(), "unknown config keys") {
		t.Fatalf("expected unknown config keys error, got: %v", err)
	}

	_, err = config.Parse(`
[repo]
path = "`+repoDir+`"
[daemon]
state_dir = "`+stateDir+`"
[budget]
max_run_cost_usd = 20.0
max_daily_cost_usd = 10.0
`, repoDir)
	if err == nil || !strings.Contains(err.Error(), "cannot exceed") {
		t.Fatalf("expected run vs daily budget validation error, got: %v", err)
	}
}

func TestParse_AppliesSafeDefaultsAndExternalPaths(t *testing.T) {
	repoDir := t.TempDir()
	stateDir := t.TempDir()

	cfg, err := config.Parse(`
[repo]
name = "Payments API"
path = "."
[daemon]
state_dir = "`+stateDir+`"
`, repoDir)
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if cfg.Debounce.MaxAutonomousHops != 1 {
		t.Fatalf("expected default MaxAutonomousHops=1, got %d", cfg.Debounce.MaxAutonomousHops)
	}
	if cfg.Gate.VerifyCmd != "make check" {
		t.Fatalf("expected default VerifyCmd='make check', got %q", cfg.Gate.VerifyCmd)
	}
	if !strings.HasPrefix(cfg.WorktreesRoot(), stateDir) {
		t.Fatalf("expected WorktreesRoot under external stateDir %s, got %s", stateDir, cfg.WorktreesRoot())
	}
	if config.USDToMicros(1.50) != 1_500_000 {
		t.Fatalf("expected 1.50 USD -> 1500000 micros, got %d", config.USDToMicros(1.50))
	}
}

func TestParse_MultiRepoBackfillRoutingAndOverrides(t *testing.T) {
	repoA := filepath.Join(t.TempDir(), "alpha")
	repoB := filepath.Join(t.TempDir(), "beta")
	repoC := filepath.Join(t.TempDir(), "gamma")
	stateDir := t.TempDir()

	cfg, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoA+`"
default_branch = "main"
remote_repo = "acme/alpha"

  [repos.gate]
  verify_cmd = "make check-alpha"

[[repos]]
name = "beta"
path = "`+repoB+`"
default_branch = "trunk"
remote_repo = "acme/beta"
enabled = true

[[repos]]
name = "gamma"
path = "`+repoC+`"
enabled = false

[daemon]
state_dir = "`+stateDir+`"
`, repoA)
	if err != nil {
		t.Fatalf("unexpected multi-repo parse error: %v", err)
	}
	eff := cfg.EffectiveRepos()
	if len(eff) != 2 {
		t.Fatalf("expected 2 enabled repos (gamma disabled), got %d", len(eff))
	}
	if cfg.Repo.Name != "alpha" || cfg.Repo.Path != repoA {
		t.Fatalf("expected c.Repo backfilled from first enabled repo, got %+v", cfg.Repo)
	}
	if cfg.RepoID() != eff[0].RepoID() {
		t.Fatalf("expected legacy RepoID() to match first enabled repo")
	}
	alpha, ok := cfg.RepoByID(eff[0].RepoID())
	if !ok || alpha.Name != "alpha" {
		t.Fatalf("RepoByID failed: ok=%v repo=%+v", ok, alpha)
	}
	if _, ok := cfg.RepoBySlug("acme/beta"); !ok {
		t.Fatalf("expected RepoBySlug(acme/beta) to resolve")
	}
	if _, ok := cfg.RepoByName("BETA"); !ok {
		t.Fatalf("expected RepoByName to be case-insensitive")
	}
	if _, ok := cfg.RepoByName("gamma"); ok {
		t.Fatalf("disabled repo gamma must not resolve as effective repo")
	}
	if cfg.WorktreesRootFor(eff[1].RepoID()) == cfg.WorktreesRootFor(eff[0].RepoID()) {
		t.Fatalf("expected per-repo worktrees roots to be isolated")
	}
	if !strings.HasPrefix(cfg.PRWorktreesRootFor(eff[0].RepoID()), stateDir) {
		t.Fatalf("expected PRWorktreesRootFor under state dir, got %s", cfg.PRWorktreesRootFor(eff[0].RepoID()))
	}
	alphaRuntime, err := cfg.RuntimeConfigForRepo(alpha.RepoID())
	if err != nil {
		t.Fatalf("RuntimeConfigForRepo: %v", err)
	}
	if alphaRuntime.Gate.VerifyCmd != "make check-alpha" {
		t.Fatalf("expected per-repo gate override applied, got %q", alphaRuntime.Gate.VerifyCmd)
	}
	if alphaRuntime.Repo.Path != repoA {
		t.Fatalf("expected runtime config repo path %s, got %s", repoA, alphaRuntime.Repo.Path)
	}
}

func TestParse_MultiRepoFailClosedValidation(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	stateDir := t.TempDir()
	base := func(reposBody string) string {
		return reposBody + "\n[daemon]\nstate_dir = \"" + stateDir + "\"\n"
	}

	// Both [repo] and [[repos]] defined -> reject ambiguity
	if _, err := config.Parse(`
[repo]
name = "a"
path = "`+repoA+`"

[[repos]]
name = "b"
path = "`+repoB+`"
`+base(""), repoA); err == nil || !strings.Contains(err.Error(), "must not define both") {
		t.Fatalf("expected both [repo] and [[repos]] rejection, got %v", err)
	}

	// Duplicate RepoID (same name + same path)
	if _, err := config.Parse(base(`
[[repos]]
name = "dup"
path = "`+repoA+`"

[[repos]]
name = "dup"
path = "`+repoA+`"
`), repoA); err == nil || !strings.Contains(err.Error(), "duplicate RepoID") {
		t.Fatalf("expected duplicate RepoID rejection, got %v", err)
	}

	// Duplicate normalized name (case/whitespace variation, distinct paths) -> fail-closed.
	if _, err := config.Parse(base(`
[[repos]]
name = "Alpha"
path = "`+repoA+`"

[[repos]]
name = " alpha "
path = "`+repoB+`"
`), repoA); err == nil || !strings.Contains(err.Error(), "duplicate repo name") {
		t.Fatalf("expected case-insensitive duplicate repo name rejection, got %v", err)
	}

	// state_dir inside one repo path -> reject
	if _, err := config.Parse(`
[[repos]]
name = "a"
path = "`+repoA+`"

[[repos]]
name = "b"
path = "`+repoB+`"

[daemon]
state_dir = "`+filepath.Join(repoB, "nested-state")+`"
`, repoA); err == nil || !strings.Contains(err.Error(), "outside repo.path") {
		t.Fatalf("expected state_dir inside second repo rejection, got %v", err)
	}

	// state_dir inside /root/workspace/.wt -> reject
	if _, wtErr := config.Parse(`
[[repos]]
name = "a"
path = "`+repoA+`"

[daemon]
state_dir = "/root/workspace/.wt/nightwatch-state"
`, repoA); wtErr == nil || !strings.Contains(wtErr.Error(), "/root/workspace/.wt") {
		t.Fatalf("expected state_dir inside /root/workspace/.wt rejection, got %v", wtErr)
	}

	// Relative repo path resolved against baseDir
	relBase := t.TempDir()
	_ = repoA
	relCfg, err := config.Parse(`
[[repos]]
name = "rel"
path = "./subrepo"

[daemon]
state_dir = "`+t.TempDir()+`"
`, relBase)
	if err != nil {
		t.Fatalf("expected relative repo path parse ok, got %v", err)
	}
	if relCfg.EffectiveRepos()[0].Path != filepath.Join(relBase, "subrepo") {
		t.Fatalf("expected relative repo path resolved against baseDir, got %s", relCfg.EffectiveRepos()[0].Path)
	}
}

func TestParse_DeployFailClosedAndTokenSeparation(t *testing.T) {
	repoA := t.TempDir()
	stateDir := t.TempDir()

	// deploy.enabled without any health probe -> fail closed
	_, err := config.Parse(`
[[repos]]
name = "svc"
path = "`+repoA+`"

[repos.deploy]
enabled = true

[daemon]
state_dir = "`+stateDir+`"
`, repoA)
	if err == nil || !strings.Contains(err.Error(), "healthcheck") {
		t.Fatalf("expected fail-closed deploy healthcheck rejection, got %v", err)
	}

	// systemd_unit with soak_sec < 10 -> reject
	_, err = config.Parse(`
[[repos]]
name = "svc"
path = "`+repoA+`"

[repos.deploy]
enabled = true
systemd_unit = "svc.service"

[repos.healthcheck]
http_url = "http://127.0.0.1:9000/health"
soak_sec = 5

[daemon]
state_dir = "`+stateDir+`"
`, repoA)
	if err == nil || !strings.Contains(err.Error(), "soak_sec") {
		t.Fatalf("expected systemd soak_sec>=10 rejection, got %v", err)
	}

	// deploy.enabled=true with release.enabled=false -> fail closed (prevents silent no-op deploy)
	_, err = config.Parse(`
[[repos]]
name = "svc"
path = "`+repoA+`"

[repos.deploy]
enabled = true

[repos.healthcheck]
http_url = "http://127.0.0.1:9000/health"

[daemon]
state_dir = "`+stateDir+`"
`, repoA)
	if err == nil || !strings.Contains(err.Error(), "release.enabled=true") {
		t.Fatalf("expected deploy.enabled without release.enabled fail-closed rejection, got %v", err)
	}

	// Valid deploy config with probe + soak >= 10 accepted (distinct read/write PATs)
	t.Setenv("NW_TEST_READ_TOKEN", "distinct-read-token")
	t.Setenv("NW_TEST_WRITE_TOKEN", "distinct-write-token")
	cfg, err := config.Parse(`
[[repos]]
name = "svc"
path = "`+repoA+`"

[repos.release]
enabled = true
adapter_mode = "script_assets"

[repos.deploy]
enabled = true
systemd_unit = "svc.service"

[repos.healthcheck]
probe_cmd = "curl -fsS http://127.0.0.1:9000/health"
soak_sec = 15

[credentials]
enforce_token_separation = true
github_read_token_env = "NW_TEST_READ_TOKEN"
github_write_token_env = "NW_TEST_WRITE_TOKEN"

[daemon]
state_dir = "`+stateDir+`"
`, repoA)
	if err != nil {
		t.Fatalf("expected valid deploy/release config accepted, got %v", err)
	}

	// Token separation: same value in both envs -> reject
	t.Setenv("NW_TEST_READ_TOKEN", "same-token-value")
	t.Setenv("NW_TEST_WRITE_TOKEN", "same-token-value")
	if err := cfg.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "enforce_token_separation") {
		t.Fatalf("expected token separation rejection, got %v", err)
	}

	// Fail-Closed: one side missing or whitespace-only -> reject (never fail open)
	t.Setenv("NW_TEST_WRITE_TOKEN", "")
	if err := cfg.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "non-empty token") {
		t.Fatalf("expected missing write token rejection, got %v", err)
	}
	t.Setenv("NW_TEST_WRITE_TOKEN", "   \t ")
	if err := cfg.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "non-empty token") {
		t.Fatalf("expected whitespace-only write token rejection, got %v", err)
	}
	t.Setenv("NW_TEST_WRITE_TOKEN", "different-write-token")
	t.Setenv("NW_TEST_READ_TOKEN", "")
	if err := cfg.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "non-empty token") {
		t.Fatalf("expected missing read token rejection, got %v", err)
	}
	t.Setenv("NW_TEST_READ_TOKEN", " \n")
	if err := cfg.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "non-empty token") {
		t.Fatalf("expected whitespace-only read token rejection, got %v", err)
	}

	// Distinct token values -> accepted
	t.Setenv("NW_TEST_READ_TOKEN", "distinct-read-token")
	if err := cfg.NormalizeAndValidate(); err != nil {
		t.Fatalf("expected distinct tokens accepted, got %v", err)
	}
}

func TestParse_NetworkProxyDefaultsAndValidation(t *testing.T) {
	repoDir := t.TempDir()
	stateDir := t.TempDir()
	cfg, err := config.Parse(`
[repo]
path = "`+repoDir+`"

[daemon]
state_dir = "`+stateDir+`"
`, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Network.ProxyFallbackChain) != 4 || cfg.Network.ProxyFallbackChain[3] != "direct" {
		t.Fatalf("unexpected default proxy fallback chain: %v", cfg.Network.ProxyFallbackChain)
	}
	if cfg.Network.DialTimeoutSec != 2 || cfg.Network.ProbeCacheSec != 60 {
		t.Fatalf("unexpected network defaults: %+v", cfg.Network)
	}

	_, err = config.Parse(`
[repo]
path = "`+repoDir+`"

[daemon]
state_dir = "`+stateDir+`"

[network]
proxy_fallback_chain = ["socks5://127.0.0.1:1080"]
`, repoDir)
	if err == nil || !strings.Contains(err.Error(), "proxy_fallback_chain") {
		t.Fatalf("expected malformed proxy chain rejection, got %v", err)
	}
}

// TestConfig_SymlinkStateDirEscapeDisabledRepoAndMonotonicOverrides covers state_dir symlink
// escapes (including disabled repos) and per-repo overridden protective path unions / *bool flips.
func TestConfig_SymlinkStateDirEscapeDisabledRepoAndMonotonicOverrides(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	stateDir := t.TempDir()

	// 1. state_dir symlink pointing INSIDE an enabled repo must be rejected.
	symlinkToRepo := filepath.Join(t.TempDir(), "state-link")
	if err := os.Symlink(filepath.Join(repoA, "nested-state"), symlinkToRepo); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoA+`"

[daemon]
state_dir = "`+symlinkToRepo+`"
`, repoA); err == nil || !strings.Contains(err.Error(), "outside repo.path") {
		t.Fatalf("expected state_dir symlink into repo rejected, got %v", err)
	}

	// 2. state_dir symlink pointing inside /root/workspace/.wt must be rejected.
	symlinkToWT := filepath.Join(t.TempDir(), "wt-link")
	if err := os.Symlink("/root/workspace/.wt/state-cache", symlinkToWT); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoA+`"

[daemon]
state_dir = "`+symlinkToWT+`"
`, repoA); err == nil || !strings.Contains(err.Error(), "/root/workspace/.wt") {
		t.Fatalf("expected state_dir symlink into .wt rejected, got %v", err)
	}

	// 3. Disabled repo path is also checked for state_dir containment.
	if _, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoA+`"

[[repos]]
name = "disabled-beta"
path = "`+repoB+`"
enabled = false

[daemon]
state_dir = "`+filepath.Join(repoB, "nested-state")+`"
`, repoA); err == nil || !strings.Contains(err.Error(), "outside repo.path") {
		t.Fatalf("expected state_dir inside disabled repo rejected, got %v", err)
	}

	// 4. Per-repo overrides cannot drop global protected/deny paths and *bool flags flip both ways.
	falseVal := false
	trueVal := true
	cfg := config.Default(repoA)
	cfg.Repos = []config.RepoTargetConfig{
		{
			RepoConfig: config.RepoConfig{Name: "alpha", Path: repoA},
			Gate: &config.GateOverrideConfig{
				ProtectedPaths: []string{"custom/**"},
				BaselineCheck:  &falseVal,
			},
			Autopilot: &config.AutopilotOverrideConfig{
				DenyPaths:       []string{"**/custom-secret/**"},
				ReviewerEnabled: &trueVal,
			},
			Watchers: &config.WatchersOverrideConfig{
				LogTail: config.LogTailWatcherOverrideConfig{Enabled: &falseVal},
			},
		},
	}
	cfg.Daemon.StateDir = stateDir
	if err := cfg.NormalizeAndValidate(); err != nil {
		t.Fatalf("merged config validation failed: %v", err)
	}
	// Programmatic single Repos without the [[repos]] TOML marker is indistinguishable from
	// v0.1 single-repo mode, which is intentionally preserved.
	rc, err := cfg.RuntimeConfigForRepo(cfg.Repos[0].RepoID())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Makefile", "AGENTS.md", ".env*", "custom/**"} {
		if !containsStr(rc.Gate.ProtectedPaths, want) {
			t.Fatalf("merged protected paths lost %q: %v", want, rc.Gate.ProtectedPaths)
		}
	}
	for _, want := range []string{"**/migrations/**", "go.mod", "**/custom-secret/**"} {
		if !containsStr(rc.Autopilot.DenyPaths, want) {
			t.Fatalf("merged deny paths lost %q: %v", want, rc.Autopilot.DenyPaths)
		}
	}
	if rc.Gate.BaselineCheck || !rc.Autopilot.ReviewerEnabled || rc.Watchers.LogTail.Enabled {
		t.Fatalf("*bool override did not flip both directions: gate=%v reviewer=%v logtail=%v",
			rc.Gate.BaselineCheck, rc.Autopilot.ReviewerEnabled, rc.Watchers.LogTail.Enabled)
	}

	// 5. Invalid merged numeric override is rejected by NormalizeAndValidate.
	cfg.Repos[0].Autopilot.VerifyRepeats = 99
	if err := cfg.NormalizeAndValidate(); err == nil || !strings.Contains(err.Error(), "verify_repeats") {
		t.Fatalf("expected merged verify_repeats bound rejection, got %v", err)
	}

	// 6. TOML [[repos]] with only one enabled repo must still report IsMultiRepo().
	singleRaw := `
[[repos]]
name = "alpha"
path = "` + repoA + `"

[daemon]
state_dir = "` + stateDir + `"
`
	singleCfg, err := config.Parse(singleRaw, repoA)
	if err != nil {
		t.Fatal(err)
	}
	if !singleCfg.IsMultiRepo() || len(singleCfg.EffectiveRepos()) != 1 {
		t.Fatal("expected IsMultiRepo()=true for [[repos]] with one enabled repo")
	}
}

func containsStr(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func TestPRAuditRoleTimeoutVisualPreviewPreviewCmdAndVisualsDir(t *testing.T) {
	repoDir := t.TempDir()
	stateDir := t.TempDir()

	// 1. Defaults: 15-minute role timeout, visual preview enabled, empty preview_cmd.
	cfg, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoDir+`"

[daemon]
state_dir = "`+stateDir+`"
`, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	auditCfg := cfg.EffectiveRepos()[0].Audit
	if got := auditCfg.EffectiveRoleTimeout(); got != 15*time.Minute {
		t.Fatalf("default EffectiveRoleTimeout = %v, want 15m", got)
	}
	if !auditCfg.VisualPreviewEnabled() {
		t.Fatal("default VisualPreviewEnabled must be true when unset")
	}
	if auditCfg.PreviewCmd != "" {
		t.Fatalf("default PreviewCmd = %q, want empty", auditCfg.PreviewCmd)
	}

	// 2. TOML values are decoded (role_timeout_sec, visual_preview=false, preview_cmd).
	cfg2, err := config.Parse(`
[[repos]]
name = "alpha"
path = "`+repoDir+`"

  [repos.audit]
  role_timeout_sec = 120
  visual_preview = false
  preview_cmd = "/usr/local/bin/preview --out $NIGHTWATCH_PREVIEW_DIR"

[daemon]
state_dir = "`+stateDir+`"
`, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	a2 := cfg2.EffectiveRepos()[0].Audit
	if got := a2.EffectiveRoleTimeout(); got != 120*time.Second {
		t.Fatalf("configured EffectiveRoleTimeout = %v, want 120s", got)
	}
	if a2.VisualPreviewEnabled() {
		t.Fatal("explicit visual_preview=false must disable visuals")
	}
	if !strings.Contains(a2.PreviewCmd, "$NIGHTWATCH_PREVIEW_DIR") {
		t.Fatalf("PreviewCmd not decoded: %q", a2.PreviewCmd)
	}

	// 3. Clamping: unset/<=0 -> 900s, <60 -> 60s, >3600 -> 3600s, boundaries preserved.
	for _, tc := range []struct {
		in   int
		want time.Duration
	}{
		{0, 900 * time.Second},
		{-30, 900 * time.Second},
		{1, 60 * time.Second},
		{59, 60 * time.Second},
		{60, 60 * time.Second},
		{900, 900 * time.Second},
		{3600, 3600 * time.Second},
		{3601, 3600 * time.Second},
		{99999, 3600 * time.Second},
	} {
		if got := (config.PRAuditConfig{RoleTimeoutSec: tc.in}).EffectiveRoleTimeout(); got != tc.want {
			t.Fatalf("RoleTimeoutSec=%d -> %v, want %v", tc.in, got, tc.want)
		}
	}

	// 4. VisualPreview nil/true/false.
	tr, fl := true, false
	if !(config.PRAuditConfig{VisualPreview: nil}).VisualPreviewEnabled() {
		t.Fatal("nil VisualPreview must default true")
	}
	if !(config.PRAuditConfig{VisualPreview: &tr}).VisualPreviewEnabled() {
		t.Fatal("VisualPreview=true must enable")
	}
	if (config.PRAuditConfig{VisualPreview: &fl}).VisualPreviewEnabled() {
		t.Fatal("VisualPreview=false must disable")
	}

	// 5. PRVisualsDirFor sanitization and traversal rejection.
	wantDir := filepath.Join(stateDir, "visuals", "prw-abc_123")
	if got := cfg.PRVisualsDirFor("prw-abc_123"); got != wantDir {
		t.Fatalf("PRVisualsDirFor valid = %q, want %q", got, wantDir)
	}
	if got := cfg.PRVisualsDirFor("prw!@#abc"); got != filepath.Join(stateDir, "visuals", "prwabc") {
		t.Fatalf("PRVisualsDirFor should keep only [a-zA-Z0-9_-], got %q", got)
	}
	for _, bad := range []string{"", "   ", "..", "../etc", "a/b", "a\\b", "a..b", "中文", "a\x00b"} {
		if got := cfg.PRVisualsDirFor(bad); got != "" {
			t.Fatalf("PRVisualsDirFor(%q) = %q, want empty rejection", bad, got)
		}
		if got := cfg.PRVisualsGenDirFor(bad, 3); got != "" {
			t.Fatalf("PRVisualsGenDirFor(%q, 3) = %q, want empty rejection", bad, got)
		}
	}
	if got := cfg.PRVisualsGenDirFor("prw-abc_123", 7); got != filepath.Join(wantDir, "f7") {
		t.Fatalf("PRVisualsGenDirFor token=7 = %q, want %q", got, filepath.Join(wantDir, "f7"))
	}
	for _, zeroOrNeg := range []int64{0, -1, -99} {
		if got := cfg.PRVisualsGenDirFor("prw-abc_123", zeroOrNeg); got != filepath.Join(wantDir, "f0") {
			t.Fatalf("PRVisualsGenDirFor token=%d = %q, want f0", zeroOrNeg, got)
		}
	}
}
