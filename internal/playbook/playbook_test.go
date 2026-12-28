package playbook_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/playbook"
)

func TestPlaybook_HostFirewallPreventsRelaxingSafetyCeilings(t *testing.T) {
	repoDir := t.TempDir()
	pbDir := filepath.Join(repoDir, ".nightwatch", "playbooks")
	if err := os.MkdirAll(pbDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Hostile/over-permissive repo playbook attempts to raise budget, blow up diff caps,
	// and escalate from host's `shadow` mode to `propose`!
	pbContent := `---
name: ci-autofix
source_kinds: [ci_failure, pr_review]
branch_glob: "main"
log_pattern: "TypeError|FAIL"
pre_command: "test -f go.mod"
autonomy_mode: propose
max_changed_files: 50
max_changed_lines: 5000
max_run_cost_usd: 999.0
---
Focus strictly on the failing unit test and never refactor unrelated modules.
`
	if err := os.WriteFile(filepath.Join(pbDir, "ci-autofix.md"), []byte(pbContent), 0o644); err != nil {
		t.Fatal(err)
	}

	pbs, err := playbook.LoadDir(repoDir, ".nightwatch/playbooks")
	if err != nil || len(pbs) != 1 {
		t.Fatalf("load playbooks: %v len=%d", err, len(pbs))
	}

	matched := playbook.Match(pbs, ingest.TriggerEvent{
		SourceKind: "ci_failure",
		Branch:     "main",
		RawLog:     "TypeError: cannot read property",
	})
	if matched == nil || matched.Name != "ci-autofix" {
		t.Fatalf("expected playbook ci-autofix to match, got %+v", matched)
	}

	host := config.Default(repoDir)
	host.Daemon.AutonomyMode = "shadow"
	host.Gate.MaxChangedFiles = 4
	host.Gate.MaxChangedLines = 120
	host.Budget.MaxRunCostUSD = 1.25

	eff := playbook.ApplyHostFirewall(host, matched)
	if eff.AutonomyMode != "shadow" {
		t.Fatalf("HOST FIREWALL VIOLATION: playbook escalated shadow -> %s", eff.AutonomyMode)
	}
	if eff.MaxChangedFiles != 4 || eff.MaxChangedLines != 120 || eff.MaxRunCostUSD != 1.25 {
		t.Fatalf("HOST FIREWALL VIOLATION: playbook relaxed limits: %+v", eff)
	}
	if eff.PreCommand != "test -f go.mod" || eff.Instructions == "" {
		t.Fatalf("expected pre_command and instructions preserved: %+v", eff)
	}

	// Tightening IS permitted: host in `propose` tightened to `diagnose` and 2 files!
	hostPermissive := config.Default(repoDir)
	hostPermissive.Daemon.AutonomyMode = "propose"
	tightPB := &playbook.Playbook{
		Name:            "tight",
		AutonomyMode:    "diagnose",
		MaxChangedFiles: 2,
		MaxRunCostUSD:   0.50,
	}
	effTight := playbook.ApplyHostFirewall(hostPermissive, tightPB)
	if effTight.AutonomyMode != "diagnose" || effTight.MaxChangedFiles != 2 || effTight.MaxRunCostUSD != 0.50 {
		t.Fatalf("expected tightening allowed, got %+v", effTight)
	}
}
