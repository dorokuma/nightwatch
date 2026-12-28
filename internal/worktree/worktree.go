package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Workspace struct {
	RepoPath      string
	RunID         string
	WorktreePath  string
	HiddenRef     string
	BaseBranch    string
	BaseCommitSHA string
	TmpDir        string
	LogDir        string
}

type PrepareSpec struct {
	RepoPath       string
	WorktreesRoot  string
	RunID          string
	Branch         string
	BaseCommitSHA  string
	SetupCmd       string
	PassthroughEnv []string
	ReuseIfPresent bool
}

type CommitMeta struct {
	RunID         string
	CorrelationID string
	HopCount      int
	Summary       string
}

type DiffStats struct {
	ChangedFiles    int
	AddedLines      int
	DeletedLines    int
	TouchedPaths    []string
	TouchedSymlinks []string
}

type CandidateSnapshot struct {
	CommitSHA   string
	TreeOID     string
	UnifiedDiff string
	PatchSHA256 string
	Stats       DiffStats
}

type ExecResult struct {
	Stdout     string
	Stderr     string
	Combined   string
	ExitCode   int
	DurationMs int64
	TimedOut   bool
}

var ErrTargetBranchDrifted = errors.New("target branch moved concurrently before apply")

type ApplySpec struct {
	RepoPath          string
	TargetBranch      string
	BaseCommitSHA     string
	ExpectedTargetSHA string // Optional CAS guard: if set, ApplyZeroTouch refuses to land if target branch HEAD != ExpectedTargetSHA
	PatchCommitSHA    string
	PatchDiff         string
	RunID             string
	Summary           string
	CorrelationID     string
	HopCount          int
}

type ApplyResult struct {
	Strategy       string // "atomic_update_ref" | "checked_out_ff_only" | "fallback_branch_conflict" | "fallback_branch_dirty_overlap"
	PreApplyRefSHA string // Exact target branch SHA observed inside repo mutex right before advancing
	AppliedCommit  string
	FallbackBranch string
	Detail         string
}

type Manager struct {
	repoLocks sync.Map // map[absRepoPath]*sync.Mutex
	inFlight  sync.Map // map[cleanWorktreePath]struct{} — protects live prepares & ephemeral worktrees from ReconcileOrphans
}

func NewManager() *Manager {
	return &Manager{}
}

