package daemon_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/daemon"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/store"
)

type spyChannel struct {
	delivered atomic.Int32
}

func (s *spyChannel) Name() string { return "spy" }
func (s *spyChannel) Deliver(_ context.Context, _ store.DecisionCard) (string, error) {
	s.delivered.Add(1)
	return "spy-ok", nil
}

func TestFlakeShield_SkipsLLMWhenBaselineAlreadyPasses(t *testing.T) {
	ctx := context.Background()
	cfg, st, _ := setupE2ERepoAndConfig(t)
	cfg.Gate.BaselineCheck = true

	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "service.conf"), "TOKEN_MODE=safe\n")
	runGitCmd(t, cfg.Repo.Path, "add", "service.conf")
	runGitCmd(t, cfg.Repo.Path, "commit", "-m", "already green baseline")
	greenSHA := strings.TrimSpace(runGitCmd(t, cfg.Repo.Path, "rev-parse", "HEAD"))

	var agentCalls atomic.Int32
	eng := agent.FuncEngine{
		EngineName: "should-not-run",
		Fn: func(_ context.Context, _ agent.ProposeRequest) (agent.ProposeResult, error) {
			agentCalls.Add(1)
			return agent.ProposeResult{}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}

	_, _ = sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", CommitSHA: greenSHA, Actor: "alice", RawLog: "flaky timeout",
	})
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}
	if agentCalls.Load() != 0 {
		t.Fatalf("expected Flake Shield to spend 0 LLM calls when baseline passes, got %d", agentCalls.Load())
	}
	sc, _ := st.ShadowScorecard()
	if sc.FlakySavedRuns != 1 {
		t.Fatalf("expected FlakySavedRuns=1 in scorecard, got %+v", sc)
	}
}

func TestStagedAutonomy_ShadowModeSilentAndUnapplicable(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)
	cfg.Daemon.AutonomyMode = "shadow"

	spy := &spyChannel{}
	eng := agent.FuncEngine{
		EngineName: "shadow-fixer",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
			return agent.ProposeResult{RootCause: "shadow verified fix"}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, []delivery.Channel{spy})
	if err != nil {
		t.Fatal(err)
	}

	_, _ = sup.SubmitEvent(ctx, ingest.TriggerEvent{
		SourceKind: "ci_failure", Branch: "main", CommitSHA: baseSHA, Actor: "alice", RawLog: "TokenBrokenError",
	})
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}
	if spy.delivered.Load() != 0 {
		t.Fatalf("shadow mode must stay 100%% silent on external notification channels, got %d deliveries", spy.delivered.Load())
	}
	cards, _ := st.ListCards("PENDING", 10)
	if len(cards) != 1 || cards[0].CardKind != store.CardShadowVerified {
		t.Fatalf("expected 1 SHADOW_VERIFIED card, got %+v", cards)
	}
	if _, _, err := sup.ApproveCard(ctx, cards[0].CardID, cards[0].Rev, "cli"); err == nil {
		t.Fatalf("SHADOW_VERIFIED card must be physically blocked from ApproveCard")
	}
	sc, _ := st.ShadowScorecard()
	if sc.ShadowVerified != 1 {
		t.Fatalf("expected ShadowVerified=1, got %+v", sc)
	}
}

