package deploy

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/store"
)

// ErrRollbackFailedManual signals that deploy failed AND post-rollback health re-verification
// of the restored previous version ALSO failed (circuit breaker: requires manual operator recovery).
var ErrRollbackFailedManual = errors.New("deploy rollback failed old-version re-verification (ROLLBACK_FAILED_MANUAL)")

// Deployer executes transactional deployments with full-path snapshots, active health/soak probes,
// and mandatory old-version re-verification on automatic or manual rollback (Iron Rule 7).
type Deployer struct {
	Cfg   config.Config
	Store *store.Store
	Now   func() time.Time
}

// Request describes one deployment run for an approved/released PR workflow.
type Request struct {
	WorkflowID      string
	ReleaseID       string
	Repo            config.RepoTargetConfig
	PreDeployRefSHA string
	TargetRefSHA    string
	PrevVersion     string
	ExpectedVersion string
	// StagedAssetsDir holds verified local release assets (for archive_install).
	StagedAssetsDir string
	// SourceDir is the clean checked-out release tree (for binary_swap local build).
	SourceDir string
}

// Result captures the final persisted DeploySnapshot and health/rollback diagnostics.
type Result struct {
	Snapshot       store.DeploySnapshot
	HealthReport   HealthReport
	RollbackReport *HealthReport
}