func (m *Manager) lockRepo(repoPath string) func() {
	abs, err := filepath.Abs(repoPath)
	if err != nil {
		abs = filepath.Clean(repoPath)
	}
	v, _ := m.repoLocks.LoadOrStore(abs, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (m *Manager) ResolveHeadSHA(ctx context.Context, repoPath, branch string) (string, error) {
	ref := "HEAD"
	if strings.TrimSpace(branch) != "" {
		candidate := "refs/heads/" + strings.TrimSpace(branch)
		if out, err := runGit(ctx, repoPath, nil, "rev-parse", "--verify", candidate); err == nil && out != "" {
			return out, nil
		}
	}
	return runGit(ctx, repoPath, nil, "rev-parse", "--verify", ref)
}

func (m *Manager) Prepare(ctx context.Context, spec PrepareSpec) (*Workspace, error) {
	repoPath, err := filepath.Abs(spec.RepoPath)
	if err != nil {
		return nil, err
	}
	wtRoot, err := filepath.Abs(spec.WorktreesRoot)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(wtRoot, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir worktrees root: %w", err)
	}

	branch := strings.TrimSpace(spec.Branch)
	if branch == "" {
		branch = "main"
	}

	unlock := m.lockRepo(repoPath)
	baseSHA := strings.TrimSpace(spec.BaseCommitSHA)
	if baseSHA == "" {
		baseSHA, err = m.ResolveHeadSHA(ctx, repoPath, branch)
		if err != nil {
			unlock()
			return nil, fmt.Errorf("resolve base commit sha: %w", err)
		}
	} else {
		resolved, revErr := runGit(ctx, repoPath, nil, "rev-parse", "--verify", baseSHA+"^{commit}")
		if revErr != nil {
			unlock()
			return nil, fmt.Errorf("invalid base commit %q: %w", baseSHA, revErr)
		}
		baseSHA = resolved
	}

	wtPath := filepath.Join(wtRoot, spec.RunID)
	m.inFlight.Store(filepath.Clean(wtPath), struct{}{})
	defer m.inFlight.Delete(filepath.Clean(wtPath))
	hiddenRef := "refs/nightwatch/runs/" + spec.RunID
	ws := &Workspace{
		RepoPath:      repoPath,
		RunID:         spec.RunID,
		WorktreePath:  wtPath,
		HiddenRef:     hiddenRef,
		BaseBranch:    branch,
		BaseCommitSHA: baseSHA,
		TmpDir:        filepath.Join(wtPath, ".nw-tmp"),
		LogDir:        filepath.Join(wtPath, ".nw-logs"),
	}

	reuseValid := false
	if st, statErr := os.Stat(wtPath); statErr == nil && st.IsDir() {
		if _, gitErr := runGit(ctx, wtPath, nil, "rev-parse", "--is-inside-work-tree"); gitErr == nil {
			reuseValid = true
		} else {
			_ = os.RemoveAll(wtPath)
			_, _ = runGit(ctx, repoPath, nil, "worktree", "prune", "--expire", "now")
		}
	}

	if !reuseValid {
		if _, err := runGit(ctx, repoPath, nil, "worktree", "add", "--detach", wtPath, baseSHA); err != nil {
			unlock()
			return nil, fmt.Errorf("git worktree add --detach: %w", err)
		}
		_, _ = runGit(ctx, repoPath, nil, "worktree", "lock", "--reason", fmt.Sprintf("nightwatch:run=%s", spec.RunID), wtPath)
		if _, err := runGit(ctx, repoPath, nil, "update-ref", hiddenRef, baseSHA); err != nil {
			unlock()
			return nil, fmt.Errorf("pin hidden ref %s: %w", hiddenRef, err)
		}
	} else if !spec.ReuseIfPresent {
		_, _ = runGit(ctx, wtPath, nil, "reset", "--hard", baseSHA)
		_, _ = runGit(ctx, wtPath, nil, "clean", "-fd", "-e", ".nw-tmp", "-e", ".nw-logs")
	}
	unlock()

	if err := os.MkdirAll(ws.TmpDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(ws.LogDir, 0o700); err != nil {
		return nil, err
	}

	if strings.TrimSpace(spec.SetupCmd) != "" && (!reuseValid || !spec.ReuseIfPresent) {
		res, execErr := ExecInProcessGroup(ctx, wtPath, IsolatedEnv(os.Environ(), ws.TmpDir, nil, spec.PassthroughEnv...), spec.SetupCmd)
		if execErr != nil || res.ExitCode != 0 {
			return nil, fmt.Errorf("worktree setup_cmd failed (exit=%d): %s", res.ExitCode, strings.TrimSpace(res.Combined))
		}
	}
	return ws, nil
}

// InspectWorkingChanges returns all modified, deleted, untracked, or newly-created ignored paths
// (excluding .nw-tmp / .nw-logs) relative to ws.BaseCommitSHA using NUL-delimited unquoted git output,
// and blocks untracked symlinks via os.Lstat so host files cannot be exfiltrated into diffs.
func (m *Manager) InspectWorkingChanges(ctx context.Context, ws *Workspace) (touchedPaths []string, unifiedDiff string, stats DiffStats, err error) {
	seen := make(map[string]bool)
	var symlinks []string

	// 1. Committed/staged/unstaged tracked changes vs BaseCommitSHA (NUL-delimited, unquoted)
	nameStatusOut, err := runGitRaw(ctx, ws.WorktreePath, nil, "diff", "--name-only", "-z", ws.BaseCommitSHA)
	if err != nil {
		return nil, "", DiffStats{}, err
	}
	for _, p := range splitNUL(nameStatusOut) {
		if p != "" && !isInternalScratch(p) && !seen[p] {
			seen[p] = true
			touchedPaths = append(touchedPaths, p)
			if fi, lErr := os.Lstat(filepath.Join(ws.WorktreePath, p)); lErr == nil && fi.Mode()&os.ModeSymlink != 0 {
				symlinks = append(symlinks, p)
			}
		}
	}

	// 2. Untracked files (NUL-delimited, unquoted)
	untrackedOut, err := runGitRaw(ctx, ws.WorktreePath, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, "", DiffStats{}, err
	}
	var untracked []string
	for _, p := range splitNUL(untrackedOut) {
		if p != "" && !isInternalScratch(p) {
			untracked = append(untracked, p)
			if !seen[p] {
				seen[p] = true
				touchedPaths = append(touchedPaths, p)
			}
		}
	}

	// 3. Newly created ignored files (e.g., `.env` listed in .gitignore) so Pre-Gate catches them before VerifyCmd runs!
	ignoredOut, _ := runGitRaw(ctx, ws.WorktreePath, nil, "status", "--porcelain=v1", "-z", "--ignored=matching", "-uall")
	for _, rec := range splitNUL(ignoredOut) {
		if len(rec) >= 4 && strings.HasPrefix(rec, "!! ") {
			p := rec[3:]
			if p != "" && !isInternalScratch(p) && !seen[p] {
				seen[p] = true
				touchedPaths = append(touchedPaths, p)
				if fi, lErr := os.Lstat(filepath.Join(ws.WorktreePath, p)); lErr == nil && fi.Mode()&os.ModeSymlink != 0 {
					symlinks = append(symlinks, p)
				}
			}
		}
	}

	var diffBuf strings.Builder
	trackedDiff, err := runGitRaw(ctx, ws.WorktreePath, nil, "diff", "--no-ext-diff", "--unified=3", ws.BaseCommitSHA, "--", ".")
	if err != nil {
		return nil, "", DiffStats{}, err
	}
	diffBuf.WriteString(trackedDiff)

	numstatOut, _ := runGit(ctx, ws.WorktreePath, nil, "diff", "--numstat", ws.BaseCommitSHA, "--", ".")
	added, deleted := parseNumstat(numstatOut)

	for _, u := range untracked {
		absU := filepath.Join(ws.WorktreePath, u)
		fi, lErr := os.Lstat(absU)
		if lErr != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			symlinks = append(symlinks, u)
			continue
		}
		if fi.IsDir() || fi.Size() > 512*1024 {
			continue
		}
		content, readErr := os.ReadFile(absU)
		if readErr != nil {
			continue
		}
		lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
		if len(content) == 0 {
			lines = nil
		}
		added += len(lines)
		fmt.Fprintf(&diffBuf, "\ndiff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", u, u, u, len(lines))
		for _, l := range lines {
			diffBuf.WriteByte('+')
			diffBuf.WriteString(l)
			diffBuf.WriteByte('\n')
		}
	}

	stats = DiffStats{
		ChangedFiles:    len(touchedPaths),
		AddedLines:      added,
		DeletedLines:    deleted,
		TouchedPaths:    touchedPaths,
		TouchedSymlinks: symlinks,
	}
	return touchedPaths, strings.TrimSpace(diffBuf.String()), stats, nil
}

func (m *Manager) ResetToBase(ctx context.Context, ws *Workspace) error {
	if _, err := runGit(ctx, ws.WorktreePath, nil, "reset", "--hard", ws.BaseCommitSHA); err != nil {
		return err
	}
	_, err := runGit(ctx, ws.WorktreePath, nil, "clean", "-fd", "-e", ".nw-tmp", "-e", ".nw-logs")
	return err
}

// CommitVerifiedCandidate squashes/commits the verified workspace edits on top of BaseCommitSHA
// with Nightwatch provenance trailers (Anti-Loop L2 & L3) and updates refs/nightwatch/runs/<run_id>.
func (m *Manager) CommitVerifiedCandidate(ctx context.Context, ws *Workspace, meta CommitMeta) (CandidateSnapshot, error) {
	// Ensure any intermediate commits made by an inner CLI engine (like Aider) are collapsed cleanly onto BaseCommitSHA
	currentHead, err := runGit(ctx, ws.WorktreePath, nil, "rev-parse", "HEAD")
	if err != nil {
		return CandidateSnapshot{}, err
	}
	if currentHead != ws.BaseCommitSHA {
		// Verify BaseCommitSHA is still ancestor of HEAD (Invariant: no history rewrite!)
		if _, mbErr := runGit(ctx, ws.WorktreePath, nil, "merge-base", "--is-ancestor", ws.BaseCommitSHA, currentHead); mbErr != nil {
			return CandidateSnapshot{}, errors.New("tamper detected: worktree HEAD rewrote base commit lineage")
		}
		if _, err := runGit(ctx, ws.WorktreePath, nil, "reset", "--soft", ws.BaseCommitSHA); err != nil {
			return CandidateSnapshot{}, err
		}
	}

	if _, err := runGit(ctx, ws.WorktreePath, nil, "add", "-A", "--", "."); err != nil {
		return CandidateSnapshot{}, err
	}
	// Never stage Nightwatch internal scratch dirs
	_, _ = runGit(ctx, ws.WorktreePath, nil, "reset", "-q", "HEAD", "--", ".nw-tmp", ".nw-logs")

	touched, _, _, err := m.InspectWorkingChanges(ctx, ws)
	if err != nil {
		return CandidateSnapshot{}, err
	}
	if len(touched) == 0 {
		return CandidateSnapshot{}, errors.New("no file changes produced in isolated worktree")
	}

	summary := strings.TrimSpace(meta.Summary)
	if summary == "" {
		summary = "fix: automated patch verified by nightwatch"
	}
	if idx := strings.IndexByte(summary, '\n'); idx >= 0 {
		summary = strings.TrimSpace(summary[:idx])
	}
	hop := meta.HopCount
	if hop <= 0 {
		hop = 1
	}
	commitMsg := fmt.Sprintf(
		"%s\n\nAutomated minimal patch verified by Nightwatch deterministic gate.\n\nGenerated-By: nightwatch/v0.1\nX-Nightwatch-Run-ID: %s\nX-Nightwatch-Correlation-ID: %s\nX-Nightwatch-Hop: %d\n",
		summary, meta.RunID, meta.CorrelationID, hop,
	)

	botEnv := map[string]string{
		"GIT_AUTHOR_NAME":     "nightwatch[bot]",
		"GIT_AUTHOR_EMAIL":    "nightwatch-bot@users.noreply.localhost",
		"GIT_COMMITTER_NAME":  "nightwatch[bot]",
		"GIT_COMMITTER_EMAIL": "nightwatch-bot@users.noreply.localhost",
	}
	if _, err := runGit(ctx, ws.WorktreePath, botEnv, "commit", "--no-gpg-sign", "-m", commitMsg); err != nil {
		return CandidateSnapshot{}, fmt.Errorf("commit verified candidate: %w", err)
	}

	commitSHA, err := runGit(ctx, ws.WorktreePath, nil, "rev-parse", "HEAD")
	if err != nil {
		return CandidateSnapshot{}, err
	}
	treeOID, err := runGit(ctx, ws.WorktreePath, nil, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return CandidateSnapshot{}, err
	}
	diffText, err := runGitRaw(ctx, ws.WorktreePath, nil, "diff", "--no-ext-diff", "--unified=3", ws.BaseCommitSHA, commitSHA)
	if err != nil {
		return CandidateSnapshot{}, err
	}
	numstatOut, _ := runGit(ctx, ws.WorktreePath, nil, "diff", "--numstat", ws.BaseCommitSHA, commitSHA)
	added, deleted := parseNumstat(numstatOut)
	namesOut, _ := runGit(ctx, ws.WorktreePath, nil, "diff", "--name-only", ws.BaseCommitSHA, commitSHA)
	var files []string
	for _, f := range strings.Split(namesOut, "\n") {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			files = append(files, trimmed)
		}
	}

	unlock := m.lockRepo(ws.RepoPath)
	_, pinErr := runGit(ctx, ws.RepoPath, nil, "update-ref", ws.HiddenRef, commitSHA)
	unlock()
	if pinErr != nil {
		return CandidateSnapshot{}, pinErr
	}

	sum := sha256.Sum256([]byte(diffText))
	return CandidateSnapshot{
		CommitSHA:   commitSHA,
		TreeOID:     treeOID,
		UnifiedDiff: strings.TrimSpace(diffText),
		PatchSHA256: hex.EncodeToString(sum[:]),
		Stats: DiffStats{
			ChangedFiles: len(files),
			AddedLines:   added,
			DeletedLines: deleted,
			TouchedPaths: files,
		},
	}, nil
}

func (m *Manager) Teardown(ctx context.Context, repoPath, runID, wtPath string, deleteHiddenRef bool) error {
	unlock := m.lockRepo(repoPath)
	defer unlock()

	if wtPath != "" {
		_, _ = runGit(ctx, repoPath, nil, "worktree", "unlock", wtPath)
		if _, err := runGit(ctx, repoPath, nil, "worktree", "remove", "--force", "--force", wtPath); err != nil {
			_ = os.RemoveAll(wtPath)
			_, _ = runGit(ctx, repoPath, nil, "worktree", "prune", "--expire", "now")
		}
	}
	if deleteHiddenRef && runID != "" {
		_, _ = runGit(ctx, repoPath, nil, "update-ref", "-d", "refs/nightwatch/runs/"+runID)
	}
	return nil
}

// ReconcileOrphans compares `git worktree list --porcelain` against activeRunIDs in SQLite
// and removes any zombie worktrees left over from crashes.
func (m *Manager) ReconcileOrphans(ctx context.Context, repoPath, worktreesRoot string, activeRunIDs map[string]bool) ([]string, error) {
	absRoot, err := filepath.Abs(worktreesRoot)
	if err != nil {
		return nil, err
	}
	unlock := m.lockRepo(repoPath)
	porcelain, err := runGitRaw(ctx, repoPath, nil, "worktree", "list", "--porcelain")
	unlock()
	if err != nil {
		return nil, err
	}

	var pruned []string
	for _, entry := range parseWorktreePorcelain(porcelain) {
		cleanWT := filepath.Clean(entry.Path)
		if !strings.HasPrefix(cleanWT, absRoot+string(filepath.Separator)) {
			continue
		}
		if _, live := m.inFlight.Load(cleanWT); live {
			continue
		}
		runID := filepath.Base(cleanWT)
		if strings.HasPrefix(runID, "ephemeral-") || activeRunIDs[runID] {
			continue
		}
		_ = m.Teardown(ctx, repoPath, runID, cleanWT, true)
		pruned = append(pruned, runID)
	}
	return pruned, nil
}

// ApplyZeroTouch applies an approved patch without corrupting the developer's main working tree or active index:
// 1. Pre-checks three-way merge conflicts in memory via `git merge-tree --write-tree`.
// 2. Checks `git worktree list --porcelain` to determine if TargetBranch is checked out in the main working tree:
//   - Not checked out -> pure atomic `git update-ref` (zero main directory touch).
//   - Checked out -> checks dirty/staged files in main working tree; if zero intersection with patch files, runs `--ff-only`;
//     if dirty files overlap or code conflicts exist, safely materializes `refs/heads/nightwatch/fix-<short_id>`.
func (m *Manager) ApplyZeroTouch(ctx context.Context, spec ApplySpec) (ApplyResult, error) {
	repoPath, err := filepath.Abs(spec.RepoPath)
	if err != nil {
		return ApplyResult{}, err
	}
	targetBranch := strings.TrimSpace(spec.TargetBranch)
	if targetBranch == "" {
		targetBranch = "main"
	}
	targetRef := "refs/heads/" + targetBranch
	shortID := shortRunSlug(spec.RunID)
	fallbackBranch := "nightwatch/fix-" + shortID

	unlock := m.lockRepo(repoPath)
	defer unlock()

	patchSHA := strings.TrimSpace(spec.PatchCommitSHA)
	if patchSHA == "" || !commitExists(ctx, repoPath, patchSHA) {
		// Reconstruct commit object from persisted SQLite PatchDiff if git object was pruned!
		if strings.TrimSpace(spec.PatchDiff) == "" {
			return ApplyResult{}, errors.New("neither patch commit object nor patch diff snapshot available")
		}
		rebuilt, rebuildErr := reconstructCommitFromDiff(ctx, repoPath, spec)
		if rebuildErr != nil {
			return ApplyResult{}, fmt.Errorf("reconstruct patch commit from diff snapshot: %w", rebuildErr)
		}
		patchSHA = rebuilt
	}

	targetSHA, err := runGit(ctx, repoPath, nil, "rev-parse", "--verify", targetRef)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("resolve target branch %s: %w", targetRef, err)
	}
	if exp := strings.TrimSpace(spec.ExpectedTargetSHA); exp != "" && targetSHA != exp {
		return ApplyResult{PreApplyRefSHA: targetSHA}, fmt.Errorf("%w: expected %s=%s, actual=%s", ErrTargetBranchDrifted, targetBranch, shortSHA(exp), shortSHA(targetSHA))
	}

	// Fast idempotency check: already applied?
	if _, ancErr := runGit(ctx, repoPath, nil, "merge-base", "--is-ancestor", patchSHA, targetSHA); ancErr == nil {
		return ApplyResult{
			Strategy:       "already_applied",
			PreApplyRefSHA: targetSHA,
			AppliedCommit:  targetSHA,
			Detail:         fmt.Sprintf("patch %s is already an ancestor of %s", shortSHA(patchSHA), targetBranch),
		}, nil
	}

	// Zero-worktree in-memory three-way conflict check (`git merge-tree --write-tree`)
	mergeArgs := []string{"merge-tree", "--write-tree"}
	if base := strings.TrimSpace(spec.BaseCommitSHA); base != "" && commitExists(ctx, repoPath, base) {
		mergeArgs = append(mergeArgs, "--merge-base="+base)
	}
	mergeArgs = append(mergeArgs, targetSHA, patchSHA)
	mergedTreeOut, mergeErr := runGit(ctx, repoPath, nil, mergeArgs...)
	if mergeErr != nil {
		// git merge-tree exits 1 strictly on merge conflict; any other exit code (e.g. 128/129 tool/repo error)
		// MUST return an error directly instead of silently materializing a fallback branch!
		if !isGitExitCode(mergeErr, 1) {
			return ApplyResult{PreApplyRefSHA: targetSHA}, fmt.Errorf("git merge-tree failed: %w", mergeErr)
		}
		// Conflict detected! Materialize fallback visible branch cleanly without touching main worktree.
		if _, refErr := runGit(ctx, repoPath, nil, "update-ref", "refs/heads/"+fallbackBranch, patchSHA); refErr != nil {
			return ApplyResult{}, refErr
		}
		return ApplyResult{
			Strategy:       "fallback_branch_conflict",
			PreApplyRefSHA: targetSHA,
			AppliedCommit:  patchSHA,
			FallbackBranch: fallbackBranch,
			Detail:         fmt.Sprintf("merge conflict with latest %s; materialized clean branch %s instead of touching main working tree", targetBranch, fallbackBranch),
		}, nil
	}
	mergedTreeOID := strings.Fields(mergedTreeOut)[0]

	// Determine the fast-forwardable commit to advance targetBranch to:
	// - If targetSHA == BaseCommitSHA (or targetSHA is direct parent of patchSHA), patchSHA itself is fast-forward!
	// - Otherwise targetBranch moved forward cleanly without conflict: synthesize a linear commit on top of targetSHA with mergedTreeOID!
	ffCommitSHA := patchSHA
	if _, isFF := runGit(ctx, repoPath, nil, "merge-base", "--is-ancestor", targetSHA, patchSHA); isFF != nil {
		msg, _ := runGitRaw(ctx, repoPath, nil, "log", "-1", "--format=%B", patchSHA)
		if strings.TrimSpace(msg) == "" {
			msg = fmt.Sprintf("fix: nightwatch verified patch (%s)\n\nX-Nightwatch-Run-ID: %s\n", shortID, spec.RunID)
		}
		botEnv := map[string]string{
			"GIT_AUTHOR_NAME":     "nightwatch[bot]",
			"GIT_AUTHOR_EMAIL":    "nightwatch-bot@users.noreply.localhost",
			"GIT_COMMITTER_NAME":  "nightwatch[bot]",
			"GIT_COMMITTER_EMAIL": "nightwatch-bot@users.noreply.localhost",
		}
		newSHA, ctErr := runGitWithStdin(ctx, repoPath, botEnv, msg, "commit-tree", mergedTreeOID, "-p", targetSHA)
		if ctErr != nil {
			return ApplyResult{}, fmt.Errorf("synthesize fast-forward commit-tree: %w", ctErr)
		}
		ffCommitSHA = strings.TrimSpace(newSHA)
	}

	// Check whether targetBranch is currently checked out in ANY worktree (specifically the main working tree!)
	porcelain, err := runGitRaw(ctx, repoPath, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return ApplyResult{}, err
	}
	checkedOutWorktree := ""
	for _, wt := range parseWorktreePorcelain(porcelain) {
		if wt.BranchRef == targetRef {
			checkedOutWorktree = wt.Path
			break
		}
	}

	// Path A: targetBranch is NOT checked out anywhere -> pure atomic CAS `git update-ref`!
	if checkedOutWorktree == "" {
		if _, err := runGit(ctx, repoPath, nil, "update-ref", targetRef, ffCommitSHA, targetSHA); err != nil {
			return ApplyResult{}, fmt.Errorf("atomic update-ref %s: %w", targetRef, err)
		}
		return ApplyResult{
			Strategy:       "atomic_update_ref",
			PreApplyRefSHA: targetSHA,
			AppliedCommit:  ffCommitSHA,
			Detail:         fmt.Sprintf("atomically advanced %s -> %s via update-ref (main worktree untouched)", targetBranch, shortSHA(ffCommitSHA)),
		}, nil
	}

	// Path B: targetBranch IS checked out at checkedOutWorktree!
	// NEVER call update-ref directly (it would desynchronize .git/index). Check dirty-file overlap first!
	overlapping, overlapErr := checkDirtyOverlap(ctx, repoPath, checkedOutWorktree, targetSHA, ffCommitSHA)
	if overlapErr != nil {
		return ApplyResult{}, fmt.Errorf("check dirty worktree overlap: %w", overlapErr)
	}

	if len(overlapping) > 0 {
		// Protect developer's unsaved/uncommitted dirty buffer! Materialize fallback branch instead.
		if _, refErr := runGit(ctx, repoPath, nil, "update-ref", "refs/heads/"+fallbackBranch, ffCommitSHA); refErr != nil {
			return ApplyResult{}, refErr
		}
		return ApplyResult{
			Strategy:       "fallback_branch_dirty_overlap",
			PreApplyRefSHA: targetSHA,
			AppliedCommit:  ffCommitSHA,
			FallbackBranch: fallbackBranch,
			Detail:         fmt.Sprintf("protected dirty main worktree files (%s); materialized %s instead", strings.Join(overlapping, ", "), fallbackBranch),
		}, nil
	}

	// Zero dirty overlap: `git merge --ff-only` updates ONLY patchSet files and keeps index synchronized!
	if _, err := runGit(ctx, checkedOutWorktree, nil, "merge", "--ff-only", ffCommitSHA); err != nil {
		// Defensive fallback if concurrent edit occurred milliseconds ago
		if _, refErr := runGit(ctx, repoPath, nil, "update-ref", "refs/heads/"+fallbackBranch, ffCommitSHA); refErr != nil {
			return ApplyResult{}, fmt.Errorf("ff-only declined (%v) and fallback ref failed: %w", err, refErr)
		}
		return ApplyResult{
			Strategy:       "fallback_branch_dirty_overlap",
			PreApplyRefSHA: targetSHA,
			AppliedCommit:  ffCommitSHA,
			FallbackBranch: fallbackBranch,
			Detail:         fmt.Sprintf("ff-only declined (%v); materialized %s safely", err, fallbackBranch),
		}, nil
	}

	return ApplyResult{
		Strategy:       "checked_out_ff_only",
		PreApplyRefSHA: targetSHA,
		AppliedCommit:  ffCommitSHA,
		Detail:         fmt.Sprintf("fast-forwarded checked-out %s -> %s (0 dirty file overlaps)", targetBranch, shortSHA(ffCommitSHA)),
	}, nil
}

