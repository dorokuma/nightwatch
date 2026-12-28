package daemon

import (
	"context"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/doctor"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/store"
)

func (s *Supervisor) telegramChannel() *delivery.TelegramChannel {
	for _, ch := range s.channels {
		if tc, ok := ch.(*delivery.TelegramChannel); ok {
			return tc
		}
	}
	if s.cfg.Delivery.Telegram.Enabled && strings.TrimSpace(s.cfg.Delivery.Telegram.BotToken) != "" {
		return &delivery.TelegramChannel{
			BotToken:   strings.TrimSpace(s.cfg.Delivery.Telegram.BotToken),
			ChatID:     s.cfg.Delivery.Telegram.ChatID,
			APIBaseURL: s.cfg.Delivery.Telegram.APIBaseURL,
		}
	}
	return nil
}

// --- delivery.TelegramBotCallbacks implementation on *Supervisor ---

func (s *Supervisor) FormatStatusHTML(_ context.Context) string {
	nowMs := time.Now().UnixMilli()
	stats, _ := s.store.Stats(nowMs)
	sc, _ := s.store.ShadowScorecard()
	ap, _ := s.store.AutopilotMetrics(s.cfg.RepoID(), nowMs)
	pausedBadge := "▶️ ACTIVE"
	if s.IsPaused() {
		pausedBadge = "⏸ PAUSED"
	}
	return fmt.Sprintf(
		"🦉 <b>Nightwatch Status</b> · %s\n\n"+
			"<b>Repo:</b> <code>%s</code> (<code>%s</code>)\n"+
			"<b>Engine:</b> <code>%s</code> · <b>Mode:</b> <code>%s</code>\n"+
			"<b>Queues:</b> %d debouncing · %d queued · %d running\n"+
			"<b>Autopilot:</b> <b>%d</b> landed (<b>%d</b> post-verified, <b>%d</b> rolled back) · <code>%d/%d</code> hr cap\n"+
			"<b>Inbox:</b> <b>%d</b> pending card(s) (%d ready, %d blocked)\n"+
			"<b>Trust:</b> %d anti-loop dropped · %d flaky CI saved ($0) · %d fix memories\n"+
			"<b>24h Budget:</b> <code>$%.4f / $%.2f</code> (%d open circuits)",
		pausedBadge,
		html.EscapeString(s.cfg.Repo.Name),
		html.EscapeString(s.cfg.Repo.DefaultBranch),
		html.EscapeString(s.engine.Name()),
		html.EscapeString(s.EffectiveAutonomyMode()),
		stats.ActiveBuckets, stats.QueuedRuns, stats.RunningRuns,
		ap.TotalAutoApplied, ap.TotalPostVerified, ap.TotalRolledBack, ap.HourlyAutoApplies, s.cfg.Autopilot.MaxHourlyAutoApplies,
		stats.PendingCards, stats.AwaitingApproval, stats.DiagnosedBlocked,
		stats.DroppedEventsTotal, sc.FlakySavedRuns, ap.PositiveMemories+ap.NegativeMemories,
		config.MicrosToUSD(stats.Rolling24hCostMicro), s.cfg.Budget.MaxDailyCostUSD, stats.OpenCircuits,
	)
}

func (s *Supervisor) ListPendingCards(limit int) ([]store.DecisionCard, error) {
	return s.store.ListCards("PENDING", limit)
}

func (s *Supervisor) GetCardByIDOrSuffix(id string) (store.DecisionCard, error) {
	return s.store.GetCard(id)
}

func (s *Supervisor) PreviewCardStrategy(ctx context.Context, cardID string) string {
	prev, err := s.PreviewCardApply(ctx, cardID)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s (%s)", prev.Strategy, prev.Detail)
}