// Deploy runs the full transactional deploy state machine:
// STAGING_OK -> SNAPSHOTTED -> SWAPPED -> PROBING -> SOAKING -> SUCCEEDED
// On any failure after SNAPSHOTTED -> ROLLING_BACK -> restore -> mandatory old-version probe ->
// ROLLED_BACK (or ROLLBACK_FAILED_MANUAL if old version fails health check!).
func (d *Deployer) Deploy(ctx context.Context, req Request) (Result, error) {
	var res Result
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	repo := req.Repo
	if !repo.Deploy.Enabled {
		return res, errors.New("deploy is not enabled for repository")
	}
	if strings.TrimSpace(repo.Healthcheck.HTTPURL) == "" && strings.TrimSpace(repo.Healthcheck.ProbeCmd) == "" {
		return res, errors.New("deploy.enabled=true requires healthcheck.http_url or healthcheck.probe_cmd (fail-closed)")
	}
	if len(repo.Deploy.TargetPaths) == 0 {
		return res, errors.New("deploy.target_paths must not be empty (fail-closed: full-path backup required)")
	}
	strategy := strings.ToLower(strings.TrimSpace(repo.Deploy.Strategy))
	if strategy == "" {
		strategy = "archive_install"
	}
	switch strategy {
	case "archive_install", "binary_swap", "command":
	default:
		return res, fmt.Errorf("unsupported deploy strategy %q (v0.2.0 supports archive_install, binary_swap, command)", strategy)
	}

	// Step 1 & 2: Capture full-path pre-deploy backup snapshot BEFORE ANY user/repo build or
	// install command executes (Iron Rule 7). For `archive_install`/`command`, staging runs zero
	// user commands (only safe tar extraction into /tmp) so bad tarballs fail pre-snapshot without
	// leaving snapshot rows; for `binary_swap`, install_cmd runs during staging so the full backup
	// MUST be captured BEFORE install_cmd runs (and any failure auto-restores in case install_cmd
	// touched target_paths).
	var (
		stageWorkDir     string
		stageCleanup     = func() {}
		stagedBinaryPath string
		snap             store.DeploySnapshot
		manifest         BackupManifest
		err              error
	)
	captureSnapshot := func() error {
		snapID := store.NewID("dep")
		snapDir := filepath.Join(d.Cfg.Daemon.StateDir, "deploy-snapshots", snapID)
		snap = store.DeploySnapshot{
			SnapshotID:      snapID,
			WorkflowID:      req.WorkflowID,
			ReleaseID:       req.ReleaseID,
			RepoID:          repo.RepoID(),
			Strategy:        strategy,
			State:           store.PRDeployStateStagingOK,
			PreDeployRefSHA: req.PreDeployRefSHA,
			TargetRefSHA:    req.TargetRefSHA,
			ExpectedVersion: req.ExpectedVersion,
			StartedAtMs:     d.nowMs(),
		}
		if d.Store != nil {
			saved, sErr := d.Store.CreateDeploySnapshot(snap, d.nowMs())
			if sErr != nil {
				return fmt.Errorf("persist STAGING_OK snapshot: %w", sErr)
			}
			snap = saved
		}
		res.Snapshot = snap
		m, cErr := CaptureFullSnapshot(snapDir, repo.Deploy.TargetPaths, req.PrevVersion)
		if cErr != nil {
			return fmt.Errorf("capture pre-deploy backup snapshot (host untouched): %w", cErr)
		}
		manifest = m
		snap.TargetsBackupJSON = MarshalManifest(manifest)
		snap.State = store.PRDeployStateSnapshotted
		if d.Store != nil {
			if saved, sErr := d.Store.UpdateDeploySnapshot(snap, d.nowMs()); sErr != nil {
				return fmt.Errorf("persist SNAPSHOTTED state: %w", sErr)
			} else {
				snap = saved
			}
		}
		res.Snapshot = snap
		return nil
	}

	if strategy == "binary_swap" {
		if err = captureSnapshot(); err != nil {
			return res, err
		}
		stageWorkDir, stageCleanup, stagedBinaryPath, err = d.prepareStaging(ctx, strategy, req)
		if err != nil {
			return d.autoRollback(ctx, snap, manifest, repo, fmt.Errorf("deploy staging failed: %w", err))
		}
		defer stageCleanup()
	} else {
		stageWorkDir, stageCleanup, stagedBinaryPath, err = d.prepareStaging(ctx, strategy, req)
		if err != nil {
			return res, fmt.Errorf("deploy staging failed (pre-swap, host untouched): %w", err)
		}
		defer stageCleanup()
		if err = captureSnapshot(); err != nil {
			return res, err
		}
	}

	// Step 3: Execute strategy swap! Any failure from here triggers full atomic rollback.
	swapErr := d.applySwap(ctx, strategy, req, stageWorkDir, stagedBinaryPath)
	if swapErr != nil {
		return d.autoRollback(ctx, snap, manifest, repo, fmt.Errorf("deploy swap failed: %w", swapErr))
	}
	snap.State = store.PRDeployStateSwapped
	snap.SwapEpochSec = d.now().Unix()
	if d.Store != nil {
		if saved, sErr := d.Store.UpdateDeploySnapshot(snap, d.nowMs()); sErr == nil {
			snap = saved
		}
	}

	// Step 4: Active health probe + stability soak check!
	snap.State = store.PRDeployStateProbing
	if d.Store != nil {
		if saved, sErr := d.Store.UpdateDeploySnapshot(snap, d.nowMs()); sErr == nil {
			snap = saved
		}
	}
	redactList := d.Cfg.CollectSecretValues()
	healthRep := RunHealthProbe(ctx, repo.Healthcheck, d.Cfg.Network.ProxyConfig(), req.ExpectedVersion, redactList)
	if !healthRep.Passed {
		snap.HealthReportJSON = MarshalHealthReport(healthRep)
		return d.autoRollback(ctx, snap, manifest, repo, fmt.Errorf("post-deploy health probe failed: %s", healthRep.FailureReason))
	}

	snap.State = store.PRDeployStateSoaking
	snap.HealthReportJSON = MarshalHealthReport(healthRep)
	if d.Store != nil {
		if saved, sErr := d.Store.UpdateDeploySnapshot(snap, d.nowMs()); sErr == nil {
			snap = saved
		}
	}
	soakRep := RunSoakCheck(ctx, repo.Healthcheck, repo.Deploy.SoakSec, d.Cfg.Network.ProxyConfig(), req.ExpectedVersion, redactList)
	res.HealthReport = soakRep
	snap.HealthReportJSON = MarshalHealthReport(soakRep)
	if !soakRep.Passed {
		return d.autoRollback(ctx, snap, manifest, repo, fmt.Errorf("post-deploy soak check failed: %s", soakRep.FailureReason))
	}

	// Step 5: SUCCEEDED!
	snap.State = store.PRDeployStateSucceeded
	snap.CompletedAtMs = d.nowMs()
	if d.Store != nil {
		if saved, sErr := d.Store.UpdateDeploySnapshot(snap, d.nowMs()); sErr != nil {
			return res, fmt.Errorf("persist SUCCEEDED snapshot: %w", sErr)
		} else {
			snap = saved
		}
	}
	res.Snapshot = snap
	return res, nil
}

