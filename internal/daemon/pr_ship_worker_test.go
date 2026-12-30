package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/deploy"
	"github.com/dorokuma/nightwatch/internal/release"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

func TestPRShipWorker_EndToEndShipEmergencyRollbackLockAndBootAlert(t *testing.T) {
	bareDir := filepath.Join(t.TempDir(), "origin.git")
	repoDir := filepath.Join(t.TempDir(), "repo")
	deployTargetRoot := t.TempDir()
	modDir := filepath.Join(deployTargetRoot, "mods", "loupe")
	_ = os.MkdirAll(bareDir, 0o755)
	_ = os.MkdirAll(repoDir, 0o755)
	_ = os.MkdirAll(modDir, 0o755)
	_ = os.WriteFile(filepath.Join(modDir, "VERSION"), []byte("0.1.0\n"), 0o644)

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
	git(bareDir, "init", "--bare", "-b", "main")
	git(repoDir, "init", "-b", "main")
	git(repoDir, "config", "user.name", "Test")
	git(repoDir, "config", "user.email", "test@example.com")
	git(repoDir, "remote", "add", "origin", bareDir)

	relScript := `#!/bin/sh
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
tar -czf "$OUT/loupe-$VER.tar.gz" VERSION install.sh
`
	instScript := "#!/bin/sh\nset -e\ncp VERSION '" + filepath.Join(modDir, "VERSION") + "'\n"
	_ = os.WriteFile(filepath.Join(repoDir, "VERSION"), []byte("0.1.0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "CHANGELOG.md"), []byte("# Changelog\n\n## [0.1.0] - 2026-01-01\n\n- Init\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "install.sh"), []byte(instScript), 0o755)
	_ = os.MkdirAll(filepath.Join(repoDir, "scripts"), 0o755)
	_ = os.WriteFile(filepath.Join(repoDir, "scripts", "release-check.sh"), []byte(relScript), 0o755)
	git(repoDir, "add", ".")
	git(repoDir, "commit", "-m", "chore: init")
	git(repoDir, "push", "-u", "origin", "main")
	baseSHA := git(repoDir, "rev-parse", "HEAD")

	git(repoDir, "checkout", "-b", "pr-7")
	_ = os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("updated\n"), 0o644)
	git(repoDir, "add", "README.md")
	git(repoDir, "commit", "-m", "fix: readme")
	headSHA := git(repoDir, "rev-parse", "HEAD")
	git(repoDir, "checkout", "main")

	var ghMu sync.Mutex
	var ghServer *httptest.Server
	ghServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ghMu.Lock()
		defer ghMu.Unlock()
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/releases") {
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         1,
				"tag_name":   "v0.1.1",
				"html_url":   ghServer.URL + "/acme/loupe/releases/tag/v0.1.1",
				"upload_url": ghServer.URL + "/uploads/1{?name,label}",
			})
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/uploads/") {
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 2, "name": r.URL.Query().Get("name"), "size": 99})
			return
		}
		http.NotFound(w, r)
	}))
	defer ghServer.Close()

	var tgMu sync.Mutex
	var tgTexts []string
	var tgMsgID int64 = 100
	tgServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		tgMu.Lock()
		if txt, ok := p["text"].(string); ok {
			tgTexts = append(tgTexts, txt)
		}
		tgMsgID++
		id := tgMsgID
		tgMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": id}})
	}))
	defer tgServer.Close()

	t.Setenv("TEST_NW_READ_PAT", "ghp_read_test")
	t.Setenv("TEST_NW_WRITE_PAT", "ghp_write_test")

	stateDir := t.TempDir()
	rawCfg := `
[[repos]]
name = "loupe"
path = "` + repoDir + `"
remote_repo = "acme/loupe"

  [repos.pr_poll]
  api_base_url = "` + ghServer.URL + `"

  [repos.release]
  enabled = true
  adapter_mode = "script_assets"

  [repos.deploy]
  enabled = true
  strategy = "archive_install"
  install_cmd = "sh ./install.sh"
  target_paths = ["` + modDir + `"]

  [repos.healthcheck]
  probe_cmd = "test \"$(tr -d '\\n' < '` + filepath.Join(modDir, "VERSION") + `')\" = \"$NIGHTWATCH_EXPECTED_VERSION\""

[credentials]
github_read_token_env = "TEST_NW_READ_PAT"
github_write_token_env = "TEST_NW_WRITE_PAT"
enforce_token_separation = true

[daemon]
state_dir = "` + stateDir + `"

[delivery.telegram]
enabled = true
bot_token = "bot-tok"
chat_id = "-100"
api_base_url = "` + tgServer.URL + `"
forum_topics_enabled = true
general_thread_id = 888
`
	cfg, err := config.Parse(rawCfg, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ch := &delivery.TelegramChannel{BotToken: "bot-tok", ChatID: "-100", APIBaseURL: tgServer.URL, Client: tgServer.Client()}
	sup, err := NewSupervisor(cfg, st, worktree.NewManager(), &agent.FuncEngine{}, []delivery.Channel{ch})
	if err != nil {
		t.Fatal(err)
	}
	origRelFactory := releaseEngineFactory
	t.Cleanup(func() { releaseEngineFactory = origRelFactory })
	releaseEngineFactory = func(s *Supervisor) *release.Engine {
		return &release.Engine{Cfg: s.cfg, Store: s.store, SkipPublishedVerify: true}
	}
	origDepFactory := deployEngineFactory
	t.Cleanup(func() { deployEngineFactory = origDepFactory })
	deployEngineFactory = func(s *Supervisor) *deploy.Deployer {
		return &deploy.Deployer{Cfg: s.cfg, Store: s.store}
	}

	repo := sup.cfg.EffectiveRepos()[0]
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repo.RepoID(), PRNumber: 7, PRTitle: "fix: readme update",
		BaseBranch: "main", BaseSHA: baseSHA, HeadBranch: "pr-7",
		PRHeadSHA: headSHA, ApprovedHeadSHA: headSHA, ProposedSemver: "patch",
		TGChatID: -100, TGThreadID: 601, State: store.PRStateApprovedQueued,
	}, 1000)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Contended repo lock releases workflow lease cleanly without mutating APPROVED_QUEUED.
	otherLock, err := st.AcquireRepoExclusiveLock(repo.RepoID(), "other-wf", "ship", "other-boot", time.Minute, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if processed, err := sup.ProcessNextApprovedPR(context.Background()); processed || err != nil {
		t.Fatalf("expected busy repo lock to defer cleanly, got processed=%v err=%v", processed, err)
	}
	stillQueued, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if stillQueued.State != store.PRStateApprovedQueued || stillQueued.LeaseOwner != "" {
		t.Fatalf("expected APPROVED_QUEUED with cleared lease on lock contention, got %+v", stillQueued)
	}
	_ = st.ReleaseRepoExclusiveLock(repo.RepoID(), "other-wf", otherLock)

	// 2. Full merge -> Mode A release -> archive_install deploy -> DEPLOYED + 24h topic close!
	processed, err := sup.ProcessNextApprovedPR(context.Background())
	if err != nil || !processed {
		t.Fatalf("ProcessNextApprovedPR failed: processed=%v err=%v", processed, err)
	}
	deployed, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if deployed.State != store.PRStateDeployed || deployed.TopicCloseDueMs == 0 {
		t.Fatalf("expected DEPLOYED with 24h topic_close_due_ms, got state=%s close=%d", deployed.State, deployed.TopicCloseDueMs)
	}
	if b, _ := os.ReadFile(filepath.Join(modDir, "VERSION")); strings.TrimSpace(string(b)) != "0.1.1" {
		t.Fatalf("expected deployed VERSION 0.1.1, got %q", string(b))
	}

	// 3. Emergency `pd` callback rolls back to 0.1.0, verifies healthy, and blocks workflow!
	rbMsg, err := sup.PRDecisionFromTelegram(context.Background(), "pd", deployed.WorkflowID, deployed.Rev, "owner")
	if err != nil || !strings.Contains(rbMsg, "Rolled back PR #7") {
		t.Fatalf("pd emergency rollback failed: msg=%q err=%v", rbMsg, err)
	}
	if b, _ := os.ReadFile(filepath.Join(modDir, "VERSION")); strings.TrimSpace(string(b)) != "0.1.0" {
		t.Fatalf("expected VERSION rolled back to 0.1.0, got %q", string(b))
	}
	afterRB, _ := st.GetPRWorkflowByID(wf.WorkflowID)
	if afterRB.State != store.PRStateBlocked {
		t.Fatalf("expected BLOCKED after emergency rollback, got %s", afterRB.State)
	}

	// 4. Regression (Oracle R1 #2): same workflow + same boot with different operation ("ship" vs "rollback")
	// or different invocation holder ID MUST NOT re-enter AcquireRepoExclusiveLock!
	shipTok, err := st.AcquireRepoExclusiveLock(repo.RepoID(), wf.WorkflowID, "ship", sup.bootUUID+":ship1", time.Minute, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AcquireRepoExclusiveLock(repo.RepoID(), wf.WorkflowID, "rollback", sup.bootUUID+":rb1", time.Minute, time.Now().UnixMilli()); err != store.ErrRepoLockHeld {
		t.Fatalf("rollback MUST NOT re-enter active ship lock on same workflow, got %v", err)
	}
	if _, err := st.AcquireRepoExclusiveLock(repo.RepoID(), wf.WorkflowID, "ship", sup.bootUUID+":ship2", time.Minute, time.Now().UnixMilli()); err != store.ErrRepoLockHeld {
		t.Fatalf("second ship invocation MUST NOT re-enter active lock, got %v", err)
	}
	_ = st.ReleaseRepoExclusiveLock(repo.RepoID(), wf.WorkflowID, shipTok)

	// 5. Regression (Reviewer R1 #3 + Oracle R1 #4): BootRecover converges stuck MERGING (pre-push -> requeued)
	// and stuck RELEASING (post-push -> parked BLOCKED + urgent TG alert), plus incomplete deploy snapshot alert!
	wfMerging, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repo.RepoID(), PRNumber: 8, PRTitle: "fix: stuck merging",
		BaseBranch: "main", BaseSHA: baseSHA, PRHeadSHA: headSHA, ApprovedHeadSHA: headSHA,
		LeaseOwner: "pr-ship:old-boot-uuid:worker", LeaseExpiresAtMs: time.Now().Add(time.Minute).UnixMilli(),
		State: store.PRStateMerging,
	}, 2000)
	if err != nil {
		t.Fatal(err)
	}
	wfReleasing, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repo.RepoID(), PRNumber: 9, PRTitle: "fix: stuck releasing",
		BaseBranch: "main", BaseSHA: baseSHA, PRHeadSHA: headSHA, ApprovedHeadSHA: headSHA,
		LeaseOwner: "pr-ship:old-boot-uuid:worker", LeaseExpiresAtMs: time.Now().Add(time.Minute).UnixMilli(),
		TGChatID: -100, TGThreadID: 602, State: store.PRStateReleasing,
	}, 2000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.CreateDeploySnapshot(store.DeploySnapshot{
		WorkflowID: wf.WorkflowID, RepoID: repo.RepoID(), Strategy: "archive_install",
		State: store.PRDeployStateRollbackFailedManual, ExpectedVersion: "0.1.2",
	}, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.BootRecover(context.Background()); err != nil {
		t.Fatalf("BootRecover failed: %v", err)
	}
	reloadedMerging, _ := st.GetPRWorkflowByID(wfMerging.WorkflowID)
	if reloadedMerging.State != store.PRStateApprovedQueued {
		t.Fatalf("stuck MERGING without push must be requeued to APPROVED_QUEUED, got %s", reloadedMerging.State)
	}
	reloadedReleasing, _ := st.GetPRWorkflowByID(wfReleasing.WorkflowID)
	if reloadedReleasing.State != store.PRStateBlocked {
		t.Fatalf("stuck RELEASING across restart must be parked in BLOCKED, got %s", reloadedReleasing.State)
	}
	tgMu.Lock()
	joined := strings.Join(tgTexts, "\n")
	tgMu.Unlock()
	if !strings.Contains(joined, "Incomplete Deploy Snapshots Detected") || !strings.Contains(joined, "ROLLBACK_FAILED_MANUAL") {
		t.Fatalf("expected BootRecover urgent TG alert for incomplete deploy snapshot, got:\n%s", joined)
	}
	if !strings.Contains(joined, "Interrupted Release/Deploy Workflows Parked") {
		t.Fatalf("expected BootRecover urgent TG alert for stuck RELEASING workflow, got:\n%s", joined)
	}
}