// ExecInProcessGroup runs a shell command in its own Unix process group (setpgid), closes interactive stdin,
// and performs graceful cascade termination (SIGTERM -> 1.5s -> SIGKILL to -pgid) upon context cancellation/timeout.
func ExecInProcessGroup(ctx context.Context, dir string, env []string, shellCmd string) (ExecResult, error) {
	return ExecArgsWithStdinInProcessGroup(ctx, dir, env, nil, "bash", "-c", shellCmd)
}

// ExecArgsInProcessGroup executes binary directly with explicit argv (zero shell interpolation, zero ARG_MAX $(cat) hacks).
func ExecArgsInProcessGroup(ctx context.Context, dir string, env []string, binary string, args ...string) (ExecResult, error) {
	return ExecArgsWithStdinInProcessGroup(ctx, dir, env, nil, binary, args...)
}

func ExecArgsWithStdinInProcessGroup(ctx context.Context, dir string, env []string, stdin []byte, binary string, args ...string) (ExecResult, error) {
	start := time.Now()
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	} else {
		cmd.Stdin = nil
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stdoutBuf, stderrBuf, combinedBuf bytes.Buffer
	var mu sync.Mutex
	cmd.Stdout = writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		stdoutBuf.Write(p)
		combinedBuf.Write(p)
		return len(p), nil
	})
	cmd.Stderr = writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		stderrBuf.Write(p)
		combinedBuf.Write(p)
		return len(p), nil
	})

	if err := cmd.Start(); err != nil {
		return ExecResult{ExitCode: -1, DurationMs: time.Since(start).Milliseconds()}, err
	}

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	timedOut := false
	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-ctx.Done():
		timedOut = true
		pgid := cmd.Process.Pid
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
		select {
		case waitErr = <-waitDone:
		case <-time.After(1500 * time.Millisecond):
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
			waitErr = <-waitDone
		}
	}

	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	if timedOut && exitCode == 0 {
		exitCode = 124
	}

	return ExecResult{
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		Combined:   combinedBuf.String(),
		ExitCode:   exitCode,
		DurationMs: time.Since(start).Milliseconds(),
		TimedOut:   timedOut,
	}, nil
}

