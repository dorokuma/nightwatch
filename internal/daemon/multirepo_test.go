package daemon_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/store"
)

func initMultiRepoFixture(t *testing.T, name string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGitCmd(t, dir, "init", "-b", "main")
	runGitCmd(t, dir, "config", "user.name", "Multi Test")
	runGitCmd(t, dir, "config", "user.email", "multi@example.com")
	writeRepoFile(t, filepath.Join(dir, "app.txt"), "state=broken-"+name+"\n")
	runGitCmd(t, dir, "add", ".")
	runGitCmd(t, dir, "commit", "-m", "init "+name)
	return dir, strings.TrimSpace(runGitCmd(t, dir, "rev-parse", "HEAD"))
}

func multiRepoTestConfig(t *testing.T, betaDir, alphaDir, stateDir string) config.Config {
	t.Helper()
	raw := `
[[repos]]
name = "beta"
path = "` + betaDir + `"
default_branch = "main"
remote_repo = "acme/beta"

[[repos]]
name = "alpha"
path = "` + alphaDir + `"
default_branch = "main"
remote_repo = "acme/alpha"

[daemon]
state_dir = "` + stateDir + `"
insecure_dev_webhooks = true
worker_concurrency = 2

[debounce]
quiet_period_ms = 0
max_wait_ms = 0
cooldown_sec = 0

[gate]
verify_cmd = "true"
baseline_check = false

[agent]
engine = "exec"
command = "true"
`
	cfg, err := config.Parse(raw, stateDir)
	if err != nil {
		t.Fatalf("parse multi-repo config: %v", err)
	}
	return cfg
}

func newMultiRepoSupervisor(t *testing.T) (config.Config, *store.Store, *daemon.Supervisor, string, string, string, string) {
	t.Helper()
	stateDir := t.TempDir()
	betaDir, betaHead := initMultiRepoFixture(t, "beta")
	alphaDir, alphaHead := initMultiRepoFixture(t, "alpha")
	if betaHead == alphaHead {
		t.Fatalf("fixture heads must differ")
	}
	cfg := multiRepoTestConfig(t, betaDir, alphaDir, stateDir)
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	eng := agent.FuncEngine{
		EngineName: "multi-stub",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			writeRepoFile(t, filepath.Join(req.WorktreePath, "fix-"+req.RunID+".txt"), "fixed\n")
			return agent.ProposeResult{RootCause: "applied fix", CommitSummary: "fix: test"}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, []delivery.Channel{})
	if err != nil {
		t.Fatal(err)
	}
	return cfg, st, sup, stateDir, betaDir, betaHead, alphaHead
}