// RollbackSnapshot restores a persisted DeploySnapshot and runs mandatory old-version health re-verification.
// Used by the Telegram emergency rollback (pd) action. Before restoring, it captures a pre-rollback safety
// backup of the current target_paths so the overwritten generation is never irrecoverably lost.
func (d *Deployer) RollbackSnapshot(ctx context.Context, snapshotID string, repo config.RepoTargetConfig) (Result, error) {
	if d.Store == nil {
		return Result{}, errors.New("store is required for RollbackSnapshot")
	}
	snap, err := d.Store.GetDeploySnapshot(snapshotID)
	if err != nil {
		return Result{}, fmt.Errorf("load deploy snapshot %s: %w", snapshotID, err)
	}
	if strings.TrimSpace(snap.RepoID) != "" && snap.RepoID != repo.RepoID() {
		return Result{Snapshot: snap}, fmt.Errorf("snapshot %s belongs to repo %q, not %q (fail-closed)", snapshotID, snap.RepoID, repo.RepoID())
	}
	manifest, err := UnmarshalManifest(snap.TargetsBackupJSON)
	if err != nil {
		return Result{Snapshot: snap}, fmt.Errorf("parse targets_backup_json: %w", err)
	}
	if len(manifest.Entries) == 0 {
		return Result{Snapshot: snap}, errors.New("backup manifest has no entries (fail-closed)")
	}
	// Capture a pre-rollback safety snapshot of the currently deployed generation before mutating target_paths.
	if strings.TrimSpace(d.Cfg.Daemon.StateDir) != "" && len(manifest.Entries) > 0 {
		paths := make([]string, 0, len(manifest.Entries))
		for _, e := range manifest.Entries {
			if strings.TrimSpace(e.OriginalPath) != "" {
				paths = append(paths, e.OriginalPath)
			}
		}
		if len(paths) > 0 {
			preRBDir := filepath.Join(d.Cfg.Daemon.StateDir, "deploy-snapshots", "pre-rb-"+snap.SnapshotID+"-"+store.NewID("bak"))
			if _, bErr := CaptureFullSnapshot(preRBDir, paths, snap.ExpectedVersion); bErr != nil {
				return Result{Snapshot: snap}, fmt.Errorf("capture pre-rollback safety snapshot: %w", bErr)
			}
		}
	}
	return d.executeRollback(ctx, snap, manifest, repo, nil)
}

func (d *Deployer) autoRollback(_ context.Context, snap store.DeploySnapshot, manifest BackupManifest, repo config.RepoTargetConfig, triggerErr error) (Result, error) {
	return d.executeRollback(context.Background(), snap, manifest, repo, triggerErr)
}

