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
