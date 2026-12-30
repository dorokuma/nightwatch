package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

var (
	// ErrHostWorkspaceDirty is returned when the host repo checkout has uncommitted changes.
	ErrHostWorkspaceDirty = errors.New("host workspace has uncommitted changes; aborting before any remote mutation")
	// ErrHostBranchDiverged is returned when the host local base branch has unpushed commits not in origin.
	ErrHostBranchDiverged = errors.New("host local branch has unpushed commits ahead of origin; aborting before any remote mutation")
	// ErrApprovalSHAMismatch is returned when approved_head_sha is empty or drifted from pr_head_sha.
	ErrApprovalSHAMismatch = errors.New("approved_head_sha missing or does not match pr_head_sha")
)

// Engine executes local-first verified squash merges and Mode A / Mode B1 releases (Iron Rule 4).
type Engine struct {
	Cfg            config.Config
	Store          *store.Store
	GitHub         *GitHubClient
	GitEnvBase     []string
	Now            func() time.Time
	CIPollInterval time.Duration
	CIPollTimeout  time.Duration
	// SkipPublishedVerify skips Mode A `--published` live GitHub verification (for offline httptest).
	SkipPublishedVerify bool
}

// Options carries per-run lifecycle hooks and staging overrides.
type Options struct {
	// OnBeforePush is invoked after local verification passes and BEFORE pushing to origin
	// (e.g. to transition PR workflow state MERGING -> RELEASING under fencing).
	OnBeforePush func() error
	// KeepReleaseWorktree keeps the isolated verified release worktree alive until Result.Cleanup()
	// so binary_swap/command deploys build from the exact verified ReleaseCommitSHA rather than host repo.Path.
	KeepReleaseWorktree bool
}

// Result captures the verified merge & release outcome and optional local staged assets dir.
type Result struct {
	ReleaseID          string
	SkippedRelease     bool
	AdapterMode        string
	PrevVersion        string
	NextVersion        string
	TagName            string
	MergeCommitSHA     string
	ReleaseCommitSHA   string
	ReleaseURL         string
	AssetsSHA256       map[string]string
	StagedAssetsDir    string
	ReleaseWorktreeDir string
	HostSyncWarning    string
	Cleanup            func()
}

