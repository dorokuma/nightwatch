package config_test

import (
	"path/filepath"
	"strings"
	"testing"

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
