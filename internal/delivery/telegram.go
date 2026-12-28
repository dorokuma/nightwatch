package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/store"
)

type TelegramInlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data"`
}

// TelegramChannel is Nightwatch's first-class Telegram Bot transport:
// rich HTML Decision Cards (with deterministic trust headers & syntax-clean diffs),
// compact <=32-byte inline callback handles, in-place progress edits, and command registration.
type TelegramChannel struct {
	BotToken   string
	ChatID     string
	APIBaseURL string
	Client     *http.Client
}

func (t *TelegramChannel) Name() string { return "telegram" }

func (t *TelegramChannel) apiBase() string {
	base := strings.TrimRight(t.APIBaseURL, "/")
	if base == "" {
		return "https://api.telegram.org"
	}
	return base
}

func (t *TelegramChannel) httpClient() *http.Client {
	if t.Client != nil {
		return t.Client
	}
	return &http.Client{Timeout: 12 * time.Second}
}

func (t *TelegramChannel) Deliver(ctx context.Context, card store.DecisionCard) (string, error) {
	htmlText := RenderTelegramCardHTML(card, "")
	kb := BuildTelegramCardKeyboard(card)
	var markup any
	if len(kb) > 0 {
		markup = map[string]any{"inline_keyboard": kb}
	}
	msgID, err := t.SendHTML(ctx, t.ChatID, htmlText, markup, false)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("tg:%s:%d", t.ChatID, msgID), nil
}

// SendHTML sends an HTML-formatted message and returns the Telegram message_id for later in-place edits.
// Automatically falls back to plain text if Telegram returns HTTP 400 (entity parse error) so critical alerts are never dropped.
func (t *TelegramChannel) SendHTML(ctx context.Context, chatID, htmlText string, replyMarkup any, silent bool) (int64, error) {
	if chatID == "" {
		chatID = t.ChatID
	}
	payload := map[string]any{
		"chat_id":                  chatID,
		"text":                     clampTelegramText(htmlText),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	if silent {
		payload["disable_notification"] = true
	}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}
	respBody, err := t.postJSON(ctx, "sendMessage", payload)
	if err != nil && strings.Contains(err.Error(), "HTTP 400") {
		delete(payload, "parse_mode")
		payload["text"] = stripHTMLTags(clampTelegramText(htmlText))
		respBody, err = t.postJSON(ctx, "sendMessage", payload)
	}
	if err != nil {
		return 0, err
	}
	var parsed struct {
		OK     bool `json:"ok"`
		Result struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
	}
	_ = json.Unmarshal(respBody, &parsed)
	return parsed.Result.MessageID, nil
}

// EditHTML updates an existing Telegram message in-place (used for calm live progress & locking decided cards).
func (t *TelegramChannel) EditHTML(ctx context.Context, chatID string, messageID int64, htmlText string, replyMarkup any) error {
	if chatID == "" {
		chatID = t.ChatID
	}
	if messageID <= 0 {
		return nil
	}
	payload := map[string]any{
		"chat_id":                  chatID,
		"message_id":               messageID,
		"text":                     clampTelegramText(htmlText),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	} else {
		payload["reply_markup"] = map[string]any{"inline_keyboard": [][]TelegramInlineButton{}}
	}
	_, err := t.postJSON(ctx, "editMessageText", payload)
	if err != nil && strings.Contains(err.Error(), "HTTP 400") {
		delete(payload, "parse_mode")
		payload["text"] = stripHTMLTags(clampTelegramText(htmlText))
		_, err = t.postJSON(ctx, "editMessageText", payload)
	}
	return err
}

func (t *TelegramChannel) AnswerCallback(ctx context.Context, callbackQueryID, text string) error {
	if len(text) > 190 {
		text = text[:187] + "..."
	}
	_, err := t.postJSON(ctx, "answerCallbackQuery", map[string]any{
		"callback_query_id": callbackQueryID,
		"text":              text,
	})
	return err
}

