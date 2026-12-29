package delivery

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/netutil"
	"github.com/dorokuma/nightwatch/internal/store"
)

type Channel interface {
	Name() string
	Deliver(ctx context.Context, card store.DecisionCard) (externalRef string, err error)
}

// RenderCardText formats a DecisionCard using Nightwatch's 5-section high-signal layout.
// Note that DIAGNOSED_BLOCKED / SHADOW_VERIFIED / DIAGNOSED_ONLY cards physically omit Approve/Apply controls.
func RenderCardText(c store.DecisionCard) string {
	var b strings.Builder
	headerIcon := "READY"
	switch c.CardKind {
	case store.CardDiagnosedBlocked:
		headerIcon = "DIAGNOSED (AUTO-FIX BLOCKED)"
	case store.CardShadowVerified:
		headerIcon = "SHADOW VERIFIED (DRY-RUN ONLY)"
	case store.CardDiagnosedOnly:
		headerIcon = "DIAGNOSED ONLY (READ-ONLY MODE)"
	}

	b.WriteString("==============================================================================\n")
	fmt.Fprintf(&b, "NIGHTWATCH %s | Card %s (rev %d) | Status: %s | Risk: %s\n",
		headerIcon, c.CardID, c.Rev, c.Status, c.RiskLevel)
	fmt.Fprintf(&b, "TRUST   : GATE=%s (exit=%d, %dms) | BLAST=+%d/-%d (%d files) | STORM=%dx->1\n",
		c.GateIntegrityBadge, c.GateExitCode, c.GateDurationMs, c.AddedLines, c.DeletedLines, c.ChangedFiles, c.CoalescedCount)
	fmt.Fprintf(&b, "Trigger : %s\n", c.TriggerSummary)
	if c.CardKind == store.CardVerifiedReady || c.CardKind == store.CardShadowVerified {
		fmt.Fprintf(&b, "Target  : %s @ %s -> Verified Patch %s\n",
			c.Branch, shortSHA(c.BaseCommitSHA), shortSHA(c.PatchCommitSHA))
	} else {
		fmt.Fprintf(&b, "Target  : %s @ %s (Clean baseline preserved)\n",
			c.Branch, shortSHA(c.BaseCommitSHA))
	}

	b.WriteString("------------------------------------------------------------------------------\n")
	b.WriteString("[1/4] ROOT CAUSE VERDICT\n")
	b.WriteString(strings.TrimSpace(c.RootCause) + "\n")

	if c.CardKind == store.CardVerifiedReady || c.CardKind == store.CardShadowVerified {
		b.WriteString("------------------------------------------------------------------------------\n")
		fmt.Fprintf(&b, "[2/4] MINIMAL DIFF (+%d / -%d across %d files)\n",
			c.AddedLines, c.DeletedLines, c.ChangedFiles)
		fmt.Fprintf(&b, "Gate Integrity: %s\n", c.GateIntegrityBadge)
		if diff := truncateLines(c.PatchDiff, 30); diff != "" {
			b.WriteString(diff + "\n")
		}
	} else {
		b.WriteString("------------------------------------------------------------------------------\n")
		b.WriteString("[2/4] PATCH POLICY\n")
		b.WriteString("No unverified patch proposed; workspace reset cleanly to baseline.\n")
	}

	b.WriteString("------------------------------------------------------------------------------\n")
	b.WriteString("[3/4] DETERMINISTIC VERIFICATION EVIDENCE\n")
	fmt.Fprintf(&b, "$ %s   (exit=%d, duration=%dms)\n", c.GateCommand, c.GateExitCode, c.GateDurationMs)
	if excerpt := truncateLines(c.GateOutputExcerpt, 16); excerpt != "" {
		b.WriteString(excerpt + "\n")
	}

	b.WriteString("------------------------------------------------------------------------------\n")
	b.WriteString("[4/4] ONE-ACTION CONTROLS\n")
	if c.Status == store.CardPending {
		if c.CardKind == store.CardVerifiedReady {
			fmt.Fprintf(&b, "  Approve & Apply : nightwatch approve %s\n", c.CardID)
			fmt.Fprintf(&b, "  Refine Patch    : nightwatch refine %s -m \"<guidance>\"\n", c.CardID)
			fmt.Fprintf(&b, "  Reject & Mute   : nightwatch reject %s --mute 24h\n", c.CardID)
		} else {
			fmt.Fprintf(&b, "  Refine w/ Hint  : nightwatch refine %s -m \"<guidance>\"\n", c.CardID)
			fmt.Fprintf(&b, "  Dismiss & Mute  : nightwatch reject %s --mute 24h\n", c.CardID)
		}
		if c.WorktreePath != "" {
			fmt.Fprintf(&b, "  Takeover Shell  : cd %s\n", c.WorktreePath)
		}
	} else {
		fmt.Fprintf(&b, "  Decided (%s) by %s", c.Status, c.DecidedBy)
		if c.ApplyOutcome != "" {
			fmt.Fprintf(&b, " — %s", c.ApplyOutcome)
		}
		b.WriteByte('\n')
	}
	b.WriteString("==============================================================================")
	return b.String()
}

