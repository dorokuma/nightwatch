package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	RunCanceled     RunStatus = "CANCELED"
	RunFlakySkipped RunStatus = "FLAKY_SKIPPED"

	CardShadowVerified CardKind = "SHADOW_VERIFIED"
	CardDiagnosedOnly  CardKind = "DIAGNOSED_ONLY"

	CardUndone CardStatus = "UNDONE"
)

type PlanStep struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "pending" | "in_progress" | "completed" | "failed" | "canceled"
}

type RunActivity struct {
	Seq         int64      `json:"seq"`
	RunID       string     `json:"run_id"`
	Kind        string     `json:"kind"` // "plan" | "thought" | "action" | "elicitation" | "response" | "error"
	Title       string     `json:"title"`
	Detail      string     `json:"detail,omitempty"`
	Plan        []PlanStep `json:"plan,omitempty"`
	CreatedAtMs int64      `json:"created_at_ms"`
}

type IngestAuditEntry struct {
	Seq              int64  `json:"seq"`
	EventID          string `json:"event_id"`
	Provider         string `json:"provider"`
	SourceKind       string `json:"source_kind"`
	RepoID           string `json:"repo_id"`
	Branch           string `json:"branch"`
	FaultFingerprint string `json:"fault_fingerprint"`
	Verdict          string `json:"verdict"` // "ALLOWED" | "DROPPED" | "IGNORED" | "RESOLVED_STALE" | "FLAKY_SKIPPED" | "DUPLICATE_DELIVERY"
	Reason           string `json:"reason"`
	Detail           string `json:"detail"`
	CreatedAtMs      int64  `json:"created_at_ms"`
}

type DebounceBucketSummary struct {
	BucketKey      string `json:"bucket_key"`
	RepoID         string `json:"repo_id"`
	Branch         string `json:"branch"`
	SourceKind     string `json:"source_kind"`
	Fingerprint    string `json:"fault_fingerprint"`
	Title          string `json:"title"`
	CoalescedCount int    `json:"coalesced_count"`
	FirstSeenMs    int64  `json:"first_seen_ms"`
	FireAtMs       int64  `json:"fire_at_ms"`
}

type FingerprintCircuit struct {
	RepoID              string       `json:"repo_id"`
	FaultFingerprint    string       `json:"fault_fingerprint"`
	State               CircuitState `json:"state"`
	ConsecutiveFailures int          `json:"consecutive_failures"`
	OpenUntilMs         int64        `json:"open_until_ms"`
	LastFailedBaseSHA   string       `json:"last_failed_base_sha"`
	UpdatedAtMs         int64        `json:"updated_at_ms"`
}

type Suppression struct {
	RepoID           string `json:"repo_id"`
	Branch           string `json:"branch"`
	FaultFingerprint string `json:"fault_fingerprint"`
	Reason           string `json:"reason"`
	ExpiresAtMs      int64  `json:"expires_at_ms"`
}

type ApplyUndoRecord struct {
	CardID           string `json:"card_id"`
	RepoPath         string `json:"repo_path"`
	TargetBranch     string `json:"target_branch"`
	PreApplyRefSHA   string `json:"pre_apply_ref_sha"`
	AppliedCommitSHA string `json:"applied_commit_sha"`
	Strategy         string `json:"strategy"`
	FallbackBranch   string `json:"fallback_branch,omitempty"`
	AppliedAtMs      int64  `json:"applied_at_ms"`
}

type ShadowScorecard struct {
	ShadowVerified int `json:"shadow_verified"`
	ShadowBlocked  int `json:"shadow_blocked"`
	DiagnosedOnly  int `json:"diagnosed_only"`
	FlakySavedRuns int `json:"flaky_saved_runs"`
}

