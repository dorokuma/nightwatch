package deploy

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// BackupEntry records one target path captured in a pre-deploy snapshot for atomic rollback.
type BackupEntry struct {
	OriginalPath string      `json:"original_path"`
	BackupPath   string      `json:"backup_path"`
	Existed      bool        `json:"existed"`
	IsDir        bool        `json:"is_dir"`
	Mode         fs.FileMode `json:"mode"`
	SHA256       string      `json:"sha256,omitempty"`
	Immutable    bool        `json:"immutable,omitempty"`
}

// BackupManifest is persisted as JSON in deploy_snapshots.targets_backup_json.
type BackupManifest struct {
	SnapshotDir string        `json:"snapshot_dir"`
	PrevVersion string        `json:"prev_version,omitempty"`
	Entries     []BackupEntry `json:"entries"`
}

// CaptureFullSnapshot copies every declared target path (files or recursive directory trees)
// into a private 0700 snapshotDir BEFORE any deployment mutation begins (Iron Rule 7).
func CaptureFullSnapshot(snapshotDir string, targetPaths []string, prevVersion string) (BackupManifest, error) {
	if strings.TrimSpace(snapshotDir) == "" {
		return BackupManifest{}, errors.New("snapshot_dir is required")
	}
	if len(targetPaths) == 0 {
		return BackupManifest{}, errors.New("target_paths must not be empty (fail-closed: cannot deploy without backup manifest)")
	}
	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		return BackupManifest{}, fmt.Errorf("create snapshot dir: %w", err)
	}
	if err := os.Chmod(snapshotDir, 0o700); err != nil {
		return BackupManifest{}, fmt.Errorf("chmod snapshot dir: %w", err)
	}

	manifest := BackupManifest{
		SnapshotDir: snapshotDir,
		PrevVersion: strings.TrimSpace(prevVersion),
		Entries:     make([]BackupEntry, 0, len(targetPaths)),
	}
	seen := make(map[string]bool, len(targetPaths))
	for i, raw := range targetPaths {
		p := filepath.Clean(strings.TrimSpace(raw))
		if p == "" || !filepath.IsAbs(p) || p == "/" {
			return BackupManifest{}, fmt.Errorf("invalid deploy target path %q (must be absolute non-root)", raw)
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		backupPath := filepath.Join(snapshotDir, fmt.Sprintf("item-%03d", i))
		info, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			manifest.Entries = append(manifest.Entries, BackupEntry{
				OriginalPath: p,
				BackupPath:   backupPath,
				Existed:      false,
			})
			continue
		}
		if err != nil {
			return BackupManifest{}, fmt.Errorf("stat deploy target %s: %w", p, err)
		}
		entry := BackupEntry{
			OriginalPath: p,
			BackupPath:   backupPath,
			Existed:      true,
			IsDir:        info.IsDir(),
			Mode:         info.Mode().Perm(),
		}
		if info.IsDir() {
			if err := copyDirPreserve(p, backupPath); err != nil {
				return BackupManifest{}, fmt.Errorf("snapshot dir %s: %w", p, err)
			}
		} else if info.Mode().IsRegular() {
			entry.Immutable = isFileImmutable(p)
			sum, err := copyFileWithHash(p, backupPath, info.Mode().Perm())
			if err != nil {
				return BackupManifest{}, fmt.Errorf("snapshot file %s: %w", p, err)
			}
			entry.SHA256 = sum
		} else if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return BackupManifest{}, fmt.Errorf("readlink %s: %w", p, err)
			}
			if err := os.Symlink(target, backupPath); err != nil {
				return BackupManifest{}, fmt.Errorf("snapshot symlink %s: %w", p, err)
			}
		} else {
			return BackupManifest{}, fmt.Errorf("unsupported deploy target file mode for %s: %s", p, info.Mode())
		}
		manifest.Entries = append(manifest.Entries, entry)
	}
	return manifest, nil
}

// RestoreFullSnapshot atomically restores every path recorded in manifest back to its pre-deploy state.
// Pre-flight validates that every Existed==true backup exists BEFORE mutating or deleting any target
// so a missing backup never leaves the host in a half-deleted state.
func RestoreFullSnapshot(manifest BackupManifest) error {
	if len(manifest.Entries) == 0 {
		return errors.New("backup manifest is empty; refusing blind rollback")
	}
	for _, e := range manifest.Entries {
		if !e.Existed {
			continue
		}
		if _, err := os.Lstat(e.BackupPath); err != nil {
			return fmt.Errorf("rollback preflight failed: backup missing for %s at %s: %w", e.OriginalPath, e.BackupPath, err)
		}
	}
	var errs []string
	for i := len(manifest.Entries) - 1; i >= 0; i-- {
		e := manifest.Entries[i]
		if err := restoreOneEntry(e); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", e.OriginalPath, err))
		}
	}
	if len(errs) > 0 {
		return errors.New("rollback restore errors: " + strings.Join(errs, "; "))
	}
	return nil
}