// IsolatedEnv builds a strict minimal allowlist environment for untrusted repository subprocesses
// (verify_cmd, setup_cmd, pre_command, watchers, and Agent Engines), stripping all host credentials
// (`GITHUB_TOKEN`, `AWS_*`, `SSH_AUTH_SOCK`, `NIGHTWATCH_*`, `*_TOKEN`, `*_SECRET`, `*_KEY`, `*_PASSWORD`).
// Explicit `passthrough` names may be opted in via `worktree.passthrough_env`, except control-plane secrets.
func IsolatedEnv(baseEnv []string, tmpDir string, extra map[string]string, passthrough ...string) []string {
	allowedExact := map[string]bool{
		"PATH":             true,
		"HOME":             true,
		"USER":             true,
		"LOGNAME":          true,
		"SHELL":            true,
		"LANG":             true,
		"TERM":             true,
		"TZ":               true,
		"GOPATH":           true,
		"GOMODCACHE":       true,
		"GOCACHE":          true,
		"GOROOT":           true,
		"GOFLAGS":          true,
		"CGO_ENABLED":      true,
		"CARGO_HOME":       true,
		"RUSTUP_HOME":      true,
		"NODE_PATH":        true,
		"NPM_CONFIG_CACHE": true,
		"PNPM_HOME":        true,
		"VIRTUAL_ENV":      true,
		"PYTHONPATH":       true,
		"HTTP_PROXY":       true,
		"HTTPS_PROXY":      true,
		"NO_PROXY":         true,
		"http_proxy":       true,
		"https_proxy":      true,
		"no_proxy":         true,
		"SSL_CERT_FILE":    true,
		"SSL_CERT_DIR":     true,
		"XDG_CACHE_HOME":   true,
		"XDG_CONFIG_HOME":  true,
	}
	hardBlocked := map[string]bool{
		"TMPDIR":         true,
		"PORT":           true,
		"GIT_DIR":        true,
		"GIT_WORK_TREE":  true,
		"GIT_INDEX_FILE": true,
		"SSH_AUTH_SOCK":  true,
		"SSH_AGENT_PID":  true,
	}
	passSet := make(map[string]bool, len(passthrough))
	for _, name := range passthrough {
		u := strings.ToUpper(strings.TrimSpace(name))
		if u == "" || hardBlocked[u] || strings.HasPrefix(u, "NIGHTWATCH_") {
			continue
		}
		passSet[u] = true
	}

	out := make([]string, 0, len(extra)+24)
	for _, kv := range baseEnv {
		idx := strings.IndexByte(kv, '=')
		if idx <= 0 {
			continue
		}
		key := kv[:idx]
		upper := strings.ToUpper(key)
		if hardBlocked[upper] || strings.HasPrefix(upper, "NIGHTWATCH_") {
			continue
		}
		if allowedExact[key] || allowedExact[upper] || strings.HasPrefix(upper, "LC_") || passSet[upper] {
			out = append(out, kv)
		}
	}
	if tmpDir != "" {
		out = append(out, "TMPDIR="+tmpDir)
	}
	out = append(out, "PORT=0")
	for k, v := range extra {
		out = append(out, k+"="+v)
	}
	return out
}