func TestMultiRepo_TickRoutesPerRepoBaseSHAAndWebhooksIgnoreUnmonitored(t *testing.T) {
	ctx := context.Background()
	cfg, st, sup, _, _, betaHead, alphaHead := newMultiRepoSupervisor(t)
	betaRepo, ok := cfg.RepoByName("beta")
	if !ok {
		t.Fatal("beta repo missing")
	}
	alphaRepo, ok := cfg.RepoByName("alpha")
	if !ok {
		t.Fatal("alpha repo missing")
	}

	// Ingest buckets with EMPTY commit SHA so the flush MUST resolve defaultBaseSHA per repo_id.
	now := time.Now().UnixMilli()
	for _, ev := range []ingest.TriggerEvent{
		{EventID: "evt-beta", SourceKind: "ci_failure", RepoID: betaRepo.RepoID(), RepoRoot: betaRepo.Path, Branch: "main", Actor: "alice", Title: "beta broken", RawLog: "Error: beta pipeline failed"},
		{EventID: "evt-alpha", SourceKind: "ci_failure", RepoID: alphaRepo.RepoID(), RepoRoot: alphaRepo.Path, Branch: "main", Actor: "alice", Title: "alpha broken", RawLog: "Error: alpha pipeline failed"},
	} {
		ev.ReceivedAtMs = now
		verdict := ingest.EvaluateInbound(ev, ingest.Policy{MaxAutonomousHops: 1}, st)
		if !verdict.Allowed {
			t.Fatalf("event %s unexpectedly dropped: %+v", ev.EventID, verdict)
		}
		if _, _, err := st.IngestToDebounce(ev, verdict, 0, 0); err != nil {
			t.Fatal(err)
		}
	}

	processed, err := sup.Tick(ctx, now+1000, true)
	if err != nil || processed != 2 {
		t.Fatalf("expected 2 multi-repo runs processed, got processed=%d err=%v", processed, err)
	}
	cards, err := st.ListCards("PENDING", 10)
	if err != nil || len(cards) != 2 {
		t.Fatalf("expected 2 pending cards across repos, got %+v err=%v", cards, err)
	}
	baseByRepo := map[string]string{}
	for _, c := range cards {
		run, rErr := st.GetRun(c.RunID)
		if rErr != nil {
			t.Fatal(rErr)
		}
		baseByRepo[c.RepoID] = run.BaseCommitSHA
	}
	if baseByRepo[alphaRepo.RepoID()] != alphaHead {
		t.Fatalf("alpha run got crossed base SHA: got %s want %s", baseByRepo[alphaRepo.RepoID()], alphaHead)
	}
	if baseByRepo[betaRepo.RepoID()] != betaHead {
		t.Fatalf("beta run got crossed base SHA: got %s want %s", baseByRepo[betaRepo.RepoID()], betaHead)
	}

	// Webhook routing: second repo (alpha) must route by repository.full_name, not to the first repo.
	srv := httptest.NewServer(sup.Handler())
	defer srv.Close()

	ghPayload, _ := json.Marshal(map[string]any{
		"action":     "completed",
		"repository": map[string]any{"full_name": "acme/alpha", "default_branch": "main"},
		"sender":     map[string]any{"login": "alice", "type": "User"},
		"workflow_run": map[string]any{
			"id": 501, "name": "CI", "head_branch": "main", "head_sha": alphaHead,
			"conclusion": "failure", "display_title": "test",
		},
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhooks/github", bytes.NewReader(ghPayload))
	req.Header.Set("X-GitHub-Event", "workflow_run")
	req.Header.Set("X-GitHub-Delivery", "del-gh-501")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 for monitored alpha webhook, got %d", resp.StatusCode)
	}

	// Unmonitored repository MUST be ignored with 200 {"status":"ignored","reason":"unmonitored_repo"} (never first repo!).
	unmonPayload, _ := json.Marshal(map[string]any{
		"action":     "completed",
		"repository": map[string]any{"full_name": "acme/unknown", "default_branch": "main"},
		"sender":     map[string]any{"login": "alice", "type": "User"},
		"workflow_run": map[string]any{
			"id": 502, "name": "CI", "head_branch": "main", "head_sha": alphaHead,
			"conclusion": "failure", "display_title": "unmonitored",
		},
	})
	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhooks/github", bytes.NewReader(unmonPayload))
	req2.Header.Set("X-GitHub-Event", "workflow_run")
	req2.Header.Set("X-GitHub-Delivery", "del-gh-502")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(body2), "unmonitored_repo") {
		t.Fatalf("expected 200 ignored unmonitored_repo, got status=%d body=%s", resp2.StatusCode, string(body2))
	}

	// GitLab routing by project.path_with_namespace (beta)
	glPayload, _ := json.Marshal(map[string]any{
		"object_kind":  "build",
		"build_id":     9,
		"build_name":   "test",
		"build_stage":  "test",
		"build_status": "failed",
		"ref":          "main",
		"sha":          betaHead,
		"user":         map[string]any{"username": "bob"},
		"project":      map[string]any{"path_with_namespace": "acme/beta"},
	})
	req3, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhooks/gitlab", bytes.NewReader(glPayload))
	req3.Header.Set("X-Gitlab-Event-UUID", "del-gl-9")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 for monitored beta gitlab webhook, got %d", resp3.StatusCode)
	}

	buckets, err := st.ListDebounceBuckets()
	if err != nil {
		t.Fatal(err)
	}
	seenRepos := map[string]bool{}
	for _, b := range buckets {
		seenRepos[b.RepoID] = true
	}
	if !seenRepos[alphaRepo.RepoID()] || !seenRepos[betaRepo.RepoID()] || len(seenRepos) != 2 {
		t.Fatalf("expected webhook buckets only for alpha+beta repos, got %+v", buckets)
	}
	audits, _ := st.ListIngestAudit(20)
	foundIgnored := false
	for _, a := range audits {
		if a.Verdict == "IGNORED" && a.Reason == "unmonitored_repo" && a.RepoID == "acme/unknown" {
			foundIgnored = true
		}
	}
	if !foundIgnored {
		t.Fatalf("expected unmonitored_repo audit entry, got %+v", audits)
	}

	// Sentry webhook carries no repository slug: in [[repos]] multi-repo mode it MUST be ignored,
	// never routed to eff[0].
	sentryPayload, _ := json.Marshal(map[string]any{
		"id": "sentry-del-1", "message": "panic in worker",
		"issue": map[string]any{"id": "42", "title": "panic in worker"},
	})
	reqS, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhooks/sentry", bytes.NewReader(sentryPayload))
	reqS.Header.Set("X-Sentry-Delivery", "sentry-del-1")
	respS, sErr := http.DefaultClient.Do(reqS)
	if sErr != nil {
		t.Fatal(sErr)
	}
	bodyS, _ := io.ReadAll(respS.Body)
	_ = respS.Body.Close()
	if respS.StatusCode != http.StatusOK || !strings.Contains(string(bodyS), "unmonitored_repo") {
		t.Fatalf("expected empty-slug webhook ignored in multi-repo mode, got status=%d body=%s", respS.StatusCode, string(bodyS))
	}

	// Disabled repo id event MUST be rejected by resolveRepoForEvent (never fall back to eff[0]).
	_, disabledSup, disabledStateDir, disabledAlphaID, disabledAlphaPath, alphaDir, disabledSrv := newSingleEnabledMultiRepoSupervisor(t)
	defer disabledSrv.Close()
	if _, err := disabledSup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", RepoID: disabledAlphaID, Title: "disabled repo", RawLog: "Error: broken",
	}); err == nil {
		t.Fatal("expected disabled repo_id event to be rejected")
	}
	if _, err := disabledSup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", RepoRoot: disabledAlphaPath, Title: "disabled root", RawLog: "Error: broken",
	}); err == nil {
		t.Fatal("expected disabled repo_root event to be rejected")
	}
	if _, err := disabledSup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", RepoRoot: "/nonexistent/other-repo", Title: "unknown root", RawLog: "Error: broken",
	}); err == nil {
		t.Fatal("expected unknown repo_root event to be rejected")
	}

	// Empty-slug webhook in [[repos]] mode with only ONE enabled repo MUST be ignored (not routed to eff[0]).
	sentryDisabled, _ := json.Marshal(map[string]any{"id": "sentry-disabled-1", "message": "panic", "issue": map[string]any{"id": "7"}})
	reqDS, _ := http.NewRequest(http.MethodPost, disabledSrv.URL+"/webhooks/sentry", bytes.NewReader(sentryDisabled))
	reqDS.Header.Set("X-Sentry-Delivery", "sentry-disabled-1")
	respDS, sErr := http.DefaultClient.Do(reqDS)
	if sErr != nil {
		t.Fatal(sErr)
	}
	bodyDS, _ := io.ReadAll(respDS.Body)
	_ = respDS.Body.Close()
	if respDS.StatusCode != http.StatusOK || !strings.Contains(string(bodyDS), "unmonitored_repo") {
		t.Fatalf("expected empty-slug webhook ignored in single-enabled [[repos]] mode, got status=%d body=%s", respDS.StatusCode, string(bodyDS))
	}

	// Disabled repo card MUST NOT be approved into alpha (the sole enabled repo).
	nowMs := time.Now().UnixMilli()
	if _, err := disabledSup.PreviewCardApply(ctx, "card_fake_disabled"); err == nil {
		t.Fatal("expected card lookup failure")
	}
	if _, _, err := disabledSup.ApproveCard(ctx, "card_fake_disabled", 1, "test"); err == nil {
		t.Fatal("expected card lookup failure")
	}
	// Create a genuine pending card with a disabled repo_id directly in SQLite so ApproveCard hits
	// configForRepo (rather than Card lookup) and must refuse instead of touching alpha.
	disabledSt, stErr := store.Open(filepath.Join(disabledStateDir, "state.db"))
	if stErr != nil {
		t.Fatal(stErr)
	}
	defer func() { _ = disabledSt.Close() }()
	var gamma config.RepoTargetConfig
	for _, raw := range cfg.Repos {
		if raw.Name == "gamma" {
			gamma = raw
		}
	}
	disabledGammaID := gamma.RepoID()
	_, _, insErr := disabledSt.IngestToDebounce(ingest.TriggerEvent{
		EventID: "evt-disabled", SourceKind: "ci_failure", RepoID: disabledGammaID,
		Branch: "main", Title: "disabled card", RawLog: "Error: broken",
		ReceivedAtMs: nowMs,
	}, ingest.Verdict{Allowed: true, FaultFingerprint: "fp-disabled"}, 0, 0)
	if insErr != nil {
		t.Fatal(insErr)
	}
	if _, err := disabledSup.Tick(ctx, nowMs+1, true); err == nil {
		t.Fatal("expected Tick to reject queued run for disabled repo")
	}
	runs, err := disabledSt.ListRuns(10)
	if err != nil || len(runs) == 0 {
		t.Fatalf("expected queued run for disabled repo, got %+v err=%v", runs, err)
	}
	card, err := disabledSt.ParkRunWithCard(runs[0].RunID, runs[0].FencingToken, store.RunAwaitingApproval, store.DecisionCard{
		CardKind: store.CardVerifiedReady, RiskLevel: "LOW", BaseCommitSHA: "sha-disabled",
		PatchCommitSHA: "patch-disabled", PatchDiff: "diff --git a/x b/x",
		GateIntegrityBadge: "PASS", GateCommand: "true",
	}, 3, 60, 0, nowMs+2)
	if err != nil {
		t.Fatal(err)
	}
	cardID := card.CardID
	if cardID == "" || cardID == runs[0].RunID || !strings.HasPrefix(cardID, "card_") {
		t.Fatalf("expected real card_... ID distinct from run ID, got cardID=%q runID=%q", cardID, runs[0].RunID)
	}
	if _, err := disabledSup.PreviewCardApply(ctx, cardID); err == nil || errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), "unknown repo id") {
		t.Fatalf("expected PreviewCardApply for disabled repo to fail with unknown repo id (not ErrNotFound), got %v", err)
	}
	if _, _, err := disabledSup.ApproveCard(ctx, cardID, card.Rev, "test"); err == nil || errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), "unknown repo id") {
		t.Fatalf("expected ApproveCard for disabled repo to fail with unknown repo id (not ErrNotFound), got %v", err)
	}
	unchanged, _ := os.ReadFile(filepath.Join(alphaDir, "app.txt"))
	if strings.TrimSpace(string(unchanged)) != "state=broken-alpha" {
		t.Fatalf("alpha repo must stay untouched after disabled repo ApproveCard, got %q", string(unchanged))
	}
}

