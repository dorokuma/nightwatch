package worktree

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

type ApplyPreview struct {
	Strategy       string `json:"strategy"`
	TargetBranch   string `json:"target_branch"`
	PreApplyRefSHA string `json:"pre_apply_ref_sha"`
	FallbackBranch string `json:"fallback_branch,omitempty"`
	Detail         string `json:"detail"`
	SafeDirect     bool   `json:"safe_direct"`
}

// PreviewApplyZeroTouch performs a 100% read-only dry-run of the 3-way Zero-Touch Apply protocol
// (`git merge-tree --write-tree` + `git worktree list --porcelain` + dirty file overlap check)
// so the Decision Card UI can show the exact merge strategy BEFORE the developer clicks Approve.
func (m *Manager) PreviewApplyZeroTouch(ctx context.Context, spec ApplySpec) (ApplyPreview, error) {
	repoPath, err := filepath.Abs(spec.RepoPath)
	if err != nil {
		return ApplyPreview{}, err
	}
	targetBranch := strings.TrimSpace(spec.TargetBranch)
	if targetBranch == "" {
		targetBranch = "main"
	}
	targetRef := "refs/heads/" + targetBranch
	fallbackBranch := "nightwatch/fix-" + shortRunSlug(spec.RunID)

	unlock := m.lockRepo(repoPath)
	defer unlock()

	targetSHA, err := runGit(ctx, repoPath, nil, "rev-parse", "--verify", targetRef)
	if err != nil {
		return ApplyPreview{}, fmt.Errorf("resolve target branch %s: %w", targetRef, err)
	}
	preview := ApplyPreview{
		TargetBranch:   targetBranch,
		PreApplyRefSHA: targetSHA,
	}

	patchSHA := strings.TrimSpace(spec.PatchCommitSHA)
	if patchSHA == "" || !commitExists(ctx, repoPath, patchSHA) {
		preview.Strategy = "reconstruct_from_snapshot"
		preview.Detail = "will reconstruct verified commit from persisted SQLite diff snapshot"
		return preview, nil
	}

	if _, ancErr := runGit(ctx, repoPath, nil, "merge-base", "--is-ancestor", patchSHA, targetSHA); ancErr == nil {
		preview.Strategy = "already_applied"
		preview.Detail = fmt.Sprintf("patch %s already present on %s", shortSHA(patchSHA), targetBranch)
		preview.SafeDirect = true
		return preview, nil
	}

	mergeArgs := []string{"merge-tree", "--write-tree"}
	if base := strings.TrimSpace(spec.BaseCommitSHA); base != "" && commitExists(ctx, repoPath, base) {
		mergeArgs = append(mergeArgs, "--merge-base="+base)
	}
	mergeArgs = append(mergeArgs, targetSHA, patchSHA)
	if _, mergeErr := runGit(ctx, repoPath, nil, mergeArgs...); mergeErr != nil {
		if !isGitExitCode(mergeErr, 1) {
			return ApplyPreview{}, fmt.Errorf("git merge-tree preview failed: %w", mergeErr)
		}
		preview.Strategy = "fallback_branch_conflict"
		preview.FallbackBranch = fallbackBranch
		preview.Detail = fmt.Sprintf("code conflict with %s -> will safely create branch %s", targetBranch, fallbackBranch)
		return preview, nil
	}

	porcelain, err := runGitRaw(ctx, repoPath, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return ApplyPreview{}, err
	}
	checkedOutWT := ""
	for _, wt := range parseWorktreePorcelain(porcelain) {
		if wt.BranchRef == targetRef {
			checkedOutWT = wt.Path
			break
		}
	}
	if checkedOutWT == "" {
		preview.Strategy = "atomic_update_ref"
		preview.SafeDirect = true
		preview.Detail = fmt.Sprintf("will atomically advance %s via update-ref (0 main worktree touch)", targetBranch)
		return preview, nil
	}

	// Check dirty file overlap in checked-out worktree using NUL-delimited unquoted porcelain
	diffBase := spec.BaseCommitSHA
	if diffBase == "" {
		diffBase = targetSHA
	}
	overlaps, overlapErr := checkDirtyOverlap(ctx, repoPath, checkedOutWT, diffBase, patchSHA)
	if overlapErr != nil {
		return ApplyPreview{}, fmt.Errorf("preview dirty overlap check: %w", overlapErr)
	}
	if len(overlaps) > 0 {
		preview.Strategy = "fallback_branch_dirty_overlap"
		preview.FallbackBranch = fallbackBranch
		preview.Detail = fmt.Sprintf("dirty overlap on %s -> will protect buffer & create branch %s", strings.Join(overlaps, ", "), fallbackBranch)
		return preview, nil
	}

	preview.Strategy = "checked_out_ff_only"
	preview.SafeDirect = true
	preview.Detail = fmt.Sprintf("will cleanly fast-forward checked-out %s (0 dirty overlaps)", targetBranch)
	return preview, nil
}