func (d *Deployer) executeRollback(_ context.Context, snap store.DeploySnapshot, manifest BackupManifest, repo config.RepoTargetConfig, triggerErr error) (Result, error) {
	// Always use a dedicated bounded background context for BOTH automatic and manual (pd) rollbacks
	// so an incoming daemon SIGTERM mid-rollback NEVER kills rollback_cmd or old-version health
	// re-verification and leaves the host half-restored with a false ROLLBACK_FAILED_MANUAL alert.
	rbCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	res := Result{Snapshot: snap}
	snap.State = store.PRDeployStateRollingBack
	if d.Store != nil {
		if saved, sErr := d.Store.UpdateDeploySnapshot(snap, d.nowMs()); sErr == nil {
			snap = saved
		}
	}

	restoreErr := RestoreFullSnapshot(manifest)
	var cmdErr error
	if restoreErr == nil && strings.TrimSpace(repo.Deploy.RollbackCmd) != "" {
		cmd := exec.CommandContext(rbCtx, "/bin/sh", "-c", repo.Deploy.RollbackCmd)
		cmd.Env = deployCommandEnv(os.Environ(), manifest.PrevVersion, d.Cfg.CollectSecretValues())
		if out, err := cmd.CombinedOutput(); err != nil {
			cmdErr = fmt.Errorf("rollback_cmd failed: %w: %s", err, gate.ScrubSecrets(strings.TrimSpace(string(out)), d.Cfg.CollectSecretValues()))
		}
	}

	// Mandatory old-version health re-verification (Iron Rule 7):
	// Rollback is ONLY declared ROLLED_BACK if restoring files succeeded AND the old version probes healthy!
	redactList := d.Cfg.CollectSecretValues()
	var rbRep HealthReport
	if restoreErr != nil {
		rbRep = HealthReport{Passed: false, ProbeKind: "restore", FailureReason: restoreErr.Error()}
	} else if cmdErr != nil {
		rbRep = HealthReport{Passed: false, ProbeKind: "rollback_cmd", FailureReason: cmdErr.Error()}
	} else {
		rbRep = RunHealthProbe(rbCtx, repo.Healthcheck, d.Cfg.Network.ProxyConfig(), manifest.PrevVersion, redactList)
	}
	res.RollbackReport = &rbRep
	snap.RollbackReportJSON = MarshalHealthReport(rbRep)
	snap.CompletedAtMs = d.nowMs()

	if !rbRep.Passed {
		snap.State = store.PRDeployStateRollbackFailedManual
		if d.Store != nil {
			if saved, sErr := d.Store.UpdateDeploySnapshot(snap, d.nowMs()); sErr == nil {
				snap = saved
			}
		}
		res.Snapshot = snap
		if triggerErr != nil {
			return res, fmt.Errorf("%w: deploy failed (%v) and old-version re-verify failed (%s)", ErrRollbackFailedManual, triggerErr, rbRep.FailureReason)
		}
		return res, fmt.Errorf("%w: %s", ErrRollbackFailedManual, rbRep.FailureReason)
	}

	snap.State = store.PRDeployStateRolledBack
	if d.Store != nil {
		if saved, sErr := d.Store.UpdateDeploySnapshot(snap, d.nowMs()); sErr == nil {
			snap = saved
		}
	}
	res.Snapshot = snap
	if triggerErr != nil {
		return res, fmt.Errorf("deploy failed and cleanly rolled back to previous version (verified healthy): %w", triggerErr)
	}
	return res, nil
}