func TestNativeGitHubWebhook_TelegramBotControlPlane_ForceReplyRefine_ApproveUndo(t *testing.T) {
	ctx := context.Background()
	cfg, st, baseSHA := setupE2ERepoAndConfig(t)
	ghKey := "gh_wh_fixture_xyz"
	cfg.Daemon.GitHubWebhookSecret = ghKey
	writeRepoFile(t, filepath.Join(cfg.Repo.Path, "notes.md"), "dirty developer note\n")

	var mu sync.Mutex
	var queuedUpdates []map[string]any
	var sentMessages []map[string]any
	var editedMessages []map[string]any
	var msgSeq int64 = 100

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/getUpdates"):
			batch := queuedUpdates
			queuedUpdates = nil
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": batch})
		case strings.Contains(r.URL.Path, "/sendMessage"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			sentMessages = append(sentMessages, body)
			msgSeq++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": msgSeq}})
		case strings.Contains(r.URL.Path, "/editMessageText"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			editedMessages = append(editedMessages, body)
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer tgSrv.Close()

	cfg.Delivery.Telegram.Enabled = true
	tgVal := "123:TG_BOT"
	cfg.Delivery.Telegram.BotToken = tgVal
	cfg.Delivery.Telegram.ChatID = "-10042"
	cfg.Delivery.Telegram.AllowedUserIDs = []string{"4242"}
	cfg.Delivery.Telegram.APIBaseURL = tgSrv.URL
	cfg.Delivery.Telegram.LiveProgress = true

	eng := agent.FuncEngine{
		EngineName: "agy",
		Fn: func(_ context.Context, req agent.ProposeRequest) (agent.ProposeResult, error) {
			if strings.Contains(req.HumanRefineFeedback, "safe_strict") {
				writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe_strict\n")
				return agent.ProposeResult{RootCause: "upgraded to safe_strict via Telegram Refine", CommitSummary: "fix: safe_strict"}, nil
			}
			writeRepoFile(t, filepath.Join(req.WorktreePath, "service.conf"), "TOKEN_MODE=safe\n")
			return agent.ProposeResult{RootCause: "service.conf fixed for GitHub CI", CommitSummary: "fix: safe token mode"}, nil
		},
	}
	sup, err := daemon.NewSupervisor(cfg, st, nil, eng, nil)
	if err != nil {
		t.Fatal(err)
	}
	whSrv := httptest.NewServer(sup.Handler())
	defer whSrv.Close()

	// 1. Send signed GitHub workflow_job failure webhook + verify X-GitHub-Delivery dedup
	ghPayload := []byte(`{
		"action": "completed",
		"repository": {"full_name": "acme/service", "default_branch": "main"},
		"sender": {"login": "alice", "type": "User"},
		"workflow_job": {
			"id": 501,
			"name": "verify",
			"head_branch": "main",
			"head_sha": "` + baseSHA + `",
			"conclusion": "failure",
			"steps": [{"name": "make check", "number": 2, "conclusion": "failure"}]
		}
	}`)
	mac := hmac.New(sha256.New, []byte(cfg.Daemon.GitHubWebhookSecret))
	mac.Write(ghPayload)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	reqGH, _ := http.NewRequest(http.MethodPost, whSrv.URL+"/webhooks/github", bytes.NewReader(ghPayload))
	reqGH.Header.Set("X-GitHub-Event", "workflow_job")
	reqGH.Header.Set("X-GitHub-Delivery", "gh-deliv-501")
	reqGH.Header.Set("X-Hub-Signature-256", sig)
	respGH, err := http.DefaultClient.Do(reqGH)
	if err != nil || respGH.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 on signed github webhook, got %v err=%v", respGH.StatusCode, err)
	}
	_ = respGH.Body.Close()

	reqDup, _ := http.NewRequest(http.MethodPost, whSrv.URL+"/webhooks/github", bytes.NewReader(ghPayload))
	reqDup.Header.Set("X-GitHub-Event", "workflow_job")
	reqDup.Header.Set("X-GitHub-Delivery", "gh-deliv-501")
	reqDup.Header.Set("X-Hub-Signature-256", sig)
	respDup, _ := http.DefaultClient.Do(reqDup)
	if respDup.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 idempotent dedup on duplicate X-GitHub-Delivery, got %d", respDup.StatusCode)
	}
	_ = respDup.Body.Close()

	// 2. Execute run -> verify calm single-message Telegram live progress edited in-place into final READY card!
	if _, err := sup.Tick(ctx, time.Now().UnixMilli(), true); err != nil {
		t.Fatal(err)
	}
	cards, _ := st.ListCards("PENDING", 10)
	if len(cards) != 1 {
		t.Fatalf("expected 1 card from GitHub webhook, got %+v", cards)
	}
	card := cards[0]

	mu.Lock()
	if len(sentMessages) != 1 || len(editedMessages) < 2 {
		t.Fatalf("expected 1 silent progress message edited in-place into final card (0 spam), got sent=%d edited=%d", len(sentMessages), len(editedMessages))
	}
	lastEditedText, _ := editedMessages[len(editedMessages)-1]["text"].(string)
	mu.Unlock()
	if !strings.Contains(lastEditedText, "NIGHTWATCH READY") || !strings.Contains(lastEditedText, "TOKEN_MODE=safe") {
		t.Fatalf("expected final in-place Telegram edit to show READY card & diff, got:\n%s", lastEditedText)
	}

	// 3. Drive full Telegram Bot control plane via TelegramPoller:
	//    /status -> tap [Refine] (ForceReply!) -> reply "safe_strict" -> tap [Approve] -> tap [Undo]!
	poller := &delivery.TelegramPoller{
		BotToken:       cfg.Delivery.Telegram.BotToken,
		AllowedUserIDs: cfg.Delivery.Telegram.AllowedUserIDs,
		APIBaseURL:     tgSrv.URL,
		PollTimeoutSec: 1,
		Callbacks:      sup,
	}

	// 3a. Slash command /status + button tap [Refine]
	mu.Lock()
	queuedUpdates = []map[string]any{
		{
			"update_id": 1,
			"message": map[string]any{
				"message_id": 10,
				"text":       "/status",
				"chat":       map[string]any{"id": -10042},
				"from":       map[string]any{"id": 4242, "username": "alice"},
			},
		},
		{
			"update_id": 2,
			"callback_query": map[string]any{
				"id":   "cq_refine",
				"data": delivery.EncodeCompactCallback("r", card.CardID, card.Rev),
				"from": map[string]any{"id": 4242, "username": "alice"},
				"message": map[string]any{
					"message_id": 101,
					"chat":       map[string]any{"id": -10042},
				},
			},
		},
	}
	mu.Unlock()
	nextOff, err := poller.PollOnce(ctx, 0)
	if err != nil || nextOff != 3 {
		t.Fatalf("poller batch 1 failed: off=%d err=%v", nextOff, err)
	}

	// 3b. User replies to ForceReply prompt with "Please use safe_strict" (binding reply_to_message.message_id!)
	mu.Lock()
	forceReplyPromptID := msgSeq
	queuedUpdates = []map[string]any{
		{
			"update_id": 3,
			"message": map[string]any{
				"message_id":       11,
				"text":             "Please use safe_strict",
				"chat":             map[string]any{"id": -10042},
				"from":             map[string]any{"id": 4242, "username": "alice"},
				"reply_to_message": map[string]any{"message_id": forceReplyPromptID, "text": "Refine"},
			},
		},
	}
	mu.Unlock()
	if _, err := poller.PollOnce(ctx, nextOff); err != nil {
		t.Fatalf("poller refine reply failed: %v", err)
	}

	// Wait briefly for async Refine background Tick to complete rev 2
	deadline := time.Now().Add(5 * time.Second)
	var refined store.DecisionCard
	for time.Now().Before(deadline) {
		c, _ := st.GetCard(card.CardID)
		if c.Rev == 2 && c.Status == store.CardPending {
			refined = c
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if refined.Rev != 2 || !strings.Contains(refined.PatchDiff, "TOKEN_MODE=safe_strict") {
		t.Fatalf("expected Telegram ForceReply Refine to produce rev=2 with safe_strict, got %+v", refined)
	}

	// 3c. User taps [Approve & Apply] in Telegram -> verifies applied to main with dirty notes preserved!
	mu.Lock()
	queuedUpdates = []map[string]any{
		{
			"update_id": 4,
			"callback_query": map[string]any{
				"id":   "cq_approve",
				"data": delivery.EncodeCompactCallback("a", refined.CardID, refined.Rev),
				"from": map[string]any{"id": 4242, "username": "alice"},
				"message": map[string]any{
					"message_id": 102,
					"chat":       map[string]any{"id": -10042},
				},
			},
		},
	}
	mu.Unlock()
	if _, err := poller.PollOnce(ctx, 4); err != nil {
		t.Fatalf("poller approve failed: %v", err)
	}
	confApplied, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "service.conf"))
	if strings.TrimSpace(string(confApplied)) != "TOKEN_MODE=safe_strict" {
		t.Fatalf("expected Telegram approve to apply safe_strict, got %q", string(confApplied))
	}

	// 3d. User taps in-place [Undo Apply] button in Telegram -> verifies clean revert & dirty notes preserved!
	appliedCard, _ := st.GetCard(card.CardID)
	mu.Lock()
	queuedUpdates = []map[string]any{
		{
			"update_id": 5,
			"callback_query": map[string]any{
				"id":   "cq_undo",
				"data": delivery.EncodeCompactCallback("u", appliedCard.CardID, appliedCard.Rev),
				"from": map[string]any{"id": 4242, "username": "alice"},
				"message": map[string]any{
					"message_id": 102,
					"chat":       map[string]any{"id": -10042},
				},
			},
		},
	}
	mu.Unlock()
	if _, err := poller.PollOnce(ctx, 5); err != nil {
		t.Fatalf("poller undo failed: %v", err)
	}
	confUndone, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "service.conf"))
	notesStillDirty, _ := os.ReadFile(filepath.Join(cfg.Repo.Path, "notes.md"))
	if strings.TrimSpace(string(confUndone)) != "TOKEN_MODE=broken" {
		t.Fatalf("expected Telegram Undo to restore service.conf to broken, got %q", string(confUndone))
	}
	if string(notesStillDirty) != "dirty developer note\n" {
		t.Fatalf("expected Telegram Undo to preserve unrelated dirty notes.md, got %q", string(notesStillDirty))
	}
}
