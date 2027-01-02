package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
)

func TestSandbox_MandatoryArgsFailClosedAndBindValidation(t *testing.T) {
	cfg := config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true, TmpfsSizeMB: 256}
	args := MandatoryArgs(cfg)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--unshare-all", "--unshare-user", "--die-with-parent", "--new-session",
		"--cap-drop ALL", "--disable-userns", "--assert-userns-disabled", "--clearenv",
		"--tmpfs /", "--proc /proc", "--dev /dev", "--ro-bind /usr/bin /usr/bin", "--ro-bind /usr/lib /usr/lib",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("MandatoryArgs missing %q in: %s", want, joined)
		}
	}
	if strings.Contains(joined, "--ro-bind /usr /usr") {
		t.Fatalf("MandatoryArgs must NOT mount entire /usr (exposes /usr/local/bin): %s", joined)
	}

	// Fail-Closed: driver=none or missing bwrap must error, never silently fall back.
	if err := CheckAvailability(config.SandboxConfig{Driver: "none", FailClosed: true}); err == nil {
		t.Fatal("expected fail-closed error for driver=none")
	}
	if err := CheckAvailability(config.SandboxConfig{Driver: "bwrap", BwrapPath: "/nonexistent/bwrap-missing", FailClosed: true}); err == nil {
		t.Fatal("expected fail-closed error for missing bwrap")
	}

	// Forbidden host bindings (prefix + symlink), including /usr/local control-plane tools.
	for _, bad := range []string{
		"/root", "/root/.ssh", "/etc/nightwatch/secrets.env", "/etc/fleet-ops",
		"/opt/komari-agent", "/usr/local", "/usr/local/bin/hc", "/usr/local/bin/dispatch-agent",
	} {
		if err := ValidateBindSource(bad); err == nil {
			t.Fatalf("expected forbidden host bind %q to be rejected", bad)
		}
	}
	linkDir := t.TempDir()
	badLink := filepath.Join(linkDir, "escape")
	if err := os.Symlink("/root", badLink); err == nil {
		if err := ValidateBindSource(badLink); err == nil {
			t.Fatal("expected symlink pointing to /root to be rejected")
		}
	}
	if err := ValidateBindSource(linkDir); err != nil {
		t.Fatalf("safe temp dir should be allowed: %v", err)
	}
}

func TestStage_WorktreeCopyRejectsEscapeSymlinkAndNormalizesPerms(t *testing.T) {
	src := t.TempDir()
	sub := filepath.Join(src, "scripts")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(sub, "check.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho ok\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("check.sh", filepath.Join(sub, "link-inside.sh")); err != nil {
		t.Fatal(err)
	}

	dst := t.TempDir()
	if err := stageWorktreeCopy(src, dst, -1, -1); err != nil {
		t.Fatalf("expected clean worktree copy to pass: %v", err)
	}
	stDir, err := os.Stat(filepath.Join(dst, "scripts"))
	if err != nil || stDir.Mode().Perm()&0o055 != 0o055 {
		t.Fatalf("expected 0700 subdir normalized to world-traversable, got perm=%o err=%v", stDir.Mode().Perm(), err)
	}
	stFile, err := os.Stat(filepath.Join(dst, "scripts", "check.sh"))
	if err != nil || stFile.Mode().Perm()&0o100 == 0 || stFile.Mode().Perm()&0o044 != 0o044 {
		t.Fatalf("expected executable script normalized preserving exec bit, got perm=%o err=%v", stFile.Mode().Perm(), err)
	}

	// Escape symlink outside worktree MUST fail closed.
	if err := os.Symlink("../../etc/passwd", filepath.Join(sub, "escape-link")); err != nil {
		t.Fatal(err)
	}
	dst2 := t.TempDir()
	if err := stageWorktreeCopy(src, dst2, -1, -1); err == nil || !strings.Contains(err.Error(), ErrOutsideRepoSymlink.Error()) {
		t.Fatalf("expected ErrOutsideRepoSymlink, got %v", err)
	}
}