func restoreOneEntry(e BackupEntry) error {
	if !e.Existed {
		if err := os.RemoveAll(e.OriginalPath); err != nil {
			return fmt.Errorf("remove newly created target: %w", err)
		}
		return nil
	}
	info, err := os.Lstat(e.BackupPath)
	if err != nil {
		return fmt.Errorf("backup missing at %s: %w", e.BackupPath, err)
	}
	parent := filepath.Dir(e.OriginalPath)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("ensure parent dir %s: %w", parent, err)
	}
	if e.IsDir {
		tmpDir, err := os.MkdirTemp(parent, ".nw-restore-dir-")
		if err != nil {
			return err
		}
		_ = os.RemoveAll(tmpDir)
		if err := copyDirPreserve(e.BackupPath, tmpDir); err != nil {
			_ = os.RemoveAll(tmpDir)
			return err
		}
		oldTrash := ""
		if _, stErr := os.Lstat(e.OriginalPath); stErr == nil {
			oldTrash = tmpDir + ".old"
			if err := os.Rename(e.OriginalPath, oldTrash); err != nil {
				_ = os.RemoveAll(tmpDir)
				return fmt.Errorf("stage old dir out: %w", err)
			}
		}
		if err := os.Rename(tmpDir, e.OriginalPath); err != nil {
			if oldTrash != "" {
				_ = os.Rename(oldTrash, e.OriginalPath)
			}
			_ = os.RemoveAll(tmpDir)
			return fmt.Errorf("swap restored dir into place: %w", err)
		}
		if oldTrash != "" {
			chmodWritableTree(oldTrash)
			_ = os.RemoveAll(oldTrash)
		}
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(e.BackupPath)
		if err != nil {
			return err
		}
		var rnd [6]byte
		_, _ = rand.Read(rnd[:])
		tmpLink := filepath.Join(parent, ".nw-restore-link-"+hex.EncodeToString(rnd[:]))
		_ = os.Remove(tmpLink)
		if err := os.Symlink(target, tmpLink); err != nil {
			return err
		}
		if err := os.Rename(tmpLink, e.OriginalPath); err != nil {
			_ = os.Remove(tmpLink)
			return err
		}
		return nil
	}
	// Regular file atomic swap (respecting Linux immutable chattr +i when present).
	currentlyImmutable := isFileImmutable(e.OriginalPath)
	if currentlyImmutable || e.Immutable {
		_ = setFileImmutable(e.OriginalPath, false)
	}
	tmpFile, err := os.CreateTemp(parent, ".nw-restore-file-")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Close()
	if _, err := copyFileWithHash(e.BackupPath, tmpPath, e.Mode); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, e.OriginalPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if e.Immutable {
		_ = setFileImmutable(e.OriginalPath, true)
	}
	return nil
}

// MarshalManifest encodes BackupManifest to JSON.
func MarshalManifest(m BackupManifest) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// UnmarshalManifest decodes BackupManifest from JSON.
func UnmarshalManifest(raw string) (BackupManifest, error) {
	var m BackupManifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return BackupManifest{}, err
	}
	return m, nil
}

func copyFileWithHash(src, dst string, perm fs.FileMode) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	if perm == 0 {
		perm = 0o644
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), in); err != nil {
		_ = out.Close()
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(dst, perm); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyDirPreserve(srcRoot, dstRoot string) error {
	srcRoot = filepath.Clean(srcRoot)
	return filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstRoot, rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(target, dst)
		case d.IsDir():
			if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
				return err
			}
			return os.Chmod(dst, info.Mode().Perm())
		case d.Type().IsRegular():
			_, err := copyFileWithHash(p, dst, info.Mode().Perm())
			return err
		default:
			return nil
		}
	})
}

func isFileImmutable(path string) bool {
	lsattr, err := exec.LookPath("lsattr")
	if err != nil {
		return false
	}
	out, err := exec.Command(lsattr, "-d", path).CombinedOutput()
	if err != nil {
		return false
	}
	fields := strings.Fields(string(out))
	return len(fields) > 0 && strings.ContainsRune(fields[0], 'i')
}

func setFileImmutable(path string, enable bool) error {
	chattr, err := exec.LookPath("chattr")
	if err != nil {
		return err
	}
	flag := "-i"
	if enable {
		flag = "+i"
	}
	return exec.Command(chattr, flag, path).Run()
}

func chmodWritableTree(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
}