func (d *Deployer) prepareStaging(ctx context.Context, strategy string, req Request) (workDir string, cleanup func(), stagedBinary string, err error) {
	cleanup = func() {}
	switch strategy {
	case "archive_install":
		if strings.TrimSpace(req.Repo.Deploy.InstallCmd) == "" {
			return "", cleanup, "", errors.New("archive_install requires deploy.install_cmd")
		}
		tarball, fErr := findReleaseTarball(req.StagedAssetsDir)
		if fErr != nil {
			return "", cleanup, "", fErr
		}
		unpackDir, mkErr := os.MkdirTemp("", "nw-deploy-unpack-")
		if mkErr != nil {
			return "", cleanup, "", fmt.Errorf("create deploy unpack dir: %w", mkErr)
		}
		_ = os.Chmod(unpackDir, 0o700)
		cleanup = func() { _ = os.RemoveAll(unpackDir) }
		if err := extractTarGzSafely(tarball, unpackDir); err != nil {
			cleanup()
			return "", func() {}, "", fmt.Errorf("unpack release archive %s: %w", filepath.Base(tarball), err)
		}
		installDir := resolveArchiveRootDir(unpackDir)
		return installDir, cleanup, "", nil

	case "binary_swap":
		if len(req.Repo.Deploy.TargetPaths) != 1 {
			return "", cleanup, "", fmt.Errorf("binary_swap expects exactly 1 target_paths binary (got %d)", len(req.Repo.Deploy.TargetPaths))
		}
		targetBin := filepath.Clean(req.Repo.Deploy.TargetPaths[0])
		parentDir := filepath.Dir(targetBin)
		if err := os.MkdirAll(parentDir, 0o755); err != nil {
			return "", cleanup, "", fmt.Errorf("ensure binary target dir %s: %w", parentDir, err)
		}
		// Stage inside an unpredictable 0700 directory on the SAME filesystem as targetBin
		// (so os.Rename stays atomic) and pre-create the file with O_CREATE|O_EXCL|O_NOFOLLOW
		// so neither local users nor a malicious install_cmd can redirect writes/chmod via symlink.
		stageDir, mkErr := os.MkdirTemp(parentDir, ".nw-stage-")
		if mkErr != nil {
			return "", cleanup, "", fmt.Errorf("create private staging dir in %s: %w", parentDir, mkErr)
		}
		if err := os.Chmod(stageDir, 0o700); err != nil {
			_ = os.RemoveAll(stageDir)
			return "", cleanup, "", fmt.Errorf("chmod private staging dir: %w", err)
		}
		cleanup = func() { _ = os.RemoveAll(stageDir) }
		stagedPath := filepath.Join(stageDir, filepath.Base(targetBin))
		preFile, cErr := os.OpenFile(stagedPath, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
		if cErr != nil {
			cleanup()
			return "", func() {}, "", fmt.Errorf("pre-create staged binary %s: %w", stagedPath, cErr)
		}
		_ = preFile.Close()

		srcDir := strings.TrimSpace(req.SourceDir)
		if srcDir == "" {
			srcDir = req.Repo.Path
		}
		installCmd := strings.TrimSpace(req.Repo.Deploy.InstallCmd)
		if installCmd == "" {
			cleanup()
			return "", func() {}, "", errors.New("binary_swap requires deploy.install_cmd writing staged binary to $NIGHTWATCH_STAGED_BIN")
		}
		env := append(deployCommandEnv(os.Environ(), req.ExpectedVersion, d.Cfg.CollectSecretValues()),
			"NIGHTWATCH_STAGED_BIN="+stagedPath,
		)
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", installCmd)
		cmd.Dir = srcDir
		cmd.Env = env
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			cleanup()
			return "", func() {}, "", fmt.Errorf("binary_swap build/stage command failed: %w: %s", runErr,
				gate.ScrubSecrets(strings.TrimSpace(string(out)), d.Cfg.CollectSecretValues()))
		}
		// Reject symlinks/non-regular files with Lstat + O_NOFOLLOW and chmod via the open fd itself.
		linfo, lstErr := os.Lstat(stagedPath)
		if lstErr != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			cleanup()
			return "", func() {}, "", fmt.Errorf("staged binary missing, symlinked, or non-regular at %s: %v", stagedPath, lstErr)
		}
		sf, oErr := os.OpenFile(stagedPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if oErr != nil {
			cleanup()
			return "", func() {}, "", fmt.Errorf("open staged binary (no-follow) %s: %w", stagedPath, oErr)
		}
		finfo, fstErr := sf.Stat()
		if fstErr != nil || !finfo.Mode().IsRegular() {
			_ = sf.Close()
			cleanup()
			return "", func() {}, "", fmt.Errorf("staged binary fd is not a regular file: %v", fstErr)
		}
		if err := sf.Chmod(0o755); err != nil {
			_ = sf.Close()
			cleanup()
			return "", func() {}, "", err
		}
		_ = sf.Close()
		return srcDir, cleanup, stagedPath, nil

	case "command":
		if strings.TrimSpace(req.Repo.Deploy.InstallCmd) == "" {
			return "", cleanup, "", errors.New("command deploy strategy requires deploy.install_cmd")
		}
		srcDir := strings.TrimSpace(req.SourceDir)
		if srcDir == "" {
			srcDir = req.Repo.Path
		}
		return srcDir, cleanup, "", nil
	default:
		return "", cleanup, "", fmt.Errorf("unsupported strategy %q", strategy)
	}
}

func (d *Deployer) applySwap(ctx context.Context, strategy string, req Request, workDir, stagedBinary string) error {
	switch strategy {
	case "archive_install", "command":
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", req.Repo.Deploy.InstallCmd)
		cmd.Dir = workDir
		cmd.Env = deployCommandEnv(os.Environ(), req.ExpectedVersion, d.Cfg.CollectSecretValues())
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s install_cmd failed: %w: %s", strategy, err,
				gate.ScrubSecrets(strings.TrimSpace(string(out)), d.Cfg.CollectSecretValues()))
		}
		return nil
	case "binary_swap":
		targetBin := filepath.Clean(req.Repo.Deploy.TargetPaths[0])
		return swapBinaryAtomically(stagedBinary, targetBin)
	default:
		return fmt.Errorf("unsupported deploy strategy %q", strategy)
	}
}

func swapBinaryAtomically(stagedPath, targetPath string) error {
	wasImmutable := isFileImmutable(targetPath)
	if wasImmutable {
		if err := setFileImmutable(targetPath, false); err != nil {
			return fmt.Errorf("chattr -i %s: %w", targetPath, err)
		}
	}
	if err := os.Rename(stagedPath, targetPath); err != nil {
		if wasImmutable {
			_ = setFileImmutable(targetPath, true)
		}
		return fmt.Errorf("atomic rename %s -> %s: %w", stagedPath, targetPath, err)
	}
	if wasImmutable {
		if err := setFileImmutable(targetPath, true); err != nil {
			return fmt.Errorf("restore chattr +i %s: %w", targetPath, err)
		}
	}
	return nil
}

