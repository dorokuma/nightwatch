package doctor_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/doctor"
)

func TestDoctorRun_DetectsStackAndVerifiesHostInvariants(t *testing.T) {
	repoDir := t.TempDir()
	stateDir := t.TempDir()

	cmd := exec.Command("git", "init", "-b", "main")
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, string(out))
	}
	_ = os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/demo\n\ngo 1.26\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("check:\n\t@true\n"), 0o644)

	cfg := config.Default(repoDir)
	cfg.Daemon.StateDir = stateDir
	cfg.Agent.Engine = "exec"
	cfg.Agent.Command = "true"
	if err := cfg.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}

	rep := doctor.Run(context.Background(), cfg)
	if !rep.OverallOK {
		t.Fatalf("expected doctor OverallOK=true, got:\n%s", doctor.RenderText(rep))
	}
	if rep.Probe.Stack != "go" {
		t.Fatalf("expected detected stack=go, got %s", rep.Probe.Stack)
	}
	txt := doctor.RenderText(rep)
	if !strings.Contains(txt, "git_version") || !strings.Contains(txt, "Overall: READY") {
		t.Fatalf("unexpected doctor output:\n%s", txt)
	}
}

func TestDoctorRun_MultiRepoChecksEveryEnabledRepo(t *testing.T) {
	stateDir := t.TempDir()
	var repos []string
	for _, name := range []string{"alpha", "beta"} {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "init", "-b", "main")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, string(out))
		}
		_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/"+name+"\n\ngo 1.26\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "Makefile"), []byte("check:\n\t@true\n"), 0o644)
		repos = append(repos, dir)
	}
	raw := `
[[repos]]
name = "alpha"
path = "` + repos[0] + `"

[[repos]]
name = "beta"
path = "` + repos[1] + `"

[daemon]
state_dir = "` + stateDir + `"

[gate]
verify_cmd = "make check"

[agent]
engine = "exec"
command = "true"
`
	cfg, err := config.Parse(raw, stateDir)
	if err != nil {
		t.Fatalf("parse multi-repo doctor config: %v", err)
	}
	rep := doctor.Run(context.Background(), cfg)
	if !rep.OverallOK {
		t.Fatalf("expected doctor OverallOK=true for multi-repo config, got:\n%s", doctor.RenderText(rep))
	}
	txt := doctor.RenderText(rep)
	for _, name := range []string{"alpha", "beta"} {
		if !strings.Contains(txt, "repo_git:"+name) {
			t.Fatalf("expected per-repo check for %s in doctor output:\n%s", name, txt)
		}
		if !strings.Contains(txt, "verification_gate:"+name) {
			t.Fatalf("expected per-repo verification_gate check for %s:\n%s", name, txt)
		}
	}
}