// RegisterCommands configures Telegram's native `/` slash-command autocomplete menu.
func (t *TelegramChannel) RegisterCommands(ctx context.Context) error {
	commands := []map[string]string{
		{"command": "status", "description": "Daemon health, mode, budget & shadow scorecard"},
		{"command": "cards", "description": "List pending Decision Cards with quick open buttons"},
		{"command": "trace", "description": "Inspect recent anti-loop & ingest audit verdicts"},
		{"command": "mode", "description": "Switch mode (autopilot/propose/diagnose/shadow)"},
		{"command": "digest", "description": "Show Autopilot zero-touch rollup digest"},
		{"command": "memory", "description": "Inspect verified episodic fix memory & rollback warnings"},
		{"command": "pause", "description": "Global Kill-Switch: pause autonomous runs"},
		{"command": "resume", "description": "Resume autonomous background runs"},
		{"command": "doctor", "description": "Check git, agy/pig engine & verification gate health"},
		{"command": "emit", "description": "Trigger a background task: /emit <problem description>"},
		{"command": "flush", "description": "Flush pending debounce buckets & run immediately"},
		{"command": "circuits", "description": "View OPEN fingerprint circuits & reset"},
		{"command": "help", "description": "Show Nightwatch Telegram Bot command reference"},
	}
	_, err := t.postJSON(ctx, "setMyCommands", map[string]any{"commands": commands})
	return err
}

func (t *TelegramChannel) SendTestPing(ctx context.Context, repoName, engineName, mode string) (int64, error) {
	msg := fmt.Sprintf(
		"🟢 <b>Nightwatch Bot Connected</b>\n\n"+
			"<b>Repo:</b> <code>%s</code>\n"+
			"<b>Engine:</b> <code>%s</code> · <b>Mode:</b> <code>%s</code>\n"+
			"<b>Transport:</b> Zero-NAT Long Polling (no public IP required)\n\n"+
			"Send /status, /cards, /doctor, or /help anytime to control your daemon.",
		html.EscapeString(repoName),
		html.EscapeString(engineName),
		html.EscapeString(mode),
	)
	return t.SendHTML(ctx, t.ChatID, msg, nil, false)
}

