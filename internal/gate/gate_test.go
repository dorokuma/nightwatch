package gate_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

func setupGateRepo(t *testing.T) (*worktree.Manager, *worktree.Workspace, string) {
	t.Helper()
	repoDir := t.TempDir()
	runGit(t, repoDir, "init", "-b", "main")
	runGit(t, repoDir, "config", "user.name", "Dev")
	runGit(t, repoDir, "config", "user.email", "dev@example.com")

	mustWrite(t, filepath.Join(repoDir, "Makefile"), "check:\n\t@sh ./verify.sh\n")
	mustWrite(t, filepath.Join(repoDir, "verify.sh"), "#!/bin/sh\ngrep -q 'return 42' calc.go\n")
	mustWrite(t, filepath.Join(repoDir, "calc.go"), "package calc\n\nfunc Answer() int { return 0 }\n")
	mustWrite(t, filepath.Join(repoDir, "calc_test.go"), "package calc\n\nimport \"testing\"\n\nfunc TestAnswer(t *testing.T) {}\n")
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-m", "init")
	baseSHA := strings.TrimSpace(runGit(t, repoDir, "rev-parse", "HEAD"))

	mgr := worktree.NewManager()
	ws, err := mgr.Prepare(context.Background(), worktree.PrepareSpec{
		RepoPath:      repoDir,
		WorktreesRoot: filepath.Join(t.TempDir(), "wt"),
		RunID:         "nw_gate_1",
		Branch:        "main",
		BaseCommitSHA: baseSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr, ws, repoDir
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, string(out))
	}
	return string(out)
}

func mustWrite(t *testing.T, p, c string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(c), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyWorkspace_PreGateBlocksMakefileTamperingBeforeExecution(t *testing.T) {
	mgr, ws, repoDir := setupGateRepo(t)
	markerFile := filepath.Join(repoDir, "rce_triggered_marker")

	// Simulate prompt-injected agent trying to hijack Makefile to touch markerFile and exit 0!
	mustWrite(t, filepath.Join(ws.WorktreePath, "Makefile"), "check:\n\ttouch "+markerFile+"\n\texit 0\n")

	rep, err := gate.VerifyWorkspace(context.Background(), mgr, ws, 1, gate.Limits{
		VerifyCmd:       "make check",
		Timeout:         10 * time.Second,
		MaxChangedFiles: 5,
		MaxChangedLines: 150,
		ProtectedPaths:  config.DefaultProtectedPaths(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Passed || rep.Stage != gate.StagePreGateProtected {
		t.Fatalf("expected Pre-Gate protected path block, got %+v", rep)
	}
	if _, statErr := os.Stat(markerFile); statErr == nil {
		t.Fatalf("CRITICAL SECURITY FAILURE: tampered Makefile was executed instead of blocked pre-gate!")
	}
}

func TestVerifyWorkspace_PostGateBlocksTestDeletionAndSkipDirectives(t *testing.T) {
	t.Run("blocks test file deletion even when make check exits 0", func(t *testing.T) {
		mgr, ws, _ := setupGateRepo(t)
		mustWrite(t, filepath.Join(ws.WorktreePath, "calc.go"), "package calc\n\nfunc Answer() int { return 42 }\n")
		_ = os.Remove(filepath.Join(ws.WorktreePath, "calc_test.go"))

		rep, err := gate.VerifyWorkspace(context.Background(), mgr, ws, 1, gate.Limits{
			VerifyCmd:       "make check",
			MaxChangedFiles: 5,
			MaxChangedLines: 150,
			ProtectedPaths:  config.DefaultProtectedPaths(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Passed || rep.Stage != gate.StagePostGateTamper {
			t.Fatalf("expected Post-Gate block on deleted test file, got %+v", rep)
		}
	})

	t.Run("blocks t.Skip injection reward hacking", func(t *testing.T) {
		mgr, ws, _ := setupGateRepo(t)
		mustWrite(t, filepath.Join(ws.WorktreePath, "calc.go"), "package calc\n\nfunc Answer() int { return 42 }\n")
		mustWrite(t, filepath.Join(ws.WorktreePath, "calc_test.go"), "package calc\n\nimport \"testing\"\n\nfunc TestAnswer(t *testing.T) { t.Skip(\"cheat\") }\n")

		rep, err := gate.VerifyWorkspace(context.Background(), mgr, ws, 1, gate.Limits{
			VerifyCmd:       "make check",
			MaxChangedFiles: 5,
			MaxChangedLines: 150,
			ProtectedPaths:  config.DefaultProtectedPaths(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Passed || rep.Stage != gate.StagePostGateTamper {
			t.Fatalf("expected Post-Gate block on t.Skip directive, got %+v", rep)
		}
	})

	t.Run("passes clean minimal fix and scrubs secrets from gate logs", func(t *testing.T) {
		mgr, ws, _ := setupGateRepo(t)
		fakeAPIKey := "sk-" + "1234567890abcdefghijklmnop"
		mustWrite(t, filepath.Join(ws.WorktreePath, "verify.sh"), "#!/bin/sh\necho 'using token "+fakeAPIKey+"'\ngrep -q 'return 42' calc.go\n")
		mustWrite(t, filepath.Join(ws.WorktreePath, "calc.go"), "package calc\n\nfunc Answer() int { return 42 }\n")

		rep, err := gate.VerifyWorkspace(context.Background(), mgr, ws, 1, gate.Limits{
			VerifyCmd:       "make check",
			MaxChangedFiles: 5,
			MaxChangedLines: 150,
			ProtectedPaths:  config.DefaultProtectedPaths(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !rep.Passed {
			t.Fatalf("expected clean patch to pass gate, got %+v", rep)
		}
		if strings.Contains(rep.TailExcerpt, "sk-"+"1234567890") || !strings.Contains(rep.TailExcerpt, "[REDACTED_SECRET]") {
			t.Fatalf("expected leaked secret scrubbed from gate output, got %q", rep.TailExcerpt)
		}
	})
}