func splitNUL(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// checkDirtyOverlap compares files changed between fromSHA..toSHA against all dirty/staged/untracked
// files in checkedOutWorktree using NUL-delimited unquoted git output (handles spaces, UTF-8, renames, dirs).
func checkDirtyOverlap(ctx context.Context, repoPath, checkedOutWT, fromSHA, toSHA string) ([]string, error) {
	patchFilesRaw, err := runGitRaw(ctx, repoPath, nil, "diff", "--name-only", "-z", fromSHA, toSHA)
	if err != nil {
		return nil, fmt.Errorf("diff patch file list: %w", err)
	}
	patchSet := make(map[string]bool)
	for _, f := range splitNUL(patchFilesRaw) {
		patchSet[f] = true
	}
	if len(patchSet) == 0 {
		return nil, nil
	}

	statusRaw, err := runGitRaw(ctx, checkedOutWT, nil, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return nil, fmt.Errorf("git status porcelain: %w", err)
	}
	entries := strings.Split(statusRaw, "\x00")
	var overlapping []string
	seen := make(map[string]bool)
	for i := 0; i < len(entries); i++ {
		rec := entries[i]
		if len(rec) < 4 {
			continue
		}
		x, y := rec[0], rec[1]
		p1 := rec[3:]
		if patchSet[p1] && !seen[p1] {
			seen[p1] = true
			overlapping = append(overlapping, p1)
		}
		// In porcelain v1 -z, renames/copies (R or C in X or Y) emit the second path as the next NUL record!
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 < len(entries) {
				i++
				p2 := entries[i]
				if patchSet[p2] && !seen[p2] {
					seen[p2] = true
					overlapping = append(overlapping, p2)
				}
			}
		}
	}
	return overlapping, nil
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

type worktreeEntry struct {
	Path      string
	HeadSHA   string
	BranchRef string
}

func parseWorktreePorcelain(raw string) []worktreeEntry {
	var entries []worktreeEntry
	var cur *worktreeEntry
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			if cur != nil {
				entries = append(entries, *cur)
				cur = nil
			}
			continue
		}
		if strings.HasPrefix(line, "worktree ") {
			if cur != nil {
				entries = append(entries, *cur)
			}
			cur = &worktreeEntry{Path: strings.TrimSpace(strings.TrimPrefix(line, "worktree "))}
		} else if cur != nil && strings.HasPrefix(line, "HEAD ") {
			cur.HeadSHA = strings.TrimSpace(strings.TrimPrefix(line, "HEAD "))
		} else if cur != nil && strings.HasPrefix(line, "branch ") {
			cur.BranchRef = strings.TrimSpace(strings.TrimPrefix(line, "branch "))
		}
	}
	if cur != nil {
		entries = append(entries, *cur)
	}
	return entries
}