func TestPRShipWorker_R2Regressions_CrossGenPDMergeOnlyBlockedRollbackStarvationAndHeartbeat(t *testing.T) {
	// Exercise real heartbeat goroutine ticks under -race!
	origHB := shipHeartbeatInterval
	shipHeartbeatInterval = 15 * time.Millisecond
	t.Cleanup(func() { shipHeartbeatInterval = origHB })

	makeRepo := func(name string) (bareDir, repoDir, baseSHA, head1, head2 string) {
		t.Helper()
		bareDir = filepath.Join(t.TempDir(), name+"-origin.git")
		repoDir = filepath.Join(t.TempDir(), name+"-repo")
		_ = os.MkdirAll(bareDir, 0o755)
		_ = os.MkdirAll(repoDir, 0o755)
		git := func(dir string, args ...string) string {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git -C %s %v: %v\n%s", dir, args, err, string(out))
			}
			return strings.TrimSpace(string(out))
		}
		git(bareDir, "init", "--bare", "-b", "main")
		git(repoDir, "init", "-b", "main")
		git(repoDir, "config", "user.name", "T")
		git(repoDir, "config", "user.email", "t@e")
		git(repoDir, "remote", "add", "origin", bareDir)
		_ = os.WriteFile(filepath.Join(repoDir, "VERSION"), []byte("1.0.0\n"), 0o644)
		_ = os.WriteFile(filepath.Join(repoDir, "CHANGELOG.md"), []byte("# Changelog\n\n## [1.0.0] - 2026-01-01\n\n- Init\n"), 0o644)
		_ = os.MkdirAll(filepath.Join(repoDir, "scripts"), 0o755)
		// Sleep 60ms so the 15ms heartbeat goroutine ticks multiple times under -race!
		_ = os.WriteFile(filepath.Join(repoDir, "scripts", "release-check.sh"), []byte("#!/bin/sh\nsleep 0.06\n"), 0o755)
		_ = os.WriteFile(filepath.Join(repoDir, "payload.txt"), []byte("v1.0.0\n"), 0o644)
		git(repoDir, "add", ".")
		git(repoDir, "commit", "-m", "chore: init")
		git(repoDir, "push", "-u", "origin", "main")
		baseSHA = git(repoDir, "rev-parse", "HEAD")

		git(repoDir, "checkout", "-b", "pr-1")
		_ = os.WriteFile(filepath.Join(repoDir, "payload.txt"), []byte("v1.0.1\n"), 0o644)
		git(repoDir, "add", "payload.txt")
		git(repoDir, "commit", "-m", "fix: pr1")
		head1 = git(repoDir, "rev-parse", "HEAD")

		git(repoDir, "checkout", "main")
		git(repoDir, "checkout", "-b", "pr-2")
		_ = os.WriteFile(filepath.Join(repoDir, "payload2.txt"), []byte("v1.0.2\n"), 0o644)
		git(repoDir, "add", "payload2.txt")
		git(repoDir, "commit", "-m", "fix: pr2")
		head2 = git(repoDir, "rev-parse", "HEAD")
		git(repoDir, "checkout", "main")
		return bareDir, repoDir, baseSHA, head1, head2
	}

	_, repoADir, baseA, headA1, headA2 := makeRepo("engram")
	_, repoBDir, baseB, headB1, _ := makeRepo("helper")

	// Deploy target for repo A (binary_swap reading VERSION + payload from ReleaseWorktreeDir!).
	binDir := t.TempDir()
	targetBin := filepath.Join(binDir, "engram")
	_ = os.WriteFile(targetBin, []byte("#!/bin/sh\necho 'engram v1.0.0'\n"), 0o755)
	sourceProbeFile := filepath.Join(t.TempDir(), "binary-swap-source-dir.txt")

	t.Setenv("TEST_NW_R2_READ", "ghp_r2_read")
	t.Setenv("TEST_NW_R2_WRITE", "ghp_r2_write")

	b1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tag := filepath.Base(r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 9, "tag_name": tag, "html_url": "https://example.invalid/" + tag, "draft": false,
			"assets": []map[string]any{
				{"id": 1, "name": "engram-linux-amd64", "size": 100},
				{"id": 2, "name": "SHA256SUMS", "size": 64},
			},
		})
	}))
	defer b1Server.Close()

	stateDir := t.TempDir()
	installCmd := `pwd > '` + sourceProbeFile + `' && VER=$(tr -d '\n' < VERSION) && printf '#!/bin/sh\necho "engram v%s"\n' "$VER" > "$NIGHTWATCH_STAGED_BIN"`
	rawCfg := `
[[repos]]
name = "engram"
path = "` + repoADir + `"
remote_repo = "acme/engram"

  [repos.pr_poll]
  api_base_url = "` + b1Server.URL + `"

  [repos.release]
  enabled = true
  adapter_mode = "tag_triggers_ci"

  [repos.deploy]
  enabled = true
  strategy = "binary_swap"
  install_cmd = ` + strconv.Quote(installCmd) + `
  target_paths = [` + strconv.Quote(targetBin) + `]

  [repos.healthcheck]
  probe_cmd = ` + strconv.Quote(`"`+targetBin+`" | grep -F "engram v$NIGHTWATCH_EXPECTED_VERSION"`) + `

[[repos]]
name = "helper"
path = "` + repoBDir + `"
remote_repo = "acme/helper"

  [repos.audit]
  verify_cmd = "true"

[credentials]
github_read_token_env = "TEST_NW_R2_READ"
github_write_token_env = "TEST_NW_R2_WRITE"
enforce_token_separation = true

[daemon]
state_dir = "` + stateDir + `"
`
	cfg, err := config.Parse(rawCfg, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sup, err := NewSupervisor(cfg, st, worktree.NewManager(), &agent.FuncEngine{}, []delivery.Channel{})
	if err != nil {
		t.Fatal(err)
	}
	origRelFactory := releaseEngineFactory
	t.Cleanup(func() { releaseEngineFactory = origRelFactory })
	releaseEngineFactory = func(s *Supervisor) *release.Engine {
		return &release.Engine{Cfg: s.cfg, Store: s.store, CIPollInterval: 5 * time.Millisecond, CIPollTimeout: 2 * time.Second}
	}

	repoA := sup.cfg.EffectiveRepos()[0]
	repoB := sup.cfg.EffectiveRepos()[1]

	// 1. PR1 deploys V1.0.1 via binary_swap; verify SourceDir was ReleaseWorktreeDir (NOT repoADir)
	// AND heartbeat goroutine updated last_heartbeat_at_ms!
	wf1, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repoA.RepoID(), PRNumber: 1, PRTitle: "fix: pr1",
		BaseBranch: "main", BaseSHA: baseA, PRHeadSHA: headA1, ApprovedHeadSHA: headA1,
		ProposedSemver: "patch", State: store.PRStateApprovedQueued,
	}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := sup.ProcessNextApprovedPR(context.Background()); !ok || err != nil {
		t.Fatalf("PR1 ship failed: ok=%v err=%v", ok, err)
	}
	builtFrom, _ := os.ReadFile(sourceProbeFile)
	builtFromStr := strings.TrimSpace(string(builtFrom))
	if builtFromStr == "" || builtFromStr == repoADir || !strings.Contains(builtFromStr, "release-worktrees") {
		t.Fatalf("expected binary_swap to build from isolated ReleaseWorktreeDir, got %q (host=%q)", builtFromStr, repoADir)
	}
	wf1Deployed, _ := st.GetPRWorkflowByID(wf1.WorkflowID)
	if wf1Deployed.State != store.PRStateDeployed {
		t.Fatalf("expected PR1 DEPLOYED, got %s", wf1Deployed.State)
	}
	if wf1Deployed.LastHeartbeatAtMs <= 0 {
		t.Fatalf("expected 15ms heartbeat goroutine to update last_heartbeat_at_ms, got %d", wf1Deployed.LastHeartbeatAtMs)
	}

	// 2. PR2 deploys V1.0.2 on the same repoA!
	wf2, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repoA.RepoID(), PRNumber: 2, PRTitle: "fix: pr2",
		BaseBranch: "main", BaseSHA: baseA, PRHeadSHA: headA2, ApprovedHeadSHA: headA2,
		ProposedSemver: "patch", State: store.PRStateApprovedQueued,
	}, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := sup.ProcessNextApprovedPR(context.Background()); !ok || err != nil {
		t.Fatalf("PR2 ship failed: ok=%v err=%v", ok, err)
	}
	if b, _ := os.ReadFile(targetBin); !strings.Contains(string(b), "engram v1.0.2") {
		t.Fatalf("expected host at v1.0.2 after PR2, got %q", string(b))
	}

	// 3. Regression (Oracle R2 #3): clicking old PR1's `pd` button MUST be refused fail-closed
	// so V1.0.2 is NEVER clobbered back to V1.0.0!
	if _, err := sup.PRDecisionFromTelegram(context.Background(), "pd", wf1Deployed.WorkflowID, wf1Deployed.Rev, "owner"); err == nil || !strings.Contains(err.Error(), "stale-generation") {
		t.Fatalf("expected stale-generation pd refusal for PR1 after PR2 deployed, got %v", err)
	}
	if b, _ := os.ReadFile(targetBin); !strings.Contains(string(b), "engram v1.0.2") {
		t.Fatalf("stale PR1 pd clobbered V1.0.2 binary: %q", string(b))
	}

	// 3b. Regression (Oracle/Reviewer R4 Must #1): upstream PR close on GitHub MUST NOT overwrite
	// DEPLOYED PR #2 into CLOSED_UPSTREAM (nor list it in ListOpenPRNumbers) so `pd` stays intact!
	openNums, oErr := st.ListOpenPRNumbers(repoA.RepoID())
	if oErr != nil {
		t.Fatal(oErr)
	}
	for _, num := range openNums {
		if num == 1 || num == 2 {
			t.Fatalf("ListOpenPRNumbers must exclude DEPLOYED PRs, got %v", openNums)
		}
	}
	wf2BeforeClose, _ := st.GetPRWorkflowByID(wf2.WorkflowID)
	sup.OnPRClosedUpstream(context.Background(), repoA.RepoID(), wf2BeforeClose.PRNumber)
	wf2AfterClose, _ := st.GetPRWorkflowByID(wf2.WorkflowID)
	if wf2AfterClose.State != store.PRStateDeployed || wf2AfterClose.Rev != wf2BeforeClose.Rev {
		t.Fatalf("OnPRClosedUpstream corrupted DEPLOYED workflow: got state=%s rev=%d (want DEPLOYED rev=%d)",
			wf2AfterClose.State, wf2AfterClose.Rev, wf2BeforeClose.Rev)
	}

	// 4. Regression (Oracle R2 Should #3): BootRecover-blocked mid-deploy workflow (SWAPPED snapshot)
	// MUST still allow `pd` emergency rollback to restore V1.0.2 cleanly!
	wf3, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repoA.RepoID(), PRNumber: 3, PRTitle: "fix: crashed deploy",
		BaseBranch: "main", BaseSHA: baseA, PRHeadSHA: headA2, ApprovedHeadSHA: headA2,
		LeaseOwner: "pr-ship:dead-boot:worker", LeaseExpiresAtMs: time.Now().Add(time.Minute).UnixMilli(),
		State: store.PRStateDeploying,
	}, 3000)
	if err != nil {
		t.Fatal(err)
	}
	snap3Dir := filepath.Join(stateDir, "deploy-snapshots", "dep-crashed-3")
	man3, err := deploy.CaptureFullSnapshot(snap3Dir, []string{targetBin}, "1.0.2")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate partial swap: host has broken v1.0.3 on disk when daemon crashed!
	_ = os.WriteFile(targetBin, []byte("#!/bin/sh\necho 'engram v1.0.3'\n"), 0o755)
	_, err = st.CreateDeploySnapshot(store.DeploySnapshot{
		SnapshotID: "dep-crashed-3", WorkflowID: wf3.WorkflowID, RepoID: repoA.RepoID(),
		Strategy: "binary_swap", State: store.PRDeployStateSwapped, ExpectedVersion: "1.0.3",
		TargetsBackupJSON: deploy.MarshalManifest(man3), StartedAtMs: time.Now().Add(time.Second).UnixMilli(),
	}, time.Now().Add(time.Second).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.BootRecover(context.Background()); err != nil {
		t.Fatal(err)
	}
	wf3Blocked, _ := st.GetPRWorkflowByID(wf3.WorkflowID)
	if wf3Blocked.State != store.PRStateBlocked {
		t.Fatalf("expected crashed DEPLOYING parked in BLOCKED, got %s", wf3Blocked.State)
	}
	// Card must render pd on this BootRecover-blocked workflow!
	if card := sup.currentPRCardInput(wf3Blocked); !card.CanEmergencyRollback {
		t.Fatal("expected BootRecover-blocked workflow with latest SWAPPED snapshot to enable CanEmergencyRollback")
	}
	// Upstream PR close on post-swap BLOCKED PR #3 MUST ALSO be ignored so `pd` stays available!
	sup.OnPRClosedUpstream(context.Background(), repoA.RepoID(), wf3Blocked.PRNumber)
	wf3StillBlocked, _ := st.GetPRWorkflowByID(wf3.WorkflowID)
	if wf3StillBlocked.State != store.PRStateBlocked || wf3StillBlocked.Rev != wf3Blocked.Rev {
		t.Fatalf("OnPRClosedUpstream corrupted post-swap BLOCKED workflow: state=%s rev=%d", wf3StillBlocked.State, wf3StillBlocked.Rev)
	}
	if _, err := sup.PRDecisionFromTelegram(context.Background(), "pd", wf3Blocked.WorkflowID, wf3Blocked.Rev, "owner"); err != nil {
		t.Fatalf("expected pd rollback on BootRecover-blocked workflow to succeed, got %v", err)
	}
	if b, _ := os.ReadFile(targetBin); !strings.Contains(string(b), "engram v1.0.2") {
		t.Fatalf("expected host restored back to v1.0.2 after blocked-workflow pd, got %q", string(b))
	}
	_ = wf2

	// 5. Regression (Reviewer R2 #3 + Oracle R2 Should #2): repo A lock held MUST NOT starve
	// repo B's merge-only APPROVED_QUEUED PR, AND merge-only transitions MERGING -> RELEASING -> COMPLETED!
	_, _, _ = st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repoA.RepoID(), PRNumber: 4, PRTitle: "fix: queued on locked repoA",
		BaseBranch: "main", BaseSHA: baseA, PRHeadSHA: headA2, ApprovedHeadSHA: headA2,
		ProposedSemver: "patch", State: store.PRStateApprovedQueued,
	}, 4000)
	wfB, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repoB.RepoID(), PRNumber: 1, PRTitle: "fix: merge only on repoB",
		BaseBranch: "main", BaseSHA: baseB, PRHeadSHA: headB1, ApprovedHeadSHA: headB1,
		ProposedSemver: "skip_release", State: store.PRStateApprovedQueued,
	}, 5000)
	if err != nil {
		t.Fatal(err)
	}
	lockA, err := st.AcquireRepoExclusiveLock(repoA.RepoID(), "blocker-wf", "ship", "other", time.Minute, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.ReleaseRepoExclusiveLock(repoA.RepoID(), "blocker-wf", lockA) }()

	// Even though repoA's PR #4 was created earlier (4000 < 5000), repoB's PR #1 MUST ship immediately!
	processed, err := sup.ProcessNextApprovedPR(context.Background())
	if err != nil || !processed {
		t.Fatalf("expected unlocked repoB PR to ship without starvation while repoA locked: processed=%v err=%v", processed, err)
	}
	wfBDone, _ := st.GetPRWorkflowByID(wfB.WorkflowID)
	// Rev progression: initial(1) -> MERGING(2) -> RELEASING(3, OnBeforePush!) -> COMPLETED(4)!
	if wfBDone.State != store.PRStateCompleted || wfBDone.Rev < 4 {
		t.Fatalf("expected merge-only PR to transition MERGING->RELEASING->COMPLETED (rev>=4), got state=%s rev=%d", wfBDone.State, wfBDone.Rev)
	}
	// Regression (Reviewer R3 Must #2): pd on COMPLETED workflow MUST be rejected fail-closed!
	if _, err := sup.PRDecisionFromTelegram(context.Background(), "pd", wfBDone.WorkflowID, wfBDone.Rev, "owner"); err == nil {
		t.Fatal("expected pd on COMPLETED workflow to be rejected")
	}

	// 6. Regression (Reviewer R2 #4 + Oracle/Reviewer R3 Should #1): RunMaintenance respects the
	// 2min orphan age guard (preserves fresh rel-* dir), acquires repo lock atomically, prunes aged
	// orphan release-worktrees, and prunes old terminal snapshots while keeping newest SUCCEEDED!
	freshWT := filepath.Join(release.WorktreesDirForRepo(stateDir, repoB.RepoID()), "rel-fresh-f1")
	orphanWT := filepath.Join(release.WorktreesDirForRepo(stateDir, repoB.RepoID()), "rel-orphan-f1")
	_ = os.MkdirAll(freshWT, 0o700)
	_ = os.MkdirAll(orphanWT, 0o700)
	oldTime := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(orphanWT, oldTime, oldTime)
	// Also put an aged orphan under locked repoA — RunMaintenance MUST skip locked repoA!
	lockedOrphanWT := filepath.Join(release.WorktreesDirForRepo(stateDir, repoA.RepoID()), "rel-locked-f1")
	_ = os.MkdirAll(lockedOrphanWT, 0o700)
	_ = os.Chtimes(lockedOrphanWT, oldTime, oldTime)
	for i := 0; i < 7; i++ {
		id := store.NewID("depold")
		d := filepath.Join(stateDir, "deploy-snapshots", id)
		_ = os.MkdirAll(d, 0o700)
		_, _ = st.CreateDeploySnapshot(store.DeploySnapshot{
			SnapshotID: id, WorkflowID: wf1.WorkflowID, RepoID: repoB.RepoID(),
			Strategy: "archive_install", State: store.PRDeployStateRolledBack,
			StartedAtMs: int64(1000 + i),
		}, int64(1000+i))
	}
	if err := sup.RunMaintenance(context.Background()); err != nil {
		t.Fatalf("RunMaintenance failed: %v", err)
	}
	if _, stErr := os.Stat(freshWT); stErr != nil {
		t.Fatalf("expected fresh (<2m) release worktree %s preserved by min-age guard, err=%v", freshWT, stErr)
	}
	if _, stErr := os.Stat(lockedOrphanWT); stErr != nil {
		t.Fatalf("expected locked repoA release worktree %s preserved by atomic repo lock, err=%v", lockedOrphanWT, stErr)
	}
	if _, stErr := os.Stat(orphanWT); !os.IsNotExist(stErr) {
		t.Fatalf("expected aged orphan release worktree %s pruned by RunMaintenance", orphanWT)
	}
	remOld, _ := filepath.Glob(filepath.Join(stateDir, "deploy-snapshots", "depold*"))
	if len(remOld) > 5 {
		t.Fatalf("expected old terminal deploy snapshots pruned to <=5, still have %d", len(remOld))
	}
}
