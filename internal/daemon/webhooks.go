package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/store"
)

// Handler returns Nightwatch's pure headless HTTP router for:
// - Native signed webhooks (/webhooks/github, /webhooks/sentry, /webhooks/gitlab, /webhooks/standard, /v1/events)
// - Loopback-only read-only JSON health/status inspection (/v1/status, /v1/cards)
// Telegram interactions are served exclusively via Zero-NAT outbound `getUpdates` long polling (no HTTP callback endpoint).
func (s *Supervisor) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /webhooks/github", s.handleGitHubWebhook)
	mux.HandleFunc("POST /webhooks/sentry", s.handleSentryWebhook)
	mux.HandleFunc("POST /webhooks/gitlab", s.handleGitLabWebhook)
	mux.HandleFunc("POST /webhooks/standard", s.handleStandardEventWebhook)
	mux.HandleFunc("POST /v1/events", s.handleStandardEventWebhook)

	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRequest(r) {
			http.Error(w, "status endpoint is restricted to loopback", http.StatusForbidden)
			return
		}
		st, err := s.store.Stats(time.Now().UnixMilli())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sc, _ := s.store.ShadowScorecard()
		ap, _ := s.store.AutopilotMetrics(s.cfg.RepoID(), time.Now().UnixMilli())
		writeJSON(w, http.StatusOK, map[string]any{
			"repo":              s.cfg.Repo.Name,
			"engine":            s.engine.Name(),
			"autonomy_mode":     s.EffectiveAutonomyMode(),
			"paused":            s.IsPaused(),
			"stats":             st,
			"shadow_scorecard":  sc,
			"autopilot_metrics": ap,
		})
	})

	mux.HandleFunc("GET /v1/cards", func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackRequest(r) {
			http.Error(w, "cards endpoint is restricted to loopback", http.StatusForbidden)
			return
		}
		cards, err := s.store.ListCards(r.URL.Query().Get("status"), 50)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, cards)
	})

	return mux
}

func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Supervisor) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	if !s.cfg.Daemon.InsecureDevWebhooks || strings.TrimSpace(s.cfg.Daemon.GitHubWebhookSecret) != "" {
		if err := ingest.VerifyGitHubSignature(s.cfg.Daemon.GitHubWebhookSecret, r.Header, rawBody); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
	}
	parsed, err := ingest.ParseGitHubWebhook(r.Header, rawBody, s.cfg.RepoID(), s.cfg.Repo.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.finishParsedWebhook(w, r.Context(), parsed)
}

func (s *Supervisor) handleSentryWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	if !s.cfg.Daemon.InsecureDevWebhooks || strings.TrimSpace(s.cfg.Daemon.SentryClientSecret) != "" {
		if err := ingest.VerifySentrySignature(s.cfg.Daemon.SentryClientSecret, r.Header, rawBody, time.Now()); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
	}
	parsed, err := ingest.ParseSentryWebhook(r.Header, rawBody, s.cfg.RepoID(), s.cfg.Repo.Path, s.cfg.Repo.DefaultBranch)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.finishParsedWebhook(w, r.Context(), parsed)
}

func (s *Supervisor) handleGitLabWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	if !s.cfg.Daemon.InsecureDevWebhooks || strings.TrimSpace(s.cfg.Daemon.GitLabWebhookToken) != "" {
		if err := ingest.VerifyGitLabToken(s.cfg.Daemon.GitLabWebhookToken, r.Header); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
	}
	parsed, err := ingest.ParseGitLabWebhook(r.Header, rawBody, s.cfg.RepoID(), s.cfg.Repo.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.finishParsedWebhook(w, r.Context(), parsed)
}

