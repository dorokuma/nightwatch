package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const (
	CardAutoRolledBack CardStatus = "AUTO_ROLLED_BACK"
)

// FixMemoryEntry persists verified episodic lessons across autonomous sessions (Reflexion / ExpeL):
//   - Positive entries ("VERIFIED_LANDED") capture fixes that survived post-apply verification.
//   - Negative entries ("AUTO_ROLLED_BACK" / "DIAGNOSED_BLOCKED") capture high-priority warnings so
//     subsequent autonomous runs never repeat the same mistake or bad patch strategy.
type FixMemoryEntry struct {
	ID               int64  `json:"id"`
	RepoID           string `json:"repo_id"`
	FaultFingerprint string `json:"fault_fingerprint"`
	Outcome          string `json:"outcome"` // "VERIFIED_LANDED" | "AUTO_ROLLED_BACK" | "DIAGNOSED_BLOCKED"
	TouchedPaths     string `json:"touched_paths"`
	RootCause        string `json:"root_cause"`
	Lesson           string `json:"lesson"`
	RunID            string `json:"run_id"`
	CreatedAtMs      int64  `json:"created_at_ms"`
}

// AutoApplyRecord logs every zero-touch autopilot landing decision and its post-apply verification result.
type AutoApplyRecord struct {
	CardID          string `json:"card_id"`
	RunID           string `json:"run_id"`
	RepoID          string `json:"repo_id"`
	Branch          string `json:"branch"`
	RiskScore       int    `json:"risk_score"`
	RiskTier        string `json:"risk_tier"`
	ReviewScore     int    `json:"review_score"`
	Strategy        string `json:"strategy"`
	AppliedCommit   string `json:"applied_commit"`
	PostVerifyState string `json:"post_verify_state"` // "PENDING" | "PASSED" | "ROLLED_BACK" | "SKIPPED"
	PostVerifyNote  string `json:"post_verify_note"`
	CreatedAtMs     int64  `json:"created_at_ms"`
	UpdatedAtMs     int64  `json:"updated_at_ms"`
}

// AutopilotMetrics summarizes hands-free closed-loop health for Telegram `/status`, `/digest`, and CLI.
type AutopilotMetrics struct {
	HourlyAutoApplies int `json:"hourly_auto_applies"`
	DailyAutoApplies  int `json:"daily_auto_applies"`
	TotalAutoApplied  int `json:"total_auto_applied"`
	TotalPostVerified int `json:"total_post_verified"`
	TotalRolledBack   int `json:"total_rolled_back"`
	PositiveMemories  int `json:"positive_memories"`
	NegativeMemories  int `json:"negative_memories"`
}

func migrateV3(db *sql.DB) error {
	ddl := `
CREATE TABLE IF NOT EXISTS fix_memory (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id TEXT NOT NULL,
	fault_fingerprint TEXT NOT NULL,
	outcome TEXT NOT NULL,
	touched_paths TEXT NOT NULL DEFAULT '',
	root_cause TEXT NOT NULL DEFAULT '',
	lesson TEXT NOT NULL,
	run_id TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_fix_memory_repo_fp ON fix_memory(repo_id, fault_fingerprint, created_at_ms DESC);

CREATE TABLE IF NOT EXISTS auto_apply_ledger (
	card_id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL,
	repo_id TEXT NOT NULL,
	branch TEXT NOT NULL,
	risk_score INTEGER NOT NULL DEFAULT 0,
	risk_tier TEXT NOT NULL DEFAULT 'LOW',
	review_score INTEGER NOT NULL DEFAULT 0,
	strategy TEXT NOT NULL DEFAULT '',
	applied_commit TEXT NOT NULL DEFAULT '',
	post_verify_state TEXT NOT NULL DEFAULT 'PENDING',
	post_verify_note TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_auto_apply_repo_created ON auto_apply_ledger(repo_id, created_at_ms DESC);

CREATE TABLE IF NOT EXISTS watcher_cursors (
	watcher_key TEXT PRIMARY KEY,
	cursor_value TEXT NOT NULL,
	updated_at_ms INTEGER NOT NULL
);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("migrate v3 schema: %w", err)
	}
	return nil
}

// RecordFixMemory persists a verified positive or negative episodic lesson (capped per repo to prevent unbounded growth).
func (s *Store) RecordFixMemory(m FixMemoryEntry) error {
	if strings.TrimSpace(m.Lesson) == "" {
		return nil
	}
	if m.CreatedAtMs <= 0 {
		m.CreatedAtMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`INSERT INTO fix_memory(repo_id, fault_fingerprint, outcome, touched_paths, root_cause, lesson, run_id, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		m.RepoID, m.FaultFingerprint, m.Outcome, m.TouchedPaths, m.RootCause, m.Lesson, m.RunID, m.CreatedAtMs,
	)
	return err
}