func RenderCardsTable(cards []store.DecisionCard) string {
	if len(cards) == 0 {
		return "No decision cards found."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%-26s %-18s %-10s %-6s %-10s %s\n", "CARD_ID", "KIND", "STATUS", "RISK", "BRANCH", "ROOT_CAUSE")
	b.WriteString(strings.Repeat("-", 96) + "\n")
	for _, c := range cards {
		rc := strings.TrimSpace(c.RootCause)
		if len(rc) > 42 {
			rc = rc[:39] + "..."
		}
		fmt.Fprintf(&b, "%-26s %-18s %-10s %-6s %-10s %s\n",
			c.CardID, c.CardKind, c.Status, c.RiskLevel, c.Branch, rc)
	}
	return strings.TrimRight(b.String(), "\n")
}

// JSONLChannel appends every DecisionCard event atomically to a local 0600 JSONL sink.
type JSONLChannel struct {
	Path string
	mu   sync.Mutex
}

func (j *JSONLChannel) Name() string { return "jsonl" }

func (j *JSONLChannel) Deliver(_ context.Context, card store.DecisionCard) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(j.Path), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(j.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()

	raw, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(append(raw, '\n')); err != nil {
		return "", err
	}
	return fmt.Sprintf("jsonl:%s:rev%d", card.CardID, card.Rev), nil
}

// WebhookChannel delivers DecisionCards following the Standard Webhooks specification
// (`webhook-id`, `webhook-timestamp`, `webhook-signature: v1,<base64-hmac-sha256>`).
type WebhookChannel struct {
	URL    string
	Secret string
	Client *http.Client
}

func (w *WebhookChannel) Name() string { return "webhook" }

func (w *WebhookChannel) Deliver(ctx context.Context, card store.DecisionCard) (string, error) {
	body, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	msgID := fmt.Sprintf("msg_%s_rev%d", card.CardID, card.Rev)
	ts := strconv.FormatInt(time.Now().Unix(), 10)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", msgID)
	req.Header.Set("webhook-timestamp", ts)
	if w.Secret != "" {
		req.Header.Set("webhook-signature", SignStandardWebhook(w.Secret, msgID, ts, body))
	}

	client := w.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return msgID, nil
}

func SignStandardWebhook(secret, msgID, timestamp string, rawBody []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(msgID))
	mac.Write([]byte("."))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(rawBody)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyStandardWebhook validates `webhook-id`, `webhook-timestamp` (<= 300s replay window),
// and constant-time HMAC-SHA256 signature directly over the raw unparsed HTTP body bytes.
func VerifyStandardWebhook(secret string, headers http.Header, rawBody []byte, now time.Time) error {
	if strings.TrimSpace(secret) == "" {
		return errors.New("webhook secret is not configured (fail-closed)")
	}
	msgID := strings.TrimSpace(headers.Get("webhook-id"))
	tsStr := strings.TrimSpace(headers.Get("webhook-timestamp"))
	sigHeader := strings.TrimSpace(headers.Get("webhook-signature"))
	if msgID == "" || tsStr == "" || sigHeader == "" {
		return errors.New("missing Standard Webhooks signature headers (webhook-id, webhook-timestamp, webhook-signature)")
	}
	tsSec, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return errors.New("invalid webhook-timestamp")
	}
	skew := now.Unix() - tsSec
	if skew < -300 || skew > 300 {
		return fmt.Errorf("webhook timestamp outside 300s replay window (skew=%ds)", skew)
	}

	expected := SignStandardWebhook(secret, msgID, tsStr, rawBody)
	for _, candidate := range strings.Fields(sigHeader) {
		if hmac.Equal([]byte(strings.TrimSpace(candidate)), []byte(expected)) {
			return nil
		}
	}
	return errors.New("webhook HMAC-SHA256 signature mismatch")
}

func BuildChannels(cfg config.Config) []Channel {
	var channels []Channel
	if cfg.Delivery.JSONL.Enabled {
		channels = append(channels, &JSONLChannel{Path: cfg.CardsJSONLPath()})
	}
	if cfg.Delivery.Webhook.Enabled && strings.TrimSpace(cfg.Delivery.Webhook.URL) != "" {
		channels = append(channels, &WebhookChannel{
			URL:    cfg.Delivery.Webhook.URL,
			Secret: strings.TrimSpace(cfg.Delivery.Webhook.Secret),
		})
	}
	if cfg.Delivery.Telegram.Enabled && strings.TrimSpace(cfg.Delivery.Telegram.BotToken) != "" && strings.TrimSpace(cfg.Delivery.Telegram.ChatID) != "" {
		tg := &TelegramChannel{
			BotToken:         strings.TrimSpace(cfg.Delivery.Telegram.BotToken),
			ChatID:           cfg.Delivery.Telegram.ChatID,
			APIBaseURL:       cfg.Delivery.Telegram.APIBaseURL,
			MaxMsgsPerMinute: cfg.Delivery.Telegram.MaxMsgsPerMinute,
		}
		if len(cfg.Network.ProxyFallbackChain) > 0 {
			tg.Client = netutil.NewHTTPClient(cfg.Network.ProxyConfig(), 12*time.Second)
		}
		channels = append(channels, tg)
	}
	return channels
}

func truncateLines(s string, maxLines int) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) <= maxLines {
		return trimmed
	}
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... (%d more lines)", len(lines)-maxLines)
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	if s == "" {
		return "HEAD"
	}
	return s
}
