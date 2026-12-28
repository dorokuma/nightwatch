package worktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ComputeFreshMergedCommit implements Bors-NG's "Not Rocket Science Rule" pre-land rebase/merge:
// if targetBranch moved while the autonomous Run executed, it performs an in-memory 3-way
// `git merge-tree --write-tree --merge-base=<base>` onto the fresh HEAD and constructs a commit object
// returning BOTH the merged commit SHA and the exact targetHead SHA (for CAS ExpectedTargetSHA in ApplyZeroTouch).
func (m *Manager) ComputeFreshMergedCommit(ctx context.Context, spec ApplySpec) (commitSHA string, targetHeadSHA string, drifted bool, err error) {
	repoPath, err := filepath.Abs(spec.RepoPath)
	if err != nil {
		return "", "", false, err
	}
	targetBranch := strings.TrimSpace(spec.TargetBranch)
	if targetBranch == "" {
		targetBranch = "main"
	}
	targetRef := "refs/heads/" + targetBranch

	unlock := m.lockRepo(repoPath)
	defer unlock()

	targetHead, err := runGit(ctx, repoPath, nil, "rev-parse", "--verify", targetRef)
	if err != nil {
		return "", "", false, fmt.Errorf("resolve %s: %w", targetRef, err)
	}
	patchSHA := strings.TrimSpace(spec.PatchCommitSHA)
	if patchSHA == "" {
		return "", targetHead, false, fmt.Errorf("missing patch commit SHA")
	}
	if strings.TrimSpace(spec.BaseCommitSHA) == targetHead {
		return patchSHA, targetHead, false, nil
	}

	// Branch moved concurrently! Compute 3-way merged tree strictly in memory (zero main-worktree touch).
	mergeArgs := []string{"merge-tree", "--write-tree"}
	if base := strings.TrimSpace(spec.BaseCommitSHA); base != "" && commitExists(ctx, repoPath, base) {
		mergeArgs = append(mergeArgs, "--merge-base="+base)
	}
	mergeArgs = append(mergeArgs, targetHead, patchSHA)
	treeOID, mergeErr := runGit(ctx, repoPath, nil, mergeArgs...)
	if mergeErr != nil {
		return "", targetHead, true, fmt.Errorf("merge conflict against drifted %s@%s: %w", targetBranch, shortSHA(targetHead), mergeErr)
	}
	treeOID = strings.TrimSpace(strings.Split(treeOID, "\n")[0])

	summary := strings.TrimSpace(spec.Summary)
	if summary == "" {
		summary = "fix: automated patch verified by nightwatch"
	}
	hop := spec.HopCount
	if hop <= 0 {
		hop = 1
	}
	msg := fmt.Sprintf("%s\n\nX-Nightwatch-Run-ID: %s\nX-Nightwatch-Correlation-ID: %s\nX-Nightwatch-Autonomous-Hop: %d\nX-Nightwatch-Bors-Reverified-Base: %s\n",
		summary, spec.RunID, spec.CorrelationID, hop, shortSHA(targetHead))

	authorEnv := map[string]string{
		"GIT_AUTHOR_NAME":     "nightwatch[bot]",
		"GIT_AUTHOR_EMAIL":    "nightwatch-bot@users.noreply.localhost",
		"GIT_COMMITTER_NAME":  "nightwatch[bot]",
		"GIT_COMMITTER_EMAIL": "nightwatch-bot@users.noreply.localhost",
	}
	newSHA, err := runGitWithStdin(ctx, repoPath, authorEnv, msg, "commit-tree", treeOID, "-p", targetHead)
	if err != nil {
		return "", targetHead, true, fmt.Errorf("commit-tree on fresh base: %w", err)
	}
	return strings.TrimSpace(newSHA), targetHead, true, nil
}