func TestParseGoModuleRequirements_DecodesUppercaseAndStripsGoModSuffix(t *testing.T) {
	goMod := `module example.com/app
require (
	github.com/Azure/go-ansiterm v0.0.0-20230124172434-306776ec8161
	modernc.org/sqlite v1.34.5 // indirect
)`
	goSum := `github.com/!azure/go-ansiterm v0.0.0-20230124172434-306776ec8161/go.mod h1:abc=
github.com/!pi-in-!go/!pi!g v0.1.0 h1:def=
github.com/!pi-in-!go/!pi!g v0.1.0/go.mod h1:ghi=`

	reqs := ParseGoModuleRequirements(goMod, goSum)
	want := map[string]bool{
		"github.com/Azure/go-ansiterm@v0.0.0-20230124172434-306776ec8161": false,
		"github.com/Pi-in-Go/PiG@v0.1.0":                                  false,
		"modernc.org/sqlite@v1.34.5":                                      false,
	}
	for _, r := range reqs {
		if strings.HasSuffix(r, "/go.mod") {
			t.Fatalf("go.sum /go.mod suffix leaked into requirement %q", r)
		}
		if _, ok := want[r]; ok {
			want[r] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("missing decoded module requirement %q in %v", k, reqs)
		}
	}
	if got := encodeGoModulePath("github.com/Pi-in-Go/PiG"); got != "github.com/!pi-in-!go/!pi!g" {
		t.Fatalf("encodeGoModulePath mismatch: %q", got)
	}

	// Regression: 4-field local path replace and replace (...) blocks must never panic.
	localReplaceMod := `module example.com/x

go 1.22

replace example.com/foo => ./third_party/foo
replace (
	example.com/bar v1.0.0 => ../local/bar
	example.com/baz => example.com/baz-fork v1.2.3
)
`
	repReqs := ParseGoModuleRequirements(localReplaceMod, "")
	if len(repReqs) != 1 || repReqs[0] != "example.com/baz-fork@v1.2.3" {
		t.Fatalf("expected only remote versioned replace [example.com/baz-fork@v1.2.3], got %v", repReqs)
	}
}

func TestHostLLMProxy_EnforcesWhitelistAuthStripQuotaAndSingleV1Path(t *testing.T) {
	var seenAuth, seenPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		if r.URL.Path == "/v1/redirect" {
			http.Redirect(w, r, "http://evil.example/steal", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-1",
			"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7},
		})
	}))
	defer upstream.Close()

	sock := filepath.Join(t.TempDir(), "llm.sock")
	proxy, err := StartHostLLMProxy(HostLLMProxyConfig{
		SocketPath:      sock,
		UpstreamBaseURL: upstream.URL + "/v1",
		AllowedModels:   []string{"group/reviewer"},
		MaxRequests:     4,
		UpstreamKey:     "host-real-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	cli := DialHostUDS(context.Background(), sock)

	// 1. Forbidden path/method -> 403.
	resp, err := cli.Get("http://uds/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on GET /v1/models, got %d", resp.StatusCode)
	}

	// 2. Non-allowlisted model -> 403.
	reqBadModel, _ := http.NewRequest(http.MethodPost, "http://uds/v1/chat/completions", strings.NewReader(`{"model":"gpt-4-unlisted"}`))
	resp, err = cli.Do(reqBadModel)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on non-allowlisted model, got %d", resp.StatusCode)
	}

	// 3. Body > 4 MiB -> 413.
	big := bytes.Repeat([]byte("a"), int(MaxLLMRequestBody)+16)
	reqBig, _ := http.NewRequest(http.MethodPost, "http://uds/v1/chat/completions", bytes.NewReader(big))
	resp, err = cli.Do(reqBig)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on >4MiB request, got %d", resp.StatusCode)
	}

	// 4. Allowed model: strips client Authorization, injects host key, no double /v1/v1.
	reqOK, _ := http.NewRequest(http.MethodPost, "http://uds/v1/chat/completions", strings.NewReader(`{"model":"group/reviewer","messages":[]}`))
	reqOK.Header.Set("Authorization", "Bearer sandbox-spoofed")
	resp, err = cli.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on allowed model, got %d", resp.StatusCode)
	}
	if seenAuth != "Bearer host-real-key" {
		t.Fatalf("expected host key injected, got %q", seenAuth)
	}
	if seenPath != "/v1/chat/completions" {
		t.Fatalf("expected single /v1/chat/completions path (no double /v1/v1), got %q", seenPath)
	}

	// 5. Quota exhausted (MaxRequests=4 already reached) -> 403.
	reqQuota, _ := http.NewRequest(http.MethodPost, "http://uds/v1/chat/completions", strings.NewReader(`{"model":"group/reviewer"}`))
	resp, err = cli.Do(reqQuota)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 after MaxRequests quota, got %d", resp.StatusCode)
	}
	// 6. Verify private 0600 UDS socket permissions (no other local UID can connect).
	if info, err := os.Stat(sock); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 UDS socket mode, got perm=%o err=%v", info.Mode().Perm(), err)
	}
	stats := proxy.Stats()
	if stats.Allowed != 1 || stats.PromptTokens != 11 || stats.OutputTokens != 7 || stats.Denied != 4 {
		t.Fatalf("unexpected proxy stats: %+v", stats)
	}
}