// Execute runs the full local-first verified merge & release flow for an approved PR workflow.
// Zero remote mutation occurs until host cleanliness, local merge, version bump, and local
// release-check/make-check all exit 0.
func (e *Engine) Execute(ctx context.Context, wf store.PRWorkflow, repo config.RepoTargetConfig, writeToken string, opts Options) (Result, error) {
	res := Result{Cleanup: func() {}}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	approvedSHA := strings.TrimSpace(wf.ApprovedHeadSHA)
	if approvedSHA == "" || approvedSHA != strings.TrimSpace(wf.PRHeadSHA) {
		return res, ErrApprovalSHAMismatch
	}
	baseBranch := strings.TrimSpace(wf.BaseBranch)
	if baseBranch == "" {
		baseBranch = strings.TrimSpace(repo.DefaultBranch)
	}
	if baseBranch == "" {
		baseBranch = "main"
	}

	// Step 0: Verify host main workspace is completely clean BEFORE touching anything.
	readEnv, readCleanup, err := worktree.IsolatedGitEnv(e.gitEnvBase(), "", false)
	if err != nil {
		return res, err
	}
	defer readCleanup()
	porcelain, err := runGit(ctx, repo.Path, readEnv, "status", "--porcelain")
	if err != nil {
		return res, fmt.Errorf("check host workspace status: %w", err)
	}
	if strings.TrimSpace(porcelain) != "" {
		return res, fmt.Errorf("%w: %s", ErrHostWorkspaceDirty, repo.Path)
	}

	skipRelease := !repo.Release.Enabled || strings.EqualFold(strings.TrimSpace(wf.ProposedSemver), "skip_release")
	adapterMode := strings.ToLower(strings.TrimSpace(repo.Release.AdapterMode))
	if !skipRelease && adapterMode == "" {
		adapterMode = "script_assets"
	}
	if !skipRelease && adapterMode != "script_assets" && adapterMode != "tag_triggers_ci" {
		return res, fmt.Errorf("unsupported release adapter_mode %q (v0.2.0 supports script_assets and tag_triggers_ci)", adapterMode)
	}
	res.SkippedRelease = skipRelease
	res.AdapterMode = adapterMode

	var rec store.ReleaseRecord
	if !skipRelease && e.Store != nil {
		rec = store.ReleaseRecord{
			ReleaseID:   store.NewID("rel"),
			WorkflowID:  wf.WorkflowID,
			RepoID:      wf.RepoID,
			AdapterMode: adapterMode,
			State:       store.PRReleaseStatePlanned,
		}
		if saved, sErr := e.Store.UpsertReleaseRecord(rec, e.nowMs()); sErr != nil {
			return res, fmt.Errorf("create release record: %w", sErr)
		} else {
			rec = saved
			res.ReleaseID = rec.ReleaseID
		}
	}

	// Step 1: Credential-isolated environments (least privilege):
	// - readEnv has NO GIT_ASKPASS file on disk and NO tokens; used for all local git operations;
	// - scriptEnv strips ALL host secrets/PATs/GH_TOKEN/GIT_ASKPASS before running repo scripts;
	// - Write PAT GIT_ASKPASS files are created ONLY inside tight short-lived withWriteGitEnv scopes
	//   around `git fetch` and `git push` and deleted BEFORE any repo script executes!
	scriptEnv := stripSensitiveEnv(readEnv, e.Cfg.CollectSecretValues())

	relRoot := WorktreesDirForRepo(e.Cfg.Daemon.StateDir, wf.RepoID)
	slot := fmt.Sprintf("rel-%s-f%d", sanitizePathSeg(wf.WorkflowID), wf.FencingToken)
	wtDir := filepath.Join(relRoot, slot)

	wtKept := false
	cleanupWT := func() {
		cleanupReleaseWorktree(repo.Path, wtDir, readEnv)
	}
	defer func() {
		if !wtKept {
			cleanupWT()
		}
	}()

	failRecord := func(cause error) (Result, error) {
		if rec.ReleaseID != "" && e.Store != nil && ctx.Err() == nil {
			rec.State = store.PRReleaseStateFailed
			rec.ErrorDetail = gate.ScrubSecrets(cause.Error(), e.Cfg.CollectSecretValues())
			_, _ = e.Store.UpsertReleaseRecord(rec, e.nowMs())
		}
		if res.StagedAssetsDir != "" {
			_ = os.RemoveAll(res.StagedAssetsDir)
			res.StagedAssetsDir = ""
		}
		wtKept = false
		res.ReleaseWorktreeDir = ""
		res.Cleanup = func() {}
		return res, cause
	}

	if err := os.MkdirAll(relRoot, 0o700); err != nil {
		return failRecord(fmt.Errorf("create release worktree root: %w", err))
	}

	// Fetch latest base branch & PR head commit from origin inside a short-lived askpass scope
	// so the GIT_ASKPASS script is removed from /tmp BEFORE any repo script runs.
	hasOrigin := hasGitRemote(ctx, repo.Path, readEnv, "origin")
	baseRef := baseBranch
	if hasOrigin {
		if fErr := e.withWriteGitEnv(writeToken, func(netEnv []string) error {
			if _, err := runGit(ctx, repo.Path, netEnv, "fetch", "--no-tags", "origin", baseBranch); err != nil {
				return fmt.Errorf("fetch base branch %s: %w", baseBranch, err)
			}
			baseRef = "origin/" + baseBranch
			if _, cErr := runGit(ctx, repo.Path, readEnv, "cat-file", "-e", approvedSHA+"^{commit}"); cErr != nil {
				if wf.PRNumber > 0 {
					_, _ = runGit(ctx, repo.Path, netEnv, "fetch", "--no-tags", "origin", fmt.Sprintf("refs/pull/%d/head", wf.PRNumber))
				}
				if _, cErr2 := runGit(ctx, repo.Path, readEnv, "cat-file", "-e", approvedSHA+"^{commit}"); cErr2 != nil {
					if _, err := runGit(ctx, repo.Path, netEnv, "fetch", "--no-tags", "origin", approvedSHA); err != nil {
						return fmt.Errorf("fetch approved PR head %s: %w", approvedSHA, err)
					}
				}
			}
			return nil
		}); fErr != nil {
			return failRecord(fErr)
		}
	} else if _, cErr := runGit(ctx, repo.Path, readEnv, "cat-file", "-e", approvedSHA+"^{commit}"); cErr != nil {
		return failRecord(fmt.Errorf("approved PR head %s unavailable locally: %w", approvedSHA, cErr))
	}

	// Pre-push guard (zero remote mutation): verify no other worktree has baseBranch checked out
	// and host local refs/heads/<baseBranch> has no unpushed commits diverged from origin/<baseBranch>.
	if err := ensureHostBranchFastForwardable(ctx, repo.Path, baseBranch, baseRef, hasOrigin, readEnv); err != nil {
		return failRecord(err)
	}

	// Self-heal any stale release worktree at wtDir, then add detached worktree at baseRef.
	cleanupReleaseWorktree(repo.Path, wtDir, readEnv)
	if _, err := runGit(ctx, repo.Path, readEnv, "worktree", "add", "--force", "--force", "--detach", wtDir, baseRef); err != nil {
		return failRecord(fmt.Errorf("add release worktree: %w", err))
	}
	_, _ = runGit(ctx, repo.Path, readEnv, "worktree", "lock", wtDir)

	// Perform clean local squash merge with pure English ASCII Conventional Commit subject.
	if _, err := runGit(ctx, wtDir, readEnv, "merge", "--squash", approvedSHA); err != nil {
		return failRecord(fmt.Errorf("local squash merge failed (zero remote mutation): %w", err))
	}
	subject := FormatASCIICommitSubject(wf.PRTitle, wf.PRNumber)
	if _, err := runGit(ctx, wtDir, readEnv, "-c", "user.name=Nightwatch", "-c", "user.email=nightwatch@local",
		"commit", "-m", subject); err != nil {
		return failRecord(fmt.Errorf("squash commit failed: %w", err))
	}
	mergeSHA, err := runGit(ctx, wtDir, readEnv, "rev-parse", "HEAD")
	if err != nil {
		return failRecord(err)
	}
	res.MergeCommitSHA = strings.TrimSpace(mergeSHA)
	rec.MergeCommitSHA = res.MergeCommitSHA
	out, outErr := e.finishReleaseAndPush(ctx, wf, repo, writeToken, opts, wtDir, baseBranch, hasOrigin, readEnv, scriptEnv, subject, &rec, &res, failRecord)
	if outErr == nil && opts.KeepReleaseWorktree {
		wtKept = true
		out.ReleaseWorktreeDir = wtDir
		prevCleanup := out.Cleanup
		out.Cleanup = func() {
			if prevCleanup != nil {
				prevCleanup()
			}
			cleanupWT()
		}
	}
	return out, outErr
}

