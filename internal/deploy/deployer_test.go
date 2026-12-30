package deploy

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/store"
)

func writeTestTarGz(t *testing.T, archivePath string, files map[string]string, symlinks map[string]string) {
	t.Helper()
	f, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	defer gz.Close()
	tw := tar.NewWriter(gz)
	defer tw.Close()
	for name, body := range files {
		mode := int64(0o644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	for name, linkTarget := range symlinks {
		if err := tw.WriteHeader(&tar.Header{Name: name, Linkname: linkTarget, Typeflag: tar.TypeSymlink}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDeployer_ArchiveInstallHappyPathAndTarTraversalReject(t *testing.T) {
	stateDir := t.TempDir()
	st, err := store.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	targetRoot := t.TempDir()
	modDir := filepath.Join(targetRoot, "mods", "loupe")
	keysFile := filepath.Join(targetRoot, "keys.json")
	newFile := filepath.Join(targetRoot, "manifest.json")
	_ = os.MkdirAll(modDir, 0o755)
	_ = os.WriteFile(filepath.Join(modDir, "VERSION"), []byte("0.3.4\n"), 0o644)
	_ = os.WriteFile(keysFile, []byte(`{"old":true}`), 0o644)

	assetsDir := t.TempDir()
	tarPath := filepath.Join(assetsDir, "loupe-0.3.5.tar.gz")
	installScript := "#!/bin/sh\nset -e\n" +
		"printf '0.3.5\\n' > '" + filepath.Join(modDir, "VERSION") + "'\n" +
		"printf '{\"new\":true}' > '" + keysFile + "'\n" +
		"printf '{\"ver\":\"0.3.5\"}' > '" + newFile + "'\n"
	writeTestTarGz(t, tarPath, map[string]string{
		"loupe-0.3.5/install.sh": installScript,
		"loupe-0.3.5/VERSION":    "0.3.5\n",
	}, nil)

	cfg := config.Config{Daemon: config.DaemonConfig{StateDir: stateDir}}
	repo := config.RepoTargetConfig{
		RepoConfig: config.RepoConfig{Name: "loupe", Path: targetRoot},
		Deploy: config.PRDeployConfig{
			Enabled:     true,
			Strategy:    "archive_install",
			InstallCmd:  "sh ./install.sh",
			TargetPaths: []string{modDir, keysFile, newFile},
		},
		Healthcheck: config.HealthcheckConfig{
			ProbeCmd: `test "$(tr -d '\n' < '` + filepath.Join(modDir, "VERSION") + `')" = "$NIGHTWATCH_EXPECTED_VERSION"`,
		},
	}
	dep := &Deployer{Cfg: cfg, Store: st}
	res, err := dep.Deploy(context.Background(), Request{
		WorkflowID: "prw-1", ReleaseID: "rel-1", Repo: repo,
		PrevVersion: "0.3.4", ExpectedVersion: "0.3.5", StagedAssetsDir: assetsDir,
	})
	if err != nil {
		t.Fatalf("archive_install Deploy failed: %v", err)
	}
	if res.Snapshot.State != store.PRDeployStateSucceeded || !res.HealthReport.Passed {
		t.Fatalf("expected SUCCEEDED deploy, got %+v", res)
	}

	// Emergency RollbackSnapshot restores v0.3.4, removes newly created manifest.json, and re-verifies v0.3.4 healthy!
	rbRes, err := dep.RollbackSnapshot(context.Background(), res.Snapshot.SnapshotID, repo)
	if err != nil {
		t.Fatalf("RollbackSnapshot failed: %v", err)
	}
	if rbRes.Snapshot.State != store.PRDeployStateRolledBack || rbRes.RollbackReport == nil || !rbRes.RollbackReport.Passed {
		t.Fatalf("expected ROLLED_BACK with healthy old-version probe, got %+v", rbRes)
	}
	if b, _ := os.ReadFile(filepath.Join(modDir, "VERSION")); strings.TrimSpace(string(b)) != "0.3.4" {
		t.Fatalf("expected VERSION restored to 0.3.4, got %q", string(b))
	}
	if _, statErr := os.Stat(newFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected newly created file removed on rollback, statErr=%v", statErr)
	}

	// Malicious tar with path traversal MUST be rejected before touching host!
	evilDir := t.TempDir()
	writeTestTarGz(t, filepath.Join(evilDir, "evil.tar.gz"), map[string]string{"../escape.txt": "pwn"}, nil)
	if _, err := dep.Deploy(context.Background(), Request{
		WorkflowID: "prw-evil", Repo: repo, PrevVersion: "0.3.4", ExpectedVersion: "0.3.6", StagedAssetsDir: evilDir,
	}); err == nil || !strings.Contains(err.Error(), "escapes destination") {
		t.Fatalf("expected tar traversal rejected, got %v", err)
	}

	// Regression (Oracle R1 #1): tar symlink folding (`a -> .`, `a/b -> .`, `a/b/y/link -> ../../../tmp/pwn`,
	// then regular file `a/b/y/link`) MUST be rejected with ZERO writes outside dstRoot!
	outsideSentinel := filepath.Join(t.TempDir(), "nw-fold-pwn")
	foldArchive := filepath.Join(t.TempDir(), "fold.tar.gz")
	f, err := os.Create(foldArchive)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "a", Linkname: ".", Typeflag: tar.TypeSymlink})
	_ = tw.WriteHeader(&tar.Header{Name: "a/b", Linkname: ".", Typeflag: tar.TypeSymlink})
	_ = tw.WriteHeader(&tar.Header{Name: "a/b/y/link", Linkname: "../../.." + outsideSentinel, Typeflag: tar.TypeSymlink})
	_ = tw.WriteHeader(&tar.Header{Name: "a/b/y/link", Mode: 0o644, Size: 5, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("PWNED"))
	_ = tw.Close()
	_ = gz.Close()
	_ = f.Close()
	if err := extractTarGzSafely(foldArchive, t.TempDir()); err == nil {
		t.Fatal("expected symlink folding archive to be rejected")
	}
	if _, statErr := os.Stat(outsideSentinel); !os.IsNotExist(statErr) {
		t.Fatalf("symlink folding wrote outside extraction root: %s", outsideSentinel)
	}

	// Regression (Oracle R2 #1): multi-hop relative symlink chain (`deep/nest/a -> ../../shallow`,
	// `evil -> deep/nest/a/../../../etc/passwd`) MUST be rejected BOTH in forward AND reverse tar order
	// with zero escaping symlinks left behind!
	writeSymlinkChainTar := func(archivePath string, reverse bool) {
		f, err := os.Create(archivePath)
		if err != nil {
			t.Fatal(err)
		}
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		_ = tw.WriteHeader(&tar.Header{Name: "deep/", Mode: 0o755, Typeflag: tar.TypeDir})
		_ = tw.WriteHeader(&tar.Header{Name: "deep/nest/", Mode: 0o755, Typeflag: tar.TypeDir})
		_ = tw.WriteHeader(&tar.Header{Name: "shallow/", Mode: 0o755, Typeflag: tar.TypeDir})
		if reverse {
			_ = tw.WriteHeader(&tar.Header{Name: "evil", Linkname: "deep/nest/a/../../../etc/passwd", Typeflag: tar.TypeSymlink})
			_ = tw.WriteHeader(&tar.Header{Name: "deep/nest/a", Linkname: "../../shallow", Typeflag: tar.TypeSymlink})
		} else {
			_ = tw.WriteHeader(&tar.Header{Name: "deep/nest/a", Linkname: "../../shallow", Typeflag: tar.TypeSymlink})
			_ = tw.WriteHeader(&tar.Header{Name: "evil", Linkname: "deep/nest/a/../../../etc/passwd", Typeflag: tar.TypeSymlink})
		}
		_ = tw.Close()
		_ = gz.Close()
		_ = f.Close()
	}
	for _, rev := range []bool{false, true} {
		chainArc := filepath.Join(t.TempDir(), "chain.tar.gz")
		chainDst := t.TempDir()
		writeSymlinkChainTar(chainArc, rev)
		if err := extractTarGzSafely(chainArc, chainDst); err == nil {
			t.Fatalf("expected multi-hop relative symlink chain (reverse=%v) to be rejected", rev)
		}
		if _, statErr := os.Lstat(filepath.Join(chainDst, "evil")); !os.IsNotExist(statErr) {
			t.Fatalf("escaping symlink evil was left in dstRoot (reverse=%v): statErr=%v", rev, statErr)
		}
	}

	// Regression (Reviewer R2 #1 + Oracle R2 #3): manual RollbackSnapshot MUST succeed with an
	// already-cancelled request ctx (SIGTERM immunity) AND capture a pre-rollback safety snapshot!
	res2, err := dep.Deploy(context.Background(), Request{
		WorkflowID: "prw-2", ReleaseID: "rel-2", Repo: repo,
		PrevVersion: "0.3.4", ExpectedVersion: "0.3.5", StagedAssetsDir: assetsDir,
	})
	if err != nil {
		t.Fatalf("second archive_install Deploy failed: %v", err)
	}
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	rbMarker := filepath.Join(t.TempDir(), "rb-cmd-ran")
	repoWithRBCmd := repo
	repoWithRBCmd.Deploy.RollbackCmd = "echo ok > '" + rbMarker + "'"
	rbRes2, err := dep.RollbackSnapshot(cancelledCtx, res2.Snapshot.SnapshotID, repoWithRBCmd)
	if err != nil || rbRes2.Snapshot.State != store.PRDeployStateRolledBack {
		t.Fatalf("RollbackSnapshot must survive cancelled request ctx, got res=%+v err=%v", rbRes2, err)
	}
	if _, stErr := os.Stat(rbMarker); stErr != nil {
		t.Fatalf("expected rollback_cmd to run under dedicated bg ctx despite cancelled request ctx: %v", stErr)
	}
	preRBMatches, _ := filepath.Glob(filepath.Join(stateDir, "deploy-snapshots", "pre-rb-"+res2.Snapshot.SnapshotID+"-*"))
	if len(preRBMatches) == 0 {
		t.Fatalf("expected pre-rollback safety snapshot directory under %s", filepath.Join(stateDir, "deploy-snapshots"))
	}

	// Regression (Oracle R1 #3): RestoreFullSnapshot preflight MUST abort before deleting Existed=false
	// targets if any Existed=true backup file is missing!
	preDir := t.TempDir()
	keepNew := filepath.Join(preDir, "keep-new.txt")
	_ = os.WriteFile(keepNew, []byte("still-here"), 0o644)
	badManifest := BackupManifest{
		Entries: []BackupEntry{
			{OriginalPath: filepath.Join(preDir, "a.txt"), BackupPath: filepath.Join(preDir, "missing-backup"), Existed: true},
			{OriginalPath: keepNew, Existed: false},
		},
	}
	if err := RestoreFullSnapshot(badManifest); err == nil {
		t.Fatal("expected RestoreFullSnapshot preflight failure when backup is missing")
	}
	if _, statErr := os.Stat(keepNew); statErr != nil {
		t.Fatalf("RestoreFullSnapshot deleted Existed=false target despite missing earlier backup: %v", statErr)
	}

	// Regression (Reviewer R1 #4): deployCommandEnv strips host secrets/PATs/GH_TOKEN.
	cleanedEnv := deployCommandEnv([]string{
		"PATH=/usr/bin",
		"GH_TOKEN=secret-gh",
		"NIGHTWATCH_GITHUB_WRITE_TOKEN=ghp_supersecret",
		"CUSTOM_KEY=my-raw-secret-val",
	}, "1.2.3", []string{"my-raw-secret-val"})
	joinedEnv := strings.Join(cleanedEnv, "\n")
	for _, leaked := range []string{"GH_TOKEN", "ghp_supersecret", "my-raw-secret-val"} {
		if strings.Contains(joinedEnv, leaked) {
			t.Fatalf("deployCommandEnv leaked %q in:\n%s", leaked, joinedEnv)
		}
	}
}

func TestDeployer_BinarySwapAutoRollbackAndRollbackFailedManual(t *testing.T) {
	stateDir := t.TempDir()
	st, err := store.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	binDir := t.TempDir()
	targetBin := filepath.Join(binDir, "engram")
	v1Script := "#!/bin/sh\necho 'engram v1.0.0'\n"
	if err := os.WriteFile(targetBin, []byte(v1Script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{Daemon: config.DaemonConfig{StateDir: stateDir}}
	// Install builds a broken v2 binary (exits 1) so health probe fails and triggers auto-rollback!
	repoBroken := config.RepoTargetConfig{
		RepoConfig: config.RepoConfig{Name: "engram", Path: binDir},
		Deploy: config.PRDeployConfig{
			Enabled:     true,
			Strategy:    "binary_swap",
			InstallCmd:  `printf '#!/bin/sh\necho broken >&2\nexit 1\n' > "$NIGHTWATCH_STAGED_BIN"`,
			TargetPaths: []string{targetBin},
		},
		Healthcheck: config.HealthcheckConfig{
			ProbeCmd: `"` + targetBin + `" | grep -F "engram v$NIGHTWATCH_EXPECTED_VERSION"`,
		},
	}
	dep := &Deployer{Cfg: cfg, Store: st}
	res, err := dep.Deploy(context.Background(), Request{
		WorkflowID: "prw-rb-ok", ReleaseID: "rel-rb-ok", Repo: repoBroken,
		PrevVersion: "1.0.0", ExpectedVersion: "1.0.1", SourceDir: binDir,
	})
	if err == nil || errors.Is(err, ErrRollbackFailedManual) {
		t.Fatalf("expected clean auto-rollback error (not manual failure), got %v", err)
	}
	if res.Snapshot.State != store.PRDeployStateRolledBack || res.RollbackReport == nil || !res.RollbackReport.Passed {
		t.Fatalf("expected ROLLED_BACK with verified v1.0.0 health, got %+v", res)
	}
	if b, _ := os.ReadFile(targetBin); !strings.Contains(string(b), "engram v1.0.0") {
		t.Fatalf("expected v1.0.0 binary restored atomically, got %q", string(b))
	}

	// Fault injection 2: old version ALSO fails health re-verification -> ROLLBACK_FAILED_MANUAL!
	repoManual := repoBroken
	repoManual.Healthcheck.ProbeCmd = "exit 1"
	resManual, err := dep.Deploy(context.Background(), Request{
		WorkflowID: "prw-rb-manual", ReleaseID: "rel-rb-manual", Repo: repoManual,
		PrevVersion: "1.0.0", ExpectedVersion: "1.0.1", SourceDir: binDir,
	})
	if !errors.Is(err, ErrRollbackFailedManual) {
		t.Fatalf("expected ErrRollbackFailedManual when old-version re-verify fails, got %v", err)
	}
	if resManual.Snapshot.State != store.PRDeployStateRollbackFailedManual {
		t.Fatalf("expected snapshot state ROLLBACK_FAILED_MANUAL, got %s", resManual.Snapshot.State)
	}

	// Regression (Reviewer R3 Must #1): malicious binary_swap install_cmd replacing $NIGHTWATCH_STAGED_BIN
	// with a symlink to an external file MUST fail closed WITHOUT modifying or chmodding the external file!
	extFile := filepath.Join(t.TempDir(), "protected.txt")
	if err := os.WriteFile(extFile, []byte("DO_NOT_TOUCH"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoSymlinkSwap := repoBroken
	repoSymlinkSwap.Deploy.InstallCmd = `rm -f "$NIGHTWATCH_STAGED_BIN" && ln -s '` + extFile + `' "$NIGHTWATCH_STAGED_BIN"`
	if _, err := dep.Deploy(context.Background(), Request{
		WorkflowID: "prw-sym-swap", ReleaseID: "rel-sym-swap", Repo: repoSymlinkSwap,
		PrevVersion: "1.0.0", ExpectedVersion: "1.0.2", SourceDir: binDir,
	}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected binary_swap symlinked staged file rejected, got %v", err)
	}
	if info, stErr := os.Lstat(extFile); stErr != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("external file mode was altered by symlinked staged binary: mode=%v err=%v", info.Mode(), stErr)
	}

	// Regression (Oracle/Reviewer R4 Should #1): binary_swap MUST capture pre-deploy snapshot BEFORE
	// install_cmd executes AND must NOT expose NIGHTWATCH_TARGET_BIN, so even if install_cmd directly
	// mutates targetBin before failing healthcheck, auto-rollback still restores the genuine OLD binary!
	repoMutatesLive := repoBroken
	repoMutatesLive.Deploy.InstallCmd = `test -z "${NIGHTWATCH_TARGET_BIN:-}" && printf '#!/bin/sh\necho polluted\nexit 1\n' > '` + targetBin + `' && printf '#!/bin/sh\necho polluted\nexit 1\n' > "$NIGHTWATCH_STAGED_BIN"`
	resMut, err := dep.Deploy(context.Background(), Request{
		WorkflowID: "prw-mut-live", ReleaseID: "rel-mut-live", Repo: repoMutatesLive,
		PrevVersion: "1.0.0", ExpectedVersion: "1.0.3", SourceDir: binDir,
	})
	if err == nil || errors.Is(err, ErrRollbackFailedManual) {
		t.Fatalf("expected clean auto-rollback restoring genuine OLD binary, got err=%v res=%+v", err, resMut)
	}
	if b, _ := os.ReadFile(targetBin); !strings.Contains(string(b), "engram v1.0.0") {
		t.Fatalf("pre-deploy snapshot was polluted by binary_swap install_cmd; expected v1.0.0 restored, got %q", string(b))
	}

	// Regression (Reviewer R3 Should #2): RollbackSnapshot MUST reject mismatched repo RepoID fail-closed!
	otherRepo := repoBroken
	otherRepo.RepoConfig.Name = "different-repo"
	if _, err := dep.RollbackSnapshot(context.Background(), res.Snapshot.SnapshotID, otherRepo); err == nil || !strings.Contains(err.Error(), "belongs to repo") {
		t.Fatalf("expected RollbackSnapshot to reject mismatched RepoID, got %v", err)
	}
}