func (s *Supervisor) FormatTraceHTML(limit int) string {
	entries, err := s.store.ListIngestAudit(limit)
	if err != nil || len(entries) == 0 {
		return "📋 <b>Event Trace</b>\nNo inbound trigger events recorded yet."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📋 <b>Recent Event Funnel Trace (%d)</b>\n\n", len(entries))
	for _, e := range entries {
		icon := "🟢"
		if e.Verdict == "DROPPED" {
			icon = "🛡"
		} else if e.Verdict != "ALLOWED" {
			icon = "🟡"
		}
		ts := time.UnixMilli(e.CreatedAtMs).Format("15:04:05")
		fmt.Fprintf(&b, "%s <code>%s</code> <b>%s</b> [%s/%s]\n   %s %s\n",
			icon, ts, html.EscapeString(e.Verdict),
			html.EscapeString(e.Provider), html.EscapeString(e.Branch),
			html.EscapeString(e.Reason), html.EscapeString(e.Detail),
		)
	}
	return b.String()
}

func (s *Supervisor) FormatDoctorHTML(ctx context.Context) string {
	rep := doctor.Run(ctx, s.cfg)
	var b strings.Builder
	b.WriteString("🩺 <b>Nightwatch Doctor</b>\n\n")
	for _, c := range rep.Checks {
		icon := "✅"
		if c.Status == doctor.StatusWarn {
			icon = "⚠️"
		} else if c.Status == doctor.StatusFail {
			icon = "❌"
		}
		fmt.Fprintf(&b, "%s <code>%s</code>: %s\n", icon, html.EscapeString(c.Name), html.EscapeString(c.Detail))
		if c.Remediation != "" {
			fmt.Fprintf(&b, "   ↳ <i>%s</i>\n", html.EscapeString(c.Remediation))
		}
	}
	return b.String()
}

func (s *Supervisor) FormatCircuitsHTML() string {
	circuits, err := s.store.ListCircuits()
	if err != nil || len(circuits) == 0 {
		return "🔌 <b>Circuits</b>\nAll per-fingerprint circuit breakers are <code>CLOSED</code>."
	}
	var b strings.Builder
	b.WriteString("🔌 <b>Per-Fingerprint Circuits</b>\n\n")
	for _, c := range circuits {
		icon := "🟢"
		if c.State == store.CircuitOpen {
			icon = "🔴"
		} else if c.State == store.CircuitHalfOpen {
			icon = "🟡"
		}
		fmt.Fprintf(&b, "%s <code>%s</code> — <b>%s</b> (fails=%d)\n",
			icon, html.EscapeString(c.FaultFingerprint[:minInt(12, len(c.FaultFingerprint))]),
			html.EscapeString(string(c.State)), c.ConsecutiveFailures)
	}
	b.WriteString("\nSend /reset to close all open circuits.")
	return b.String()
}

func (s *Supervisor) ResetAllCircuits() error {
	return s.store.ResetCircuit(s.cfg.RepoID(), "", time.Now().UnixMilli())
}

func (s *Supervisor) TriggerFromTelegram(ctx context.Context, actor, prompt string) (string, error) {
	out, err := s.SubmitEventWithProvider(ctx, "telegram_cmd", ingest.TriggerEvent{
		SourceKind: "manual_task",
		Branch:     s.cfg.Repo.DefaultBranch,
		Actor:      actor,
		Title:      prompt,
		RawLog:     prompt,
	})
	if err != nil {
		return "", err
	}
	if !out.Verdict.Allowed {
		return fmt.Sprintf("🛡 Dropped by anti-loop guard (<code>%s</code>): %s",
			html.EscapeString(string(out.Verdict.DropReason)), html.EscapeString(out.Verdict.DropDetail)), nil
	}
	go func() {
		_, _ = s.Tick(context.Background(), time.Now().UnixMilli(), true)
	}()
	return fmt.Sprintf("🚀 Dispatched background task (fp=<code>%s</code>). You'll receive a Decision Card once the Verification Gate finishes.",
		html.EscapeString(out.Verdict.FaultFingerprint[:minInt(12, len(out.Verdict.FaultFingerprint))])), nil
}

func (s *Supervisor) FlushNow(ctx context.Context) (int, error) {
	return s.Tick(ctx, time.Now().UnixMilli(), true)
}

func (s *Supervisor) ApproveFromTelegram(ctx context.Context, suffix string, rev int, actor string) (store.DecisionCard, string, error) {
	card, res, err := s.ApproveCard(ctx, suffix, rev, actor)
	if err != nil {
		return store.DecisionCard{}, "", err
	}
	return card, res.Detail, nil
}

func (s *Supervisor) RejectFromTelegram(ctx context.Context, suffix string, rev int, actor string, mute time.Duration, reason string) (store.DecisionCard, error) {
	return s.RejectCard(ctx, suffix, rev, actor, mute, reason)
}

func (s *Supervisor) RefineFromTelegram(ctx context.Context, suffix string, rev int, actor, feedback string) (string, error) {
	run, err := s.RefineCard(ctx, suffix, rev, actor, feedback)
	if err != nil {
		return "", err
	}
	go func() {
		_, _ = s.Tick(context.Background(), time.Now().UnixMilli(), false)
	}()
	return run.RunID, nil
}

func (s *Supervisor) UndoFromTelegram(ctx context.Context, suffix, actor string) (store.DecisionCard, string, error) {
	return s.UndoCardApply(ctx, suffix, actor)
}

func (s *Supervisor) TakeoverFromTelegram(ctx context.Context, suffix string) (string, error) {
	return s.TakeoverCard(ctx, suffix)
}

func (s *Supervisor) CancelRunFromTelegram(ctx context.Context, runSuffix, actor string) error {
	runs, err := s.store.ListRuns(30)
	if err == nil {
		for _, r := range runs {
			if r.RunID == runSuffix || strings.HasSuffix(r.RunID, runSuffix) || strings.Contains(r.RunID, runSuffix) {
				return s.CancelRun(ctx, r.RunID, "stopped via "+actor)
			}
		}
	}
	return s.CancelRun(ctx, runSuffix, "stopped via "+actor)
}

// --- Single-message calm live progress tracker for Telegram ---

type tgProgressTracker struct {
	ch        *delivery.TelegramChannel
	runID     string
	branch    string
	coalesced int
	msgID     int64
}

func (s *Supervisor) startTelegramProgress(ctx context.Context, run *store.Run, mode string) *tgProgressTracker {
	if mode == "shadow" || !s.cfg.Delivery.Telegram.LiveProgress {
		return nil
	}
	tc := s.telegramChannel()
	if tc == nil || strings.TrimSpace(tc.ChatID) == "" {
		return nil
	}
	tr := &tgProgressTracker{
		ch:        tc,
		runID:     run.RunID,
		branch:    run.Branch,
		coalesced: run.CoalescedCount,
	}
	text := tr.formatLine("Preparing isolated detached git worktree...")
	msgID, err := tc.SendHTML(ctx, tc.ChatID, text, map[string]any{
		"inline_keyboard": delivery.BuildProgressKeyboard(run.RunID),
	}, true)
	if err == nil {
		tr.msgID = msgID
	}
	return tr
}

func (tr *tgProgressTracker) Update(ctx context.Context, phaseLine string) {
	if tr == nil || tr.msgID <= 0 {
		return
	}
	_ = tr.ch.EditHTML(ctx, tr.ch.ChatID, tr.msgID, tr.formatLine(phaseLine), map[string]any{
		"inline_keyboard": delivery.BuildProgressKeyboard(tr.runID),
	})
}

func (tr *tgProgressTracker) FinishWithCard(ctx context.Context, card store.DecisionCard, preview string) bool {
	if tr == nil || tr.msgID <= 0 {
		return false
	}
	kb := delivery.BuildTelegramCardKeyboard(card)
	var markup any
	if len(kb) > 0 {
		markup = map[string]any{"inline_keyboard": kb}
	}
	return tr.ch.EditHTML(ctx, tr.ch.ChatID, tr.msgID, delivery.RenderTelegramCardHTML(card, preview), markup) == nil
}

func (tr *tgProgressTracker) FinishWithText(ctx context.Context, htmlText string) {
	if tr == nil || tr.msgID <= 0 {
		return
	}
	_ = tr.ch.EditHTML(ctx, tr.ch.ChatID, tr.msgID, htmlText, nil)
}

func (tr *tgProgressTracker) formatLine(status string) string {
	return fmt.Sprintf(
		"⏳ <b>Nightwatch Investigating</b> · <code>%s</code>\n🌿 <code>%s</code> · Storm: <code>%dx→1</code>\n▸ %s",
		html.EscapeString(tr.runID),
		html.EscapeString(tr.branch),
		tr.coalesced,
		html.EscapeString(status),
	)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
