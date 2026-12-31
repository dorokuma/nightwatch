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
	"strings"
	"sync"
	"testing"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/audit"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/jev"
	"github.com/dorokuma/nightwatch/internal/sandbox"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

type staticRoleRunner struct {
	onRun func(ctx context.Context, req audit.RoleRequest) (audit.RoleResponse, error)
}

func (r staticRoleRunner) RunRole(ctx context.Context, req audit.RoleRequest) (audit.RoleResponse, error) {
	if r.onRun != nil {
		return r.onRun(ctx, req)
	}
	return audit.RoleResponse{
		Role:    req.Role,
		Text:    `{"verdict":"APPROVE","summary":"本次改动已核对，自动化测试通过，建议批准上线。","must_fix":[],"should_fix":[],"non_bugfix":[],"consider_inbox":[]}`,
		Settled: true,
	}, nil
}

func TestPRAuditWorker_ClaimAuditNotifyOrphanGCAndGeneralThreadID(t *testing.T) {
	repoDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		full := append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
		cmd := exec.Command("git", full...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Worker Test")
	runGit("config", "user.email", "worker@example.com")
	_ = os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# demo\n"), 0o644)
	runGit("add", ".")
	runGit("commit", "-m", "init")
	baseSHA := runGit("rev-parse", "HEAD")

	runGit("checkout", "-B", "pr-docs", "main")
	_ = os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# demo updated\n"), 0o644)
	runGit("add", "README.md")
	runGit("commit", "-m", "docs: update readme")
	headSHA := runGit("rev-parse", "HEAD")
	runGit("checkout", "main")

	var mu sync.Mutex
	var payloads []map[string]any
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/botbot-tok/")
		body, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(body, &p)
		mu.Lock()
		payloads = append(payloads, p)
		mu.Unlock()
		switch method {
		case "sendDocument":
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":901}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":101}}`))
		}
	}))
	defer tg.Close()

	stateDir := t.TempDir()
	rawCfg := `
[[repos]]
name = "alpha"
path = "` + repoDir + `"
remote_repo = "acme/alpha"

  [repos.audit]
  enabled = true

[[repos]]
name = "beta"
path = "` + repoDir + `"
remote_repo = "acme/beta"

  [repos.audit]
  enabled = false

[daemon]
state_dir = "` + stateDir + `"

[delivery.telegram]
enabled = true
bot_token = "bot-tok"
chat_id = "-100"
api_base_url = "` + tg.URL + `"
forum_topics_enabled = true
general_thread_id = 777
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

	ch := &delivery.TelegramChannel{BotToken: "bot-tok", ChatID: "-100", APIBaseURL: tg.URL, Client: tg.Client()}
	sup, err := NewSupervisor(cfg, st, worktree.NewManager(), &agent.FuncEngine{}, []delivery.Channel{ch})
	if err != nil {
		t.Fatal(err)
	}

	repo := sup.cfg.EffectiveRepos()[0]
	wf, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repo.RepoID(), PRNumber: 42, PRTitle: "docs: update readme", IsExternal: false,
		BaseBranch: "main", BaseSHA: baseSHA, HeadBranch: "pr-docs", PRHeadSHA: headSHA,
		TGChatID: -100, TGThreadID: 555, State: store.PRStateDiscovered,
	}, 1000)
	if err != nil {
		t.Fatal(err)
	}

	origFactory := auditOrchestratorFactory
	t.Cleanup(func() { auditOrchestratorFactory = origFactory })
	auditOrchestratorFactory = func(s *Supervisor) *audit.Orchestrator {
		return &audit.Orchestrator{
			Cfg:        s.cfg,
			Store:      s.store,
			Sandbox:    sandbox.NewRunner(s.cfg.Sandbox),
			RoleRunner: staticRoleRunner{},
			JevClient:  jev.NewClient("http://127.0.0.1:1/v1", ""),
		}
	}

	// 1. ProcessNextPRWorkflow claims -> audits (Tier A docs-only) -> AWAITING_TG_DECISION + TG card.
	processed, err := sup.ProcessNextPRWorkflow(context.Background())
	if err != nil || !processed {
		t.Fatalf("ProcessNextPRWorkflow failed: processed=%v err=%v", processed, err)
	}
	reloaded, err := st.GetPRWorkflowByID(wf.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.State != store.PRStateAwaitingTGDecision || reloaded.GateTier != "A" {
		t.Fatalf("expected Tier A + AWAITING_TG_DECISION, got tier=%s state=%s", reloaded.GateTier, reloaded.State)
	}
	if reloaded.TGDecisionMsgID == 0 || reloaded.TGReportDocMsgID == 0 {
		t.Fatalf("expected TG decision card and .md attachment recorded, got msg=%d doc=%d", reloaded.TGDecisionMsgID, reloaded.TGReportDocMsgID)
	}

	// 2. ReconcilePRWorktreeOrphans prunes locked orphan dir + pr-audit ref without touching
	// fresh (<2m) dirs, active dirs, or v0.1 refs/nightwatch/runs/.
	prRoot := sup.cfg.PRWorktreesRootFor(repo.RepoID())
	orphanDir := filepath.Join(prRoot, "pr-orphan123")
	freshDir := filepath.Join(prRoot, "pr-fresh789")
	activeDir := filepath.Join(prRoot, "pr-keep456")
	_ = os.MkdirAll(prRoot, 0o755)
	runGit("worktree", "add", "--detach", orphanDir, baseSHA)
	runGit("worktree", "lock", orphanDir)
	_ = os.MkdirAll(freshDir, 0o755)
	_ = os.MkdirAll(activeDir, 0o755)
	runGit("update-ref", "refs/nightwatch/pr-audit/orphan123", baseSHA)
	runGit("update-ref", "refs/nightwatch/runs/keep-v01", baseSHA)
	_, _, _ = st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repo.RepoID(), PRNumber: 43, PRHeadSHA: headSHA,
		AuditWorktreePath: activeDir, State: store.PRStateAuditing,
	}, 2000)

	// Freshly created untracked directory must be spared while within grace period.
	if err := sup.ReconcilePRWorktreeOrphans(context.Background(), repo); err != nil {
		t.Fatalf("ReconcilePRWorktreeOrphans (grace window) failed: %v", err)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatalf("expected fresh (<2m) dir spared during grace window, stat err=%v", err)
	}

	// After grace window expires, locked orphan must be unlocked, removed, and pruned cleanly.
	origMinAge := prWorktreeOrphanMinAge
	prWorktreeOrphanMinAge = 0
	t.Cleanup(func() { prWorktreeOrphanMinAge = origMinAge })
	if err := sup.ReconcilePRWorktreeOrphans(context.Background(), repo); err != nil {
		t.Fatalf("ReconcilePRWorktreeOrphans failed: %v", err)
	}
	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("expected locked orphan PR worktree dir removed, stat err=%v", err)
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Fatalf("expected active PR worktree dir preserved, stat err=%v", err)
	}
	if out := exec.Command("git", "-C", repoDir, "show-ref", "--verify", "refs/nightwatch/runs/keep-v01").Run(); out != nil {
		t.Fatal("v0.1 refs/nightwatch/runs/ ref must NEVER be touched by PR orphan GC")
	}

	// 3. sendGeneralMessage routes to GeneralThreadID=777 when ForumTopicsEnabled=true.
	if ok := sup.sendGeneralMessage(context.Background(), "<b>Digest</b>", true, nil); !ok {
		t.Fatal("expected sendGeneralMessage to succeed")
	}
	mu.Lock()
	snap := append([]map[string]any{}, payloads...)
	mu.Unlock()
	foundGeneralThread := false
	for _, p := range snap {
		if tid, ok := p["message_thread_id"].(float64); ok && int64(tid) == 777 {
			foundGeneralThread = true
		}
	}
	if !foundGeneralThread {
		t.Fatalf("expected General announcement routed to message_thread_id=777, payloads=%+v", snap)
	}

	// 4. Regression: graceful shutdown ctx cancellation must NOT write a false MustFix;
	// genuine audit pipeline error MUST park in AWAITING_TG_DECISION with Fail-Closed MustFix.
	wfErr, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repo.RepoID(), PRNumber: 44, PRTitle: "bad head", IsExternal: true,
		BaseBranch: "main", BaseSHA: baseSHA, HeadBranch: "bad", PRHeadSHA: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		TGChatID: -100, TGThreadID: 556, State: store.PRStateDiscovered,
	}, 3000)
	if err != nil {
		t.Fatal(err)
	}
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if processed, cErr := sup.ProcessNextPRWorkflow(cctx); processed || cErr == nil {
		t.Fatalf("cancelled ctx must not claim workflow, got processed=%v err=%v", processed, cErr)
	}
	stillDiscovered, _ := st.GetPRWorkflowByID(wfErr.WorkflowID)
	if stillDiscovered.State != store.PRStateDiscovered || stillDiscovered.AuditReportJSON != "" {
		t.Fatalf("cancelled ctx mutated workflow state: %+v", stillDiscovered)
	}
	if processed, rErr := sup.ProcessNextPRWorkflow(context.Background()); !processed || rErr == nil {
		t.Fatalf("expected bad head SHA runErr, got processed=%v err=%v", processed, rErr)
	}
	afterErr, _ := st.GetPRWorkflowByID(wfErr.WorkflowID)
	if afterErr.State != store.PRStateAwaitingTGDecision || !strings.Contains(afterErr.AuditReportJSON, "审计流程异常（已自动拦截）") ||
		!strings.Contains(afterErr.AuditReportJSON, "# PR 审计异常报告") {
		t.Fatalf("expected Fail-Closed AWAITING_TG_DECISION with Chinese MustFix (not immutable FAILED), got state=%s report=%s",
			afterErr.State, afterErr.AuditReportJSON)
	}

	// 5. Regression: in-flight parent ctx cancellation DURING RunRole (after transitioning to AUDITING)
	// MUST leave the workflow in PRStateAuditing with empty AuditReportJSON and ZERO fake MustFix,
	// and while in AUDITING, /pk abort MUST be accepted!
	wfInFlight, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: repo.RepoID(), PRNumber: 45, PRTitle: "docs: inflight cancel", IsExternal: false,
		BaseBranch: "main", BaseSHA: baseSHA, HeadBranch: "pr-docs", PRHeadSHA: headSHA,
		TGChatID: -100, TGThreadID: 557, State: store.PRStateDiscovered,
	}, 4000)
	if err != nil {
		t.Fatal(err)
	}
	inFlightCtx, inFlightCancel := context.WithCancel(context.Background())
	var observedAuditingState string
	auditOrchestratorFactory = func(s *Supervisor) *audit.Orchestrator {
		return &audit.Orchestrator{
			Cfg:     s.cfg,
			Store:   s.store,
			Sandbox: sandbox.NewRunner(s.cfg.Sandbox),
			RoleRunner: staticRoleRunner{
				onRun: func(ctx context.Context, req audit.RoleRequest) (audit.RoleResponse, error) {
					cur, _ := s.store.GetPRWorkflowByID(wfInFlight.WorkflowID)
					observedAuditingState = cur.State
					inFlightCancel()
					<-ctx.Done()
					return audit.RoleResponse{}, ctx.Err()
				},
			},
			JevClient: jev.NewClient("http://127.0.0.1:1/v1", ""),
		}
	}
	if _, cErr := sup.ProcessNextPRWorkflow(inFlightCtx); cErr == nil {
		t.Fatal("expected context.Canceled from in-flight ProcessNextPRWorkflow")
	}
	if observedAuditingState != store.PRStateAuditing {
		t.Fatalf("expected workflow transitioned to AUDITING during audit (enabling /pk abort), got %q", observedAuditingState)
	}
	afterCancel, _ := st.GetPRWorkflowByID(wfInFlight.WorkflowID)
	if afterCancel.State != store.PRStateAuditing || afterCancel.AuditReportJSON != "" {
		t.Fatalf("in-flight ctx cancel MUST NOT write fake MustFix or move to AWAITING_TG_DECISION, got state=%s report=%q",
			afterCancel.State, afterCancel.AuditReportJSON)
	}

	// 6. Regression: repo with [repos.audit].enabled = false MUST NOT invoke orchestrator/sandbox.
	betaRepo := sup.cfg.EffectiveRepos()[1]
	wfDisabled, _, err := st.UpsertPRWorkflow(store.PRWorkflow{
		RepoID: betaRepo.RepoID(), PRNumber: 46, PRTitle: "disabled repo pr", IsExternal: true,
		BaseBranch: "main", BaseSHA: baseSHA, HeadBranch: "pr-docs", PRHeadSHA: headSHA,
		TGChatID: -100, TGThreadID: 558, State: store.PRStateDiscovered,
	}, 5000)
	if err != nil {
		t.Fatal(err)
	}
	invoked := false
	auditOrchestratorFactory = func(s *Supervisor) *audit.Orchestrator {
		invoked = true
		return &audit.Orchestrator{Cfg: s.cfg, Store: s.store, Sandbox: sandbox.NewRunner(s.cfg.Sandbox)}
	}
	if processed, dErr := sup.ProcessNextPRWorkflow(context.Background()); !processed || dErr != nil {
		t.Fatalf("expected disabled-audit repo handled cleanly, got processed=%v err=%v", processed, dErr)
	}
	if invoked {
		t.Fatal("orchestrator MUST NOT run when [repos.audit].enabled = false")
	}
	afterDisabled, _ := st.GetPRWorkflowByID(wfDisabled.WorkflowID)
	if afterDisabled.State != store.PRStateBlocked {
		t.Fatalf("expected disabled-audit workflow parked in BLOCKED, got %s", afterDisabled.State)
	}
}
