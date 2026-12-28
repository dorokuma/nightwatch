package worktree_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/worktree"
)

func initTestGitRepo(t *testing.T) (repoDir string, baseSHA string) {
	t.Helper()
	repoDir = t.TempDir()
	runCmd(t, repoDir, "git", "init", "-b", "main")
	runCmd(t, repoDir, "git", "config", "user.name", "Alice Dev")
	runCmd(t, repoDir, "git", "config", "user.email", "alice@example.com")

	writeFile(t, filepath.Join(repoDir, "Makefile"), "check:\n\t@test -f app.go\n")
	writeFile(t, filepath.Join(repoDir, "app.go"), "package app\n\nfunc Token() string { return \"buggy\" }\n")
	writeFile(t, filepath.Join(repoDir, "unrelated.txt"), "initial unrelated\n")
	runCmd(t, repoDir, "git", "add", ".")
	runCmd(t, repoDir, "git", "commit", "-m", "initial commit")
	baseSHA = strings.TrimSpace(runCmd(t, repoDir, "git", "rev-parse", "HEAD"))
	return repoDir, baseSHA
}

func runCmd(t *testing.T, dir string, name string, args ...string) string {
	t.Helper()
	if name == "git" {
		args = append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
	}
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
	}
	return string(out)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDetachedExternalWorktree_ZeroMainBranchClutter_AndOrphanGC(t *testing.T) {
	ctx := context.Background()
	repoDir, baseSHA := initTestGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	mgr := worktree.NewManager()

	// Dirty an uncommitted buffer in main working tree to prove 0 main-worktree interference!
	writeFile(t, filepath.Join(repoDir, "unrelated.txt"), "developer actively editing in IDE\n")

	ws, err := mgr.Prepare(ctx, worktree.PrepareSpec{
		RepoPath:      repoDir,
		WorktreesRoot: wtRoot,
		RunID:         "nw_run_1",
		Branch:        "main",
		BaseCommitSHA: baseSHA,
	})
	if err != nil {
		t.Fatalf("prepare worktree: %v", err)
	}

	// Verify 0 visible branches polluted (`git branch` only lists `main`)
	branches := strings.TrimSpace(runCmd(t, repoDir, "git", "branch", "--format=%(refname:short)"))
	if branches != "main" {
		t.Fatalf("expected zero visible branch clutter (only 'main'), got: %q", branches)
	}

	// Modify file in isolated worktree and commit verified candidate
	writeFile(t, filepath.Join(ws.WorktreePath, "app.go"), "package app\n\nfunc Token() string { return \"fixed\" }\n")
	snap, err := mgr.CommitVerifiedCandidate(ctx, ws, worktree.CommitMeta{
		RunID:         "nw_run_1",
		CorrelationID: "evt_root",
		HopCount:      1,
		Summary:       "fix(app): return fixed token",
	})
	if err != nil {
		t.Fatalf("commit candidate: %v", err)
	}
	if !strings.Contains(snap.UnifiedDiff, "+func Token() string { return \"fixed\" }") {
		t.Fatalf("unexpected diff: %s", snap.UnifiedDiff)
	}

	// Developer's dirty main working tree file MUST remain completely untouched!
	dirtyMain, _ := os.ReadFile(filepath.Join(repoDir, "unrelated.txt"))
	if string(dirtyMain) != "developer actively editing in IDE\n" {
		t.Fatalf("main worktree dirty file was corrupted: %q", string(dirtyMain))
	}

	// Test startup orphan worktree GC when nw_run_1 is no longer in activeRunIDs
	pruned, err := mgr.ReconcileOrphans(ctx, repoDir, wtRoot, map[string]bool{})
	if err != nil {
		t.Fatalf("reconcile orphans: %v", err)
	}
	if len(pruned) != 1 || pruned[0] != "nw_run_1" {
		t.Fatalf("expected nw_run_1 pruned, got %v", pruned)
	}
}