func TestStage_PrivatePermsAndOverlayWorkMount(t *testing.T) {
	runner := NewRunner(config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true})
	st, cleanup, err := runner.PrepareToolStage([]string{}, StageOptions{})
	if err != nil {
		t.Fatalf("PrepareToolStage: %v", err)
	}
	defer cleanup()

	if info, err := os.Stat(st.Root); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 stage root, got perm=%o err=%v", info.Mode().Perm(), err)
	}
	if os.Geteuid() == 0 && (st.UID < ephemeralUIDMin || st.UID > ephemeralUIDMax) {
		t.Fatalf("expected ephemeral private UID in [%d,%d] (not shared 65534), got %d", ephemeralUIDMin, ephemeralUIDMax, st.UID)
	}
	if info, err := os.Stat(st.Run); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("expected root-owned 0755 stage run dir inside 0700 root, got perm=%o err=%v", info.Mode().Perm(), err)
	}
	joined := strings.Join(st.BwrapArgs(runner.Cfg, "/work", []string{"/bin/true"}), " ")
	if !strings.Contains(joined, "--overlay-src "+st.Work+" --tmp-overlay /work") {
		t.Fatalf("expected --overlay-src + --tmp-overlay /work to block same-fs hardlinks, got: %s", joined)
	}
	if strings.Contains(joined, "--bind "+st.Work+" /work") {
		t.Fatalf("must NOT directly --bind st.Work to /work: %s", joined)
	}

	// Regression: StageRoleTools MUST fail closed when a required role tool is excluded or absent.
	restricted := NewRunner(config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true, AllowedTools: []string{"node"}})
	if err := restricted.StageRoleTools(st, []string{"pig", "nw-relay"}); err == nil || !strings.Contains(err.Error(), "pig") {
		t.Fatalf("expected StageRoleTools fail-closed error when pig is excluded, got %v", err)
	}
}