func (t *TelegramChannel) postJSON(ctx context.Context, method string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/bot%s/%s", t.apiBase(), t.BotToken, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return body, fmt.Errorf("telegram %s HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// RenderTelegramCardHTML renders Nightwatch's 5-section high-signal Decision Card in clean Telegram HTML.
func RenderTelegramCardHTML(c store.DecisionCard, previewNote string) string {
	var b strings.Builder

	badge := "🟢 <b>NIGHTWATCH READY</b>"
	switch {
	case c.Status == store.CardApplied:
		if strings.HasPrefix(c.DecidedBy, "autopilot:") {
			badge = "🤖 <b>AUTO-APPLIED &amp; VERIFIED</b>"
		} else {
			badge = "✅ <b>APPLIED</b>"
		}
	case c.Status == store.CardAutoRolledBack:
		badge = "🚨 <b>AUTO-ROLLED BACK</b>"
	case c.Status == store.CardRejected:
		badge = "🗑 <b>REJECTED</b>"
	case c.Status == store.CardUndone:
		badge = "↩️ <b>UNDONE</b>"
	case c.Status == store.CardSuperseded:
		badge = "🔁 <b>SUPERSEDED</b>"
	case c.CardKind == store.CardDiagnosedBlocked:
		badge = "🟡 <b>DIAGNOSED (BLOCKED)</b>"
	case c.CardKind == store.CardShadowVerified:
		badge = "🟣 <b>SHADOW VERIFIED</b>"
	case c.CardKind == store.CardDiagnosedOnly:
		badge = "🔵 <b>DIAGNOSED ONLY</b>"
	}

	riskEmoji := "🟡"
	if c.RiskLevel == "LOW" {
		riskEmoji = "🟢"
	} else if c.RiskLevel == "HIGH" {
		riskEmoji = "🔴"
	}

	fmt.Fprintf(&b, "%s · <code>%s</code> (rev %d)\n", badge, html.EscapeString(shortCardLabel(c.CardID)), c.Rev)
	fmt.Fprintf(&b, "🌿 <code>%s</code> @ <code>%s</code>", html.EscapeString(c.Branch), html.EscapeString(shortSHA(c.BaseCommitSHA)))
	if c.PatchCommitSHA != "" {
		fmt.Fprintf(&b, " → <code>%s</code>", html.EscapeString(shortSHA(c.PatchCommitSHA)))
	}
	fmt.Fprintf(&b, " · Risk: %s <code>%s</code>\n", riskEmoji, html.EscapeString(c.RiskLevel))
	fmt.Fprintf(&b, "🛡 <b>Gate:</b> <code>%s</code> (exit=%d, %dms) · <b>Storm:</b> <code>%dx→1</code>\n",
		html.EscapeString(c.GateIntegrityBadge), c.GateExitCode, c.GateDurationMs, c.CoalescedCount)

	fmt.Fprintf(&b, "\n🎯 <b>Root Cause</b>\n%s\n", html.EscapeString(strings.TrimSpace(c.RootCause)))

	if c.PatchDiff != "" && (c.CardKind == store.CardVerifiedReady || c.CardKind == store.CardShadowVerified) {
		snippet := compactDiffSnippet(c.PatchDiff, 18, 1200)
		fmt.Fprintf(&b, "\n🩹 <b>Diff</b> (<code>+%d / -%d</code> · %d file(s))\n<pre>%s</pre>\n",
			c.AddedLines, c.DeletedLines, c.ChangedFiles, html.EscapeString(snippet))
	} else if c.GateOutputExcerpt != "" {
		excerpt := truncateChars(truncateLines(c.GateOutputExcerpt, 10), 800)
		fmt.Fprintf(&b, "\n🔬 <b>Gate Evidence</b> (<code>%s</code>)\n<pre>%s</pre>\n",
			html.EscapeString(c.GateCommand), html.EscapeString(excerpt))
	}

	if previewNote != "" && (c.Status == store.CardPending || c.Status == store.CardApplied || c.Status == store.CardAutoRolledBack) {
		fmt.Fprintf(&b, "\n⚡ <b>Autopilot / Preview:</b> <code>%s</code>\n", html.EscapeString(previewNote))
	}
	if c.Status != store.CardPending {
		fmt.Fprintf(&b, "\n📌 <b>Outcome:</b> %s", html.EscapeString(string(c.Status)))
		if c.DecidedBy != "" {
			fmt.Fprintf(&b, " by <code>%s</code>", html.EscapeString(c.DecidedBy))
		}
		if c.ApplyOutcome != "" {
			fmt.Fprintf(&b, " — %s", html.EscapeString(c.ApplyOutcome))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func BuildTelegramCardKeyboard(c store.DecisionCard) [][]TelegramInlineButton {
	if c.Status == store.CardApplied {
		return [][]TelegramInlineButton{
			{
				{Text: "↩️ Undo Apply", CallbackData: EncodeCompactCallback("u", c.CardID, c.Rev)},
				{Text: "🔍 Full Diff", CallbackData: EncodeCompactCallback("d", c.CardID, c.Rev)},
			},
		}
	}
	if c.Status != store.CardPending {
		return nil
	}
	if c.CardKind == store.CardVerifiedReady {
		return [][]TelegramInlineButton{
			{
				{Text: "✅ Approve & Apply", CallbackData: EncodeCompactCallback("a", c.CardID, c.Rev)},
				{Text: "💬 Refine", CallbackData: EncodeCompactCallback("r", c.CardID, c.Rev)},
			},
			{
				{Text: "🔍 Diff & Log", CallbackData: EncodeCompactCallback("d", c.CardID, c.Rev)},
				{Text: "🗑 Reject", CallbackData: EncodeCompactCallback("x", c.CardID, c.Rev)},
				{Text: "🔇 Mute 24h", CallbackData: EncodeCompactCallback("m", c.CardID, c.Rev)},
			},
		}
	}
	// DIAGNOSED_BLOCKED / DIAGNOSED_ONLY / SHADOW_VERIFIED: physically NO Approve button!
	return [][]TelegramInlineButton{
		{
			{Text: "💬 Refine w/ Hint", CallbackData: EncodeCompactCallback("r", c.CardID, c.Rev)},
			{Text: "💻 Takeover Path", CallbackData: EncodeCompactCallback("t", c.CardID, c.Rev)},
		},
		{
			{Text: "🔇 Mute 24h", CallbackData: EncodeCompactCallback("m", c.CardID, c.Rev)},
			{Text: "🗑 Dismiss", CallbackData: EncodeCompactCallback("x", c.CardID, c.Rev)},
		},
	}
}

func BuildProgressKeyboard(runID string) [][]TelegramInlineButton {
	return [][]TelegramInlineButton{
		{
			{Text: "⛔ Stop Run (-PGID)", CallbackData: EncodeCompactCallback("k", runID, 0)},
		},
	}
}

func BuildModeKeyboard(currentMode string) [][]TelegramInlineButton {
	mark := func(m string) string {
		if m == currentMode {
			return "● " + m
		}
		return m
	}
	return [][]TelegramInlineButton{
		{
			{Text: mark("autopilot"), CallbackData: "nw:s:autopilot:0"},
			{Text: mark("propose"), CallbackData: "nw:s:propose:0"},
		},
		{
			{Text: mark("diagnose"), CallbackData: "nw:s:diagnose:0"},
			{Text: mark("shadow"), CallbackData: "nw:s:shadow:0"},
		},
	}
}

// EncodeCompactCallback encodes action, short suffix of card/run ID, and rev into <= 32 UTF-8 bytes
// (strictly respecting Telegram Bot API's 64-byte `callback_data` hard ceiling).
func EncodeCompactCallback(action, id string, rev int) string {
	short := id
	if len(short) > 16 {
		short = short[len(short)-16:]
	}
	cb := fmt.Sprintf("nw:%s:%s:%d", action, short, rev)
	if len(cb) > 64 {
		cb = cb[:64]
	}
	return cb
}

func ParseCompactCallback(data string) (action string, target string, rev int, err error) {
	parts := strings.Split(strings.TrimSpace(data), ":")
	if len(parts) != 4 || parts[0] != "nw" {
		return "", "", 0, errors.New("invalid compact callback format")
	}
	r, err := strconv.Atoi(parts[3])
	if err != nil || r < 0 {
		return "", "", 0, errors.New("invalid callback revision")
	}
	switch parts[1] {
	case "a", "x", "m", "r", "d", "t", "u", "k", "s", "v":
	default:
		return "", "", 0, fmt.Errorf("unsupported callback action %q", parts[1])
	}
	return parts[1], parts[2], r, nil
}

func compactDiffSnippet(diff string, maxLines, maxChars int) string {
	var keep []string
	for _, line := range strings.Split(strings.TrimSpace(diff), "\n") {
		if strings.HasPrefix(line, "index ") {
			continue
		}
		keep = append(keep, line)
		if len(keep) >= maxLines {
			keep = append(keep, "... (tap 'Diff & Log' for full diff)")
			break
		}
	}
	return truncateChars(strings.Join(keep, "\n"), maxChars)
}

func truncateChars(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	if max <= 20 {
		return string(runes[:max])
	}
	return string(runes[:max-15]) + "\n... [truncated]"
}

func clampTelegramText(s string) string {
	const limit = 3950
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit-20]) + "\n... [truncated]"
}

func stripHTMLTags(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
			continue
		}
		if r == '>' {
			inTag = false
			continue
		}
		if !inTag {
			b.WriteRune(r)
		}
	}
	return html.UnescapeString(b.String())
}

func shortCardLabel(id string) string {
	if len(id) > 22 {
		return id[len(id)-16:]
	}
	return id
}
