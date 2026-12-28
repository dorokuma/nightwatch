package delivery_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dorokuma/nightwatch/internal/delivery"
)

func TestTelegramPoller_ZeroNATLongPollingEnforcesAllowlistAndLocksMessage(t *testing.T) {
	var mu sync.Mutex
	var answered []string
	var edited bool

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/getUpdates"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"result": []map[string]any{
					{
						"update_id": 100,
						"callback_query": map[string]any{
							"id":   "cq_unauth",
							"data": "nw:a:card123:1",
							"from": map[string]any{"id": 9999, "username": "intruder"},
						},
					},
					{
						"update_id": 101,
						"callback_query": map[string]any{
							"id":   "cq_ok",
							"data": "nw:a:card123:1",
							"from": map[string]any{"id": 4242, "username": "alice"},
							"message": map[string]any{
								"message_id": 55,
								"text":       "NIGHTWATCH READY",
								"chat":       map[string]any{"id": -1001},
							},
						},
					},
				},
			})
		case strings.Contains(r.URL.Path, "/answerCallbackQuery"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			answered = append(answered, body["callback_query_id"].(string)+":"+body["text"].(string))
			_, _ = w.Write([]byte(`{"ok":true}`))
		case strings.Contains(r.URL.Path, "/editMessageText"):
			edited = true
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer tgSrv.Close()

	var decisions []string
	tok := "123:TEST"
	poller := &delivery.TelegramPoller{
		BotToken:       tok,
		AllowedUserIDs: []string{"4242"},
		APIBaseURL:     tgSrv.URL,
		PollTimeoutSec: 1,
		OnDecision: func(_ context.Context, act, suffix string, rev int, actor string) (string, error) {
			decisions = append(decisions, act+"|"+suffix+"|"+actor)
			return "Applied cleanly", nil
		},
	}

	nextOffset, err := poller.PollOnce(context.Background(), 0)
	if err != nil {
		t.Fatalf("PollOnce failed: %v", err)
	}
	if nextOffset != 102 {
		t.Fatalf("expected nextOffset=102, got %d", nextOffset)
	}
	if len(decisions) != 1 || decisions[0] != "a|card123|telegram:4242" {
		t.Fatalf("expected only authorized user 4242 decision executed, got %v", decisions)
	}
	if !edited || len(answered) != 2 {
		t.Fatalf("expected both callbacks answered and message buttons locked in-place, answered=%v edited=%v", answered, edited)
	}
}
