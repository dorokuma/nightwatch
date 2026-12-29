package delivery

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dorokuma/nightwatch/internal/store"
)

// TelegramDecisionHandler handles simple legacy callback decisions (kept for direct callers & tests).
type TelegramDecisionHandler func(ctx context.Context, action, cardSuffix string, rev int, actor string) (summary string, err error)

// TelegramBotCallbacks is the narrow seam connecting the Telegram Bot transport to daemon.Supervisor.
type TelegramBotCallbacks interface {
	FormatStatusHTML(ctx context.Context) string
	ListPendingCards(limit int) ([]store.DecisionCard, error)
	GetCardByIDOrSuffix(id string) (store.DecisionCard, error)
	PreviewCardStrategy(ctx context.Context, cardID string) string
	FormatTraceHTML(limit int) string
	FormatDoctorHTML(ctx context.Context) string
	FormatCircuitsHTML() string
	FormatDigestHTML(ctx context.Context) string
	FormatFixMemoryHTML(limit int) string
	ResetAllCircuits() error
	EffectiveAutonomyMode() string
	SetAutonomyMode(mode string) error
	SetPaused(paused bool) error
	TriggerFromTelegram(ctx context.Context, actor, prompt string) (string, error)
	FlushNow(ctx context.Context) (int, error)
	ApproveFromTelegram(ctx context.Context, suffix string, rev int, actor string) (store.DecisionCard, string, error)
	RejectFromTelegram(ctx context.Context, suffix string, rev int, actor string, mute time.Duration, reason string) (store.DecisionCard, error)
	RefineFromTelegram(ctx context.Context, suffix string, rev int, actor, feedback string) (string, error)
	UndoFromTelegram(ctx context.Context, suffix, actor string) (store.DecisionCard, string, error)
	TakeoverFromTelegram(ctx context.Context, suffix string) (string, error)
	CancelRunFromTelegram(ctx context.Context, runSuffix, actor string) error
}

// TelegramPRBotCallbacks is an OPTIONAL Phase 2A extension seam. Existing v0.1
// TelegramBotCallbacks implementations remain 100% compatible.
type TelegramPRBotCallbacks interface {
	PRDecisionFromTelegram(ctx context.Context, action, wfSuffix string, rev int, actor string) (string, error)
	PRListFromTelegram(ctx context.Context, chatID string, threadID int64, actor string) (string, error)
	PRTextFromTelegram(ctx context.Context, chatID string, threadID int64, userID int64, actor, text string, replyToMsgID int64) (string, error)
	// HasPRContextInThread reports whether a Forum Topic owns a PR workflow or an active
	// refinement prompt for this user, so non-PR topics can fall through to v0.1 behavior.
	HasPRContextInThread(chatID string, threadID int64, userID int64, replyToMsgID int64) bool
}

type pendingRefineTarget struct {
	CardSuffix string
	Rev        int
	CreatedAt  time.Time
}

// TelegramPoller powers Nightwatch's Zero-NAT bidirectional Telegram Bot control plane
// via outbound-only `getUpdates` long polling (handles both inline button callbacks and `/command` + ForceReply messages).
type TelegramPoller struct {
	BotToken       string
	AllowedUserIDs []string
	APIBaseURL     string
	PollTimeoutSec int
	Client         *http.Client
	Channel        *TelegramChannel
	Callbacks      TelegramBotCallbacks
	PRCallbacks    TelegramPRBotCallbacks
	OnDecision     TelegramDecisionHandler
	LoadOffset     func() int64
	SaveOffset     func(offset int64)
	SleepFn        func(context.Context, time.Duration) error // injectable for 429 backoff tests

	mu            sync.Mutex
	pendingRefine map[string]pendingRefineTarget // key: "<chatID>:<userID>"
}

func (p *TelegramPoller) prCallbacks() TelegramPRBotCallbacks {
	if p.PRCallbacks != nil {
		return p.PRCallbacks
	}
	if cb, ok := p.Callbacks.(TelegramPRBotCallbacks); ok {
		return cb
	}
	return nil
}