func TestSandbox_FontsMountAndExecWithOutputDirIsolation(t *testing.T) {
	cfg := config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true, TmpfsSizeMB: 256}
	joined := strings.Join(MandatoryArgs(cfg), " ")
	if !strings.Contains(joined, "--ro-bind-try /etc/fonts /etc/fonts") {
		t.Fatalf("MandatoryArgs must read-only mount /etc/fonts for CJK rendering: %s", joined)
	}

	runner := NewRunner(cfg)
	st, cleanup, err := runner.PrepareToolStage(nil, StageOptions{NoTools: true})
	if err != nil {
		t.Fatalf("PrepareToolStage: %v", err)
	}
	defer cleanup()

	if info, err := os.Stat(st.Out); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		if err != nil {
			t.Fatalf("expected 0700 st.Out, stat error: %v", err)
		}
		t.Fatalf("expected 0700 st.Out, got perm=%o", info.Mode().Perm())
	}
	// Runner.Exec args must never mount any writable host directory (including st.Out).
	execArgs := strings.Join(st.BwrapArgs(cfg, "/work", []string{"/bin/true"}), " ")
	if strings.Contains(execArgs, "/out") || strings.Contains(execArgs, "--bind ") {
		t.Fatalf("Runner.Exec must stay read-only without --bind: %s", execArgs)
	}
	// bwrapArgsWithExtra appends caller-supplied hidden output mounts before --chdir.
	outArgs := strings.Join(st.bwrapArgsWithExtra(cfg, "/work", []string{"/bin/true"}, []string{"--bind", st.Out, "/run/nw-out-test"}), " ")
	if !strings.Contains(outArgs, "--bind "+st.Out+" /run/nw-out-test") {
		t.Fatalf("bwrapArgsWithExtra must bind its output dir at the hidden mount: %s", outArgs)
	}

	if err := CheckAvailability(cfg); err != nil {
		t.Skipf("real bwrap unavailable: %v", err)
	}
	pngHeader := `\x89PNG\r\n\x1a\n`
	mp4Header := `\x00\x00\x00\x18ftypisom\x00\x00\x02\x00isomiso2`
	cmd := []string{"/bin/sh", "-c", `
set -e
printf '%s|%s|%d' "$NIGHTWATCH_PREVIEW_DIR" "$XDG_CACHE_HOME" "$([ ! -e /out ] && echo 1 || echo 0)"
printf '` + pngHeader + `body' > "$NIGHTWATCH_PREVIEW_DIR/keep.png"
printf '` + mp4Header + `mdat' > "$NIGHTWATCH_PREVIEW_DIR/keep.mp4"
echo plain > "$NIGHTWATCH_PREVIEW_DIR/ignore.txt"
ln -s "$NIGHTWATCH_PREVIEW_DIR/keep.png" "$NIGHTWATCH_PREVIEW_DIR/symlink.png"
ln -s "$NIGHTWATCH_PREVIEW_DIR/keep.mp4" "$NIGHTWATCH_PREVIEW_DIR/symlink.mp4"
: > "$NIGHTWATCH_PREVIEW_DIR/empty.mp4"
dd if=/dev/zero of="$NIGHTWATCH_PREVIEW_DIR/oversize.mp4" bs=1 count=0 seek=8388609 2>/dev/null || true
`}
	res1, out1, err := runner.ExecWithOutputDir(context.Background(), st, "/work", cmd, nil, 30*time.Second)
	if out1 != "" {
		defer os.RemoveAll(out1)
	}
	if err != nil || res1.ExitCode != 0 {
		t.Fatalf("ExecWithOutputDir first run failed: exit=%d err=%v out=%s", res1.ExitCode, err, res1.Stdout)
	}
	if strings.TrimSpace(res1.Stdout) != "/tmp/nw-preview|/tmp/xdg|1" {
		t.Fatalf("expected NIGHTWATCH_PREVIEW_DIR=/tmp/nw-preview, XDG_CACHE_HOME=/tmp/xdg, no /out; got %q", res1.Stdout)
	}
	for _, kept := range []string{"keep.png", "keep.mp4"} {
		info, statErr := os.Lstat(filepath.Join(out1, kept))
		if statErr != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("expected regular non-symlink %s harvested into out1: info=%+v err=%v", kept, info, statErr)
		}
	}
	for _, blocked := range []string{"ignore.txt", "symlink.png", "symlink.mp4", "empty.mp4", "oversize.mp4"} {
		if _, err := os.Lstat(filepath.Join(out1, blocked)); !os.IsNotExist(err) {
			t.Fatalf("non-media, symlink, empty, or >8MiB %s must never be copied to host outDir (err=%v)", blocked, err)
		}
	}
	if entries, _ := os.ReadDir(st.Out); len(entries) != 0 {
		t.Fatalf("st.Out must remain untouched by per-invocation output dirs, got %v", entries)
	}

	// Harvest cap: even if 12 regular .png files exist in /tmp/nw-preview, at most 8 reach host disk.
	manyCmd := []string{"/bin/sh", "-c", `
i=1
while [ "$i" -le 12 ]; do
  printf '\x89PNG\r\n\x1a\nx' > "$NIGHTWATCH_PREVIEW_DIR/p-$i.png"
  i=$((i + 1))
done
`}
	res2, out2, err := runner.ExecWithOutputDir(context.Background(), st, "/work", manyCmd, nil, 30*time.Second)
	if out2 != "" {
		defer os.RemoveAll(out2)
	}
	if err != nil || res2.ExitCode != 0 {
		t.Fatalf("ExecWithOutputDir second run failed: exit=%d err=%v", res2.ExitCode, err)
	}
	if out2 == out1 {
		t.Fatalf("ExecWithOutputDir must use a fresh isolated output dir per invocation (both %q)", out1)
	}
	harvested, err := os.ReadDir(out2)
	if err != nil || len(harvested) != 8 {
		t.Fatalf("expected harvest cap of 8 files in host outDir, got %d err=%v", len(harvested), err)
	}
}