func reconstructCommitFromDiff(ctx context.Context, repoPath string, spec ApplySpec) (string, error) {
	tmpWT, err := os.MkdirTemp("", "nightwatch-rebuild-*")
	if err != nil {
		return "", err
	}
	_ = os.RemoveAll(tmpWT)
	defer func() {
		_, _ = runGit(context.Background(), repoPath, nil, "worktree", "remove", "--force", "--force", tmpWT)
		_ = os.RemoveAll(tmpWT)
	}()

	base := spec.BaseCommitSHA
	if base == "" {
		base = "refs/heads/" + spec.TargetBranch
	}
	if _, err := runGit(ctx, repoPath, nil, "worktree", "add", "--detach", tmpWT, base); err != nil {
		return "", err
	}
	diffText := spec.PatchDiff
	if !strings.HasSuffix(diffText, "\n") {
		diffText += "\n"
	}
	if _, err := runGitWithStdin(ctx, tmpWT, nil, diffText, "apply", "--index", "-"); err != nil {
		return "", err
	}
	botEnv := map[string]string{
		"GIT_AUTHOR_NAME":     "nightwatch[bot]",
		"GIT_AUTHOR_EMAIL":    "nightwatch-bot@users.noreply.localhost",
		"GIT_COMMITTER_NAME":  "nightwatch[bot]",
		"GIT_COMMITTER_EMAIL": "nightwatch-bot@users.noreply.localhost",
	}
	msg := fmt.Sprintf("fix: nightwatch verified patch\n\nGenerated-By: nightwatch/v0.1\nX-Nightwatch-Run-ID: %s\n", spec.RunID)
	if _, err := runGit(ctx, tmpWT, botEnv, "commit", "--no-gpg-sign", "-m", msg); err != nil {
		return "", err
	}
	return runGit(ctx, tmpWT, nil, "rev-parse", "HEAD")
}