func (e *Engine) finishReleaseAndPush(
	ctx context.Context,
	wf store.PRWorkflow,
	repo config.RepoTargetConfig,
	writeToken string,
	opts Options,
	wtDir, baseBranch string,
	hasOrigin bool,
	readEnv, scriptEnv []string,
	subject string,
	rec *store.ReleaseRecord,
	res *Result,
	failRecord func(error) (Result, error),
) (Result, error) {
	if ctx.Err() != nil {
		return *res, ctx.Err()
	}

	// Merge-only path (skip_release or release.enabled=false): verify locally BEFORE pushing main.
	if res.SkippedRelease {
		verifyCmd := strings.TrimSpace(repo.Audit.VerifyCmd)
		if verifyCmd == "" {
			verifyCmd = strings.TrimSpace(e.Cfg.Gate.VerifyCmd)
		}
		if verifyCmd == "" {
			verifyCmd = "make check"
		}
		if err := runShellInDir(ctx, wtDir, scriptEnv, verifyCmd); err != nil {
			return failRecord(fmt.Errorf("local pre-push verify failed (zero remote mutation): %w", err))
		}
		if ctx.Err() != nil {
			return *res, ctx.Err()
		}
		if opts.OnBeforePush != nil {
			if err := opts.OnBeforePush(); err != nil {
				return failRecord(err)
			}
		}
		if hasOrigin {
			if err := e.withWriteGitEnv(writeToken, func(netEnv []string) error {
				_, pErr := runGit(ctx, wtDir, netEnv, "push", "origin", res.MergeCommitSHA+":refs/heads/"+baseBranch)
				return pErr
			}); err != nil {
				return failRecord(fmt.Errorf("push merged branch %s: %w", baseBranch, err))
			}
		}
		if ffErr := fastForwardHostBranch(ctx, repo.Path, baseBranch, res.MergeCommitSHA, readEnv); ffErr != nil {
			res.HostSyncWarning = ffErr.Error()
		}
		_ = appendAcceptedConsiderInbox(repo.Path, e.Cfg.Daemon.StateDir, wf, scriptEnv)
		return *res, nil
	}

	// Release path (Mode A script_assets OR Mode B1 tag_triggers_ci):
	// Bump VERSION (+ sibling mod VERSION) + CHANGELOG.md and commit inside isolated worktree.
	bump := strings.TrimSpace(wf.ProposedSemver)
	if bump == "" {
		bump = "patch"
	}
	prevVer, nextVer, modifiedFiles, err := BumpRepoVersionFiles(wtDir, bump, subject, e.now())
	if err != nil {
		return failRecord(fmt.Errorf("bump version files: %w", err))
	}
	tagPrefix := strings.TrimSpace(repo.Release.TagPrefix)
	if tagPrefix == "" {
		tagPrefix = "v"
	}
	if len(tagPrefix) > 20 || strings.ContainsAny(tagPrefix, " \t\r\n~^:?*[\\") || strings.Contains(tagPrefix, "..") {
		return failRecord(fmt.Errorf("invalid release.tag_prefix %q", tagPrefix))
	}
	tagName := tagPrefix + nextVer
	addArgs := append([]string{"add", "--"}, modifiedFiles...)
	if _, err := runGit(ctx, wtDir, readEnv, addArgs...); err != nil {
		return failRecord(fmt.Errorf("stage version bump: %w", err))
	}
	bumpMsg := fmt.Sprintf("chore(release): bump version to %s", tagName)
	if _, err := runGit(ctx, wtDir, readEnv, "-c", "user.name=Nightwatch", "-c", "user.email=nightwatch@local",
		"commit", "-m", bumpMsg); err != nil {
		return failRecord(fmt.Errorf("commit version bump: %w", err))
	}
	relSHA, err := runGit(ctx, wtDir, readEnv, "rev-parse", "HEAD")
	if err != nil {
		return failRecord(err)
	}
	res.PrevVersion = prevVer
	res.NextVersion = nextVer
	res.TagName = tagName
	res.ReleaseCommitSHA = strings.TrimSpace(relSHA)
	rec.PrevVersion = prevVer
	rec.NextVersion = nextVer
	rec.TagName = tagName
	rec.ReleaseCommitSHA = res.ReleaseCommitSHA

	// Step 2: Run full local pre-push release-check BEFORE creating any tag or touching origin!
	releaseCheckCmd := strings.TrimSpace(repo.Release.ReleaseCheckCmd)
	if releaseCheckCmd == "" {
		releaseCheckCmd = "./scripts/release-check.sh"
	}
	var stagedDir string
	assetsSHA := make(map[string]string)

	switch res.AdapterMode {
	case "script_assets":
		// Mode A (herdr-magpie / loupe): run `<release-check> --out <stagingDir>` locally until 100% green.
		var mkErr error
		stagedDir, mkErr = os.MkdirTemp("", "nw-release-assets-")
		if mkErr != nil {
			return failRecord(fmt.Errorf("create staged assets dir: %w", mkErr))
		}
		_ = os.Chmod(stagedDir, 0o700)
		res.StagedAssetsDir = stagedDir
		res.Cleanup = func() { _ = os.RemoveAll(stagedDir) }

		cmdStr := releaseCheckCmd + " --out " + shellQuoteRelease(stagedDir)
		envWithReq := append(append([]string{}, scriptEnv...), "LOUPE_REQUIRE_HERDR_APP=1")
		if err := runShellInDir(ctx, wtDir, envWithReq, cmdStr); err != nil {
			return failRecord(fmt.Errorf("local Mode A release-check failed (zero remote mutation): %w", err))
		}
		files, err := collectStagedAssets(stagedDir, repo.Release.AssetsGlob)
		if err != nil || len(files) == 0 {
			return failRecord(fmt.Errorf("Mode A release-check produced zero uploadable assets in %s (err=%v)", stagedDir, err))
		}
		for _, f := range files {
			sum, hErr := sha256File(f)
			if hErr != nil {
				return failRecord(fmt.Errorf("hash staged asset %s: %w", f, hErr))
			}
			assetsSHA[filepath.Base(f)] = sum
		}
	case "tag_triggers_ci":
		// Mode B1 (engram): run local release-check (version/CHANGELOG/ldflags/make check) BEFORE tagging/pushing.
		if err := runShellInDir(ctx, wtDir, scriptEnv, releaseCheckCmd); err != nil {
			return failRecord(fmt.Errorf("local Mode B1 release-check failed (zero remote mutation): %w", err))
		}
	}

	if ctx.Err() != nil {
		return *res, ctx.Err()
	}
	res.AssetsSHA256 = assetsSHA
	if len(assetsSHA) > 0 {
		b, _ := json.Marshal(assetsSHA)
		rec.AssetsSHA256JSON = string(b)
	}
	rec.State = store.PRReleaseStateStagedLocal
	if rec.ReleaseID != "" && e.Store != nil {
		if saved, sErr := e.Store.UpsertReleaseRecord(*rec, e.nowMs()); sErr == nil {
			*rec = saved
		}
	}

	// Step 3: Local verification passed 100%! Transition workflow to RELEASING, tag, and push atomically.
	if opts.OnBeforePush != nil {
		if err := opts.OnBeforePush(); err != nil {
			return failRecord(err)
		}
	}
	if _, err := runGit(ctx, wtDir, readEnv, "-c", "user.name=Nightwatch", "-c", "user.email=nightwatch@local",
		"tag", "-a", tagName, "-m", fmt.Sprintf("Release %s", tagName)); err != nil {
		return failRecord(fmt.Errorf("create annotated tag %s: %w", tagName, err))
	}
	if hasOrigin {
		if err := e.withWriteGitEnv(writeToken, func(netEnv []string) error {
			_, pErr := runGit(ctx, wtDir, netEnv, "push", "--atomic", "origin",
				res.ReleaseCommitSHA+":refs/heads/"+baseBranch, "refs/tags/"+tagName)
			return pErr
		}); err != nil {
			// Clean local tag if atomic push failed so retries remain idempotent.
			_, _ = runGit(ctx, repo.Path, readEnv, "tag", "-d", tagName)
			return failRecord(fmt.Errorf("atomic push branch+tag %s: %w", tagName, err))
		}
	}
	rec.State = store.PRReleaseStatePushed
	if rec.ReleaseID != "" && e.Store != nil {
		if saved, sErr := e.Store.UpsertReleaseRecord(*rec, e.nowMs()); sErr == nil {
			*rec = saved
		}
	}

	// Step 4: Publish / wait for GitHub Release.
	gh := e.githubClient(repo, writeToken)
	remoteSlug := strings.TrimSpace(repo.RemoteRepo)
	switch res.AdapterMode {
	case "script_assets":
		if remoteSlug != "" && gh != nil {
			notes := fmt.Sprintf("Automated Nightwatch release %s\n\n- %s\n", tagName, subject)
			relInfo, err := gh.CreateRelease(ctx, remoteSlug, tagName, tagName, notes)
			if err != nil {
				return failRecord(fmt.Errorf("publish GitHub release %s: %w", tagName, err))
			}
			files, cErr := collectStagedAssets(stagedDir, repo.Release.AssetsGlob)
			if cErr != nil || len(files) == 0 {
				return failRecord(fmt.Errorf("re-collect staged assets before upload: %v", cErr))
			}
			for _, f := range files {
				uploaded, uErr := gh.UploadReleaseAsset(ctx, relInfo.UploadURL, f)
				if uErr != nil {
					return failRecord(fmt.Errorf("upload asset %s: %w", filepath.Base(f), uErr))
				}
				assetsSHA[filepath.Base(f)] = uploaded.SHA256
			}
			res.ReleaseURL = relInfo.HTMLURL
			rec.ReleaseURL = relInfo.HTMLURL
			b, _ := json.Marshal(assetsSHA)
			rec.AssetsSHA256JSON = string(b)
		}
		rec.State = store.PRReleaseStatePublished
		if rec.ReleaseID != "" && e.Store != nil {
			if saved, sErr := e.Store.UpsertReleaseRecord(*rec, e.nowMs()); sErr == nil {
				*rec = saved
			}
		}
		if !e.SkipPublishedVerify {
			pubCmd := releaseCheckCmd + " --published " + shellQuoteRelease(nextVer)
			if err := runShellInDir(ctx, wtDir, scriptEnv, pubCmd); err != nil {
				return failRecord(fmt.Errorf("post-publish verification failed for %s: %w", tagName, err))
			}
		}
	case "tag_triggers_ci":
		if remoteSlug != "" && gh != nil {
			pollEvery := e.CIPollInterval
			if pollEvery <= 0 {
				pollEvery = 5 * time.Second
			}
			pollTimeout := e.CIPollTimeout
			if pollTimeout <= 0 {
				pollTimeout = 15 * time.Minute
			}
			relInfo, err := gh.WaitForCIReleaseAssets(ctx, remoteSlug, tagName, 1, true, pollEvery, pollTimeout)
			if err != nil {
				return failRecord(fmt.Errorf("wait for Mode B1 CI release %s: %w", tagName, err))
			}
			res.ReleaseURL = relInfo.HTMLURL
			rec.ReleaseURL = relInfo.HTMLURL
			for _, a := range relInfo.Assets {
				assetsSHA[a.Name] = fmt.Sprintf("size:%d", a.Size)
			}
			b, _ := json.Marshal(assetsSHA)
			rec.AssetsSHA256JSON = string(b)
		}
		rec.State = store.PRReleaseStatePublished
		if rec.ReleaseID != "" && e.Store != nil {
			if saved, sErr := e.Store.UpsertReleaseRecord(*rec, e.nowMs()); sErr == nil {
				*rec = saved
			}
		}
	}

	// Sync clean host main branch (strict fast-forward only!) and surface any sync warning cleanly.
	if ffErr := fastForwardHostBranch(ctx, repo.Path, baseBranch, res.ReleaseCommitSHA, readEnv); ffErr != nil {
		res.HostSyncWarning = ffErr.Error()
		rec.ErrorDetail = "host_sync_warning: " + gate.ScrubSecrets(ffErr.Error(), e.Cfg.CollectSecretValues())
	}
	rec.State = store.PRReleaseStateVerified
	if rec.ReleaseID != "" && e.Store != nil {
		_, _ = e.Store.UpsertReleaseRecord(*rec, e.nowMs())
	}
	_ = appendAcceptedConsiderInbox(repo.Path, e.Cfg.Daemon.StateDir, wf, scriptEnv)
	return *res, nil
}