func findReleaseTarball(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", errors.New("staged_assets_dir is empty for archive_install")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("read staged assets dir %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := strings.ToLower(e.Name())
		if strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz") {
			return filepath.Join(dir, e.Name()), nil
		}
	}
	return "", fmt.Errorf("no .tar.gz release archive found in %s", dir)
}

// extractTarGzSafely unpacks a verified .tar.gz archive strictly inside dstRoot, rejecting
// absolute paths, `..` traversal, symlink folding/multi-hop chains, pre-existing symlink
// overwrite (via Lstat + O_NOFOLLOW), hardlinks, and device/FIFO entries.
func extractTarGzSafely(archivePath, dstRoot string) error {
	dstRoot = filepath.Clean(dstRoot)
	if resolvedRoot, err := filepath.EvalSymlinks(dstRoot); err == nil {
		dstRoot = resolvedRoot
	}
	// mkdirNoSymlink creates each directory component under dstRoot while rejecting ANY
	// symlink component (defeating tar symlink folding attacks like `a -> .`, `a/b -> .`).
	mkdirNoSymlink := func(relDir string) (string, error) {
		relDir = filepath.Clean(relDir)
		cur := dstRoot
		if relDir == "." || relDir == "" {
			return cur, nil
		}
		for _, part := range strings.Split(relDir, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			if part == ".." {
				return "", fmt.Errorf("tar entry escapes destination via %q", relDir)
			}
			next := filepath.Join(cur, part)
			info, err := os.Lstat(next)
			if err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return "", fmt.Errorf("tar entry traverses symlink directory component %q", next)
				}
				if !info.IsDir() {
					return "", fmt.Errorf("tar entry parent %q is not a directory", next)
				}
			} else if os.IsNotExist(err) {
				if mkErr := os.Mkdir(next, 0o755); mkErr != nil {
					return "", mkErr
				}
			} else {
				return "", err
			}
			cur = next
		}
		return cur, nil
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	const maxFileBytes int64 = 256 * 1024 * 1024
	type extractedLink struct {
		linkPath   string
		linkTarget string
	}
	var createdSymlinks []extractedLink
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		if name == "." || name == "" {
			continue
		}
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("tar entry escapes destination: %q", hdr.Name)
		}
		target := filepath.Join(dstRoot, name)
		if !strings.HasPrefix(target, dstRoot+string(filepath.Separator)) {
			return fmt.Errorf("tar entry escapes destination: %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if _, err := mkdirNoSymlink(name); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size > maxFileBytes {
				return fmt.Errorf("tar entry %q exceeds max size (%d bytes)", hdr.Name, hdr.Size)
			}
			if _, err := mkdirNoSymlink(filepath.Dir(name)); err != nil {
				return err
			}
			if existing, stErr := os.Lstat(target); stErr == nil {
				if existing.Mode()&os.ModeSymlink != 0 || existing.IsDir() {
					return fmt.Errorf("refusing to overwrite existing symlink/dir at %q", hdr.Name)
				}
			}
			perm := os.FileMode(hdr.Mode).Perm()
			if perm == 0 {
				perm = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, perm)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, io.LimitReader(tr, maxFileBytes+1)); err != nil {
				_ = out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
			if err := os.Chmod(target, perm); err != nil {
				return fmt.Errorf("chmod extracted tar entry %q: %w", hdr.Name, err)
			}
		case tar.TypeSymlink:
			if filepath.IsAbs(hdr.Linkname) {
				return fmt.Errorf("absolute symlink refused in tar: %q -> %q", hdr.Name, hdr.Linkname)
			}
			realParent, err := mkdirNoSymlink(filepath.Dir(name))
			if err != nil {
				return err
			}
			// Kernel-faithful component-by-component resolution following any already-extracted
			// symlinks (defeats multi-hop relative symlink chains like `deep/nest/a -> ../../shallow`,
			// `evil -> deep/nest/a/../../../etc/passwd` as well as directory-folding links to dstRoot).
			if _, err := resolveTarSymlinkInsideRoot(dstRoot, realParent, hdr.Linkname); err != nil {
				return fmt.Errorf("escaping symlink refused in tar: %q -> %q: %w", hdr.Name, hdr.Linkname, err)
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
			createdSymlinks = append(createdSymlinks, extractedLink{linkPath: target, linkTarget: hdr.Linkname})
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			// Metadata headers handled internally by archive/tar.
		default:
			return fmt.Errorf("unsupported tar entry type %d for %q", hdr.Typeflag, hdr.Name)
		}
	}
	// Post-extraction pass: re-verify every extracted symlink now that all entries exist
	// (defeats forward-declared multi-hop chains where `evil` appears before `deep/nest/a`).
	for _, sl := range createdSymlinks {
		if _, err := resolveTarSymlinkInsideRoot(dstRoot, filepath.Dir(sl.linkPath), sl.linkTarget); err != nil {
			for _, rm := range createdSymlinks {
				_ = os.Remove(rm.linkPath)
			}
			return fmt.Errorf("post-extract escaping symlink chain refused: %q -> %q: %w", sl.linkPath, sl.linkTarget, err)
		}
	}
	return nil
}

