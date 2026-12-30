package release

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/netutil"
	"github.com/dorokuma/nightwatch/internal/store"
)

func TestSemVerAndASCIICommitSubject(t *testing.T) {
	v, err := ParseSemVer("0.17.15")
	if err != nil || v.String() != "0.17.15" {
		t.Fatalf("ParseSemVer failed: %+v err=%v", v, err)
	}
	for _, bad := range []string{"v1.0.0", "1.0", "01.2.3", "1.2.3-rc1", ""} {
		if _, err := ParseSemVer(bad); err == nil {
			t.Fatalf("expected invalid semver %q rejected", bad)
		}
	}
	p, _ := BumpSemVer(v, "patch")
	mn, _ := BumpSemVer(v, "minor")
	mj, _ := BumpSemVer(v, "major")
	if p.String() != "0.17.16" || mn.String() != "0.18.0" || mj.String() != "1.0.0" {
		t.Fatalf("unexpected bumps: patch=%s minor=%s major=%s", p, mn, mj)
	}
	if _, err := BumpSemVer(v, "bogus"); err == nil {
		t.Fatal("expected bogus bump rejected")
	}

	subj := FormatASCIICommitSubject("feat(路由): 修复中文标题并支持超长描述测试一下超过七十二个字符截断逻辑abcdefghij1234567890", 42)
	if len(subj) > 72 || !strings.HasSuffix(subj, "(#42)") || !strings.HasPrefix(subj, "feat:") {
		t.Fatalf("unexpected ASCII commit subject: %q (len=%d)", subj, len(subj))
	}
	for i := 0; i < len(subj); i++ {
		if subj[i] < 0x20 || subj[i] > 0x7e {
			t.Fatalf("non-ASCII byte 0x%x in subject %q", subj[i], subj)
		}
	}
}

