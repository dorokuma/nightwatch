package worktree

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PRSpec describes a verified candidate branch to publish as a GitHub Pull Request
// on branch-protected repositories without touching the developer's main working tree.
type PRSpec struct {
	RepoPath     string
	Remote       string
	BaseBranch   string
	HeadBranch   string
	CommitSHA    string
	Title        string
	BodyMarkdown string
	Draft        bool
	AutoMerge    bool
}

// PRResult records the published branch and Pull Request URL.
type PRResult struct {
	HeadBranch   string
	PRURL        string
	AutoMergeSet bool
	Detail       string
}

// PRPublisher abstracts `git push` + `gh pr create` (+ optional `gh pr merge --auto --squash`)
// behind a narrow seam so tests can verify the full Auto-PR closed loop deterministically.
type PRPublisher interface {
	PublishPR(ctx context.Context, spec PRSpec) (PRResult, error)
}

// MaterializeBranch creates/updates refs/heads/<branchName> pointing at commitSHA without
// touching the developer's main working tree or active index.
func (m *Manager) MaterializeBranch(ctx context.Context, repoPath, branchName, commitSHA string) error {
	repoPath, err := filepath.Abs(repoPath)
	if err != nil {
		return err
	}
	unlock := m.lockRepo(repoPath)
	defer unlock()
	if _, err := runGit(ctx, repoPath, nil, "update-ref", "refs/heads/"+branchName, commitSHA); err != nil {
		return fmt.Errorf("materialize branch %s: %w", branchName, err)
	}
	return nil
}

// GHPRPublisher publishes verified branches via `git push` + GitHub CLI (`gh pr create`) using direct
// argv execution (zero shell interpolation) and a bounded 90s network timeout.
type GHPRPublisher struct{}

func (GHPRPublisher) PublishPR(ctx context.Context, spec PRSpec) (PRResult, error) {
	repoPath, err := filepath.Abs(spec.RepoPath)
	if err != nil {
		return PRResult{}, err
	}
	remote := strings.TrimSpace(spec.Remote)
	if remote == "" {
		remote = "origin"
	}
	netCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	// 1. Push ONLY the isolated PR branch (never touches main/default branch!)
	if _, err := runGit(netCtx, repoPath, nil, "push", "-u", remote, "refs/heads/"+spec.HeadBranch); err != nil {
		return PRResult{}, fmt.Errorf("push PR branch %s: %w", spec.HeadBranch, err)
	}

	// 2. Create PR via `gh pr create` directly (no bash -c)
	args := []string{
		"pr", "create",
		"--base", spec.BaseBranch,
		"--head", spec.HeadBranch,
		"--title", spec.Title,
		"--body", spec.BodyMarkdown,
	}
	if spec.Draft {
		args = append(args, "--draft")
	}
	res, err := ExecArgsInProcessGroup(netCtx, repoPath, os.Environ(), "gh", args...)
	if err != nil || res.ExitCode != 0 {
		return PRResult{}, fmt.Errorf("gh pr create failed (exit=%d): %s", res.ExitCode, strings.TrimSpace(res.Combined))
	}
	prURL := strings.TrimSpace(res.Stdout)
	if lines := strings.Split(prURL, "\n"); len(lines) > 0 {
		prURL = strings.TrimSpace(lines[len(lines)-1])
	}

	autoMerged := false
	detail := fmt.Sprintf("opened PR %s (%s -> %s)", prURL, spec.HeadBranch, spec.BaseBranch)
	if spec.AutoMerge && !spec.Draft && prURL != "" {
		mRes, mErr := ExecArgsInProcessGroup(netCtx, repoPath, os.Environ(), "gh", "pr", "merge", prURL, "--auto", "--squash")
		if mErr == nil && mRes.ExitCode == 0 {
			autoMerged = true
			detail += " [auto-merge enabled]"
		} else {
			detail += fmt.Sprintf(" [auto-merge skipped: %s]", strings.TrimSpace(mRes.Combined))
		}
	}

	return PRResult{
		HeadBranch:   spec.HeadBranch,
		PRURL:        prURL,
		AutoMergeSet: autoMerged,
		Detail:       detail,
	}, nil
}