func TestApplyZeroTouch_ThreeWayStrategiesWithoutCorruptingIndexOrDirtyBuffers(t *testing.T) {
	ctx := context.Background()
	mgr := worktree.NewManager()

	t.Run("checked-out main with unrelated dirty file uses ff-only and keeps git index clean", func(t *testing.T) {
		repoDir, baseSHA := initTestGitRepo(t)
		wtRoot := filepath.Join(t.TempDir(), "wt")
		ws, err := mgr.Prepare(ctx, worktree.PrepareSpec{
			RepoPath: repoDir, WorktreesRoot: wtRoot, RunID: "nw_ff", Branch: "main", BaseCommitSHA: baseSHA,
		})
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(ws.WorktreePath, "app.go"), "package app\n\nfunc Token() string { return \"fixed\" }\n")
		snap, err := mgr.CommitVerifiedCandidate(ctx, ws, worktree.CommitMeta{RunID: "nw_ff", Summary: "fix: token"})
		if err != nil {
			t.Fatal(err)
		}

		// Developer has dirty uncommitted edits on unrelated.txt while main is checked out!
		writeFile(t, filepath.Join(repoDir, "unrelated.txt"), "unsaved work in unrelated.txt\n")

		res, err := mgr.ApplyZeroTouch(ctx, worktree.ApplySpec{
			RepoPath:       repoDir,
			TargetBranch:   "main",
			BaseCommitSHA:  baseSHA,
			PatchCommitSHA: snap.CommitSHA,
			PatchDiff:      snap.UnifiedDiff,
			RunID:          "nw_ff",
		})
		if err != nil {
			t.Fatalf("apply zero touch: %v", err)
		}
		if res.Strategy != "checked_out_ff_only" {
			t.Fatalf("expected strategy checked_out_ff_only, got %s (%s)", res.Strategy, res.Detail)
		}
		// Verify app.go in main worktree has the fix, unrelated.txt still has dirty edits, and app.go is NOT staged/dirty!
		appBytes, _ := os.ReadFile(filepath.Join(repoDir, "app.go"))
		if !strings.Contains(string(appBytes), `"fixed"`) {
			t.Fatalf("expected app.go updated in main worktree, got %s", string(appBytes))
		}
		status := runCmd(t, repoDir, "git", "status", "--porcelain")
		if strings.Contains(status, "app.go") || !strings.Contains(status, "unrelated.txt") {
			t.Fatalf("expected clean index on app.go and preserved dirty unrelated.txt, got status:\n%s", status)
		}
	})

	t.Run("checked-out main with overlapping dirty file falls back to branch without overwriting human buffer", func(t *testing.T) {
		repoDir, baseSHA := initTestGitRepo(t)
		wtRoot := filepath.Join(t.TempDir(), "wt")
		ws, _ := mgr.Prepare(ctx, worktree.PrepareSpec{
			RepoPath: repoDir, WorktreesRoot: wtRoot, RunID: "nw_overlap", Branch: "main", BaseCommitSHA: baseSHA,
		})
		writeFile(t, filepath.Join(ws.WorktreePath, "app.go"), "package app\n\nfunc Token() string { return \"agent-fix\" }\n")
		snap, _ := mgr.CommitVerifiedCandidate(ctx, ws, worktree.CommitMeta{RunID: "nw_overlap", Summary: "fix: token"})

		// Developer is concurrently editing the EXACT SAME file app.go in main worktree!
		writeFile(t, filepath.Join(repoDir, "app.go"), "package app\n\nfunc Token() string { return \"human-wip\" }\n")

		res, err := mgr.ApplyZeroTouch(ctx, worktree.ApplySpec{
			RepoPath:       repoDir,
			TargetBranch:   "main",
			BaseCommitSHA:  baseSHA,
			PatchCommitSHA: snap.CommitSHA,
			PatchDiff:      snap.UnifiedDiff,
			RunID:          "nw_overlap",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Strategy != "fallback_branch_dirty_overlap" || res.FallbackBranch == "" {
			t.Fatalf("expected fallback_branch_dirty_overlap, got %+v", res)
		}
		humanBytes, _ := os.ReadFile(filepath.Join(repoDir, "app.go"))
		if !strings.Contains(string(humanBytes), `"human-wip"`) {
			t.Fatalf("human buffer was overwritten! got: %s", string(humanBytes))
		}
	})

	t.Run("non-checked-out target branch uses pure atomic update-ref even when target advanced without conflict", func(t *testing.T) {
		repoDir, baseSHA := initTestGitRepo(t)
		wtRoot := filepath.Join(t.TempDir(), "wt")
		ws, _ := mgr.Prepare(ctx, worktree.PrepareSpec{
			RepoPath: repoDir, WorktreesRoot: wtRoot, RunID: "nw_ref", Branch: "main", BaseCommitSHA: baseSHA,
		})
		writeFile(t, filepath.Join(ws.WorktreePath, "app.go"), "package app\n\nfunc Token() string { return \"fixed\" }\n")
		snap, _ := mgr.CommitVerifiedCandidate(ctx, ws, worktree.CommitMeta{RunID: "nw_ref", Summary: "fix: token"})

		// Advance main with an unrelated commit, then developer switches main worktree to feat/ui!
		writeFile(t, filepath.Join(repoDir, "unrelated.txt"), "teammate merged new doc\n")
		runCmd(t, repoDir, "git", "add", "unrelated.txt")
		runCmd(t, repoDir, "git", "commit", "-m", "docs: update unrelated")
		runCmd(t, repoDir, "git", "checkout", "-b", "feat/ui")

		res, err := mgr.ApplyZeroTouch(ctx, worktree.ApplySpec{
			RepoPath:       repoDir,
			TargetBranch:   "main",
			BaseCommitSHA:  baseSHA,
			PatchCommitSHA: snap.CommitSHA,
			PatchDiff:      snap.UnifiedDiff,
			RunID:          "nw_ref",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Strategy != "atomic_update_ref" {
			t.Fatalf("expected atomic_update_ref, got %+v", res)
		}
		mainApp := runCmd(t, repoDir, "git", "show", "main:app.go")
		mainDoc := runCmd(t, repoDir, "git", "show", "main:unrelated.txt")
		if !strings.Contains(mainApp, `"fixed"`) || !strings.Contains(mainDoc, "teammate merged new doc") {
			t.Fatalf("expected three-way merged main tree, got app=%q doc=%q", mainApp, mainDoc)
		}
	})
}

func TestExecInProcessGroup_KillsChildTreeOnCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	res, _ := worktree.ExecInProcessGroup(ctx, t.TempDir(), os.Environ(), "sleep 30 & wait")
	if !res.TimedOut {
		t.Fatalf("expected TimedOut=true on context cancel, got %+v", res)
	}
}
