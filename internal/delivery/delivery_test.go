package delivery_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/store"
)

func TestRenderCardText_OmitsApproveOnDiagnosedBlocked(t *testing.T) {
	ready := store.DecisionCard{
		CardID:             "card_01J9READY",
		Rev:                1,
		CardKind:           store.CardVerifiedReady,
		Status:             store.CardPending,
		RiskLevel:          "LOW",
		Branch:             "main",
		BaseCommitSHA:      "11111112222222",
		PatchCommitSHA:     "33333334444444",
		ChangedFiles:       1,
		AddedLines:         3,
		DeletedLines:       1,
		CoalescedCount:     14,
		TriggerSummary:     "ci_failure: unit-test",
		RootCause:          "src/auth/token.go:42 missing empty-string check",
		GateIntegrityBadge: "PASS (0 protected files · 0 test deletions)",
		GateCommand:        "make check",
		GateExitCode:       0,
		GateDurationMs:     420,
		WorktreePath:       "/tmp/nw/wt/1",
	}
	readyTxt := delivery.RenderCardText(ready)
	if !strings.Contains(readyTxt, "nightwatch approve card_01J9READY") {
		t.Fatalf("expected approve command in VERIFIED_READY card:\n%s", readyTxt)
	}

	blocked := ready
	blocked.CardID = "card_01J9BLOCKED"
	blocked.CardKind = store.CardDiagnosedBlocked
	blocked.GateExitCode = 1
	blockedTxt := delivery.RenderCardText(blocked)
	if strings.Contains(blockedTxt, "nightwatch approve") {
		t.Fatalf("DIAGNOSED_BLOCKED card MUST NOT offer approve command:\n%s", blockedTxt)
	}
}

func TestStandardWebhook_SignAndVerifyRawBytesAndReplayGuard(t *testing.T) {
	key := "whsec_test_fixture_12345"
	secret := key
	var verifiedOnServer bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := delivery.VerifyStandardWebhook(secret, r.Header, raw, time.Now()); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		verifiedOnServer = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ch := &delivery.WebhookChannel{URL: srv.URL, Secret: key}
	ref, err := ch.Deliver(context.Background(), store.DecisionCard{
		CardID:   "card_wh_1",
		Rev:      2,
		CardKind: store.CardVerifiedReady,
		Status:   store.CardPending,
	})
	if err != nil || !verifiedOnServer || ref == "" {
		t.Fatalf("expected signed webhook delivery verified, got ref=%q verified=%v err=%v", ref, verifiedOnServer, err)
	}

	// Verify replay window (>300s skew) and body tampering are rejected
	body := []byte(`{"event":"test"}`)
	oldTS := "1700000000"
	hdr := http.Header{}
	hdr.Set("webhook-id", "msg_1")
	hdr.Set("webhook-timestamp", oldTS)
	hdr.Set("webhook-signature", delivery.SignStandardWebhook(secret, "msg_1", oldTS, body))

	if err := delivery.VerifyStandardWebhook(secret, hdr, body, time.Unix(1700000400, 0)); err == nil {
		t.Fatalf("expected replay window error for 400s clock skew")
	}
	if err := delivery.VerifyStandardWebhook(secret, hdr, []byte(`{"event":"tampered"}`), time.Unix(1700000010, 0)); err == nil {
		t.Fatalf("expected signature mismatch for tampered body")
	}
}

func TestTelegramCompactCallback_Under64BytesAndJSONLSink(t *testing.T) {
	longCardID := "card_00000193f8c9a1b2_998877665544"
	cb := delivery.EncodeCompactCallback("a", longCardID, 12)
	if len(cb) > 64 {
		t.Fatalf("telegram callback_data exceeded 64-byte hard limit: %d bytes (%q)", len(cb), cb)
	}
	act, suffix, rev, err := delivery.ParseCompactCallback(cb)
	if err != nil || act != "a" || rev != 12 || !strings.HasSuffix(longCardID, suffix) {
		t.Fatalf("unexpected parsed callback: act=%q suffix=%q rev=%d err=%v", act, suffix, rev, err)
	}

	var receivedPayload map[string]any
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&receivedPayload)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tgSrv.Close()

	tok := "123:ABC"
	tg := &delivery.TelegramChannel{
		BotToken:   tok,
		ChatID:     "-10099",
		APIBaseURL: tgSrv.URL,
	}
	if _, err := tg.Deliver(context.Background(), store.DecisionCard{
		CardID:    longCardID,
		Rev:       1,
		CardKind:  store.CardVerifiedReady,
		RiskLevel: "LOW",
		Branch:    "main",
		RootCause: "fixed bug",
	}); err != nil {
		t.Fatalf("telegram deliver failed: %v", err)
	}
	if receivedPayload["chat_id"] != "-10099" {
		t.Fatalf("unexpected telegram payload: %+v", receivedPayload)
	}

	jsonlPath := filepath.Join(t.TempDir(), "cards.jsonl")
	sink := &delivery.JSONLChannel{Path: jsonlPath}
	if _, err := sink.Deliver(context.Background(), store.DecisionCard{CardID: "card_1", Rev: 1}); err != nil {
		t.Fatalf("jsonl deliver failed: %v", err)
	}
	info, err := os.Stat(jsonlPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on cards.jsonl, got %v err=%v", info.Mode().Perm(), err)
	}
}