func migrateV2(db *sql.DB) error {
	ddl := `
CREATE TABLE IF NOT EXISTS run_activities (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	title TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	plan_json TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_activities_run_seq ON run_activities(run_id, seq);

CREATE TABLE IF NOT EXISTS ingest_audit_log (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	event_id TEXT NOT NULL,
	provider TEXT NOT NULL DEFAULT 'cli',
	source_kind TEXT NOT NULL,
	repo_id TEXT NOT NULL,
	branch TEXT NOT NULL,
	fault_fingerprint TEXT NOT NULL DEFAULT '',
	verdict TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_created ON ingest_audit_log(seq DESC);

CREATE TABLE IF NOT EXISTS webhook_deliveries (
	provider TEXT NOT NULL,
	delivery_id TEXT NOT NULL,
	received_at_ms INTEGER NOT NULL,
	PRIMARY KEY (provider, delivery_id)
);

CREATE TABLE IF NOT EXISTS daemon_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL,
	updated_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS apply_undo_log (
	card_id TEXT PRIMARY KEY,
	repo_path TEXT NOT NULL,
	target_branch TEXT NOT NULL,
	pre_apply_ref_sha TEXT NOT NULL,
	applied_commit_sha TEXT NOT NULL,
	strategy TEXT NOT NULL,
	fallback_branch TEXT NOT NULL DEFAULT '',
	applied_at_ms INTEGER NOT NULL
);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("migrate v2 schema: %w", err)
	}
	return nil
}

func (s *Store) AppendActivity(act RunActivity) (int64, error) {
	if act.CreatedAtMs <= 0 {
		act.CreatedAtMs = time.Now().UnixMilli()
	}
	planJSON := ""
	if len(act.Plan) > 0 {
		b, _ := json.Marshal(act.Plan)
		planJSON = string(b)
	}
	res, err := s.writer.Exec(
		`INSERT INTO run_activities(run_id, kind, title, detail, plan_json, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		act.RunID, act.Kind, act.Title, act.Detail, planJSON, act.CreatedAtMs,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) ListActivities(runID string, afterSeq int64, limit int) ([]RunActivity, error) {
	if limit <= 0 {
		limit = 100
	}
	var (
		rows *sql.Rows
		err  error
	)
	if strings.TrimSpace(runID) != "" {
		rows, err = s.reader.Query(
			`SELECT seq, run_id, kind, title, detail, plan_json, created_at_ms
			 FROM run_activities WHERE run_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`,
			runID, afterSeq, limit,
		)
	} else {
		rows, err = s.reader.Query(
			`SELECT seq, run_id, kind, title, detail, plan_json, created_at_ms
			 FROM run_activities WHERE seq > ? ORDER BY seq DESC LIMIT ?`,
			afterSeq, limit,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RunActivity
	for rows.Next() {
		var a RunActivity
		var planStr string
		if err := rows.Scan(&a.Seq, &a.RunID, &a.Kind, &a.Title, &a.Detail, &planStr, &a.CreatedAtMs); err != nil {
			return nil, err
		}
		if planStr != "" {
			_ = json.Unmarshal([]byte(planStr), &a.Plan)
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *Store) RecordIngestAudit(e IngestAuditEntry) error {
	if e.CreatedAtMs <= 0 {
		e.CreatedAtMs = time.Now().UnixMilli()
	}
	if e.Provider == "" {
		e.Provider = "cli"
	}
	_, err := s.writer.Exec(
		`INSERT INTO ingest_audit_log(event_id, provider, source_kind, repo_id, branch, fault_fingerprint, verdict, reason, detail, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		e.EventID, e.Provider, e.SourceKind, e.RepoID, e.Branch, e.FaultFingerprint, e.Verdict, e.Reason, e.Detail, e.CreatedAtMs,
	)
	return err
}

func (s *Store) ListIngestAudit(limit int) ([]IngestAuditEntry, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.reader.Query(
		`SELECT seq, event_id, provider, source_kind, repo_id, branch, fault_fingerprint, verdict, reason, detail, created_at_ms
		 FROM ingest_audit_log ORDER BY seq DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IngestAuditEntry
	for rows.Next() {
		var e IngestAuditEntry
		if err := rows.Scan(&e.Seq, &e.EventID, &e.Provider, &e.SourceKind, &e.RepoID, &e.Branch, &e.FaultFingerprint, &e.Verdict, &e.Reason, &e.Detail, &e.CreatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// RecordDeliveryOnce ensures idempotent deduplication of webhook delivery UUIDs (e.g. X-GitHub-Delivery).
func (s *Store) RecordDeliveryOnce(provider, deliveryID string, nowMs int64) (bool, error) {
	if strings.TrimSpace(deliveryID) == "" {
		return true, nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	res, err := s.writer.Exec(
		`INSERT OR IGNORE INTO webhook_deliveries(provider, delivery_id, received_at_ms) VALUES (?, ?, ?)`,
		provider, deliveryID, nowMs,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) ListRuns(limit int) ([]Run, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.reader.Query(runSelectCols+` ORDER BY updated_at_ms DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, nil
}

func (s *Store) ListDebounceBuckets() ([]DebounceBucketSummary, error) {
	rows, err := s.reader.Query(
		`SELECT bucket_key, repo_id, branch, source_kind, fault_fingerprint, title, coalesced_count, first_seen_ms, fire_at_ms
		 FROM debounce_buckets ORDER BY fire_at_ms ASC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DebounceBucketSummary
	for rows.Next() {
		var b DebounceBucketSummary
		if err := rows.Scan(&b.BucketKey, &b.RepoID, &b.Branch, &b.SourceKind, &b.Fingerprint, &b.Title, &b.CoalescedCount, &b.FirstSeenMs, &b.FireAtMs); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func (s *Store) ListCircuits() ([]FingerprintCircuit, error) {
	rows, err := s.reader.Query(
		`SELECT repo_id, fault_fingerprint, state, consecutive_failures, open_until_ms, last_failed_base_sha, updated_at_ms
		 FROM fingerprint_circuits ORDER BY updated_at_ms DESC LIMIT 50`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FingerprintCircuit
	for rows.Next() {
		var c FingerprintCircuit
		var st string
		if err := rows.Scan(&c.RepoID, &c.FaultFingerprint, &st, &c.ConsecutiveFailures, &c.OpenUntilMs, &c.LastFailedBaseSHA, &c.UpdatedAtMs); err != nil {
			return nil, err
		}
		c.State = CircuitState(st)
		out = append(out, c)
	}
	return out, nil
}

func (s *Store) ListSuppressions(nowMs int64) ([]Suppression, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	rows, err := s.reader.Query(
		`SELECT repo_id, branch, fault_fingerprint, reason, expires_at_ms
		 FROM suppressions WHERE expires_at_ms > ? ORDER BY expires_at_ms DESC`,
		nowMs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Suppression
	for rows.Next() {
		var sp Suppression
		if err := rows.Scan(&sp.RepoID, &sp.Branch, &sp.FaultFingerprint, &sp.Reason, &sp.ExpiresAtMs); err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, nil
}

func (s *Store) DeleteSuppression(repoID, branch, fp string) error {
	_, err := s.writer.Exec(
		`DELETE FROM suppressions WHERE repo_id = ? AND branch = ? AND fault_fingerprint = ?`,
		repoID, branch, fp,
	)
	return err
}

func (s *Store) ResolveStaleCardsForBranch(repoID, branch, reason string, nowMs int64) (int64, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var res sql.Result
	if strings.TrimSpace(branch) != "" {
		_, _ = tx.Exec(
			`UPDATE runs SET status = 'SUPERSEDED', failure_reason = ?, updated_at_ms = ?
			 WHERE run_id IN (SELECT run_id FROM decision_cards WHERE repo_id = ? AND branch = ? AND status = 'PENDING')
			   AND status = 'AWAITING_APPROVAL'`,
			reason, nowMs, repoID, branch,
		)
		res, err = tx.Exec(
			`UPDATE decision_cards
			 SET status = 'SUPERSEDED', apply_outcome = ?, decided_by = 'auto:resolved', decided_at_ms = ?, rev = rev + 1, updated_at_ms = ?
			 WHERE repo_id = ? AND branch = ? AND status = 'PENDING'`,
			reason, nowMs, nowMs, repoID, branch,
		)
	} else {
		_, _ = tx.Exec(
			`UPDATE runs SET status = 'SUPERSEDED', failure_reason = ?, updated_at_ms = ?
			 WHERE run_id IN (SELECT run_id FROM decision_cards WHERE repo_id = ? AND status = 'PENDING')
			   AND status = 'AWAITING_APPROVAL'`,
			reason, nowMs, repoID,
		)
		res, err = tx.Exec(
			`UPDATE decision_cards
			 SET status = 'SUPERSEDED', apply_outcome = ?, decided_by = 'auto:resolved', decided_at_ms = ?, rev = rev + 1, updated_at_ms = ?
			 WHERE repo_id = ? AND status = 'PENDING'`,
			reason, nowMs, nowMs, repoID,
		)
	}
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Store) CancelRun(runID, reason string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`UPDATE runs
		 SET status = ?, lease_owner = '', lease_expires_at_ms = 0, fencing_token = fencing_token + 1,
		     failure_reason = ?, updated_at_ms = ?
		 WHERE run_id = ? AND status IN ('QUEUED', 'LEASED_RUNNING', 'VERIFYING_GATE')`,
		string(RunCanceled), reason, nowMs, runID,
	)
	return err
}

func (s *Store) SetMeta(key, value string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`INSERT INTO daemon_meta(key, value, updated_at_ms) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at_ms = excluded.updated_at_ms`,
		key, value, nowMs,
	)
	return err
}

func (s *Store) GetMeta(key string) (string, bool) {
	var val string
	err := s.reader.QueryRow(`SELECT value FROM daemon_meta WHERE key = ?`, key).Scan(&val)
	if err != nil {
		return "", false
	}
	return val, true
}

func (s *Store) RecordApplyUndo(u ApplyUndoRecord) error {
	if u.AppliedAtMs <= 0 {
		u.AppliedAtMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`INSERT INTO apply_undo_log(card_id, repo_path, target_branch, pre_apply_ref_sha, applied_commit_sha, strategy, fallback_branch, applied_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(card_id) DO UPDATE SET
		   pre_apply_ref_sha = excluded.pre_apply_ref_sha,
		   applied_commit_sha = excluded.applied_commit_sha,
		   strategy = excluded.strategy,
		   fallback_branch = excluded.fallback_branch,
		   applied_at_ms = excluded.applied_at_ms`,
		u.CardID, u.RepoPath, u.TargetBranch, u.PreApplyRefSHA, u.AppliedCommitSHA, u.Strategy, u.FallbackBranch, u.AppliedAtMs,
	)
	return err
}

func (s *Store) GetApplyUndo(cardID string) (ApplyUndoRecord, error) {
	var u ApplyUndoRecord
	err := s.reader.QueryRow(
		`SELECT card_id, repo_path, target_branch, pre_apply_ref_sha, applied_commit_sha, strategy, fallback_branch, applied_at_ms
		 FROM apply_undo_log WHERE card_id = ?`,
		cardID,
	).Scan(&u.CardID, &u.RepoPath, &u.TargetBranch, &u.PreApplyRefSHA, &u.AppliedCommitSHA, &u.Strategy, &u.FallbackBranch, &u.AppliedAtMs)
	if errors.Is(err, sql.ErrNoRows) {
		return ApplyUndoRecord{}, ErrNotFound
	}
	return u, err
}

func (s *Store) MarkCardUndone(cardID, actor, detail string, nowMs int64) (DecisionCard, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return DecisionCard{}, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`UPDATE decision_cards SET status = ?, apply_outcome = ?, decided_by = ?, decided_at_ms = ?, rev = rev + 1, updated_at_ms = ?
		 WHERE card_id = ? AND status = 'APPLIED'`,
		string(CardUndone), detail, actor, nowMs, nowMs, cardID,
	)
	if err != nil {
		return DecisionCard{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return DecisionCard{}, ErrCardCASConflict
	}
	card, err := getCardTx(tx, cardID)
	if err != nil {
		return DecisionCard{}, err
	}
	_, _ = tx.Exec(`UPDATE runs SET status = ?, updated_at_ms = ? WHERE run_id = ?`, string(RunRejected), nowMs, card.RunID)
	if err = tx.Commit(); err != nil {
		return DecisionCard{}, err
	}
	return card, nil
}

func (s *Store) ShadowScorecard() (ShadowScorecard, error) {
	var sc ShadowScorecard
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM decision_cards WHERE card_kind = 'SHADOW_VERIFIED'`).Scan(&sc.ShadowVerified)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM decision_cards WHERE card_kind = 'DIAGNOSED_BLOCKED'`).Scan(&sc.ShadowBlocked)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM decision_cards WHERE card_kind = 'DIAGNOSED_ONLY'`).Scan(&sc.DiagnosedOnly)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM runs WHERE status = 'FLAKY_SKIPPED'`).Scan(&sc.FlakySavedRuns)
	return sc, nil
}