// resolveTarSymlinkInsideRoot simulates POSIX symlink resolution starting at startDir for relTarget,
// expanding any already-extracted symlinks encountered along the path (up to 40 hops) and verifying
// that neither an intermediate step nor the final resolved path escapes dstRoot+sep.
func resolveTarSymlinkInsideRoot(dstRoot, startDir, relTarget string) (string, error) {
	dstRoot = filepath.Clean(dstRoot)
	rootPrefix := dstRoot + string(filepath.Separator)
	cur := filepath.Clean(startDir)
	if cur != dstRoot && !strings.HasPrefix(cur, rootPrefix) {
		return "", fmt.Errorf("start dir %q outside root %q", startDir, dstRoot)
	}
	if filepath.IsAbs(relTarget) {
		return "", fmt.Errorf("absolute symlink target %q", relTarget)
	}
	splitParts := func(p string) []string {
		raw := strings.Split(filepath.ToSlash(p), "/")
		out := make([]string, 0, len(raw))
		for _, part := range raw {
			if part == "" || part == "." {
				continue
			}
			out = append(out, part)
		}
		return out
	}
	queue := splitParts(relTarget)
	const maxHops = 40
	hops := 0
	for len(queue) > 0 {
		part := queue[0]
		queue = queue[1:]
		if part == ".." {
			if cur == dstRoot {
				return "", fmt.Errorf("symlink escapes extraction root %q", dstRoot)
			}
			cur = filepath.Dir(cur)
			if cur != dstRoot && !strings.HasPrefix(cur, rootPrefix) {
				return "", fmt.Errorf("symlink escapes extraction root %q", dstRoot)
			}
			continue
		}
		next := filepath.Join(cur, part)
		if !strings.HasPrefix(next, rootPrefix) {
			return "", fmt.Errorf("symlink component %q escapes root %q", next, dstRoot)
		}
		info, err := os.Lstat(next)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			hops++
			if hops > maxHops {
				return "", fmt.Errorf("symlink chain exceeded %d hops", maxHops)
			}
			linkDest, rErr := os.Readlink(next)
			if rErr != nil {
				return "", rErr
			}
			if filepath.IsAbs(linkDest) {
				return "", fmt.Errorf("symlink chain references absolute target %q", linkDest)
			}
			// Kernel resolves symlink target relative to the directory containing the symlink (cur).
			expanded := splitParts(linkDest)
			queue = append(expanded, queue...)
			continue
		}
		cur = next
	}
	if !strings.HasPrefix(cur, rootPrefix) {
		return "", fmt.Errorf("resolved symlink target %q must stay strictly under %q", cur, dstRoot)
	}
	return cur, nil
}

// resolveArchiveRootDir returns the single top-level subdirectory inside unpackDir if the
// tarball wrapped everything in one folder (e.g. `herdr-magpie-0.17.16/`), else unpackDir.
func resolveArchiveRootDir(unpackDir string) string {
	entries, err := os.ReadDir(unpackDir)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		return unpackDir
	}
	return filepath.Join(unpackDir, entries[0].Name())
}

func (d *Deployer) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Deployer) nowMs() int64 {
	return d.now().UnixMilli()
}