func (s *Supervisor) finishParsedWebhook(w http.ResponseWriter, ctx context.Context, parsed ingest.WebhookParseResult) {
	nowMs := time.Now().UnixMilli()
	// Route by payload repository full name (repository.full_name / project.path_with_namespace).
	// Single-repo without remote_repo keeps legacy behavior; multi-repo or configured remote_repo
	// NEVER misattributes an unmonitored repo to the first repo.
	eff := s.cfg.EffectiveRepos()
	var target config.RepoTargetConfig
	routed := false
	slug := strings.TrimSpace(parsed.RepoFullName)
	if slug != "" {
		if r, ok := s.cfg.RepoBySlug(slug); ok {
			target = r
			routed = true
		}
	}
	if !routed {
		if !s.cfg.IsMultiRepo() && len(eff) == 1 && (slug == "" || strings.TrimSpace(eff[0].RemoteRepo) == "") {
			target = eff[0]
			routed = true
		}
	}
	if !routed {
		_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
			EventID:     parsed.DeliveryID,
			Provider:    parsed.Provider,
			SourceKind:  "webhook",
			RepoID:      slug,
			Branch:      parsed.Event.Branch,
			Verdict:     "IGNORED",
			Reason:      "unmonitored_repo",
			Detail:      parsed.Event.Title,
			CreatedAtMs: nowMs,
		})
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": "unmonitored_repo"})
		return
	}
	repoID := target.RepoID()

	if parsed.DeliveryID != "" {
		first, err := s.store.RecordDeliveryOnce(parsed.Provider, parsed.DeliveryID, nowMs)
		if err == nil && !first {
			_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
				EventID:     parsed.DeliveryID,
				Provider:    parsed.Provider,
				SourceKind:  "webhook",
				RepoID:      repoID,
				Branch:      parsed.Event.Branch,
				Verdict:     "DUPLICATE_DELIVERY",
				Reason:      "IDEMPOTENT_REPLAY_IGNORED",
				CreatedAtMs: nowMs,
			})
			writeJSON(w, http.StatusOK, map[string]any{"status": "duplicate_delivery", "delivery_id": parsed.DeliveryID})
			return
		}
	}

	switch parsed.Action {
	case ingest.WebhookActionIgnore:
		_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
			EventID:     parsed.DeliveryID,
			Provider:    parsed.Provider,
			SourceKind:  "webhook",
			RepoID:      repoID,
			Verdict:     "IGNORED",
			Reason:      parsed.IgnoreReason,
			CreatedAtMs: nowMs,
		})
		writeJSON(w, http.StatusOK, map[string]any{"status": "ignored", "reason": parsed.IgnoreReason})
		return

	case ingest.WebhookActionResolveStale:
		n, _ := s.store.ResolveStaleCardsForBranch(repoID, parsed.ResolveBranch, "auto-resolved by "+parsed.Provider+" green signal", nowMs)
		_ = s.store.RecordIngestAudit(store.IngestAuditEntry{
			EventID:     parsed.DeliveryID,
			Provider:    parsed.Provider,
			SourceKind:  "webhook",
			RepoID:      repoID,
			Branch:      parsed.ResolveBranch,
			Verdict:     "RESOLVED_STALE",
			Reason:      fmt.Sprintf("auto-archived %d stale pending card(s)", n),
			CreatedAtMs: nowMs,
		})
		writeJSON(w, http.StatusOK, map[string]any{"status": "resolved_stale", "archived_cards": n})
		return

	case ingest.WebhookActionTrigger:
		parsed.Event.RepoID = repoID
		parsed.Event.RepoRoot = target.Path
		if strings.TrimSpace(parsed.Event.Branch) == "" {
			parsed.Event.Branch = target.DefaultBranch
		}
		out, err := s.SubmitEventWithProvider(ctx, parsed.Provider, parsed.Event)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		code := http.StatusAccepted
		if !out.Verdict.Allowed {
			code = http.StatusOK
		}
		writeJSON(w, code, out)
	}
}

func (s *Supervisor) handleStandardEventWebhook(w http.ResponseWriter, r *http.Request) {
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}
	if !s.cfg.Daemon.InsecureDevWebhooks || strings.TrimSpace(s.cfg.Daemon.WebhookSecret) != "" {
		if err := delivery.VerifyStandardWebhook(s.cfg.Daemon.WebhookSecret, r.Header, rawBody, time.Now()); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
	}
	if msgID := strings.TrimSpace(r.Header.Get("webhook-id")); msgID != "" {
		if first, err := s.store.RecordDeliveryOnce("standard_webhook", msgID, time.Now().UnixMilli()); err == nil && !first {
			writeJSON(w, http.StatusOK, map[string]any{"status": "duplicate_delivery", "delivery_id": msgID})
			return
		}
	}
	var ev ingest.TriggerEvent
	if err := json.Unmarshal(rawBody, &ev); err != nil {
		http.Error(w, "invalid JSON payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	out, err := s.SubmitEventWithProvider(r.Context(), "standard_webhook", ev)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	code := http.StatusAccepted
	if !out.Verdict.Allowed {
		code = http.StatusOK
	}
	writeJSON(w, code, out)
}