// VerifyCommitInEphemeralWorktree checks out `commitSHA` into a sibling ephemeral-worktrees directory
// (completely isolated from ReconcileOrphans and registered in m.inFlight), runs `verifyCmd` inside
// strict allowlisted IsolatedEnv, and ALWAYS removes the ephemeral worktree before returning.
func (m *Manager) VerifyCommitInEphemeralWorktree(
	ctx context.Context,
	repoPath, worktreesRoot, tag, commitSHA, setupCmd, verifyCmd string,
	timeout time.Duration,
	passthroughEnv ...string,
) (ExecResult, error) {
	repoPath, err := filepath.Abs(repoPath)
	if err != nil {
		return ExecResult{}, err
	}
	wtRoot, err := filepath.Abs(worktreesRoot)
	if err != nil {
		return ExecResult{}, err
	}
	// Place ephemeral verification worktrees in a dedicated sibling root so ReconcileOrphans never touches them.
	ephRoot := filepath.Join(filepath.Dir(wtRoot), "ephemeral-worktrees", filepath.Base(wtRoot))
	if err := os.MkdirAll(ephRoot, 0o700); err != nil {
		return ExecResult{}, err
	}

	safeTag := strings.NewReplacer("/", "-", "\\", "-", " ", "-", ":", "-").Replace(strings.TrimSpace(tag))
	if safeTag == "" {
		safeTag = "check"
	}
	wtPath := filepath.Join(ephRoot, fmt.Sprintf("ephemeral-%s-%d", safeTag, time.Now().UnixNano()))
	cleanWT := filepath.Clean(wtPath)
	m.inFlight.Store(cleanWT, struct{}{})
	defer m.inFlight.Delete(cleanWT)

	tmpDir := filepath.Join(wtPath, ".nw-tmp")

	unlock := m.lockRepo(repoPath)
	_ = os.RemoveAll(wtPath)
	_, addErr := runGit(ctx, repoPath, nil, "worktree", "add", "--detach", wtPath, commitSHA)
	unlock()
	if addErr != nil {
		return ExecResult{}, fmt.Errorf("ephemeral worktree add %s: %w", shortSHA(commitSHA), addErr)
	}

	defer func() {
		u := m.lockRepo(repoPath)
		_, _ = runGit(context.Background(), repoPath, nil, "worktree", "remove", "--force", "--force", wtPath)
		_ = os.RemoveAll(wtPath)
		_, _ = runGit(context.Background(), repoPath, nil, "worktree", "prune", "--expire", "now")
		u()
	}()

	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return ExecResult{}, err
	}

	env := IsolatedEnv(os.Environ(), tmpDir, nil, passthroughEnv...)
	if strings.TrimSpace(setupCmd) != "" {
		setupCtx, setupCancel := context.WithTimeout(ctx, 3*time.Minute)
		setupRes, setupErr := ExecInProcessGroup(setupCtx, wtPath, env, setupCmd)
		setupCancel()
		if setupErr != nil || setupRes.ExitCode != 0 {
			return setupRes, fmt.Errorf("ephemeral setup_cmd failed (exit=%d)", setupRes.ExitCode)
		}
	}

	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return ExecInProcessGroup(runCtx, wtPath, env, verifyCmd)
}

// PushBranch pushes the verified target branch to the configured remote WITHOUT holding the local repo mutex
// across network I/O and with a hard 60s timeout (only invoked after post-apply verification passes).
func (m *Manager) PushBranch(ctx context.Context, repoPath, remote, branch string) (string, error) {
	repoPath, err := filepath.Abs(repoPath)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(remote) == "" {
		remote = "origin"
	}
	if strings.TrimSpace(branch) == "" {
		branch = "main"
	}
	pushCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := runGit(pushCtx, repoPath, nil, "push", remote, "refs/heads/"+branch)
	if err != nil {
		return out, fmt.Errorf("git push %s %s: %w", remote, branch, err)
	}
	return out, nil
}

// ReadCommitMeta reads a commit's author and full message (including trailers) from local git
// so watchers & webhooks can enrich inbound events for deterministic L2/L3/L4 anti-loop checks.
func (m *Manager) ReadCommitMeta(ctx context.Context, repoPath, commitSHA string) (author string, message string, err error) {
	if strings.TrimSpace(commitSHA) == "" {
		return "", "", nil
	}
	raw, err := runGitRaw(ctx, repoPath, nil, "log", "-1", "--format=%an%x00%B", commitSHA)
	if err != nil {
		return "", "", err
	}
	parts := strings.SplitN(raw, "\x00", 2)
	if len(parts) == 2 {
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), nil
	}
	return "", strings.TrimSpace(raw), nil
}