// UndoZeroTouchApply safely reverts a previously approved Zero-Touch Apply ONLY if the target branch
// still points at appliedCommitSHA (never clobbering newer human commits or dirty files).
func (m *Manager) UndoZeroTouchApply(ctx context.Context, repoPath, targetBranch, preApplyRefSHA, appliedCommitSHA, fallbackBranch string) (string, error) {
	repoPath, err := filepath.Abs(repoPath)
	if err != nil {
		return "", err
	}
	unlock := m.lockRepo(repoPath)
	defer unlock()

	if fallbackBranch != "" {
		// Atomic CAS delete: only delete fallbackBranch if it still points at appliedCommitSHA
		if appliedCommitSHA != "" {
			if _, err := runGit(ctx, repoPath, nil, "update-ref", "-d", "refs/heads/"+fallbackBranch, appliedCommitSHA); err != nil {
				return "", fmt.Errorf("atomic delete fallback branch %s: %w", fallbackBranch, err)
			}
		} else {
			if _, err := runGit(ctx, repoPath, nil, "branch", "-D", fallbackBranch); err != nil {
				return "", fmt.Errorf("delete fallback branch %s: %w", fallbackBranch, err)
			}
		}
		return fmt.Sprintf("deleted fallback branch %s", fallbackBranch), nil
	}

	if targetBranch == "" || preApplyRefSHA == "" || appliedCommitSHA == "" {
		return "", errors.New("incomplete undo metadata")
	}
	targetRef := "refs/heads/" + targetBranch
	curSHA, err := runGit(ctx, repoPath, nil, "rev-parse", "--verify", targetRef)
	if err != nil {
		return "", err
	}
	if curSHA != appliedCommitSHA {
		return "", fmt.Errorf("cannot safely undo: %s has moved from %s to %s since apply", targetBranch, shortSHA(appliedCommitSHA), shortSHA(curSHA))
	}

	porcelain, err := runGitRaw(ctx, repoPath, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	checkedOutWT := ""
	for _, wt := range parseWorktreePorcelain(porcelain) {
		if wt.BranchRef == targetRef {
			checkedOutWT = wt.Path
			break
		}
	}

	if checkedOutWT == "" {
		if _, err := runGit(ctx, repoPath, nil, "update-ref", targetRef, preApplyRefSHA, appliedCommitSHA); err != nil {
			return "", err
		}
		return fmt.Sprintf("reverted %s to %s via atomic update-ref", targetBranch, shortSHA(preApplyRefSHA)), nil
	}

	// Verify none of the applied patch files were edited by the developer since apply
	overlaps, overlapErr := checkDirtyOverlap(ctx, repoPath, checkedOutWT, preApplyRefSHA, appliedCommitSHA)
	if overlapErr != nil {
		return "", fmt.Errorf("refusing undo: %w", overlapErr)
	}
	if len(overlaps) > 0 {
		return "", fmt.Errorf("refusing undo: file(s) %s have local uncommitted modifications", strings.Join(overlaps, ", "))
	}

	// Safely move HEAD & patched files back without touching unrelated dirty files.
	// If update-ref CAS fails (concurrent commit), immediately compensate index/worktree back to appliedCommitSHA!
	if _, err := runGit(ctx, checkedOutWT, nil, "read-tree", "-m", "-u", appliedCommitSHA, preApplyRefSHA); err != nil {
		return "", fmt.Errorf("safe read-tree revert: %w", err)
	}
	if _, err := runGit(ctx, checkedOutWT, nil, "update-ref", targetRef, preApplyRefSHA, appliedCommitSHA); err != nil {
		_, _ = runGit(context.Background(), checkedOutWT, nil, "read-tree", "-m", "-u", preApplyRefSHA, appliedCommitSHA)
		return "", fmt.Errorf("undo update-ref CAS failed (compensated worktree cleanly): %w", err)
	}
	return fmt.Sprintf("reverted checked-out %s to %s (preserved unrelated dirty files)", targetBranch, shortSHA(preApplyRefSHA)), nil
}

// RecentCommitContext extracts the last N commits touching the repository so the Agent Engine
// receives Resolve AI-style causal history context at zero external infrastructure cost.
func (m *Manager) RecentCommitContext(ctx context.Context, repoPath, baseSHA string, limit int) string {
	if limit <= 0 {
		limit = 5
	}
	ref := baseSHA
	if strings.TrimSpace(ref) == "" {
		ref = "HEAD"
	}
	out, err := runGit(ctx, repoPath, nil, "log", fmt.Sprintf("-n%d", limit), "--stat", "--oneline", ref)
	if err != nil {
		return ""
	}
	return out
}

// DetectRemoteRepoSlug parses `git remote get-url origin` into a normalized `owner/repo` slug.
func (m *Manager) DetectRemoteRepoSlug(ctx context.Context, repoPath string) string {
	raw, err := runGit(ctx, repoPath, nil, "remote", "get-url", "origin")
	if err != nil || raw == "" {
		return ""
	}
	s := strings.TrimSuffix(strings.TrimSpace(raw), ".git")
	if idx := strings.LastIndex(s, ":"); strings.HasPrefix(s, "git@") && idx > 0 {
		return strings.TrimLeft(s[idx+1:], "/")
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		rest := s[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return strings.TrimLeft(rest[slash+1:], "/")
		}
	}
	return ""
}