// withWriteGitEnv creates an isolated GIT_ASKPASS environment ONLY for the duration of fn
// (single network fetch/push) and immediately wipes the temporary askpass script before returning
// so no Write PAT plaintext ever exists on disk while repository scripts execute.
func (e *Engine) withWriteGitEnv(writeToken string, fn func(env []string) error) error {
	netEnv, cleanup, err := worktree.IsolatedGitEnv(e.gitEnvBase(), writeToken, false)
	if err != nil {
		return err
	}
	defer cleanup()
	return fn(netEnv)
}

func (e *Engine) githubClient(repo config.RepoTargetConfig, writeToken string) *GitHubClient {
	if e.GitHub != nil {
		return e.GitHub
	}
	return NewGitHubClient(repo.PRPoll.APIBaseURL, writeToken, e.Cfg.Network.ProxyConfig())
}

func (e *Engine) gitEnvBase() []string {
	if len(e.GitEnvBase) > 0 {
		return e.GitEnvBase
	}
	return os.Environ()
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Engine) nowMs() int64 {
	return e.now().UnixMilli()
}

func runGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func hasGitRemote(ctx context.Context, repoPath string, env []string, name string) bool {
	_, err := runGit(ctx, repoPath, env, "remote", "get-url", name)
	return err == nil
}