// newSingleEnabledMultiRepoSupervisor builds a [[repos]] config with exactly one enabled repo;
// the disabled repo (named gamma) has a distinct git path so misrouting is unambiguous.
func newSingleEnabledMultiRepoSupervisor(t *testing.T) (config.Config, *daemon.Supervisor, string, string, string, string, *httptest.Server) {
	t.Helper()
	stateDir := t.TempDir()
	gammaDir, _ := initMultiRepoFixture(t, "gamma")
	alphaDir, _ := initMultiRepoFixture(t, "alpha")
	raw := `
[[repos]]
name = "gamma"
path = "` + gammaDir + `"
remote_repo = "acme/gamma"
enabled = false

[[repos]]
name = "alpha"
path = "` + alphaDir + `"
remote_repo = "acme/alpha"

[daemon]
state_dir = "` + stateDir + `"
insecure_dev_webhooks = true

[gate]
verify_cmd = "true"
baseline_check = false

[agent]
engine = "exec"
command = "true"
`
	cfg, err := config.Parse(raw, stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.IsMultiRepo() || len(cfg.EffectiveRepos()) != 1 {
		t.Fatal("expected single enabled repo in multi-repo mode")
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sup, err := daemon.NewSupervisor(cfg, st, nil, agent.FuncEngine{EngineName: "stub", Fn: func(context.Context, agent.ProposeRequest) (agent.ProposeResult, error) {
		return agent.ProposeResult{}, nil
	}}, []delivery.Channel{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(sup.Handler())
	var gamma config.RepoTargetConfig
	for _, raw := range cfg.Repos {
		if raw.Name == "gamma" {
			gamma = raw
		}
	}
	return cfg, sup, stateDir, gamma.RepoID(), gamma.Path, alphaDir, srv
}

// TestMultiRepo_PerRepoDisplayAndNotifyConfig verifies that multi-repo digest/status display
// uses each repo's effective velocity caps rather than dividing cross-repo totals by one repo's cap.
func TestMultiRepo_PerRepoDisplayAndNotifyConfig(t *testing.T) {
	ctx := context.Background()
	cfg, st, sup, _, _, _, _ := newMultiRepoSupervisor(t)
	alphaRepo, _ := cfg.RepoByName("alpha")
	nowMs := time.Now().UnixMilli()

	// Distinct per-repo velocity caps: beta=7/hr, 19/day; alpha=2/hr, 5/day.
	cfg.Repos[0].Autopilot = &config.AutopilotOverrideConfig{MaxHourlyAutoApplies: 7, MaxDailyAutoApplies: 19}
	cfg.Repos[1].Autopilot = &config.AutopilotOverrideConfig{MaxHourlyAutoApplies: 2, MaxDailyAutoApplies: 5}
	cfg.Autopilot.MaxHourlyAutoApplies = 3
	cfg.Autopilot.MaxDailyAutoApplies = 12
	if err := cfg.NormalizeAndValidate(); err != nil {
		t.Fatal(err)
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, agent.FuncEngine{EngineName: "stub", Fn: func(context.Context, agent.ProposeRequest) (agent.ProposeResult, error) {
		return agent.ProposeResult{}, nil
	}}, []delivery.Channel{})
	if err != nil {
		t.Fatal(err)
	}

	// Record one landed autopilot apply for alpha so hourly/daily numerators are non-zero.
	if err := st.RecordAutoApply(store.AutoApplyRecord{
		CardID: "card-per-repo-display", RunID: "nw-per-repo-display", RepoID: alphaRepo.RepoID(),
		Branch: "main", PostVerifyState: "PASSED", CreatedAtMs: nowMs,
	}); err != nil {
		t.Fatal(err)
	}
	digest := sup.FormatDigestHTML(ctx)
	if !strings.Contains(digest, "<code>1/2</code> hourly · <code>1/5</code> daily") {
		t.Fatalf("expected alpha per-repo caps (2/hr, 5/day) in digest, got:\n%s", digest)
	}
	if !strings.Contains(digest, "<code>0/7</code> hourly · <code>0/19</code> daily") {
		t.Fatalf("expected beta per-repo caps (7/hr, 19/day) in digest, got:\n%s", digest)
	}
	status := sup.FormatStatusHTML(ctx)
	if !strings.Contains(status, "<code>1/9</code> hr") {
		t.Fatalf("expected per-repo hourly cap sum 9 in multi-repo status, got:\n%s", status)
	}
}

func TestMultiRepo_TelegramStatusAndEmitRepoPrefix(t *testing.T) {
	ctx := context.Background()
	cfg, st, sup, _, _, _, _ := newMultiRepoSupervisor(t)
	alphaRepo, _ := cfg.RepoByName("alpha")

	status := sup.FormatStatusHTML(ctx)
	if !strings.Contains(status, "alpha") || !strings.Contains(status, "beta") || !strings.Contains(status, "Repos:</b> 2 enabled") {
		t.Fatalf("expected multi-repo status summary, got:\n%s", status)
	}

	msg, err := sup.TriggerFromTelegram(ctx, "telegram:42", "fix something")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "@&lt;repo&gt;") && !strings.Contains(msg, "Multiple repositories") {
		t.Fatalf("expected multi-repo prefix guidance, got %q", msg)
	}
	unknownMsg, err := sup.TriggerFromTelegram(ctx, "telegram:42", "@nope fix something")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unknownMsg, "Unknown repository") {
		t.Fatalf("expected unknown repo guidance, got %q", unknownMsg)
	}

	if _, err := sup.TriggerFromTelegram(ctx, "telegram:42", "@alpha fix alpha bug"); err != nil {
		t.Fatalf("trigger with @alpha failed: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cards, _ := st.ListCards("PENDING", 10)
		if len(cards) == 1 {
			if cards[0].RepoID != alphaRepo.RepoID() {
				t.Fatalf("expected card routed to alpha repo %s, got %s", alphaRepo.RepoID(), cards[0].RepoID)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for @alpha telegram run to produce a card")
		}
		time.Sleep(25 * time.Millisecond)
	}
}