func (p *TelegramPoller) sleep(ctx context.Context, d time.Duration) error {
	if p.SleepFn != nil {
		return p.SleepFn(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *TelegramPoller) channel() *TelegramChannel {
	if p.Channel != nil {
		return p.Channel
	}
	return &TelegramChannel{
		BotToken:   strings.TrimSpace(p.BotToken),
		APIBaseURL: p.APIBaseURL,
		Client:     p.Client,
	}
}

func (p *TelegramPoller) Run(ctx context.Context) error {
	if strings.TrimSpace(p.BotToken) == "" || (p.Callbacks == nil && p.OnDecision == nil) {
		return nil
	}
	_ = p.channel().RegisterCommands(ctx)

	offset := int64(0)
	if p.LoadOffset != nil {
		offset = p.LoadOffset()
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		nextOffset, err := p.PollOnce(ctx, offset)
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if nextOffset > offset {
			offset = nextOffset
			if p.SaveOffset != nil {
				p.SaveOffset(offset)
			}
		}
	}
}

type telegramChat struct {
	ID      int64  `json:"id"`
	Type    string `json:"type"`
	IsForum bool   `json:"is_forum"`
	Title   string `json:"title"`
}

type telegramUpdate struct {
	UpdateID      int64 `json:"update_id"`
	CallbackQuery *struct {
		ID   string `json:"id"`
		Data string `json:"data"`
		From struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"from"`
		Message *struct {
			MessageID       int64        `json:"message_id"`
			MessageThreadID int64        `json:"message_thread_id"`
			IsTopicMessage  bool         `json:"is_topic_message"`
			Text            string       `json:"text"`
			Chat            telegramChat `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
	Message *struct {
		MessageID       int64        `json:"message_id"`
		MessageThreadID int64        `json:"message_thread_id"`
		IsTopicMessage  bool         `json:"is_topic_message"`
		Text            string       `json:"text"`
		Chat            telegramChat `json:"chat"`
		From            struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"from"`
		ReplyToMessage *struct {
			MessageID int64  `json:"message_id"`
			Text      string `json:"text"`
		} `json:"reply_to_message"`
	} `json:"message"`
}

func (p *TelegramPoller) PollOnce(ctx context.Context, offset int64) (int64, error) {
	base := strings.TrimRight(p.APIBaseURL, "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	timeout := p.PollTimeoutSec
	if timeout <= 0 {
		timeout = 15
	}
	url := fmt.Sprintf(`%s/bot%s/getUpdates?offset=%d&timeout=%d&allowed_updates=["message","callback_query"]`, base, p.BotToken, offset, timeout)

	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: time.Duration(timeout+10) * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return offset, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return offset, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		wait, ok := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
		if !ok {
			wait, ok = retryAfterFromBody(body)
		}
		if !ok {
			wait = 2 * time.Second
		}
		if wait > 30*time.Second {
			wait = 30 * time.Second
		}
		if err := p.sleep(ctx, wait); err != nil {
			return offset, err
		}
		return offset, nil
	}
	if resp.StatusCode != http.StatusOK {
		return offset, fmt.Errorf("telegram getUpdates HTTP %d", resp.StatusCode)
	}

	var envelope struct {
		OK     bool             `json:"ok"`
		Result []telegramUpdate `json:"result"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return offset, err
	}

	maxOffset := offset
	for _, upd := range envelope.Result {
		if upd.UpdateID+1 > maxOffset {
			maxOffset = upd.UpdateID + 1
		}
		if upd.CallbackQuery != nil {
			p.handleCallbackUpdate(ctx, upd)
		} else if upd.Message != nil && strings.TrimSpace(upd.Message.Text) != "" {
			p.handleMessageUpdate(ctx, upd)
		}
	}
	return maxOffset, nil
}

func (p *TelegramPoller) handleCallbackUpdate(ctx context.Context, upd telegramUpdate) {
	cq := upd.CallbackQuery
	ch := p.channel()
	if !p.isUserAllowed(cq.From.ID, cq.From.Username) {
		_ = ch.AnswerCallback(ctx, cq.ID, "Unauthorized Telegram user")
		return
	}
	act, target, rev, parseErr := ParseCompactCallback(cq.Data)
	if parseErr != nil {
		_ = ch.AnswerCallback(ctx, cq.ID, "Invalid action payload")
		return
	}
	actor := fmt.Sprintf("telegram:%d", cq.From.ID)
	chatID := ""
	msgID := int64(0)
	origText := ""
	if cq.Message != nil {
		chatID = fmt.Sprintf("%d", cq.Message.Chat.ID)
		msgID = cq.Message.MessageID
		origText = cq.Message.Text
	}

	// Phase 2A PR decision callbacks (pa/pw/pb/pm/pr/px/pk/pd).
	switch act {
	case "pa", "pw", "pb", "pm", "pr", "px", "pk", "pd":
		if prCB := p.prCallbacks(); prCB != nil {
			summary, prErr := prCB.PRDecisionFromTelegram(ctx, act, target, rev, actor)
			if prErr != nil {
				_ = ch.AnswerCallback(ctx, cq.ID, "PR action failed: "+prErr.Error())
				return
			}
			_ = ch.AnswerCallback(ctx, cq.ID, summary)
			return
		}
	}

	// Fallback path for lightweight unit tests using OnDecision
	if p.Callbacks == nil && p.OnDecision != nil {
		summary, decErr := p.OnDecision(ctx, act, target, rev, actor)
		if decErr != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Action failed: "+decErr.Error())
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, summary)
		if msgID > 0 {
			_ = ch.EditHTML(ctx, chatID, msgID, html.EscapeString(origText)+"\n\n<b>STATUS:</b> "+html.EscapeString(summary), nil)
		}
		return
	}

	cb := p.Callbacks
	switch act {
	case "a":
		card, detail, err := cb.ApproveFromTelegram(ctx, target, rev, actor)
		if err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Approve failed: "+err.Error())
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Applied: "+detail)
		kb := BuildTelegramCardKeyboard(card)
		_ = ch.EditHTML(ctx, chatID, msgID, RenderTelegramCardHTML(card, ""), map[string]any{"inline_keyboard": kb})

	case "u":
		card, detail, err := cb.UndoFromTelegram(ctx, target, actor)
		if err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Undo failed: "+err.Error())
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Undone: "+detail)
		_ = ch.EditHTML(ctx, chatID, msgID, RenderTelegramCardHTML(card, ""), nil)

	case "x":
		card, err := cb.RejectFromTelegram(ctx, target, rev, actor, 0, "rejected via telegram")
		if err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Reject failed: "+err.Error())
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Rejected & cleaned worktree")
		_ = ch.EditHTML(ctx, chatID, msgID, RenderTelegramCardHTML(card, ""), nil)

	case "m":
		card, err := cb.RejectFromTelegram(ctx, target, rev, actor, 24*time.Hour, "muted 24h via telegram")
		if err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Mute failed: "+err.Error())
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Rejected & muted fingerprint 24h")
		_ = ch.EditHTML(ctx, chatID, msgID, RenderTelegramCardHTML(card, ""), nil)

	case "r":
		_ = ch.AnswerCallback(ctx, cq.ID, "Reply with your refinement instruction")
		prompt := fmt.Sprintf(
			"💬 <b>Refine</b> <code>%s</code> (rev %d)\nReply to this message with your guidance (Nightwatch will resume in the warm worktree and re-verify <code>make check</code>):",
			html.EscapeString(target), rev,
		)
		promptMsgID, _ := ch.SendHTML(ctx, chatID, prompt, map[string]any{
			"force_reply":             true,
			"selective":               true,
			"input_field_placeholder": "e.g., Return ErrEmptyToken instead of nil...",
		}, false)
		p.setPendingRefine(chatID, cq.From.ID, promptMsgID, target, rev)

	case "d":
		card, err := cb.GetCardByIDOrSuffix(target)
		if err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Card not found")
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Sending full diff & gate log")
		var b strings.Builder
		fmt.Fprintf(&b, "🔍 <b>Full Diff &amp; Gate Log</b> · <code>%s</code>\n", html.EscapeString(card.CardID))
		if card.PatchDiff != "" {
			fmt.Fprintf(&b, "\n<b>Unified Diff</b>\n<pre>%s</pre>\n", html.EscapeString(truncateChars(card.PatchDiff, 2000)))
		}
		fmt.Fprintf(&b, "\n<b>Gate Output</b> (<code>%s</code>, exit=%d)\n<pre>%s</pre>",
			html.EscapeString(card.GateCommand), card.GateExitCode, html.EscapeString(truncateChars(card.GateOutputExcerpt, 1200)))
		_, _ = ch.SendHTML(ctx, chatID, b.String(), nil, true)

	case "t":
		wtPath, err := cb.TakeoverFromTelegram(ctx, target)
		if err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Takeover failed: "+err.Error())
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Worktree path sent")
		_, _ = ch.SendHTML(ctx, chatID, fmt.Sprintf("💻 <b>Terminal Takeover</b>\n<code>cd %s</code>", html.EscapeString(wtPath)), nil, true)

	case "k":
		if err := cb.CancelRunFromTelegram(ctx, target, actor); err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Stop failed: "+err.Error())
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Run stopped (-PGID)")
		if msgID > 0 {
			_ = ch.EditHTML(ctx, chatID, msgID, fmt.Sprintf("⛔ <b>Run Stopped</b> (<code>%s</code>) by <code>%s</code>", html.EscapeString(target), html.EscapeString(actor)), nil)
		}

	case "s":
		if err := cb.SetAutonomyMode(target); err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Mode error: "+err.Error())
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Autonomy mode -> "+target)
		if msgID > 0 {
			_ = ch.EditHTML(ctx, chatID, msgID,
				fmt.Sprintf("🎛 <b>Autonomy Mode:</b> <code>%s</code>\n\n• <code>autopilot</code>: zero-human closed loop (policy gate + Bors rebase + post-verify + auto-rollback)\n• <code>propose</code>: verified patches + 1-tap Approve\n• <code>diagnose</code>: read-only root cause (<code>agy --mode plan</code>)\n• <code>shadow</code>: silent dry-run scorecard", html.EscapeString(target)),
				map[string]any{"inline_keyboard": BuildModeKeyboard(target)},
			)
		}

	case "v":
		card, err := cb.GetCardByIDOrSuffix(target)
		if err != nil {
			_ = ch.AnswerCallback(ctx, cq.ID, "Card not found")
			return
		}
		_ = ch.AnswerCallback(ctx, cq.ID, "Loaded card")
		preview := cb.PreviewCardStrategy(ctx, card.CardID)
		kb := BuildTelegramCardKeyboard(card)
		var markup any
		if len(kb) > 0 {
			markup = map[string]any{"inline_keyboard": kb}
		}
		_, _ = ch.SendHTML(ctx, chatID, RenderTelegramCardHTML(card, preview), markup, false)
	}
}

func (p *TelegramPoller) handleMessageUpdate(ctx context.Context, upd telegramUpdate) {
	if p.Callbacks == nil && p.prCallbacks() == nil {
		return
	}
	msg := upd.Message
	ch := p.channel()
	chatID := fmt.Sprintf("%d", msg.Chat.ID)
	if !p.isUserAllowed(msg.From.ID, msg.From.Username) {
		_, _ = ch.SendHTML(ctx, chatID, "⛔ Unauthorized Telegram user.", nil, true)
		return
	}

	text := strings.TrimSpace(msg.Text)
	actor := fmt.Sprintf("telegram:%d", msg.From.ID)
	threadID := msg.MessageThreadID
	prCB := p.prCallbacks()

	// /prs is topic-agnostic: in both General (threadID == 0) and Forum topics
	// (threadID > 0, including General with no pr_workflows row), answer directly via
	// PRListFromTelegram in the current thread without requiring a thread->PR mapping.
	if prCB != nil && strings.HasPrefix(text, "/prs") {
		fields := strings.Fields(text)
		cmd := ""
		if len(fields) > 0 {
			cmd = strings.ToLower(fields[0])
			if at := strings.IndexByte(cmd, '@'); at > 0 {
				cmd = cmd[:at]
			}
		}
		if cmd == "/prs" {
			summary, err := prCB.PRListFromTelegram(ctx, chatID, threadID, actor)
			if err != nil {
				_, _ = ch.SendHTMLInThread(ctx, chatID, threadID, "❌ "+html.EscapeString(err.Error()), nil, true)
				return
			}
			_, _ = ch.SendHTMLInThread(ctx, chatID, threadID, summary, nil, true)
			return
		}
	}

	// Phase 2A PR Topic commands and free-text routing (isolated from v0.1 decision cards).
	// All PR-topic replies MUST stay in message_thread_id.
	if prCB != nil && threadID > 0 {
		fields := strings.Fields(text)
		cmd := ""
		if len(fields) > 0 {
			cmd = strings.ToLower(fields[0])
			if at := strings.IndexByte(cmd, '@'); at > 0 {
				cmd = cmd[:at]
			}
		}
		var replyToID int64
		if msg.ReplyToMessage != nil {
			replyToID = msg.ReplyToMessage.MessageID
		}
		// Only PR topics (existing pr_workflows row or active pending_prompts for this user)
		// consume /approve, /reject, /bump and free text. Other topics fall through to v0.1.
		if (cmd == "/approve" || cmd == "/reject" || cmd == "/bump" || !strings.HasPrefix(text, "/")) &&
			prCB.HasPRContextInThread(chatID, threadID, msg.From.ID, replyToID) {
			summary, err := prCB.PRTextFromTelegram(ctx, chatID, threadID, msg.From.ID, actor, text, replyToID)
			if err != nil {
				_, _ = ch.SendHTMLInThread(ctx, chatID, threadID, "❌ "+html.EscapeString(err.Error()), nil, true)
				return
			}
			if summary != "" {
				_, _ = ch.SendHTMLInThread(ctx, chatID, threadID, summary, nil, true)
			}
			return
		}
	}

	// 1. Check if this non-command message is a conversational ForceReply to a pending Refine prompt!
	if !strings.HasPrefix(text, "/") {
		var replyToID int64
		if msg.ReplyToMessage != nil {
			replyToID = msg.ReplyToMessage.MessageID
		}
		if pending, ok := p.popPendingRefine(chatID, msg.From.ID, replyToID); ok {
			runID, err := p.Callbacks.RefineFromTelegram(ctx, pending.CardSuffix, pending.Rev, actor, text)
			if err != nil {
				_, _ = ch.SendHTML(ctx, chatID, "❌ <b>Refine failed:</b> "+html.EscapeString(err.Error()), nil, false)
				return
			}
			_, _ = ch.SendHTML(ctx, chatID, fmt.Sprintf("⏳ <b>Refining</b> <code>%s</code> (run <code>%s</code>) in warm worktree and re-verifying gate...", html.EscapeString(pending.CardSuffix), html.EscapeString(runID)), nil, true)
			return
		}
		return
	}

	// 2. Parse slash command (`/cmd@botname args...`)
	fields := strings.Fields(text)
	cmd := strings.ToLower(fields[0])
	if at := strings.IndexByte(cmd, '@'); at > 0 {
		cmd = cmd[:at]
	}
	rest := strings.TrimSpace(strings.TrimPrefix(text, fields[0]))

	switch cmd {
	case "/start", "/help":
		help := `🦉 <b>Nightwatch Telegram Control Plane</b>

<b>Observe &amp; Inspect</b>
• /status — Health, mode, 24h budget &amp; autopilot metrics
• /digest — Zero-touch Autopilot rollup digest
• /memory — Verified episodic fix memory &amp; rollback warnings
• /cards — Pending Decision Cards (tap to open)
• /card &lt;id&gt; — Render full card with buttons
• /trace — Recent anti-loop L1–L5 &amp; flake-shield verdicts
• /doctor — Verify git, <code>agy</code>/<code>pig</code> engine &amp; gate

<b>Control &amp; Trigger</b>
• /mode [autopilot|propose|diagnose|shadow] — Switch autonomy level
• /pause · /resume — Global autonomy Kill-Switch
• /emit &lt;description&gt; — Dispatch a background investigation now
• /flush — Flush pending debounce buckets immediately
• /circuits · /reset — Inspect or reset fingerprint circuit breakers
• /cancel &lt;run_id&gt; — Hard-stop an active Run (-PGID)
• /refine &lt;card_id&gt; &lt;guidance&gt; — Steer a card directly`
		_, _ = ch.SendHTML(ctx, chatID, help, nil, true)

	case "/status":
		_, _ = ch.SendHTML(ctx, chatID, p.Callbacks.FormatStatusHTML(ctx), nil, true)

	case "/digest":
		_, _ = ch.SendHTML(ctx, chatID, p.Callbacks.FormatDigestHTML(ctx), nil, true)

	case "/memory":
		_, _ = ch.SendHTML(ctx, chatID, p.Callbacks.FormatFixMemoryHTML(8), nil, true)

	case "/cards":
		cards, err := p.Callbacks.ListPendingCards(8)
		if err != nil {
			_, _ = ch.SendHTML(ctx, chatID, "❌ "+html.EscapeString(err.Error()), nil, true)
			return
		}
		if len(cards) == 0 {
			_, _ = ch.SendHTML(ctx, chatID, "✨ <b>Inbox clean</b> — no pending Decision Cards.", nil, true)
			return
		}
		var b strings.Builder
		fmt.Fprintf(&b, "📬 <b>Pending Decision Cards (%d)</b>\n\n", len(cards))
		var rows [][]TelegramInlineButton
		for _, c := range cards {
			fmt.Fprintf(&b, "• <code>%s</code> [%s | %s] — %s\n",
				html.EscapeString(shortCardLabel(c.CardID)),
				html.EscapeString(string(c.CardKind)),
				html.EscapeString(c.RiskLevel),
				html.EscapeString(truncateChars(c.RootCause, 70)),
			)
			rows = append(rows, []TelegramInlineButton{
				{Text: "Open " + shortCardLabel(c.CardID), CallbackData: EncodeCompactCallback("v", c.CardID, 0)},
			})
		}
		_, _ = ch.SendHTML(ctx, chatID, b.String(), map[string]any{"inline_keyboard": rows}, true)

	case "/card":
		if rest == "" {
			_, _ = ch.SendHTML(ctx, chatID, "Usage: <code>/card &lt;card_id&gt;</code>", nil, true)
			return
		}
		card, err := p.Callbacks.GetCardByIDOrSuffix(rest)
		if err != nil {
			_, _ = ch.SendHTML(ctx, chatID, "❌ Card not found: "+html.EscapeString(err.Error()), nil, true)
			return
		}
		preview := p.Callbacks.PreviewCardStrategy(ctx, card.CardID)
		kb := BuildTelegramCardKeyboard(card)
		var markup any
		if len(kb) > 0 {
			markup = map[string]any{"inline_keyboard": kb}
		}
		_, _ = ch.SendHTML(ctx, chatID, RenderTelegramCardHTML(card, preview), markup, false)

	case "/trace":
		_, _ = ch.SendHTML(ctx, chatID, p.Callbacks.FormatTraceHTML(10), nil, true)

	case "/doctor":
		_, _ = ch.SendHTML(ctx, chatID, p.Callbacks.FormatDoctorHTML(ctx), nil, true)

	case "/mode":
		if rest != "" {
			if err := p.Callbacks.SetAutonomyMode(rest); err != nil {
				_, _ = ch.SendHTML(ctx, chatID, "❌ "+html.EscapeString(err.Error()), nil, true)
				return
			}
		}
		cur := p.Callbacks.EffectiveAutonomyMode()
		_, _ = ch.SendHTML(ctx, chatID,
			fmt.Sprintf("🎛 <b>Autonomy Mode:</b> <code>%s</code>\n\n• <code>autopilot</code>: zero-human closed loop (policy gate + Bors rebase + post-verify + auto-rollback)\n• <code>propose</code>: verified patches + 1-tap Approve\n• <code>diagnose</code>: read-only root cause (<code>agy --mode plan</code>)\n• <code>shadow</code>: silent dry-run scorecard", html.EscapeString(cur)),
			map[string]any{"inline_keyboard": BuildModeKeyboard(cur)}, true)

	case "/pause":
		_ = p.Callbacks.SetPaused(true)
		_, _ = ch.SendHTML(ctx, chatID, "⏸ <b>Autonomy PAUSED</b> (Global Kill-Switch active). Send /resume to re-enable.", nil, false)

	case "/resume":
		_ = p.Callbacks.SetPaused(false)
		_, _ = ch.SendHTML(ctx, chatID, "▶️ <b>Autonomy RESUMED</b>.", nil, false)

	case "/emit", "/run":
		if rest == "" {
			_, _ = ch.SendHTML(ctx, chatID, "Usage: <code>/emit Fix failing auth test in internal/auth/token.go</code>", nil, true)
			return
		}
		summary, err := p.Callbacks.TriggerFromTelegram(ctx, actor, rest)
		if err != nil {
			_, _ = ch.SendHTML(ctx, chatID, "❌ Trigger failed: "+html.EscapeString(err.Error()), nil, false)
			return
		}
		_, _ = ch.SendHTML(ctx, chatID, summary, nil, true)

	case "/flush":
		_, _ = ch.SendHTML(ctx, chatID, "⚡ Flushing pending debounce buckets in background...", nil, true)
		go func() {
			n, err := p.Callbacks.FlushNow(context.Background())
			if err != nil {
				_, _ = ch.SendHTML(context.Background(), chatID, "❌ Flush failed: "+html.EscapeString(err.Error()), nil, true)
				return
			}
			_, _ = ch.SendHTML(context.Background(), chatID, fmt.Sprintf("✅ Flushed debounce buckets — processed <b>%d</b> run(s).", n), nil, true)
		}()

	case "/circuits":
		_, _ = ch.SendHTML(ctx, chatID, p.Callbacks.FormatCircuitsHTML(), nil, true)

	case "/reset":
		if err := p.Callbacks.ResetAllCircuits(); err != nil {
			_, _ = ch.SendHTML(ctx, chatID, "❌ "+html.EscapeString(err.Error()), nil, true)
			return
		}
		_, _ = ch.SendHTML(ctx, chatID, "🔄 Reset all per-fingerprint circuit breakers.", nil, true)

	case "/cancel":
		if rest == "" {
			_, _ = ch.SendHTML(ctx, chatID, "Usage: <code>/cancel &lt;run_id&gt;</code>", nil, true)
			return
		}
		if err := p.Callbacks.CancelRunFromTelegram(ctx, rest, actor); err != nil {
			_, _ = ch.SendHTML(ctx, chatID, "❌ "+html.EscapeString(err.Error()), nil, true)
			return
		}
		_, _ = ch.SendHTML(ctx, chatID, fmt.Sprintf("⛔ Stopped run <code>%s</code> (-PGID).", html.EscapeString(rest)), nil, true)

	case "/refine":
		parts := strings.SplitN(rest, " ", 2)
		if len(parts) < 2 || strings.TrimSpace(parts[1]) == "" {
			_, _ = ch.SendHTML(ctx, chatID, "Usage: <code>/refine &lt;card_id&gt; &lt;guidance&gt;</code>", nil, true)
			return
		}
		runID, err := p.Callbacks.RefineFromTelegram(ctx, parts[0], 0, actor, strings.TrimSpace(parts[1]))
		if err != nil {
			_, _ = ch.SendHTML(ctx, chatID, "❌ Refine failed: "+html.EscapeString(err.Error()), nil, true)
			return
		}
		_, _ = ch.SendHTML(ctx, chatID, fmt.Sprintf("⏳ <b>Refining</b> <code>%s</code> (run <code>%s</code>)...", html.EscapeString(parts[0]), html.EscapeString(runID)), nil, true)

	case "/approve":
		if rest == "" {
			_, _ = ch.SendHTML(ctx, chatID, "Usage: <code>/approve &lt;card_id&gt;</code>", nil, true)
			return
		}
		card, detail, err := p.Callbacks.ApproveFromTelegram(ctx, rest, 0, actor)
		if err != nil {
			_, _ = ch.SendHTML(ctx, chatID, "❌ Approve failed: "+html.EscapeString(err.Error()), nil, false)
			return
		}
		kb := BuildTelegramCardKeyboard(card)
		_, _ = ch.SendHTML(ctx, chatID, fmt.Sprintf("✅ Approved <code>%s</code>: %s", html.EscapeString(card.CardID), html.EscapeString(detail)), map[string]any{"inline_keyboard": kb}, false)

	case "/undo":
		if rest == "" {
			_, _ = ch.SendHTML(ctx, chatID, "Usage: <code>/undo &lt;card_id&gt;</code>", nil, true)
			return
		}
		card, detail, err := p.Callbacks.UndoFromTelegram(ctx, rest, actor)
		if err != nil {
			_, _ = ch.SendHTML(ctx, chatID, "❌ Undo failed: "+html.EscapeString(err.Error()), nil, false)
			return
		}
		_, _ = ch.SendHTML(ctx, chatID, fmt.Sprintf("↩️ Undone <code>%s</code>: %s", html.EscapeString(card.CardID), html.EscapeString(detail)), nil, false)

	default:
		_, _ = ch.SendHTML(ctx, chatID, "Unknown command. Send /help to see all Nightwatch commands.", nil, true)
	}
}

func (p *TelegramPoller) setPendingRefine(chatID string, userID int64, promptMsgID int64, suffix string, rev int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pendingRefine == nil {
		p.pendingRefine = make(map[string]pendingRefineTarget)
	}
	target := pendingRefineTarget{
		CardSuffix: suffix,
		Rev:        rev,
		CreatedAt:  time.Now(),
	}
	if promptMsgID > 0 {
		p.pendingRefine[fmt.Sprintf("%s:%d:msg:%d", chatID, userID, promptMsgID)] = target
	} else {
		p.pendingRefine[fmt.Sprintf("%s:%d", chatID, userID)] = target
	}
}

func (p *TelegramPoller) popPendingRefine(chatID string, userID int64, replyToMsgID int64) (pendingRefineTarget, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if replyToMsgID > 0 {
		msgKey := fmt.Sprintf("%s:%d:msg:%d", chatID, userID, replyToMsgID)
		if t, ok := p.pendingRefine[msgKey]; ok {
			delete(p.pendingRefine, msgKey)
			if time.Since(t.CreatedAt) <= 30*time.Minute {
				return t, true
			}
			return pendingRefineTarget{}, false
		}
		return pendingRefineTarget{}, false
	}
	// Fallback only when the test/client did not supply a message_id for the ForceReply prompt
	key := fmt.Sprintf("%s:%d", chatID, userID)
	t, ok := p.pendingRefine[key]
	if !ok {
		return pendingRefineTarget{}, false
	}
	delete(p.pendingRefine, key)
	if time.Since(t.CreatedAt) > 30*time.Minute {
		return pendingRefineTarget{}, false
	}
	return t, true
}

// isUserAllowed enforces Fail-Closed numeric-ID-only authentication:
// empty AllowedUserIDs denies all requests, and mutable usernames are never trusted.
func (p *TelegramPoller) isUserAllowed(uid int64, _ string) bool {
	if len(p.AllowedUserIDs) == 0 || uid == 0 {
		return false
	}
	uidStr := fmt.Sprintf("%d", uid)
	for _, a := range p.AllowedUserIDs {
		if strings.TrimSpace(a) == uidStr {
			return true
		}
	}
	return false
}