func runShellInDir(ctx context.Context, dir string, env []string, command string) error {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := strings.TrimSpace(string(out))
		if len(tail) > 1200 {
			tail = tail[len(tail)-1200:]
		}
		return fmt.Errorf("command %q failed: %w\n%s", command, err, tail)
	}
	return nil
}

func cleanupReleaseWorktree(repoPath, wtDir string, env []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = runGit(ctx, repoPath, env, "worktree", "unlock", wtDir)
	_, _ = runGit(ctx, repoPath, env, "worktree", "remove", "--force", "--force", wtDir)
	_ = os.RemoveAll(wtDir)
	_, _ = runGit(ctx, repoPath, env, "worktree", "prune")
}

func checkOtherWorktreesForBranch(ctx context.Context, repoPath, branch string, env []string) error {
	wantRef := "refs/heads/" + branch
	wtList, wErr := runGit(ctx, repoPath, env, "worktree", "list", "--porcelain")
	if wErr != nil {
		return fmt.Errorf("inspect worktrees before advancing %s: %w", branch, wErr)
	}
	canonicalRepo := filepath.Clean(repoPath)
	if resolved, rErr := filepath.EvalSymlinks(canonicalRepo); rErr == nil {
		canonicalRepo = resolved
	}
	var curWTPath string
	for _, rawLine := range strings.Split(wtList, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			curWTPath = ""
			continue
		}
		if strings.HasPrefix(line, "worktree ") {
			p := filepath.Clean(strings.TrimSpace(strings.TrimPrefix(line, "worktree ")))
			if resolved, rErr := filepath.EvalSymlinks(p); rErr == nil {
				p = resolved
			}
			curWTPath = p
			continue
		}
		if line == "branch "+wantRef && curWTPath != "" && curWTPath != canonicalRepo {
			return fmt.Errorf("branch %s is checked out in another worktree (%s); refusing fast-forward", branch, curWTPath)
		}
	}
	return nil
}