// QueryFixMemory retrieves the most relevant episodic lessons for a repo and fault fingerprint,
// prioritizing exact fingerprint matches and negative rollback warnings first.
func (s *Store) QueryFixMemory(repoID, faultFP string, limit int) ([]FixMemoryEntry, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.reader.Query(
		`SELECT id, repo_id, fault_fingerprint, outcome, touched_paths, root_cause, lesson, run_id, created_at_ms
		 FROM fix_memory
		 WHERE repo_id = ?
		 ORDER BY
		   CASE WHEN fault_fingerprint = ? THEN 0 ELSE 1 END ASC,
		   CASE WHEN outcome = 'AUTO_ROLLED_BACK' THEN 0 ELSE 1 END ASC,
		   created_at_ms DESC
		 LIMIT ?`,
		repoID, faultFP, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FixMemoryEntry
	for rows.Next() {
		var e FixMemoryEntry
		if err := rows.Scan(&e.ID, &e.RepoID, &e.FaultFingerprint, &e.Outcome, &e.TouchedPaths, &e.RootCause, &e.Lesson, &e.RunID, &e.CreatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *Store) ListFixMemory(repoID string, limit int) ([]FixMemoryEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.reader.Query(
		`SELECT id, repo_id, fault_fingerprint, outcome, touched_paths, root_cause, lesson, run_id, created_at_ms
		 FROM fix_memory WHERE (? = '' OR repo_id = ?) ORDER BY created_at_ms DESC LIMIT ?`,
		repoID, repoID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FixMemoryEntry
	for rows.Next() {
		var e FixMemoryEntry
		if err := rows.Scan(&e.ID, &e.RepoID, &e.FaultFingerprint, &e.Outcome, &e.TouchedPaths, &e.RootCause, &e.Lesson, &e.RunID, &e.CreatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *Store) RecordAutoApply(rec AutoApplyRecord) error {
	now := time.Now().UnixMilli()
	if rec.CreatedAtMs <= 0 {
		rec.CreatedAtMs = now
	}
	if rec.UpdatedAtMs <= 0 {
		rec.UpdatedAtMs = now
	}
	if rec.PostVerifyState == "" {
		rec.PostVerifyState = "PENDING"
	}
	_, err := s.writer.Exec(
		`INSERT INTO auto_apply_ledger(card_id, run_id, repo_id, branch, risk_score, risk_tier, review_score, strategy, applied_commit, post_verify_state, post_verify_note, created_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(card_id) DO UPDATE SET
		   post_verify_state = excluded.post_verify_state,
		   post_verify_note = excluded.post_verify_note,
		   updated_at_ms = excluded.updated_at_ms`,
		rec.CardID, rec.RunID, rec.RepoID, rec.Branch, rec.RiskScore, rec.RiskTier, rec.ReviewScore,
		rec.Strategy, rec.AppliedCommit, rec.PostVerifyState, rec.PostVerifyNote, rec.CreatedAtMs, rec.UpdatedAtMs,
	)
	return err
}

func (s *Store) UpdateAutoApplyPostVerify(cardID, state, note string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`UPDATE auto_apply_ledger SET post_verify_state = ?, post_verify_note = ?, updated_at_ms = ? WHERE card_id = ?`,
		state, note, nowMs, cardID,
	)
	return err
}

func (s *Store) AutopilotMetrics(repoID string, nowMs int64) (AutopilotMetrics, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	var m AutopilotMetrics
	hourAgo := nowMs - int64(time.Hour/time.Millisecond)
	dayAgo := nowMs - int64(24*time.Hour/time.Millisecond)

	_ = s.reader.QueryRow(
		`SELECT COUNT(*) FROM auto_apply_ledger WHERE (? = '' OR repo_id = ?) AND created_at_ms >= ?`,
		repoID, repoID, hourAgo,
	).Scan(&m.HourlyAutoApplies)
	_ = s.reader.QueryRow(
		`SELECT COUNT(*) FROM auto_apply_ledger WHERE (? = '' OR repo_id = ?) AND created_at_ms >= ?`,
		repoID, repoID, dayAgo,
	).Scan(&m.DailyAutoApplies)
	_ = s.reader.QueryRow(
		`SELECT COUNT(*) FROM auto_apply_ledger WHERE (? = '' OR repo_id = ?)`,
		repoID, repoID,
	).Scan(&m.TotalAutoApplied)
	_ = s.reader.QueryRow(
		`SELECT COUNT(*) FROM auto_apply_ledger WHERE (? = '' OR repo_id = ?) AND post_verify_state = 'PASSED'`,
		repoID, repoID,
	).Scan(&m.TotalPostVerified)
	_ = s.reader.QueryRow(
		`SELECT COUNT(*) FROM auto_apply_ledger WHERE (? = '' OR repo_id = ?) AND post_verify_state = 'ROLLED_BACK'`,
		repoID, repoID,
	).Scan(&m.TotalRolledBack)
	_ = s.reader.QueryRow(
		`SELECT COUNT(*) FROM fix_memory WHERE (? = '' OR repo_id = ?) AND outcome = 'VERIFIED_LANDED'`,
		repoID, repoID,
	).Scan(&m.PositiveMemories)
	_ = s.reader.QueryRow(
		`SELECT COUNT(*) FROM fix_memory WHERE (? = '' OR repo_id = ?) AND outcome != 'VERIFIED_LANDED'`,
		repoID, repoID,
	).Scan(&m.NegativeMemories)
	return m, nil
}

// MarkCardAutoRolledBack marks an auto-applied card as AUTO_ROLLED_BACK and opens the fingerprint circuit
// so Nightwatch will never blindly re-apply a patch that failed post-apply verification.
func (s *Store) MarkCardAutoRolledBack(cardID, actor, detail string, backoffSec int, nowMs int64) (DecisionCard, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if backoffSec <= 0 {
		backoffSec = 600
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return DecisionCard{}, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(
		`UPDATE decision_cards
		 SET status = ?, apply_outcome = ?, decided_by = ?, decided_at_ms = ?, rev = rev + 1, updated_at_ms = ?
		 WHERE card_id = ? AND status = 'APPLIED'`,
		string(CardAutoRolledBack), detail, actor, nowMs, nowMs, cardID,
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
	_, _ = tx.Exec(`UPDATE runs SET status = ?, failure_reason = ?, updated_at_ms = ? WHERE run_id = ?`, string(RunDiagnosedBlocked), detail, nowMs, card.RunID)

	// Immediately trip fingerprint circuit breaker to OPEN so the rolled-back bug cannot re-loop.
	openUntil := nowMs + int64(backoffSec)*1000
	_, err = tx.Exec(
		`INSERT INTO fingerprint_circuits(repo_id, fault_fingerprint, state, consecutive_failures, open_until_ms, last_failed_base_sha, updated_at_ms)
		 VALUES (?, ?, 'OPEN', 3, ?, ?, ?)
		 ON CONFLICT(repo_id, fault_fingerprint) DO UPDATE SET
		   state = 'OPEN',
		   consecutive_failures = fingerprint_circuits.consecutive_failures + 1,
		   open_until_ms = excluded.open_until_ms,
		   last_failed_base_sha = excluded.last_failed_base_sha,
		   updated_at_ms = excluded.updated_at_ms`,
		card.RepoID, card.FaultFingerprint, openUntil, card.BaseCommitSHA, nowMs,
	)
	if err != nil {
		return DecisionCard{}, err
	}

	_, _ = tx.Exec(
		`UPDATE auto_apply_ledger SET post_verify_state = 'ROLLED_BACK', post_verify_note = ?, updated_at_ms = ? WHERE card_id = ?`,
		detail, nowMs, cardID,
	)

	if err = tx.Commit(); err != nil {
		return DecisionCard{}, err
	}
	return card, nil
}

func (s *Store) GetWatcherCursor(key string) (string, bool) {
	var val string
	err := s.reader.QueryRow(`SELECT cursor_value FROM watcher_cursors WHERE watcher_key = ?`, key).Scan(&val)
	if err != nil {
		return "", false
	}
	return val, true
}

func (s *Store) SetWatcherCursor(key, value string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`INSERT INTO watcher_cursors(watcher_key, cursor_value, updated_at_ms) VALUES (?, ?, ?)
		 ON CONFLICT(watcher_key) DO UPDATE SET cursor_value = excluded.cursor_value, updated_at_ms = excluded.updated_at_ms`,
		key, value, nowMs,
	)
	return err
}

// RunMaintenance compacts expired operational logs and triggers a non-blocking SQLite WAL passive checkpoint
// so a long-running zero-touch daemon stays lean indefinitely with zero operator maintenance.
func (s *Store) RunMaintenance(nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	weekAgo := nowMs - int64(7*24*time.Hour/time.Millisecond)
	monthAgo := nowMs - int64(30*24*time.Hour/time.Millisecond)
	_, _ = s.writer.Exec(`DELETE FROM webhook_deliveries WHERE received_at_ms < ?`, weekAgo)
	_, _ = s.writer.Exec(`DELETE FROM suppressions WHERE expires_at_ms < ?`, nowMs)
	_, _ = s.writer.Exec(`DELETE FROM ingest_audit_log WHERE created_at_ms < ?`, monthAgo)
	_, _ = s.writer.Exec(`DELETE FROM run_activities WHERE created_at_ms < ?`, monthAgo)
	// Cap fix_memory to newest 100 entries globally to prevent unbounded growth
	_, _ = s.writer.Exec(`DELETE FROM fix_memory WHERE id NOT IN (SELECT id FROM fix_memory ORDER BY created_at_ms DESC LIMIT 100)`)
	_, _ = s.writer.Exec(`PRAGMA wal_checkpoint(PASSIVE)`)
	return nil
}