func setupRepoWithBareOrigin(t *testing.T, releaseScript string) (bareDir, repoDir, baseSHA, prHeadSHA string) {
	t.Helper()
	bareDir = filepath.Join(t.TempDir(), "origin.git")
	repoDir = filepath.Join(t.TempDir(), "repo")
	git := func(dir string, args ...string) string {
		t.Helper()
		full := append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
		cmd := exec.Command("git", full...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git -C %s %v: %v\n%s", dir, args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	_ = os.MkdirAll(bareDir, 0o755)
	_ = os.MkdirAll(repoDir, 0o755)
	git(bareDir, "init", "--bare", "-b", "main")
	git(repoDir, "init", "-b", "main")
	git(repoDir, "config", "user.name", "Test")
	git(repoDir, "config", "user.email", "test@example.com")
	git(repoDir, "remote", "add", "origin", bareDir)

	_ = os.WriteFile(filepath.Join(repoDir, "VERSION"), []byte("0.1.0\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(repoDir, "mods", "loupe"), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "mods", "loupe", "VERSION"), []byte("0.1.0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "CHANGELOG.md"), []byte("# Changelog\n\n## [0.1.0] - 2026-01-01\n\n- Initial\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(repoDir, "scripts"), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "scripts", "release-check.sh"), []byte(releaseScript), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("v1\n"), 0o644)
	git(repoDir, "add", ".")
	git(repoDir, "commit", "-m", "chore: init")
	git(repoDir, "push", "-u", "origin", "main")
	baseSHA = git(repoDir, "rev-parse", "HEAD")

	git(repoDir, "checkout", "-b", "pr-12")
	_ = os.WriteFile(filepath.Join(repoDir, "app.txt"), []byte("v2\n"), 0o644)
	git(repoDir, "add", "app.txt")
	git(repoDir, "commit", "-m", "fix: update app")
	prHeadSHA = git(repoDir, "rev-parse", "HEAD")
	git(repoDir, "checkout", "main")
	return bareDir, repoDir, baseSHA, prHeadSHA
}

func TestReleaseEngine_DirtyWorkspaceAndLocalFailureZeroRemotePollution(t *testing.T) {
	t.Setenv("NIGHTWATCH_GITHUB_READ_TOKEN", "ghp_read_dummy")
	t.Setenv("NIGHTWATCH_GITHUB_WRITE_TOKEN", "ghp_write_dummy")
	failScript := "#!/bin/sh\necho 'simulated local gate failure' >&2\nexit 1\n"
	bareDir, repoDir, baseSHA, prHeadSHA := setupRepoWithBareOrigin(t, failScript)

	stateDir := t.TempDir()
	st, err := store.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg, err := config.Parse(`
[[repos]]
name = "demo"
path = "`+repoDir+`"
remote_repo = "acme/demo"

  [repos.release]
  enabled = true
  adapter_mode = "script_assets"

[daemon]
state_dir = "`+stateDir+`"
`, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	repo := cfg.EffectiveRepos()[0]
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-dirty", RepoID: repo.RepoID(), PRNumber: 12, PRTitle: "fix: demo",
		BaseBranch: "main", BaseSHA: baseSHA, PRHeadSHA: prHeadSHA, ApprovedHeadSHA: prHeadSHA,
		ProposedSemver: "patch", State: store.PRStateApprovedQueued,
	}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	eng := &Engine{Cfg: cfg, Store: st, SkipPublishedVerify: true}

	// 1. Dirty host workspace MUST abort before any remote push.
	_ = os.WriteFile(filepath.Join(repoDir, "uncommitted.txt"), []byte("dirty\n"), 0o644)
	if _, err := eng.Execute(context.Background(), wf, repo, "tok-write", Options{}); !errors.Is(err, ErrHostWorkspaceDirty) {
		t.Fatalf("expected ErrHostWorkspaceDirty, got %v", err)
	}
	_ = os.Remove(filepath.Join(repoDir, "uncommitted.txt"))

	// 2. Local release-check failure MUST record FAILED and leave bare origin untouched!
	res, err := eng.Execute(context.Background(), wf, repo, "tok-write", Options{})
	if err == nil {
		t.Fatal("expected local release-check failure")
	}
	bareHead, _ := exec.Command("git", "-C", bareDir, "rev-parse", "refs/heads/main").CombinedOutput()
	if strings.TrimSpace(string(bareHead)) != baseSHA {
		t.Fatalf("origin/main MUST NOT move on local release failure: got=%s want=%s", strings.TrimSpace(string(bareHead)), baseSHA)
	}
	bareTags, _ := exec.Command("git", "-C", bareDir, "tag", "-l").CombinedOutput()
	if strings.TrimSpace(string(bareTags)) != "" {
		t.Fatalf("origin MUST NOT have tags on local failure: %q", string(bareTags))
	}
	rec, err := st.GetReleaseRecord(res.ReleaseID)
	if err != nil || rec.State != store.PRReleaseStateFailed {
		t.Fatalf("expected FAILED release record, got %+v err=%v", rec, err)
	}
}

func TestReleaseEngine_ModeAScriptAssetsAndModeB1TagTriggersCI(t *testing.T) {
	t.Setenv("NIGHTWATCH_GITHUB_READ_TOKEN", "ghp_read_dummy")
	t.Setenv("NIGHTWATCH_GITHUB_WRITE_TOKEN", "ghp_write_dummy")
	// Mode A: script_assets produces .tar.gz + .sha256 in --out dir and uploads to httptest GitHub API.
	modeAScript := `#!/bin/sh
set -e
OUT=""
while [ $# -gt 0 ]; do
  case "$1" in
    --out) OUT="$2"; shift 2 ;;
    --published) exit 0 ;;
    *) shift ;;
  esac
done
VER=$(tr -d '\n' < VERSION)
tar -czf "$OUT/demo-$VER.tar.gz" VERSION app.txt
sha256sum "$OUT/demo-$VER.tar.gz" > "$OUT/demo-$VER.tar.gz.sha256"
`
	bareA, repoA, baseA, headA := setupRepoWithBareOrigin(t, modeAScript)
	var mu sync.Mutex
	var uploaded []string
	var seenAuth string
	var ghServer *httptest.Server
	ghServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth = r.Header.Get("Authorization")
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/releases"):
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         101,
				"tag_name":   "v0.1.1",
				"html_url":   ghServer.URL + "/acme/demo/releases/tag/v0.1.1",
				"upload_url": ghServer.URL + "/uploads/101{?name,label}",
			})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/uploads/"):
			_, _ = io.ReadAll(r.Body)
			name := r.URL.Query().Get("name")
			mu.Lock()
			uploaded = append(uploaded, name)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 202, "name": name, "size": 123})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghServer.Close()

	stateDir := t.TempDir()
	st, err := store.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg, err := config.Parse(`
[[repos]]
name = "demo"
path = "`+repoA+`"
remote_repo = "acme/demo"

  [repos.pr_poll]
  api_base_url = "`+ghServer.URL+`"

  [repos.release]
  enabled = true
  adapter_mode = "script_assets"

[daemon]
state_dir = "`+stateDir+`"
`, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	repo := cfg.EffectiveRepos()[0]
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-modea", RepoID: repo.RepoID(), PRNumber: 12, PRTitle: "fix: 模式A测试更新",
		BaseBranch: "main", BaseSHA: baseA, PRHeadSHA: headA, ApprovedHeadSHA: headA,
		ProposedSemver: "patch", State: store.PRStateApprovedQueued,
		WaiverDecisionJSON: `{"actor":"owner","consider_inbox":["record follow-up debt"]}`,
	}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	eng := &Engine{Cfg: cfg, Store: st, SkipPublishedVerify: false}
	beforePushCalled := false
	resA, err := eng.Execute(context.Background(), wf, repo, "ghp_write_secret", Options{
		OnBeforePush: func() error { beforePushCalled = true; return nil },
	})
	if err != nil {
		t.Fatalf("Mode A Execute failed: %v", err)
	}
	defer resA.Cleanup()
	if !beforePushCalled || resA.TagName != "v0.1.1" || resA.NextVersion != "0.1.1" || len(uploaded) != 2 {
		t.Fatalf("unexpected Mode A result: beforePush=%v res=%+v uploaded=%v", beforePushCalled, resA, uploaded)
	}
	if seenAuth != "Bearer ghp_write_secret" {
		t.Fatalf("expected Write PAT auth header, got %q", seenAuth)
	}
	// Verify sibling VERSION, inbox.md, and bare origin tag!
	if b, _ := os.ReadFile(filepath.Join(repoA, "mods", "loupe", "VERSION")); strings.TrimSpace(string(b)) != "0.1.1" {
		t.Fatalf("expected sibling VERSION synced to 0.1.1, got %q", string(b))
	}
	// Since .agents/ is not in .gitignore of repoA, accepted consider items go to stateDir/accepted-inbox/
	// without dirtying the host workspace!
	if dirty, _ := exec.Command("git", "-C", repoA, "status", "--porcelain").CombinedOutput(); strings.TrimSpace(string(dirty)) != "" {
		t.Fatalf("expected host workspace still clean after Mode A release, got:\n%s", string(dirty))
	}
	fallbackInbox := filepath.Join(stateDir, "accepted-inbox", sanitizePathSeg(repo.RepoID())+".md")
	if b, _ := os.ReadFile(fallbackInbox); !strings.Contains(string(b), "record follow-up debt") {
		t.Fatalf("expected accepted consider_inbox recorded in %s, got %q", fallbackInbox, string(b))
	}
	if out, _ := exec.Command("git", "-C", bareA, "tag", "-l", "v0.1.1").CombinedOutput(); strings.TrimSpace(string(out)) != "v0.1.1" {
		t.Fatalf("expected v0.1.1 tag pushed to origin, got %q", string(out))
	}
	recA, _ := st.GetReleaseRecord(resA.ReleaseID)
	if recA.State != store.PRReleaseStateVerified {
		t.Fatalf("expected VERIFIED release record, got %+v", recA)
	}

	// Untrusted upload host MUST be rejected fail-closed!
	badGH := NewGitHubClient("https://api.github.com", "tok", netutil.ProxyConfig{})
	if _, err := badGH.UploadReleaseAsset(context.Background(), "https://evil.example/upload{?name}", filepath.Join(repoA, "VERSION")); err == nil {
		t.Fatal("expected untrusted upload host rejected")
	}

	// Mode B1: tag_triggers_ci pushes tag then polls until CI publishes assets + SHA256SUMS.
	modeBScript := "#!/bin/sh\nset -e\ntest -f VERSION\n"
	bareB, repoB, baseB, headB := setupRepoWithBareOrigin(t, modeBScript)
	var polls atomic.Int32
	var b1Server *httptest.Server
	b1Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := polls.Add(1)
		if n == 1 {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":       303,
			"tag_name": "v0.2.0",
			"html_url": b1Server.URL + "/acme/engram/releases/tag/v0.2.0",
			"draft":    false,
			"assets": []map[string]any{
				{"id": 1, "name": "engram-linux-amd64", "size": 4096},
				{"id": 2, "name": "SHA256SUMS", "size": 128},
			},
		})
	}))
	defer b1Server.Close()

	cfgB, err := config.Parse(`
[[repos]]
name = "engram"
path = "`+repoB+`"
remote_repo = "acme/engram"

  [repos.pr_poll]
  api_base_url = "`+b1Server.URL+`"

  [repos.release]
  enabled = true
  adapter_mode = "tag_triggers_ci"

[daemon]
state_dir = "`+stateDir+`"
`, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	repoBTarget := cfgB.EffectiveRepos()[0]
	wfB, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-modeb1", RepoID: repoBTarget.RepoID(), PRNumber: 13, PRTitle: "feat: add index",
		BaseBranch: "main", BaseSHA: baseB, PRHeadSHA: headB, ApprovedHeadSHA: headB,
		ProposedSemver: "minor", State: store.PRStateApprovedQueued,
	}, 2000)
	if err != nil {
		t.Fatal(err)
	}
	engB := &Engine{Cfg: cfgB, Store: st, CIPollInterval: 20 * time.Millisecond, CIPollTimeout: 3 * time.Second}
	resB, err := engB.Execute(context.Background(), wfB, repoBTarget, "ghp_write_b1", Options{})
	if err != nil {
		t.Fatalf("Mode B1 Execute failed: %v", err)
	}
	defer resB.Cleanup()
	if resB.TagName != "v0.2.0" || polls.Load() < 2 {
		t.Fatalf("unexpected Mode B1 result: %+v polls=%d", resB, polls.Load())
	}
	if out, _ := exec.Command("git", "-C", bareB, "tag", "-l", "v0.2.0").CombinedOutput(); strings.TrimSpace(string(out)) != "v0.2.0" {
		t.Fatalf("expected v0.2.0 tag pushed to origin, got %q", string(out))
	}
}