// ensureHostBranchFastForwardable validates BEFORE any remote push that:
// 1) no other worktree has refs/heads/<branch> checked out, and
// 2) when origin exists, local refs/heads/<branch> is an ancestor of origin/<branch>
// (refusing with ErrHostBranchDiverged if local main has unpushed commits).
func ensureHostBranchFastForwardable(ctx context.Context, repoPath, branch, baseRef string, hasOrigin bool, env []string) error {
	if err := checkOtherWorktreesForBranch(ctx, repoPath, branch, env); err != nil {
		return err
	}
	if !hasOrigin {
		return nil
	}
	wantRef := "refs/heads/" + branch
	localSHA, err := runGit(ctx, repoPath, env, "rev-parse", "--verify", wantRef)
	if err != nil {
		// Local branch does not exist yet (e.g. detached host repo); nothing to diverge.
		return nil
	}
	localSHA = strings.TrimSpace(localSHA)
	remoteSHA, err := runGit(ctx, repoPath, env, "rev-parse", "--verify", baseRef)
	if err != nil {
		return fmt.Errorf("resolve remote base ref %s: %w", baseRef, err)
	}
	remoteSHA = strings.TrimSpace(remoteSHA)
	if localSHA == remoteSHA {
		return nil
	}
	if _, err := runGit(ctx, repoPath, env, "merge-base", "--is-ancestor", localSHA, remoteSHA); err != nil {
		return fmt.Errorf("%w: local %s (%s) is not an ancestor of %s (%s)", ErrHostBranchDiverged, branch, localSHA, baseRef, remoteSHA)
	}
	return nil
}