func commitExists(ctx context.Context, repoPath, sha string) bool {
	_, err := runGit(ctx, repoPath, nil, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

func isInternalScratch(p string) bool {
	norm := strings.ReplaceAll(p, "\\", "/")
	return norm == ".nw-tmp" || strings.HasPrefix(norm, ".nw-tmp/") || norm == ".nw-logs" || strings.HasPrefix(norm, ".nw-logs/")
}

func parseNumstat(raw string) (added int, deleted int) {
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if isInternalScratch(fields[2]) {
			continue
		}
		if a, err := strconv.Atoi(fields[0]); err == nil {
			added += a
		}
		if d, err := strconv.Atoi(fields[1]); err == nil {
			deleted += d
		}
	}
	return added, deleted
}

func shortRunSlug(runID string) string {
	clean := strings.TrimPrefix(runID, "nw_")
	clean = strings.ReplaceAll(clean, "_", "-")
	if len(clean) > 12 {
		return clean[len(clean)-12:]
	}
	if clean == "" {
		return "patch"
	}
	return clean
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func isGitExitCode(err error, code int) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == code
}

func runGit(ctx context.Context, dir string, extraEnv map[string]string, args ...string) (string, error) {
	out, err := runGitRaw(ctx, dir, extraEnv, args...)
	return strings.TrimSpace(out), err
}

func runGitRaw(ctx context.Context, dir string, extraEnv map[string]string, args ...string) (string, error) {
	return runGitWithStdin(ctx, dir, extraEnv, "", args...)
}

func runGitWithStdin(ctx context.Context, dir string, extraEnv map[string]string, stdin string, args ...string) (string, error) {
	fullArgs := append([]string{"-c", "gc.auto=0", "-c", "maintenance.auto=0", "-c", "core.hooksPath=/dev/null", "-c", "core.quotePath=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = dir
	env := make([]string, 0, len(os.Environ())+len(extraEnv)+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_WORK_TREE=") || strings.HasPrefix(kv, "GIT_INDEX_FILE=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "GIT_TERMINAL_PROMPT=0")
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