func TestReleaseEngine_R1Regressions_NoPATLeakChangelogExactFFOnlyAndFailPreservesRecord(t *testing.T) {
	t.Setenv("NIGHTWATCH_GITHUB_READ_TOKEN", "ghp_read_dummy_r1")
	t.Setenv("NIGHTWATCH_GITHUB_WRITE_TOKEN", "ghp_write_secret_r1")

	// 1. Regression: CHANGELOG exact heading match must NOT skip 1.2.4 when 1.2.40 or 1.2.4-rc.1 exist.
	clDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(clDir, "VERSION"), []byte("1.2.3\n"), 0o644)
	_ = os.WriteFile(filepath.Join(clDir, "CHANGELOG.md"), []byte("# Changelog\n\n## [1.2.40] - 2026-01-01\n\n- future\n\n## [1.2.4-rc.1] - 2026-01-01\n\n- rc\n"), 0o644)
	_, nxt, _, err := BumpRepoVersionFiles(clDir, "patch", "fix: exact changelog", time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC))
	if err != nil || nxt != "1.2.4" {
		t.Fatalf("BumpRepoVersionFiles failed: nxt=%q err=%v", nxt, err)
	}
	if b, _ := os.ReadFile(filepath.Join(clDir, "CHANGELOG.md")); !strings.Contains(string(b), "## [1.2.4] - 2026-12-30") {
		t.Fatalf("expected exact ## [1.2.4] section added despite 1.2.40/1.2.4-rc.1, got:\n%s", string(b))
	}

	// 2. Regression: release-check.sh must NOT receive GH_TOKEN or GIT_ASKPASS or Write PAT,
	// AND zero /tmp/nightwatch-gh-*/git-askpass.sh containing our Write PAT may exist on disk
	// while repo scripts run (Oracle R2 #4), AND post-staging CreateRelease failure must preserve
	// TagName/ReleaseCommitSHA & remove temp assets dir!
	probeFile := filepath.Join(t.TempDir(), "env-probe.txt")
	checkScript := `#!/bin/sh
set -e
printf 'GH_TOKEN=%s\nGIT_ASKPASS=%s\nWRITE=%s\n' "${GH_TOKEN:-}" "${GIT_ASKPASS:-}" "${NIGHTWATCH_GITHUB_WRITE_TOKEN:-}" > '` + probeFile + `'
if grep -rl 'ghp_write_secret_r1' /tmp/nightwatch-gh-* 2>/dev/null; then
  echo "LEAKED_ASKPASS_ON_DISK" >&2
  exit 99
fi
OUT=""
while [ $# -gt 0 ]; do
  case "$1" in
    --out) OUT="$2"; shift 2 ;;
    *) shift ;;
  esac
done
VER=$(tr -d '\n' < VERSION)
tar -czf "$OUT/demo-$VER.tar.gz" VERSION app.txt
`
	_, repoDir, baseSHA, headSHA := setupRepoWithBareOrigin(t, checkScript)
	failGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "simulated 500", http.StatusInternalServerError)
	}))
	defer failGH.Close()

	stateDir := t.TempDir()
	st, err := store.Open(filepath.Join(stateDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg, err := config.Parse(`
[[repos]]
name = "demo"
path = "`+repoDir+`"
remote_repo = "acme/demo"

  [repos.pr_poll]
  api_base_url = "`+failGH.URL+`"

  [repos.release]
  enabled = true
  adapter_mode = "script_assets"

[daemon]
state_dir = "`+stateDir+`"
`, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	repo := cfg.EffectiveRepos()[0]
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-r1-reg", RepoID: repo.RepoID(), PRNumber: 99, PRTitle: "fix: r1",
		BaseBranch: "main", BaseSHA: baseSHA, PRHeadSHA: headSHA, ApprovedHeadSHA: headSHA,
		ProposedSemver: "patch", State: store.PRStateApprovedQueued,
	}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	eng := &Engine{Cfg: cfg, Store: st, SkipPublishedVerify: true}
	res, err := eng.Execute(context.Background(), wf, repo, "ghp_write_secret_r1", Options{})
	if err == nil {
		t.Fatal("expected CreateRelease 500 failure")
	}
	// Verify repo script saw ZERO PAT / GH_TOKEN / GIT_ASKPASS!
	probeRaw, _ := os.ReadFile(probeFile)
	if string(probeRaw) != "GH_TOKEN=\nGIT_ASKPASS=\nWRITE=\n" {
		t.Fatalf("repo release script MUST NOT see GH_TOKEN/GIT_ASKPASS/PAT, got:\n%s", string(probeRaw))
	}
	// Verify FAILED release_record preserved TagName, NextVersion, ReleaseCommitSHA!
	rec, gErr := st.GetReleaseRecord(res.ReleaseID)
	if gErr != nil || rec.State != store.PRReleaseStateFailed || rec.TagName != "v0.1.1" || rec.ReleaseCommitSHA == "" {
		t.Fatalf("FAILED release_record lost tag/commit metadata: %+v err=%v", rec, gErr)
	}
	if res.StagedAssetsDir != "" {
		t.Fatalf("expected failed Execute to clean and clear StagedAssetsDir, got %q", res.StagedAssetsDir)
	}

	// 3. Regression: fastForwardHostBranch refuses non-fast-forward update-ref when local main has unpushed commit B.
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	git("checkout", "main")
	_ = os.WriteFile(filepath.Join(repoDir, "local-only.txt"), []byte("keep me\n"), 0o644)
	git("add", "local-only.txt")
	git("commit", "-m", "chore: local unpushed commit B")
	localB := git("rev-parse", "HEAD")
	git("checkout", "-b", "side")
	if err := fastForwardHostBranch(context.Background(), repoDir, "main", rec.ReleaseCommitSHA, os.Environ()); err == nil {
		t.Fatal("expected fastForwardHostBranch to refuse non-fast-forward update-ref dropping local commit B")
	}
	if got := git("rev-parse", "refs/heads/main"); got != localB {
		t.Fatalf("local unpushed commit B was overwritten on main: got=%s want=%s", got, localB)
	}

	// 4. Regression (Oracle R2 #1 / Should #1): fastForwardHostBranch MUST refuse advancing main
	// when ANOTHER worktree also has refs/heads/main checked out, EVEN when repoDir itself is on main!
	git("checkout", "main")
	dupWT := filepath.Join(t.TempDir(), "dup-main-wt")
	git("worktree", "add", "--force", "--force", dupWT, "main")
	defer func() {
		_, _ = exec.Command("git", "-C", repoDir, "worktree", "remove", "--force", "--force", dupWT).CombinedOutput()
	}()
	// Create a strict fast-forward descendant C on detached HEAD so merge --ff-only would succeed without the guard.
	ffWT := filepath.Join(t.TempDir(), "ff-desc-wt")
	git("worktree", "add", "--detach", ffWT, localB)
	defer func() {
		_, _ = exec.Command("git", "-C", repoDir, "worktree", "remove", "--force", "--force", ffWT).CombinedOutput()
	}()
	_ = os.WriteFile(filepath.Join(ffWT, "ff.txt"), []byte("descendant\n"), 0o644)
	cmdAdd := exec.Command("git", "-C", ffWT, "-c", "core.hooksPath=/dev/null", "add", "ff.txt")
	if out, err := cmdAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add in ffWT: %v\n%s", err, string(out))
	}
	cmdCommit := exec.Command("git", "-C", ffWT, "-c", "core.hooksPath=/dev/null", "-c", "user.name=T", "-c", "user.email=t@e", "commit", "-m", "chore: ff descendant C")
	if out, err := cmdCommit.CombinedOutput(); err != nil {
		t.Fatalf("git commit in ffWT: %v\n%s", err, string(out))
	}
	descOut, _ := exec.Command("git", "-C", ffWT, "rev-parse", "HEAD").CombinedOutput()
	descC := strings.TrimSpace(string(descOut))
	if err := fastForwardHostBranch(context.Background(), repoDir, "main", descC, os.Environ()); err == nil || !strings.Contains(err.Error(), "another worktree") {
		t.Fatalf("expected fastForwardHostBranch to refuse duplicate checked-out main worktree, got %v", err)
	}
	if got := git("rev-parse", "refs/heads/main"); got != localB {
		t.Fatalf("main moved despite duplicate worktree checkout: got=%s want=%s", got, localB)
	}

	// 5. Regression (Oracle R2 #2): Mode A collectStagedAssets / sha256File / UploadReleaseAsset
	// MUST reject symlinked assets fail-closed (prevents uploading /etc/passwd or host files).
	staged := t.TempDir()
	sensitiveHostFile := filepath.Join(t.TempDir(), "host-sensitive.txt")
	_ = os.WriteFile(sensitiveHostFile, []byte("TOP_SENSITIVE_HOST_BYTES"), 0o600)
	symlinkAsset := filepath.Join(staged, "leak.tar.gz")
	if err := os.Symlink(sensitiveHostFile, symlinkAsset); err != nil {
		t.Fatal(err)
	}
	if _, err := collectStagedAssets(staged, []string{"*.tar.gz"}); err == nil {
		t.Fatal("expected collectStagedAssets (glob) to reject symlink asset fail-closed")
	}
	if _, err := collectStagedAssets(staged, nil); err == nil {
		t.Fatal("expected collectStagedAssets (readdir) to reject symlink asset fail-closed")
	}
	if _, err := sha256File(symlinkAsset); err == nil {
		t.Fatal("expected sha256File (O_NOFOLLOW) to reject symlink asset")
	}
	ghCli := NewGitHubClient(failGH.URL, "tok", netutil.ProxyConfig{})
	if _, err := ghCli.UploadReleaseAsset(context.Background(), failGH.URL+"/uploads/1{?name}", symlinkAsset); err == nil {
		t.Fatal("expected UploadReleaseAsset (O_NOFOLLOW) to reject symlink asset")
	}

	// 6. Regression (Reviewer R2 #5): appendAcceptedConsiderInbox git check-ignore hit branch
	// writes into repo/.agents/notes/inbox.md when gitignored without dirtying `git status`.
	ignDir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "T"},
		{"config", "user.email", "t@e"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", ignDir, "-c", "core.hooksPath=/dev/null"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	_ = os.WriteFile(filepath.Join(ignDir, ".gitignore"), []byte(".agents/\n"), 0o644)
	_, _ = exec.Command("git", "-C", ignDir, "-c", "core.hooksPath=/dev/null", "add", ".gitignore").CombinedOutput()
	_, _ = exec.Command("git", "-C", ignDir, "-c", "core.hooksPath=/dev/null", "commit", "-m", "chore: ignore agents").CombinedOutput()
	wfIgn := store.PRWorkflow{RepoID: "ign-repo", PRNumber: 55, WaiverDecisionJSON: `{"actor":"owner","consider_inbox":["ignored inbox item"]}`}
	if err := appendAcceptedConsiderInbox(ignDir, t.TempDir(), wfIgn, os.Environ()); err != nil {
		t.Fatalf("appendAcceptedConsiderInbox check-ignore branch failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(ignDir, ".agents", "notes", "inbox.md")); err != nil || !strings.Contains(string(b), "ignored inbox item") {
		t.Fatalf("expected gitignored .agents/notes/inbox.md written, got %q err=%v", string(b), err)
	}
	if stOut, _ := exec.Command("git", "-C", ignDir, "status", "--porcelain").CombinedOutput(); strings.TrimSpace(string(stOut)) != "" {
		t.Fatalf("gitignored inbox write must keep workspace clean, got %q", string(stOut))
	}

	// 7. Regression (Oracle R3 Should #2): clean host main with unpushed local commit B ahead of
	// origin/main MUST abort BEFORE any remote push with ErrHostBranchDiverged (zero origin mutation)!
	divBare, divRepo, divBase, divHead := setupRepoWithBareOrigin(t, "#!/bin/sh\nexit 0\n")
	for _, args := range [][]string{
		{"checkout", "main"},
	} {
		_, _ = exec.Command("git", append([]string{"-C", divRepo, "-c", "core.hooksPath=/dev/null"}, args...)...).CombinedOutput()
	}
	_ = os.WriteFile(filepath.Join(divRepo, "hotfix-local.txt"), []byte("unpushed B\n"), 0o644)
	_, _ = exec.Command("git", "-C", divRepo, "-c", "core.hooksPath=/dev/null", "add", "hotfix-local.txt").CombinedOutput()
	_, _ = exec.Command("git", "-C", divRepo, "-c", "core.hooksPath=/dev/null", "-c", "user.name=T", "-c", "user.email=t@e", "commit", "-m", "chore: unpushed local B").CombinedOutput()
	divState := t.TempDir()
	divST, err := store.Open(filepath.Join(divState, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer divST.Close()
	divCfg, err := config.Parse(`
[[repos]]
name = "div"
path = "`+divRepo+`"
remote_repo = "acme/div"
[repos.pr_poll]
api_base_url = "`+failGH.URL+`"
[repos.release]
enabled = true
adapter_mode = "tag_triggers_ci"
[daemon]
state_dir = "`+divState+`"
`, divState)
	if err != nil {
		t.Fatal(err)
	}
	divRepoCfg := divCfg.EffectiveRepos()[0]
	divWF, _, err := divST.UpsertPRWorkflow(store.PRWorkflow{
		WorkflowID: "prw-div", RepoID: divRepoCfg.RepoID(), PRNumber: 77, PRTitle: "fix: diverged",
		BaseBranch: "main", BaseSHA: divBase, PRHeadSHA: divHead, ApprovedHeadSHA: divHead,
		ProposedSemver: "patch", State: store.PRStateApprovedQueued,
	}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	divEng := &Engine{Cfg: divCfg, Store: divST, CIPollInterval: 5 * time.Millisecond, CIPollTimeout: 50 * time.Millisecond}
	if _, err := divEng.Execute(context.Background(), divWF, divRepoCfg, "ghp_write_div", Options{}); !errors.Is(err, ErrHostBranchDiverged) {
		t.Fatalf("expected ErrHostBranchDiverged before remote push, got %v", err)
	}
	if bareHead, _ := exec.Command("git", "-C", divBare, "rev-parse", "refs/heads/main").CombinedOutput(); strings.TrimSpace(string(bareHead)) != divBase {
		t.Fatalf("origin/main moved despite unpushed local commit B: got=%s want=%s", strings.TrimSpace(string(bareHead)), divBase)
	}
}