func fastForwardHostBranch(ctx context.Context, repoPath, branch, targetSHA string, env []string) error {
	// Re-check host cleanliness right before ff-only sync so concurrent user edits are never clobbered.
	if dirty, err := runGit(ctx, repoPath, env, "status", "--porcelain"); err != nil || strings.TrimSpace(dirty) != "" {
		return ErrHostWorkspaceDirty
	}
	if err := checkOtherWorktreesForBranch(ctx, repoPath, branch, env); err != nil {
		return err
	}
	wantRef := "refs/heads/" + branch
	curBranch, err := runGit(ctx, repoPath, env, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(curBranch) == branch {
		_, err = runGit(ctx, repoPath, env, "merge", "--ff-only", targetSHA)
		return err
	}
	oldSHA, err := runGit(ctx, repoPath, env, "rev-parse", "--verify", wantRef)
	if err != nil {
		return err
	}
	oldSHA = strings.TrimSpace(oldSHA)
	if oldSHA == strings.TrimSpace(targetSHA) {
		return nil
	}
	if _, err := runGit(ctx, repoPath, env, "merge-base", "--is-ancestor", oldSHA, targetSHA); err != nil {
		return fmt.Errorf("host branch %s (%s) is not an ancestor of %s; refusing non-fast-forward update-ref", branch, oldSHA, targetSHA)
	}
	_, err = runGit(ctx, repoPath, env, "update-ref", wantRef, targetSHA, oldSHA)
	return err
}

func stripSensitiveEnv(baseEnv, secrets []string) []string {
	redactValues := make(map[string]bool, len(secrets))
	for _, s := range secrets {
		if t := strings.TrimSpace(s); len(t) >= 6 {
			redactValues[t] = true
		}
	}
	out := make([]string, 0, len(baseEnv))
	for _, kv := range baseEnv {
		idx := strings.IndexByte(kv, '=')
		if idx < 0 {
			continue
		}
		key := strings.ToUpper(kv[:idx])
		val := strings.TrimSpace(kv[idx+1:])
		if redactValues[val] ||
			strings.HasPrefix(key, "GH_") || strings.HasPrefix(key, "GITHUB_") || strings.HasPrefix(key, "SSH_") ||
			key == "GIT_ASKPASS" ||
			strings.Contains(key, "TOKEN") || strings.Contains(key, "SECRET") ||
			strings.Contains(key, "PASSWORD") || strings.Contains(key, "API_KEY") ||
			strings.HasSuffix(key, "_PAT") || key == "PAT" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func collectStagedAssets(dir string, globs []string) ([]string, error) {
	cleanDir := filepath.Clean(dir)
	if resolved, err := filepath.EvalSymlinks(cleanDir); err == nil {
		cleanDir = resolved
	}
	validateRegularNoSymlink := func(candidate string) error {
		cleanM := filepath.Clean(candidate)
		if !strings.HasPrefix(cleanM, cleanDir+string(filepath.Separator)) {
			return fmt.Errorf("staged asset %q escapes staging dir %q", candidate, cleanDir)
		}
		rel, err := filepath.Rel(cleanDir, cleanM)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("staged asset %q escapes staging dir", candidate)
		}
		// Reject any symlink component anywhere in the relative path (prevents symlinked dir/file exfiltration).
		cur := cleanDir
		parts := strings.Split(rel, string(filepath.Separator))
		for i, part := range parts {
			cur = filepath.Join(cur, part)
			info, stErr := os.Lstat(cur)
			if stErr != nil {
				return fmt.Errorf("lstat staged asset %q: %w", cur, stErr)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing symlink in staged release assets: %q", cur)
			}
			if i == len(parts)-1 && !info.Mode().IsRegular() {
				return fmt.Errorf("staged release asset %q is not a regular file", cur)
			}
		}
		return nil
	}

	seen := make(map[string]bool)
	var files []string
	if len(globs) > 0 {
		for _, g := range globs {
			g = strings.TrimSpace(g)
			if g == "" || filepath.IsAbs(g) || strings.Contains(g, "..") {
				return nil, fmt.Errorf("invalid assets_glob pattern %q (must stay relative to staging dir)", g)
			}
			matches, err := filepath.Glob(filepath.Join(cleanDir, g))
			if err != nil {
				return nil, err
			}
			for _, m := range matches {
				cleanM := filepath.Clean(m)
				if info, stErr := os.Lstat(cleanM); stErr == nil && info.IsDir() {
					continue
				}
				if err := validateRegularNoSymlink(cleanM); err != nil {
					return nil, err
				}
				if !seen[cleanM] {
					seen[cleanM] = true
					files = append(files, cleanM)
				}
			}
		}
	} else {
		entries, err := os.ReadDir(cleanDir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			p := filepath.Join(cleanDir, e.Name())
			info, stErr := os.Lstat(p)
			if stErr != nil {
				return nil, stErr
			}
			if info.IsDir() {
				continue
			}
			if err := validateRegularNoSymlink(p); err != nil {
				return nil, err
			}
			files = append(files, p)
		}
	}
	sort.Strings(files)
	return files, nil
}

func sha256File(p string) (string, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("refusing to hash non-regular file %q", p)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func appendAcceptedConsiderInbox(repoPath, stateDir string, wf store.PRWorkflow, env []string) error {
	raw := strings.TrimSpace(wf.WaiverDecisionJSON)
	if raw == "" {
		return nil
	}
	var parsed struct {
		Actor         string   `json:"actor"`
		ConsiderInbox []string `json:"consider_inbox"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil || len(parsed.ConsiderInbox) == 0 {
		return nil
	}
	// Only write inside repoPath/.agents/notes/inbox.md if git ignores it (so we NEVER dirty
	// the host workspace for subsequent releases); otherwise store under stateDir/accepted-inbox/.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var inboxPath string
	if _, err := runGit(ctx, repoPath, env, "check-ignore", "-q", ".agents/notes/inbox.md"); err == nil {
		notesDir := filepath.Join(repoPath, ".agents", "notes")
		if err := os.MkdirAll(notesDir, 0o755); err != nil {
			return err
		}
		inboxPath = filepath.Join(notesDir, "inbox.md")
	} else {
		if strings.TrimSpace(stateDir) == "" {
			return errors.New("state_dir is empty; refusing relative accepted-inbox fallback")
		}
		fallbackDir := filepath.Join(stateDir, "accepted-inbox")
		if err := os.MkdirAll(fallbackDir, 0o700); err != nil {
			return err
		}
		inboxPath = filepath.Join(fallbackDir, sanitizePathSeg(wf.RepoID)+".md")
	}
	f, err := os.OpenFile(inboxPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "\n## %s — PR #%d accepted consider items (actor: %s)\n\n",
		time.Now().UTC().Format("2006-01-02"), wf.PRNumber, parsed.Actor)
	for _, item := range parsed.ConsiderInbox {
		if t := strings.TrimSpace(item); t != "" {
			b.WriteString("- " + t + "\n")
		}
	}
	_, err = f.WriteString(b.String())
	return err
}

// WorktreesDirForRepo returns the isolated release worktrees directory for a repository.
func WorktreesDirForRepo(stateDir, repoID string) string {
	return filepath.Join(stateDir, "release-worktrees", sanitizePathSeg(repoID))
}

func sanitizePathSeg(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

func shellQuoteRelease(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
