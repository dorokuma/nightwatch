package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/ingest"
	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
)

var (
	ErrFencingTokenMismatch = errors.New("fencing token mismatch: run lease lost or superseded")
	ErrCardCASConflict      = errors.New("decision card CAS conflict: card already decided or revision changed")
	ErrNotFound             = errors.New("record not found")
)

type RunStatus string

const (
	RunQueued           RunStatus = "QUEUED"
	RunLeasedRunning    RunStatus = "LEASED_RUNNING"
	RunVerifyingGate    RunStatus = "VERIFYING_GATE"
	RunAwaitingApproval RunStatus = "AWAITING_APPROVAL"
	RunDiagnosedBlocked RunStatus = "DIAGNOSED_BLOCKED"
	RunCircuitBroken    RunStatus = "CIRCUIT_BROKEN"
	RunSuperseded       RunStatus = "SUPERSEDED"
	RunApplying         RunStatus = "APPLYING"
	RunApplied          RunStatus = "APPLIED"
	RunRejected         RunStatus = "REJECTED"
	RunFailedRetryable  RunStatus = "FAILED_RETRYABLE"
	RunDeadLetter       RunStatus = "DEAD_LETTER"
)

type CardKind string

const (
	CardVerifiedReady    CardKind = "VERIFIED_READY"
	CardDiagnosedBlocked CardKind = "DIAGNOSED_BLOCKED"
)

type CardStatus string

const (
	CardPending    CardStatus = "PENDING"
	CardApplying   CardStatus = "APPLYING"
	CardApplied    CardStatus = "APPLIED"
	CardRejected   CardStatus = "REJECTED"
	CardSuperseded CardStatus = "SUPERSEDED"
)

type StepPhase string

const (
	StepIntentLogged StepPhase = "INTENT_LOGGED"
	StepCompleted    StepPhase = "COMPLETED"
	StepFailed       StepPhase = "FAILED"
)

type CircuitState string

const (
	CircuitClosed   CircuitState = "CLOSED"
	CircuitOpen     CircuitState = "OPEN"
	CircuitHalfOpen CircuitState = "HALF_OPEN"
)

type EventSample struct {
	EventID      string `json:"event_id"`
	ReceivedAtMs int64  `json:"received_at_ms"`
	CommitSHA    string `json:"commit_sha"`
	Title        string `json:"title"`
	Log          string `json:"log"`
}

type Run struct {
	RunID               string
	RepoID              string
	Branch              string
	SourceKind          string
	ConcurrencyKey      string
	FaultFingerprint    string
	CorrelationID       string
	CausationID         string
	HopCount            int
	Status              RunStatus
	BaseCommitSHA       string
	CandidateCommitSHA  string
	WorktreePath        string
	CoalescedCount      int
	Title               string
	ExceptionType       string
	Samples             []EventSample
	RefineFeedback      string
	LeaseOwner          string
	LeaseExpiresAtMs    int64
	LastHeartbeatAtMs   int64
	FencingToken        int64
	RecoveryAttempts    int
	MaxRecoveryAttempts int
	SelfHealAttempts    int
	TurnsUsed           int
	CostUSDMicros       int64
	SupersededByRunID   string
	FailureReason       string
	CreatedAtMs         int64
	UpdatedAtMs         int64
}

type StepRecord struct {
	RunID          string
	StepKey        string
	IdempotencyKey string
	Phase          StepPhase
	ExternalRef    string
	OutputJSON     string
	UpdatedAtMs    int64
}

type DecisionCard struct {
	CardID             string     `json:"card_id"`
	RunID              string     `json:"run_id"`
	RepoID             string     `json:"repo_id"`
	Branch             string     `json:"branch"`
	FaultFingerprint   string     `json:"fault_fingerprint"`
	Rev                int        `json:"rev"`
	CardKind           CardKind   `json:"card_kind"`
	Status             CardStatus `json:"status"`
	RiskLevel          string     `json:"risk_level"`
	BaseCommitSHA      string     `json:"base_commit_sha"`
	PatchCommitSHA     string     `json:"patch_commit_sha,omitempty"`
	PatchSHA256        string     `json:"patch_sha256,omitempty"`
	PatchDiff          string     `json:"patch_diff,omitempty"`
	ChangedFiles       int        `json:"changed_files"`
	AddedLines         int        `json:"added_lines"`
	DeletedLines       int        `json:"deleted_lines"`
	CoalescedCount     int        `json:"coalesced_count"`
	TriggerSummary     string     `json:"trigger_summary"`
	RootCause          string     `json:"root_cause"`
	GateIntegrityBadge string     `json:"gate_integrity_badge"`
	GateCommand        string     `json:"gate_command"`
	GateExitCode       int        `json:"gate_exit_code"`
	GateDurationMs     int64      `json:"gate_duration_ms"`
	GateOutputExcerpt  string     `json:"gate_output_excerpt"`
	WorktreePath       string     `json:"worktree_path,omitempty"`
	ApplyOutcome       string     `json:"apply_outcome,omitempty"`
	DecidedBy          string     `json:"decided_by,omitempty"`
	DecidedAtMs        int64      `json:"decided_at_ms,omitempty"`
	CreatedAtMs        int64      `json:"created_at_ms"`
	UpdatedAtMs        int64      `json:"updated_at_ms"`
}

type BudgetLimits struct {
	MaxTurnsPerRun       int
	MaxRunCostMicros     int64
	MaxHourlyRunsPerRepo int
	MaxHourlyCostMicros  int64
	MaxDailyCostMicros   int64
}

type DaemonStats struct {
	ActiveBuckets       int
	QueuedRuns          int
	RunningRuns         int
	AwaitingApproval    int
	DiagnosedBlocked    int
	PendingCards        int
	DroppedEventsTotal  int64
	DroppedByReason     map[string]int64
	Rolling24hCostMicro int64
	OpenCircuits        int
}

type FlushOutcome struct {
	CreatedRuns       []Run
	SupersededRunIDs  []string
	CircuitSkippedFPs []string
	CircuitSkipped    []CircuitSkip
}

// CircuitSkip attributes a fingerprint skipped by an OPEN circuit to its owning repo/branch.
type CircuitSkip struct {
	RepoID      string
	Branch      string
	Fingerprint string
}

type Store struct {
	dbPath string
	writer *sql.DB
	reader *sql.DB
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir state db dir: %w", err)
	}

	writerDSN := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=temp_store(MEMORY)&_pragma=wal_autocheckpoint(1000)&_txlock=immediate", dbPath)
	writer, err := sql.Open("sqlite3", writerDSN)
	if err != nil {
		return nil, fmt.Errorf("open sqlite writer: %w", err)
	}
	writer.SetMaxOpenConns(1)
	writer.SetMaxIdleConns(1)

	if err := migrate(writer); err != nil {
		_ = writer.Close()
		return nil, err
	}
	if err := migrateV2(writer); err != nil {
		_ = writer.Close()
		return nil, err
	}
	if err := migrateV3(writer); err != nil {
		_ = writer.Close()
		return nil, err
	}
	if err := migrateV4(writer); err != nil {
		_ = writer.Close()
		return nil, err
	}

	readerDSN := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=query_only(1)", dbPath)
	reader, err := sql.Open("sqlite3", readerDSN)
	if err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("open sqlite reader: %w", err)
	}
	reader.SetMaxOpenConns(4)

	return &Store{
		dbPath: dbPath,
		writer: writer,
		reader: reader,
	}, nil
}

func (s *Store) Close() error {
	var errs []error
	if s.reader != nil {
		if err := s.reader.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.writer != nil {
		if err := s.writer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func migrate(db *sql.DB) error {
	ddl := `
CREATE TABLE IF NOT EXISTS dropped_events_stat (
	drop_reason TEXT PRIMARY KEY,
	total_count INTEGER NOT NULL DEFAULT 0,
	updated_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS debounce_buckets (
	bucket_key TEXT PRIMARY KEY,
	repo_id TEXT NOT NULL,
	branch TEXT NOT NULL,
	source_kind TEXT NOT NULL,
	concurrency_key TEXT NOT NULL,
	fault_fingerprint TEXT NOT NULL,
	correlation_id TEXT NOT NULL,
	latest_causation_id TEXT NOT NULL,
	hop_count INTEGER NOT NULL,
	latest_commit_sha TEXT NOT NULL,
	title TEXT NOT NULL,
	exception_type TEXT NOT NULL,
	coalesced_count INTEGER NOT NULL DEFAULT 1,
	samples_json TEXT NOT NULL,
	first_seen_ms INTEGER NOT NULL,
	last_seen_ms INTEGER NOT NULL,
	fire_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_debounce_fire ON debounce_buckets(fire_at_ms);

CREATE TABLE IF NOT EXISTS runs (
	run_id TEXT PRIMARY KEY,
	repo_id TEXT NOT NULL,
	branch TEXT NOT NULL,
	source_kind TEXT NOT NULL,
	concurrency_key TEXT NOT NULL,
	fault_fingerprint TEXT NOT NULL,
	correlation_id TEXT NOT NULL,
	causation_id TEXT NOT NULL,
	hop_count INTEGER NOT NULL DEFAULT 1,
	status TEXT NOT NULL,
	base_commit_sha TEXT NOT NULL,
	candidate_commit_sha TEXT NOT NULL DEFAULT '',
	worktree_path TEXT NOT NULL DEFAULT '',
	coalesced_count INTEGER NOT NULL DEFAULT 1,
	title TEXT NOT NULL DEFAULT '',
	exception_type TEXT NOT NULL DEFAULT '',
	samples_json TEXT NOT NULL DEFAULT '[]',
	refine_feedback TEXT NOT NULL DEFAULT '',
	lease_owner TEXT NOT NULL DEFAULT '',
	lease_expires_at_ms INTEGER NOT NULL DEFAULT 0,
	last_heartbeat_at_ms INTEGER NOT NULL DEFAULT 0,
	fencing_token INTEGER NOT NULL DEFAULT 0,
	recovery_attempts INTEGER NOT NULL DEFAULT 0,
	max_recovery_attempts INTEGER NOT NULL DEFAULT 3,
	self_heal_attempts INTEGER NOT NULL DEFAULT 0,
	turns_used INTEGER NOT NULL DEFAULT 0,
	cost_usd_micros INTEGER NOT NULL DEFAULT 0,
	superseded_by_run_id TEXT NOT NULL DEFAULT '',
	failure_reason TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_runs_status_created ON runs(status, created_at_ms);
CREATE INDEX IF NOT EXISTS idx_runs_concurrency ON runs(concurrency_key, status);
CREATE INDEX IF NOT EXISTS idx_runs_repo_created ON runs(repo_id, created_at_ms);

CREATE TABLE IF NOT EXISTS run_steps (
	run_id TEXT NOT NULL REFERENCES runs(run_id) ON DELETE CASCADE,
	step_key TEXT NOT NULL,
	idempotency_key TEXT NOT NULL UNIQUE,
	phase TEXT NOT NULL,
	external_ref TEXT NOT NULL DEFAULT '',
	output_json TEXT NOT NULL DEFAULT '',
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (run_id, step_key)
);

CREATE TABLE IF NOT EXISTS decision_cards (
	card_id TEXT PRIMARY KEY,
	run_id TEXT NOT NULL UNIQUE REFERENCES runs(run_id) ON DELETE CASCADE,
	repo_id TEXT NOT NULL,
	branch TEXT NOT NULL,
	fault_fingerprint TEXT NOT NULL,
	rev INTEGER NOT NULL DEFAULT 1,
	card_kind TEXT NOT NULL,
	status TEXT NOT NULL,
	risk_level TEXT NOT NULL,
	base_commit_sha TEXT NOT NULL,
	patch_commit_sha TEXT NOT NULL DEFAULT '',
	patch_sha256 TEXT NOT NULL DEFAULT '',
	patch_diff TEXT NOT NULL DEFAULT '',
	changed_files INTEGER NOT NULL DEFAULT 0,
	added_lines INTEGER NOT NULL DEFAULT 0,
	deleted_lines INTEGER NOT NULL DEFAULT 0,
	coalesced_count INTEGER NOT NULL DEFAULT 1,
	trigger_summary TEXT NOT NULL,
	root_cause TEXT NOT NULL,
	gate_integrity_badge TEXT NOT NULL,
	gate_command TEXT NOT NULL,
	gate_exit_code INTEGER NOT NULL,
	gate_duration_ms INTEGER NOT NULL,
	gate_output_excerpt TEXT NOT NULL,
	worktree_path TEXT NOT NULL DEFAULT '',
	apply_outcome TEXT NOT NULL DEFAULT '',
	decided_by TEXT NOT NULL DEFAULT '',
	decided_at_ms INTEGER NOT NULL DEFAULT 0,
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cards_status_created ON decision_cards(status, created_at_ms DESC);

CREATE TABLE IF NOT EXISTS autonomous_artifacts (
	repo_id TEXT NOT NULL,
	artifact_key TEXT NOT NULL,
	run_id TEXT NOT NULL,
	correlation_id TEXT NOT NULL,
	hop_count INTEGER NOT NULL,
	created_at_ms INTEGER NOT NULL,
	PRIMARY KEY (repo_id, artifact_key)
);

CREATE TABLE IF NOT EXISTS fingerprint_circuits (
	repo_id TEXT NOT NULL,
	fault_fingerprint TEXT NOT NULL,
	state TEXT NOT NULL,
	consecutive_failures INTEGER NOT NULL DEFAULT 0,
	open_until_ms INTEGER NOT NULL DEFAULT 0,
	last_failed_base_sha TEXT NOT NULL DEFAULT '',
	updated_at_ms INTEGER NOT NULL,
	PRIMARY KEY (repo_id, fault_fingerprint)
);

CREATE TABLE IF NOT EXISTS suppressions (
	repo_id TEXT NOT NULL,
	branch TEXT NOT NULL,
	fault_fingerprint TEXT NOT NULL,
	reason TEXT NOT NULL,
	expires_at_ms INTEGER NOT NULL,
	PRIMARY KEY (repo_id, branch, fault_fingerprint)
);

CREATE TABLE IF NOT EXISTS usage_ledger (
	entry_id INTEGER PRIMARY KEY AUTOINCREMENT,
	repo_id TEXT NOT NULL,
	run_id TEXT NOT NULL,
	cost_usd_micros INTEGER NOT NULL,
	recorded_at_ms INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_usage_recorded ON usage_ledger(recorded_at_ms);
`
	_, err := db.Exec(ddl)
	if err != nil {
		return fmt.Errorf("migrate sqlite schema: %w", err)
	}
	return nil
}

// LookupAutonomousArtifact satisfies ingest.CausalityLookup.
func (s *Store) LookupAutonomousArtifact(repoID, artifactKey string) (bool, string, int) {
	var corr string
	var hop int
	err := s.reader.QueryRow(
		`SELECT correlation_id, hop_count FROM autonomous_artifacts WHERE repo_id = ? AND artifact_key = ?`,
		repoID, artifactKey,
	).Scan(&corr, &hop)
	if err != nil {
		return false, "", 0
	}
	return true, corr, hop
}

// IsSuppressedOrCoolingDown satisfies ingest.CausalityLookup.
func (s *Store) IsSuppressedOrCoolingDown(repoID, branch, fingerprint string, nowMs int64) (bool, string) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	var reason string
	var exp int64
	err := s.reader.QueryRow(
		`SELECT reason, expires_at_ms FROM suppressions
		 WHERE repo_id = ? AND (branch = ? OR branch = '*') AND fault_fingerprint = ? AND expires_at_ms > ?
		 ORDER BY expires_at_ms DESC LIMIT 1`,
		repoID, branch, fingerprint, nowMs,
	).Scan(&reason, &exp)
	if err == nil {
		return true, fmt.Sprintf("%s (until %s)", reason, time.UnixMilli(exp).UTC().Format(time.RFC3339))
	}
	return false, ""
}

func (s *Store) RecordDroppedEvent(reason ingest.DropReason, nowMs int64) error {
	if reason == ingest.DropNone {
		return nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`INSERT INTO dropped_events_stat(drop_reason, total_count, updated_at_ms)
		 VALUES (?, 1, ?)
		 ON CONFLICT(drop_reason) DO UPDATE SET
		   total_count = total_count + 1,
		   updated_at_ms = excluded.updated_at_ms`,
		string(reason), nowMs,
	)
	return err
}

func (s *Store) RecordAutonomousArtifact(repoID, artifactKey, runID, correlationID string, hopCount int, nowMs int64) error {
	if strings.TrimSpace(artifactKey) == "" {
		return nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`INSERT INTO autonomous_artifacts(repo_id, artifact_key, run_id, correlation_id, hop_count, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(repo_id, artifact_key) DO UPDATE SET
		   run_id = excluded.run_id,
		   correlation_id = excluded.correlation_id,
		   hop_count = excluded.hop_count,
		   created_at_ms = excluded.created_at_ms`,
		repoID, artifactKey, runID, correlationID, hopCount, nowMs,
	)
	return err
}

func (s *Store) SetSuppression(repoID, branch, fingerprint, reason string, expiresAtMs int64) error {
	if strings.TrimSpace(branch) == "" {
		branch = "*"
	}
	_, err := s.writer.Exec(
		`INSERT INTO suppressions(repo_id, branch, fault_fingerprint, reason, expires_at_ms)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(repo_id, branch, fault_fingerprint) DO UPDATE SET
		   reason = excluded.reason,
		   expires_at_ms = excluded.expires_at_ms`,
		repoID, branch, fingerprint, reason, expiresAtMs,
	)
	return err
}

// IngestToDebounce coalesces burst events using Inngest-style dual timers (quietPeriodMs + maxWaitMs)
// and head(1)+tail(2) reservoir sampling, while immediately superseding stale pre-apply runs if a newer commit arrives.
func (s *Store) IngestToDebounce(ev ingest.TriggerEvent, verdict ingest.Verdict, quietPeriodMs, maxWaitMs int64) (coalescedCount int, supersededIDs []string, err error) {
	nowMs := ev.ReceivedAtMs
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	branch := strings.TrimSpace(ev.Branch)
	if branch == "" {
		branch = "main"
	}
	sourceKind := strings.TrimSpace(ev.SourceKind)
	if sourceKind == "" {
		sourceKind = "generic"
	}
	bucketKey := fmt.Sprintf("%s|%s|%s", ev.RepoID, branch, verdict.FaultFingerprint)

	sample := EventSample{
		EventID:      ev.EventID,
		ReceivedAtMs: nowMs,
		CommitSHA:    strings.TrimSpace(ev.CommitSHA),
		Title:        verdict.SanitizedTitle,
		Log:          verdict.SanitizedLog,
	}

	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	// Phase-aware Supersede on arrival of a newer commit on the same concurrency key!
	if sample.CommitSHA != "" {
		supersededIDs, err = supersedeStaleRunsTx(tx, verdict.ConcurrencyKey, sample.CommitSHA, "", nowMs)
		if err != nil {
			return 0, nil, err
		}
	}

	var existingSamplesJSON string
	var firstSeenMs int64
	var currentCount int
	var existingCommit string
	qErr := tx.QueryRow(
		`SELECT coalesced_count, samples_json, first_seen_ms, latest_commit_sha
		 FROM debounce_buckets WHERE bucket_key = ?`,
		bucketKey,
	).Scan(&currentCount, &existingSamplesJSON, &firstSeenMs, &existingCommit)

	if errors.Is(qErr, sql.ErrNoRows) {
		fireAt := nowMs + quietPeriodMs
		maxDeadline := nowMs + maxWaitMs
		if fireAt > maxDeadline {
			fireAt = maxDeadline
		}
		rawSamples, _ := json.Marshal([]EventSample{sample})
		_, err = tx.Exec(
			`INSERT INTO debounce_buckets(
				bucket_key, repo_id, branch, source_kind, concurrency_key, fault_fingerprint,
				correlation_id, latest_causation_id, hop_count, latest_commit_sha, title, exception_type,
				coalesced_count, samples_json, first_seen_ms, last_seen_ms, fire_at_ms
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
			bucketKey, ev.RepoID, branch, sourceKind, verdict.ConcurrencyKey, verdict.FaultFingerprint,
			verdict.CorrelationID, verdict.CausationID, verdict.HopCount, sample.CommitSHA,
			verdict.SanitizedTitle, ev.ExceptionType, string(rawSamples), nowMs, nowMs, fireAt,
		)
		if err != nil {
			return 0, nil, err
		}
		if err = tx.Commit(); err != nil {
			return 0, nil, err
		}
		return 1, supersededIDs, nil
	}
	if qErr != nil {
		err = qErr
		return 0, nil, err
	}

	var samples []EventSample
	_ = json.Unmarshal([]byte(existingSamplesJSON), &samples)
	samples = appendReservoirHeadTail(samples, sample)
	rawSamples, _ := json.Marshal(samples)

	newCount := currentCount + 1
	fireAt := nowMs + quietPeriodMs
	maxDeadline := firstSeenMs + maxWaitMs
	if fireAt > maxDeadline {
		fireAt = maxDeadline
	}
	latestSHA := sample.CommitSHA
	if latestSHA == "" {
		latestSHA = existingCommit
	}
	title := verdict.SanitizedTitle
	_, err = tx.Exec(
		`UPDATE debounce_buckets
		 SET latest_causation_id = ?,
		     latest_commit_sha = ?,
		     title = CASE WHEN ? != '' THEN ? ELSE title END,
		     coalesced_count = ?,
		     samples_json = ?,
		     last_seen_ms = ?,
		     fire_at_ms = ?
		 WHERE bucket_key = ?`,
		verdict.CausationID, latestSHA, title, title, newCount, string(rawSamples), nowMs, fireAt, bucketKey,
	)
	if err != nil {
		return 0, nil, err
	}
	if err = tx.Commit(); err != nil {
		return 0, nil, err
	}
	return newCount, supersededIDs, nil
}

// FlushDueBuckets promotes mature debounce buckets into durable QUEUED runs while checking
// fingerprint circuit breakers and coalescing into existing in-flight runs on the same commit+fingerprint.
// This is the v0.1 single-repo compatibility wrapper around FlushDueBucketsForRepos.
func (s *Store) FlushDueBuckets(nowMs int64, defaultBaseSHA string, maxRecoveryAttempts int) (FlushOutcome, error) {
	return s.flushDueBuckets(nowMs, defaultBaseSHA, nil, maxRecoveryAttempts)
}

// FlushDueBucketsForRepos is the multi-repo flush entry point: each bucket resolves its default
// base HEAD SHA from its own repo_id via headSHAByRepo (never cross-wiring another repo's HEAD).
func (s *Store) FlushDueBucketsForRepos(nowMs int64, headSHAByRepo map[string]string, maxRecoveryAttempts int) (FlushOutcome, error) {
	return s.flushDueBuckets(nowMs, "", headSHAByRepo, maxRecoveryAttempts)
}

func (s *Store) flushDueBuckets(nowMs int64, defaultBaseSHA string, headSHAByRepo map[string]string, maxRecoveryAttempts int) (FlushOutcome, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if maxRecoveryAttempts <= 0 {
		maxRecoveryAttempts = 3
	}

	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return FlushOutcome{}, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT bucket_key, repo_id, branch, source_kind, concurrency_key, fault_fingerprint,
		        correlation_id, latest_causation_id, hop_count, latest_commit_sha, title, exception_type,
		        coalesced_count, samples_json
		 FROM debounce_buckets
		 WHERE fire_at_ms <= ?
		 ORDER BY fire_at_ms ASC`,
		nowMs,
	)
	if err != nil {
		return FlushOutcome{}, err
	}

	type bucketRow struct {
		bucketKey      string
		repoID         string
		branch         string
		sourceKind     string
		concurrencyKey string
		fingerprint    string
		correlationID  string
		causationID    string
		hopCount       int
		commitSHA      string
		title          string
		exceptionType  string
		coalescedCount int
		samplesJSON    string
	}
	var due []bucketRow
	for rows.Next() {
		var b bucketRow
		if scanErr := rows.Scan(
			&b.bucketKey, &b.repoID, &b.branch, &b.sourceKind, &b.concurrencyKey, &b.fingerprint,
			&b.correlationID, &b.causationID, &b.hopCount, &b.commitSHA, &b.title, &b.exceptionType,
			&b.coalescedCount, &b.samplesJSON,
		); scanErr != nil {
			_ = rows.Close()
			err = scanErr
			return FlushOutcome{}, err
		}
		due = append(due, b)
	}
	_ = rows.Close()

	var out FlushOutcome
	for _, b := range due {
		if _, err = tx.Exec(`DELETE FROM debounce_buckets WHERE bucket_key = ?`, b.bucketKey); err != nil {
			return FlushOutcome{}, err
		}

		baseSHA := b.commitSHA
		if baseSHA == "" {
			if headSHAByRepo != nil {
				baseSHA = strings.TrimSpace(headSHAByRepo[b.repoID])
			}
			if baseSHA == "" {
				baseSHA = defaultBaseSHA
			}
		}

		// Check per-fingerprint circuit breaker (CLOSED / OPEN / HALF_OPEN)
		allowedByCircuit, cErr := checkAndAdvanceFingerprintCircuitTx(tx, b.repoID, b.fingerprint, baseSHA, nowMs)
		if cErr != nil {
			return FlushOutcome{}, cErr
		}
		if !allowedByCircuit {
			out.CircuitSkippedFPs = append(out.CircuitSkippedFPs, b.fingerprint)
			out.CircuitSkipped = append(out.CircuitSkipped, CircuitSkip{RepoID: b.repoID, Branch: b.branch, Fingerprint: b.fingerprint})
			continue
		}

		// If an active run for the exact same concurrency_key + fingerprint + baseSHA is already running or awaiting approval, fold count into it!
		var existingRunID string
		qErr := tx.QueryRow(
			`SELECT run_id FROM runs
			 WHERE concurrency_key = ? AND fault_fingerprint = ? AND base_commit_sha = ?
			   AND status IN ('QUEUED', 'LEASED_RUNNING', 'VERIFYING_GATE', 'AWAITING_APPROVAL', 'APPLYING')
			 LIMIT 1`,
			b.concurrencyKey, b.fingerprint, baseSHA,
		).Scan(&existingRunID)
		if qErr == nil && existingRunID != "" {
			_, _ = tx.Exec(`UPDATE runs SET coalesced_count = coalesced_count + ?, updated_at_ms = ? WHERE run_id = ?`, b.coalescedCount, nowMs, existingRunID)
			_, _ = tx.Exec(`UPDATE decision_cards SET coalesced_count = coalesced_count + ?, updated_at_ms = ? WHERE run_id = ?`, b.coalescedCount, nowMs, existingRunID)
			continue
		}

		runID := NewID("nw")
		if baseSHA != "" {
			supIDs, supErr := supersedeStaleRunsTx(tx, b.concurrencyKey, baseSHA, runID, nowMs)
			if supErr != nil {
				err = supErr
				return FlushOutcome{}, err
			}
			out.SupersededRunIDs = append(out.SupersededRunIDs, supIDs...)
		}

		_, err = tx.Exec(
			`INSERT INTO runs(
				run_id, repo_id, branch, source_kind, concurrency_key, fault_fingerprint,
				correlation_id, causation_id, hop_count, status, base_commit_sha,
				coalesced_count, title, exception_type, samples_json, max_recovery_attempts,
				created_at_ms, updated_at_ms
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			runID, b.repoID, b.branch, b.sourceKind, b.concurrencyKey, b.fingerprint,
			b.correlationID, b.causationID, b.hopCount, string(RunQueued), baseSHA,
			b.coalescedCount, b.title, b.exceptionType, b.samplesJSON, maxRecoveryAttempts,
			nowMs, nowMs,
		)
		if err != nil {
			return FlushOutcome{}, err
		}

		var samples []EventSample
		_ = json.Unmarshal([]byte(b.samplesJSON), &samples)
		out.CreatedRuns = append(out.CreatedRuns, Run{
			RunID:               runID,
			RepoID:              b.repoID,
			Branch:              b.branch,
			SourceKind:          b.sourceKind,
			ConcurrencyKey:      b.concurrencyKey,
			FaultFingerprint:    b.fingerprint,
			CorrelationID:       b.correlationID,
			CausationID:         b.causationID,
			HopCount:            b.hopCount,
			Status:              RunQueued,
			BaseCommitSHA:       baseSHA,
			CoalescedCount:      b.coalescedCount,
			Title:               b.title,
			ExceptionType:       b.exceptionType,
			Samples:             samples,
			MaxRecoveryAttempts: maxRecoveryAttempts,
			CreatedAtMs:         nowMs,
			UpdatedAtMs:         nowMs,
		})
	}

	if err = tx.Commit(); err != nil {
		return FlushOutcome{}, err
	}
	return out, nil
}

func supersedeStaleRunsTx(tx *sql.Tx, concurrencyKey, newBaseSHA, supersededByRunID string, nowMs int64) ([]string, error) {
	// Never force-kill runs in APPLYING critical section!
	rows, err := tx.Query(
		`SELECT run_id FROM runs
		 WHERE concurrency_key = ?
		   AND base_commit_sha != '' AND base_commit_sha != ?
		   AND status IN ('QUEUED', 'LEASED_RUNNING', 'VERIFYING_GATE')`,
		concurrencyKey, newBaseSHA,
	)
	if err != nil {
		return nil, err
	}
	var staleIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		staleIDs = append(staleIDs, id)
	}
	_ = rows.Close()

	for _, id := range staleIDs {
		_, err := tx.Exec(
			`UPDATE runs
			 SET status = ?,
			     superseded_by_run_id = ?,
			     lease_owner = '',
			     fencing_token = fencing_token + 1,
			     failure_reason = 'superseded by newer commit ' || ?,
			     updated_at_ms = ?
			 WHERE run_id = ?`,
			string(RunSuperseded), supersededByRunID, newBaseSHA, nowMs, id,
		)
		if err != nil {
			return nil, err
		}
	}
	return staleIDs, nil
}

// RecoverOrphans sweeps any LEASED_RUNNING, VERIFYING_GATE, FAILED_RETRYABLE, or stuck APPLYING runs
// whose lease belongs to a previous daemon boot_uuid or whose lease has expired.
func (s *Store) RecoverOrphans(currentBootUUID string, nowMs int64) (recovered []string, deadLettered []string, err error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT run_id, repo_id, fault_fingerprint, base_commit_sha, lease_owner, lease_expires_at_ms, recovery_attempts, max_recovery_attempts
		 FROM runs
		 WHERE status IN ('LEASED_RUNNING', 'VERIFYING_GATE', 'FAILED_RETRYABLE')`,
	)
	if err != nil {
		return nil, nil, err
	}

	type orphan struct {
		runID       string
		repoID      string
		fp          string
		baseSHA     string
		attempts    int
		maxAttempts int
	}
	var targets []orphan
	bootMarker := ":" + currentBootUUID + ":"
	for rows.Next() {
		var id, repoID, fp, baseSHA, owner string
		var exp int64
		var att, maxAtt int
		if scanErr := rows.Scan(&id, &repoID, &fp, &baseSHA, &owner, &exp, &att, &maxAtt); scanErr != nil {
			_ = rows.Close()
			return nil, nil, scanErr
		}
		fromOldBoot := currentBootUUID != "" && owner != "" && !strings.Contains(owner, bootMarker)
		expired := exp <= nowMs
		if fromOldBoot || expired {
			targets = append(targets, orphan{runID: id, repoID: repoID, fp: fp, baseSHA: baseSHA, attempts: att + 1, maxAttempts: maxAtt})
		}
	}
	_ = rows.Close()

	for _, t := range targets {
		if t.attempts > t.maxAttempts {
			_, err = tx.Exec(
				`UPDATE runs
				 SET status = ?, recovery_attempts = ?, lease_owner = '', fencing_token = fencing_token + 1,
				     failure_reason = 'MAX_RECOVERY_ATTEMPTS_EXCEEDED', updated_at_ms = ?
				 WHERE run_id = ?`,
				string(RunDeadLetter), t.attempts, nowMs, t.runID,
			)
			if err != nil {
				return nil, nil, err
			}
			// Ensure any HALF_OPEN circuit probe that dead-letters returns cleanly to OPEN
			_, _ = tx.Exec(
				`UPDATE fingerprint_circuits
				 SET state = 'OPEN', open_until_ms = ?, updated_at_ms = ?
				 WHERE repo_id = ? AND fault_fingerprint = ? AND state = 'HALF_OPEN'`,
				nowMs+300_000, nowMs, t.repoID, t.fp,
			)
			deadLettered = append(deadLettered, t.runID)
		} else {
			_, err = tx.Exec(
				`UPDATE runs
				 SET status = ?, recovery_attempts = ?, lease_owner = '', lease_expires_at_ms = 0,
				     fencing_token = fencing_token + 1, updated_at_ms = ?
				 WHERE run_id = ?`,
				string(RunQueued), t.attempts, nowMs, t.runID,
			)
			if err != nil {
				return nil, nil, err
			}
			recovered = append(recovered, t.runID)
		}
	}

	// Recover stranded APPLYING cards/runs left behind by a crash ONLY on fresh daemon boot
	// (currentBootUUID != ""), NEVER during steady-state Tick where a slow ApplyZeroTouch may still be live!
	if currentBootUUID != "" {
		appRows, appErr := tx.Query(
			`SELECT c.card_id, c.run_id FROM decision_cards c WHERE c.status = 'APPLYING'`,
		)
		if appErr == nil {
			type stuckApply struct{ cardID, runID string }
			var stuck []stuckApply
			for appRows.Next() {
				var sa stuckApply
				if appRows.Scan(&sa.cardID, &sa.runID) == nil {
					stuck = append(stuck, sa)
				}
			}
			_ = appRows.Close()
			for _, sa := range stuck {
				var appliedCommit string
				uErr := tx.QueryRow(`SELECT applied_commit_sha FROM apply_undo_log WHERE card_id = ?`, sa.cardID).Scan(&appliedCommit)
				if uErr == nil && appliedCommit != "" {
					_, _ = tx.Exec(`UPDATE decision_cards SET status = 'APPLIED', apply_outcome = 'recovered applied state after crash', rev = rev + 1, updated_at_ms = ? WHERE card_id = ? AND status = 'APPLYING'`, nowMs, sa.cardID)
					_, _ = tx.Exec(`UPDATE runs SET status = ?, updated_at_ms = ? WHERE run_id = ? AND status = 'APPLYING'`, string(RunApplied), nowMs, sa.runID)
				} else {
					_, _ = tx.Exec(`UPDATE decision_cards SET status = 'PENDING', apply_outcome = 'recovered from crash during APPLYING', decided_by = '', decided_at_ms = 0, rev = rev + 1, updated_at_ms = ? WHERE card_id = ? AND status = 'APPLYING'`, nowMs, sa.cardID)
					_, _ = tx.Exec(`UPDATE runs SET status = ?, updated_at_ms = ? WHERE run_id = ? AND status = 'APPLYING'`, string(RunAwaitingApproval), nowMs, sa.runID)
				}
				recovered = append(recovered, sa.runID)
			}
		}
	}

	if err = tx.Commit(); err != nil {
		return nil, nil, err
	}
	return recovered, deadLettered, nil
}

// ClaimNextQueuedRun atomically claims the oldest QUEUED run whose concurrency_key does not currently
// have another active LEASED_RUNNING, VERIFYING_GATE, or APPLYING run (Keyed Single-Writer semantics).
func (s *Store) ClaimNextQueuedRun(leaseOwner string, leaseTTL time.Duration, nowMs int64) (*Run, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	expMs := nowMs + leaseTTL.Milliseconds()

	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var runID string
	qErr := tx.QueryRow(
		`SELECT q.run_id
		 FROM runs q
		 WHERE q.status = 'QUEUED'
		   AND NOT EXISTS (
		     SELECT 1 FROM runs active
		     WHERE active.concurrency_key = q.concurrency_key
		       AND active.run_id != q.run_id
		       AND active.status IN ('LEASED_RUNNING', 'VERIFYING_GATE', 'APPLYING')
		   )
		 ORDER BY q.created_at_ms ASC
		 LIMIT 1`,
	).Scan(&runID)
	if errors.Is(qErr, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, nil
	}
	if qErr != nil {
		err = qErr
		return nil, err
	}

	_, err = tx.Exec(
		`UPDATE runs
		 SET status = ?,
		     lease_owner = ?,
		     lease_expires_at_ms = ?,
		     last_heartbeat_at_ms = ?,
		     fencing_token = fencing_token + 1,
		     updated_at_ms = ?
		 WHERE run_id = ?`,
		string(RunLeasedRunning), leaseOwner, expMs, nowMs, nowMs, runID,
	)
	if err != nil {
		return nil, err
	}

	run, err := getRunTx(tx, runID)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return run, nil
}

func (s *Store) HeartbeatRun(runID string, fencingToken int64, leaseTTL time.Duration, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	res, err := s.writer.Exec(
		`UPDATE runs
		 SET lease_expires_at_ms = ?, last_heartbeat_at_ms = ?, updated_at_ms = ?
		 WHERE run_id = ? AND fencing_token = ? AND status IN ('LEASED_RUNNING', 'VERIFYING_GATE')`,
		nowMs+leaseTTL.Milliseconds(), nowMs, nowMs, runID, fencingToken,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrFencingTokenMismatch
	}
	return nil
}

func (s *Store) SetRunStatusFenced(runID string, fencingToken int64, status RunStatus, worktreePath, candidateSHA, failureReason string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	res, err := s.writer.Exec(
		`UPDATE runs
		 SET status = ?,
		     worktree_path = CASE WHEN ? != '' THEN ? ELSE worktree_path END,
		     candidate_commit_sha = CASE WHEN ? != '' THEN ? ELSE candidate_commit_sha END,
		     failure_reason = CASE WHEN ? != '' THEN ? ELSE failure_reason END,
		     updated_at_ms = ?
		 WHERE run_id = ? AND fencing_token = ?`,
		string(status), worktreePath, worktreePath, candidateSHA, candidateSHA, failureReason, failureReason, nowMs, runID, fencingToken,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrFencingTokenMismatch
	}
	return nil
}

// CheckAndChargeBudget enforces the 4-dimensional hard budget ceiling (Per-Run turns/cost, Hourly repo runs/cost, Daily global cost)
// atomically before an LLM / Agent Engine invocation is permitted to execute.
func (s *Store) CheckAndChargeBudget(runID string, fencingToken int64, turnsDelta, selfHealDelta int, costMicrosDelta int64, limits BudgetLimits, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var repoID string
	var curTurns int
	var curCost int64
	var curFencing int64
	err = tx.QueryRow(
		`SELECT repo_id, turns_used, cost_usd_micros, fencing_token FROM runs WHERE run_id = ?`,
		runID,
	).Scan(&repoID, &curTurns, &curCost, &curFencing)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if curFencing != fencingToken {
		err = ErrFencingTokenMismatch
		return err
	}

	// 1. Global 24h Daily Kill-Switch (Fail-Closed on any SQLite scan error)
	var dailyCost int64
	if err = tx.QueryRow(`SELECT COALESCE(SUM(cost_usd_micros), 0) FROM usage_ledger WHERE recorded_at_ms >= ?`, nowMs-24*3600*1000).Scan(&dailyCost); err != nil {
		return fmt.Errorf("budget check daily cost query: %w", err)
	}
	if limits.MaxDailyCostMicros > 0 && dailyCost+costMicrosDelta > limits.MaxDailyCostMicros {
		_ = tripRunCircuitTx(tx, runID, fencingToken, "global 24h daily cost ceiling exceeded", nowMs)
		_ = tx.Commit()
		return errors.New("budget circuit broken: global 24h daily cost ceiling exceeded")
	}

	// 2. Per-Repo Hourly Cost & Run Frequency Ceiling
	var hourlyCost int64
	if err = tx.QueryRow(`SELECT COALESCE(SUM(cost_usd_micros), 0) FROM usage_ledger WHERE repo_id = ? AND recorded_at_ms >= ?`, repoID, nowMs-3600*1000).Scan(&hourlyCost); err != nil {
		return fmt.Errorf("budget check hourly cost query: %w", err)
	}
	if limits.MaxHourlyCostMicros > 0 && hourlyCost+costMicrosDelta > limits.MaxHourlyCostMicros {
		_ = tripRunCircuitTx(tx, runID, fencingToken, "per-repo hourly cost ceiling exceeded", nowMs)
		_ = tx.Commit()
		return errors.New("budget circuit broken: per-repo hourly cost ceiling exceeded")
	}

	if curTurns == 0 && limits.MaxHourlyRunsPerRepo > 0 {
		var hourlyRuns int
		if err = tx.QueryRow(`SELECT COUNT(*) FROM runs WHERE repo_id = ? AND created_at_ms >= ? AND turns_used > 0`, repoID, nowMs-3600*1000).Scan(&hourlyRuns); err != nil {
			return fmt.Errorf("budget check hourly runs query: %w", err)
		}
		if hourlyRuns >= limits.MaxHourlyRunsPerRepo {
			_ = tripRunCircuitTx(tx, runID, fencingToken, "per-repo hourly run rate ceiling exceeded", nowMs)
			_ = tx.Commit()
			return errors.New("budget circuit broken: per-repo hourly run rate ceiling exceeded")
		}
	}

	// 3. Per-Run Turns & Cost Ceiling
	if limits.MaxTurnsPerRun > 0 && curTurns+turnsDelta > limits.MaxTurnsPerRun {
		_ = tripRunCircuitTx(tx, runID, fencingToken, "per-run max turns ceiling exceeded", nowMs)
		_ = tx.Commit()
		return errors.New("budget circuit broken: per-run max turns ceiling exceeded")
	}
	if limits.MaxRunCostMicros > 0 && curCost+costMicrosDelta > limits.MaxRunCostMicros {
		_ = tripRunCircuitTx(tx, runID, fencingToken, "per-run max cost ceiling exceeded", nowMs)
		_ = tx.Commit()
		return errors.New("budget circuit broken: per-run max cost ceiling exceeded")
	}

	_, err = tx.Exec(
		`UPDATE runs
		 SET turns_used = turns_used + ?,
		     self_heal_attempts = self_heal_attempts + ?,
		     cost_usd_micros = cost_usd_micros + ?,
		     updated_at_ms = ?
		 WHERE run_id = ? AND fencing_token = ?`,
		turnsDelta, selfHealDelta, costMicrosDelta, nowMs, runID, fencingToken,
	)
	if err != nil {
		return err
	}
	if costMicrosDelta > 0 {
		_, err = tx.Exec(
			`INSERT INTO usage_ledger(repo_id, run_id, cost_usd_micros, recorded_at_ms) VALUES (?, ?, ?, ?)`,
			repoID, runID, costMicrosDelta, nowMs,
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func tripRunCircuitTx(tx *sql.Tx, runID string, fencingToken int64, reason string, nowMs int64) error {
	_, err := tx.Exec(
		`UPDATE runs
		 SET status = ?, lease_owner = '', failure_reason = ?, updated_at_ms = ?
		 WHERE run_id = ? AND fencing_token = ?`,
		string(RunCircuitBroken), reason, nowMs, runID, fencingToken,
	)
	return err
}

// BeginOrGetStep implements DBOS-style two-phase step journaling:
// - If step already COMPLETED, returns existing StepRecord (skip re-executing side effects!).
// - If step was left at INTENT_LOGGED before a crash, returns existing record with Phase==StepIntentLogged so caller can verify external idempotency before re-sending.
// - Otherwise inserts INTENT_LOGGED with a deterministic idempotency_key.
func (s *Store) BeginOrGetStep(runID, stepKey string, nowMs int64) (StepRecord, bool, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return StepRecord{}, false, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	var rec StepRecord
	qErr := tx.QueryRow(
		`SELECT run_id, step_key, idempotency_key, phase, external_ref, output_json, updated_at_ms
		 FROM run_steps WHERE run_id = ? AND step_key = ?`,
		runID, stepKey,
	).Scan(&rec.RunID, &rec.StepKey, &rec.IdempotencyKey, (*string)(&rec.Phase), &rec.ExternalRef, &rec.OutputJSON, &rec.UpdatedAtMs)

	if qErr == nil {
		_ = tx.Commit()
		return rec, true, nil
	}
	if !errors.Is(qErr, sql.ErrNoRows) {
		err = qErr
		return StepRecord{}, false, err
	}

	sum := sha256.Sum256([]byte(runID + ":" + stepKey))
	idemKey := "nw_idem_" + hex.EncodeToString(sum[:])[:24]
	rec = StepRecord{
		RunID:          runID,
		StepKey:        stepKey,
		IdempotencyKey: idemKey,
		Phase:          StepIntentLogged,
		UpdatedAtMs:    nowMs,
	}
	_, err = tx.Exec(
		`INSERT INTO run_steps(run_id, step_key, idempotency_key, phase, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?)`,
		rec.RunID, rec.StepKey, rec.IdempotencyKey, string(rec.Phase), rec.UpdatedAtMs,
	)
	if err != nil {
		return StepRecord{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return StepRecord{}, false, err
	}
	return rec, false, nil
}

func (s *Store) CompleteStep(runID, stepKey, externalRef, outputJSON string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	_, err := s.writer.Exec(
		`UPDATE run_steps
		 SET phase = ?, external_ref = ?, output_json = ?, updated_at_ms = ?
		 WHERE run_id = ? AND step_key = ?`,
		string(StepCompleted), externalRef, outputJSON, nowMs, runID, stepKey,
	)
	return err
}

// ParkRunWithCard atomically transitions a Run to AWAITING_APPROVAL (or DIAGNOSED_BLOCKED), releases its
// worker lease (0% CPU suspension), updates the per-fingerprint circuit breaker, and upserts the DecisionCard (incrementing rev on Refine!).
func (s *Store) ParkRunWithCard(runID string, fencingToken int64, targetStatus RunStatus, card DecisionCard, circuitFailureThreshold int, baseBackoffSec int, cooldownSec int64, nowMs int64) (DecisionCard, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return DecisionCard{}, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	run, err := getRunTx(tx, runID)
	if err != nil {
		return DecisionCard{}, err
	}
	if run.FencingToken != fencingToken {
		err = ErrFencingTokenMismatch
		return DecisionCard{}, err
	}

	_, err = tx.Exec(
		`UPDATE runs
		 SET status = ?,
		     lease_owner = '',
		     lease_expires_at_ms = 0,
		     candidate_commit_sha = ?,
		     worktree_path = ?,
		     updated_at_ms = ?
		 WHERE run_id = ? AND fencing_token = ?`,
		string(targetStatus), card.PatchCommitSHA, card.WorktreePath, nowMs, runID, fencingToken,
	)
	if err != nil {
		return DecisionCard{}, err
	}

	// Update per-fingerprint circuit breaker & cooldown
	if targetStatus == RunAwaitingApproval {
		_, err = tx.Exec(
			`INSERT INTO fingerprint_circuits(repo_id, fault_fingerprint, state, consecutive_failures, open_until_ms, last_failed_base_sha, updated_at_ms)
			 VALUES (?, ?, 'CLOSED', 0, 0, '', ?)
			 ON CONFLICT(repo_id, fault_fingerprint) DO UPDATE SET
			   state = 'CLOSED', consecutive_failures = 0, open_until_ms = 0, last_failed_base_sha = '', updated_at_ms = excluded.updated_at_ms`,
			run.RepoID, run.FaultFingerprint, nowMs,
		)
		if err != nil {
			return DecisionCard{}, err
		}
		if card.PatchCommitSHA != "" {
			_, err = tx.Exec(
				`INSERT INTO autonomous_artifacts(repo_id, artifact_key, run_id, correlation_id, hop_count, created_at_ms)
				 VALUES (?, ?, ?, ?, ?, ?)
				 ON CONFLICT(repo_id, artifact_key) DO UPDATE SET run_id = excluded.run_id, hop_count = excluded.hop_count`,
				run.RepoID, "commit:"+card.PatchCommitSHA, run.RunID, run.CorrelationID, run.HopCount, nowMs,
			)
			if err != nil {
				return DecisionCard{}, err
			}
		}
		if cooldownSec > 0 {
			_, _ = tx.Exec(
				`INSERT INTO suppressions(repo_id, branch, fault_fingerprint, reason, expires_at_ms)
				 VALUES (?, ?, ?, 'post-verification cooldown', ?)
				 ON CONFLICT(repo_id, branch, fault_fingerprint) DO UPDATE SET
				   reason = CASE WHEN suppressions.expires_at_ms > excluded.expires_at_ms THEN suppressions.reason ELSE excluded.reason END,
				   expires_at_ms = MAX(suppressions.expires_at_ms, excluded.expires_at_ms)`,
				run.RepoID, run.Branch, run.FaultFingerprint, nowMs+cooldownSec*1000,
			)
		}
	} else {
		if err = recordFingerprintFailureTx(tx, run.RepoID, run.FaultFingerprint, run.BaseCommitSHA, circuitFailureThreshold, baseBackoffSec, nowMs); err != nil {
			return DecisionCard{}, err
		}
	}

	// Upsert DecisionCard (preserving CardID and incrementing Rev if this Run was refined!)
	var existingCardID string
	var existingRev int
	qErr := tx.QueryRow(`SELECT card_id, rev FROM decision_cards WHERE run_id = ?`, runID).Scan(&existingCardID, &existingRev)
	if qErr == nil {
		card.CardID = existingCardID
		card.Rev = existingRev + 1
	} else {
		if card.CardID == "" {
			card.CardID = "card_" + strings.TrimPrefix(runID, "nw_")
		}
		card.Rev = 1
	}
	card.RunID = runID
	card.RepoID = run.RepoID
	card.Branch = run.Branch
	card.FaultFingerprint = run.FaultFingerprint
	card.Status = CardPending
	card.CoalescedCount = run.CoalescedCount
	if card.CreatedAtMs == 0 {
		card.CreatedAtMs = nowMs
	}
	card.UpdatedAtMs = nowMs

	_, err = tx.Exec(
		`INSERT INTO decision_cards(
			card_id, run_id, repo_id, branch, fault_fingerprint, rev, card_kind, status, risk_level,
			base_commit_sha, patch_commit_sha, patch_sha256, patch_diff, changed_files, added_lines, deleted_lines,
			coalesced_count, trigger_summary, root_cause, gate_integrity_badge, gate_command, gate_exit_code,
			gate_duration_ms, gate_output_excerpt, worktree_path, apply_outcome, decided_by, decided_at_ms,
			created_at_ms, updated_at_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', 0, ?, ?)
		ON CONFLICT(card_id) DO UPDATE SET
			rev = excluded.rev,
			card_kind = excluded.card_kind,
			status = 'PENDING',
			risk_level = excluded.risk_level,
			base_commit_sha = excluded.base_commit_sha,
			patch_commit_sha = excluded.patch_commit_sha,
			patch_sha256 = excluded.patch_sha256,
			patch_diff = excluded.patch_diff,
			changed_files = excluded.changed_files,
			added_lines = excluded.added_lines,
			deleted_lines = excluded.deleted_lines,
			coalesced_count = excluded.coalesced_count,
			trigger_summary = excluded.trigger_summary,
			root_cause = excluded.root_cause,
			gate_integrity_badge = excluded.gate_integrity_badge,
			gate_command = excluded.gate_command,
			gate_exit_code = excluded.gate_exit_code,
			gate_duration_ms = excluded.gate_duration_ms,
			gate_output_excerpt = excluded.gate_output_excerpt,
			worktree_path = excluded.worktree_path,
			apply_outcome = '',
			decided_by = '',
			decided_at_ms = 0,
			updated_at_ms = excluded.updated_at_ms`,
		card.CardID, card.RunID, card.RepoID, card.Branch, card.FaultFingerprint, card.Rev, string(card.CardKind), string(card.Status), card.RiskLevel,
		card.BaseCommitSHA, card.PatchCommitSHA, card.PatchSHA256, card.PatchDiff, card.ChangedFiles, card.AddedLines, card.DeletedLines,
		card.CoalescedCount, card.TriggerSummary, card.RootCause, card.GateIntegrityBadge, card.GateCommand, card.GateExitCode,
		card.GateDurationMs, card.GateOutputExcerpt, card.WorktreePath, card.CreatedAtMs, card.UpdatedAtMs,
	)
	if err != nil {
		return DecisionCard{}, err
	}

	if err = tx.Commit(); err != nil {
		return DecisionCard{}, err
	}
	return card, nil
}

// RecordActualUsageDelta reconciles real reported LLM cost/turns after an engine or reviewer call completes.
func (s *Store) RecordActualUsageDelta(runID string, turnsDelta int, costMicrosDelta int64, nowMs int64) error {
	if turnsDelta <= 0 && costMicrosDelta <= 0 {
		return nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var repoID string
	if err := tx.QueryRow(`SELECT repo_id FROM runs WHERE run_id = ?`, runID).Scan(&repoID); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`UPDATE runs SET turns_used = turns_used + ?, cost_usd_micros = cost_usd_micros + ?, updated_at_ms = ? WHERE run_id = ?`,
		turnsDelta, costMicrosDelta, nowMs, runID,
	); err != nil {
		return err
	}
	if costMicrosDelta > 0 {
		if _, err := tx.Exec(
			`INSERT INTO usage_ledger(repo_id, run_id, cost_usd_micros, recorded_at_ms) VALUES (?, ?, ?, ?)`,
			repoID, runID, costMicrosDelta, nowMs,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BeginCardApplyCAS atomically transitions a VERIFIED_READY card from PENDING -> APPLYING and its Run to APPLYING
// using optimistic concurrency (expectedRev). DIAGNOSED_BLOCKED cards are physically rejected from applying!
func (s *Store) BeginCardApplyCAS(cardID string, expectedRev int, actor string, nowMs int64) (DecisionCard, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return DecisionCard{}, err
	}
	defer func() { _ = tx.Rollback() }()

	card, err := getCardTx(tx, cardID)
	if err != nil {
		return DecisionCard{}, err
	}
	if card.CardKind != CardVerifiedReady {
		err = errors.New("cannot approve and apply a DIAGNOSED_BLOCKED card without a verified patch")
		return DecisionCard{}, err
	}
	if card.Status != CardPending || (expectedRev > 0 && card.Rev != expectedRev) {
		err = ErrCardCASConflict
		return DecisionCard{}, err
	}

	res, err := tx.Exec(
		`UPDATE decision_cards
		 SET status = 'APPLYING', decided_by = ?, decided_at_ms = ?, rev = rev + 1, updated_at_ms = ?
		 WHERE card_id = ? AND rev = ? AND status = 'PENDING'`,
		actor, nowMs, nowMs, cardID, card.Rev,
	)
	if err != nil {
		return DecisionCard{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		err = ErrCardCASConflict
		return DecisionCard{}, err
	}

	_, err = tx.Exec(
		`UPDATE runs SET status = ?, fencing_token = fencing_token + 1, updated_at_ms = ? WHERE run_id = ?`,
		string(RunApplying), nowMs, card.RunID,
	)
	if err != nil {
		return DecisionCard{}, err
	}

	updated, err := getCardTx(tx, cardID)
	if err != nil {
		return DecisionCard{}, err
	}
	if err = tx.Commit(); err != nil {
		return DecisionCard{}, err
	}
	return updated, nil
}

// RevertCardApplyOnError restores a card and run back to PENDING/AWAITING_APPROVAL if ApplyZeroTouch
// fails before mutating git state, preventing a card from being stranded in APPLYING.
func (s *Store) RevertCardApplyOnError(cardID, errMsg string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	card, err := getCardTx(tx, cardID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		`UPDATE decision_cards
		 SET status = 'PENDING', apply_outcome = ?, decided_by = '', decided_at_ms = 0, updated_at_ms = ?
		 WHERE card_id = ? AND status = 'APPLYING'`,
		"apply failed: "+errMsg, nowMs, cardID,
	)
	if err != nil {
		return err
	}
	_, err = tx.Exec(
		`UPDATE runs SET status = ?, updated_at_ms = ? WHERE run_id = ? AND status = 'APPLYING'`,
		string(RunAwaitingApproval), nowMs, card.RunID,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) CompleteCardApply(cardID, outcome, appliedCommitOrBranch string, nowMs int64) (DecisionCard, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return DecisionCard{}, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	card, err := getCardTx(tx, cardID)
	if err != nil {
		return DecisionCard{}, err
	}
	run, err := getRunTx(tx, card.RunID)
	if err != nil {
		return DecisionCard{}, err
	}

	res, err := tx.Exec(
		`UPDATE decision_cards SET status = 'APPLIED', apply_outcome = ?, updated_at_ms = ? WHERE card_id = ? AND status = 'APPLYING'`,
		outcome, nowMs, cardID,
	)
	if err != nil {
		return DecisionCard{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return DecisionCard{}, ErrCardCASConflict
	}
	_, err = tx.Exec(
		`UPDATE runs SET status = ?, updated_at_ms = ? WHERE run_id = ?`,
		string(RunApplied), nowMs, card.RunID,
	)
	if err != nil {
		return DecisionCard{}, err
	}
	if appliedCommitOrBranch != "" {
		_, _ = tx.Exec(
			`INSERT INTO autonomous_artifacts(repo_id, artifact_key, run_id, correlation_id, hop_count, created_at_ms)
			 VALUES (?, ?, ?, ?, ?, ?)
			 ON CONFLICT(repo_id, artifact_key) DO UPDATE SET run_id = excluded.run_id`,
			run.RepoID, appliedCommitOrBranch, run.RunID, run.CorrelationID, run.HopCount, nowMs,
		)
	}
	updated, err := getCardTx(tx, cardID)
	if err != nil {
		return DecisionCard{}, err
	}
	if err = tx.Commit(); err != nil {
		return DecisionCard{}, err
	}
	return updated, nil
}

func (s *Store) RejectCardCAS(cardID string, expectedRev int, actor string, muteDuration time.Duration, reason string, nowMs int64) (DecisionCard, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return DecisionCard{}, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	card, err := getCardTx(tx, cardID)
	if err != nil {
		return DecisionCard{}, err
	}
	if card.Status != CardPending || (expectedRev > 0 && card.Rev != expectedRev) {
		err = ErrCardCASConflict
		return DecisionCard{}, err
	}

	res, err := tx.Exec(
		`UPDATE decision_cards
		 SET status = 'REJECTED', decided_by = ?, decided_at_ms = ?, apply_outcome = ?, rev = rev + 1, updated_at_ms = ?
		 WHERE card_id = ? AND rev = ? AND status = 'PENDING'`,
		actor, nowMs, reason, nowMs, cardID, card.Rev,
	)
	if err != nil {
		return DecisionCard{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		err = ErrCardCASConflict
		return DecisionCard{}, err
	}
	_, err = tx.Exec(`UPDATE runs SET status = ?, updated_at_ms = ? WHERE run_id = ?`, string(RunRejected), nowMs, card.RunID)
	if err != nil {
		return DecisionCard{}, err
	}
	if muteDuration > 0 {
		muteReason := "muted by user on reject"
		if reason != "" {
			muteReason = reason
		}
		_, err = tx.Exec(
			`INSERT INTO suppressions(repo_id, branch, fault_fingerprint, reason, expires_at_ms)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(repo_id, branch, fault_fingerprint) DO UPDATE SET reason = excluded.reason, expires_at_ms = excluded.expires_at_ms`,
			card.RepoID, card.Branch, card.FaultFingerprint, muteReason, nowMs+muteDuration.Milliseconds(),
		)
		if err != nil {
			return DecisionCard{}, err
		}
	}
	updated, err := getCardTx(tx, cardID)
	if err != nil {
		return DecisionCard{}, err
	}
	if err = tx.Commit(); err != nil {
		return DecisionCard{}, err
	}
	return updated, nil
}

// RefineCardCAS transitions a PENDING card to SUPERSEDED and re-queues its Run with human feedback
// so the daemon resumes inside the warm Isolated Worktree and re-runs the full Verification Gate!
func (s *Store) RefineCardCAS(cardID string, expectedRev int, actor, feedback string, nowMs int64) (Run, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if strings.TrimSpace(feedback) == "" {
		return Run{}, errors.New("refine feedback must not be empty")
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return Run{}, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	card, err := getCardTx(tx, cardID)
	if err != nil {
		return Run{}, err
	}
	if card.Status != CardPending || (expectedRev > 0 && card.Rev != expectedRev) {
		err = ErrCardCASConflict
		return Run{}, err
	}

	res, err := tx.Exec(
		`UPDATE decision_cards
		 SET status = 'SUPERSEDED', decided_by = ?, decided_at_ms = ?, apply_outcome = 'refined by user', updated_at_ms = ?
		 WHERE card_id = ? AND rev = ? AND status = 'PENDING'`,
		actor, nowMs, nowMs, cardID, card.Rev,
	)
	if err != nil {
		return Run{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		err = ErrCardCASConflict
		return Run{}, err
	}

	_, err = tx.Exec(
		`UPDATE runs
		 SET status = 'QUEUED',
		     refine_feedback = ?,
		     self_heal_attempts = 0,
		     fencing_token = fencing_token + 1,
		     updated_at_ms = ?
		 WHERE run_id = ?`,
		feedback, nowMs, card.RunID,
	)
	if err != nil {
		return Run{}, err
	}
	run, err := getRunTx(tx, card.RunID)
	if err != nil {
		return Run{}, err
	}
	if err = tx.Commit(); err != nil {
		return Run{}, err
	}
	return *run, nil
}

func (s *Store) ResetCircuit(repoID, fingerprint string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if fingerprint == "" {
		_, err := s.writer.Exec(`UPDATE fingerprint_circuits SET state = 'CLOSED', consecutive_failures = 0, open_until_ms = 0, last_failed_base_sha = '', updated_at_ms = ? WHERE repo_id = ?`, nowMs, repoID)
		return err
	}
	_, err := s.writer.Exec(`UPDATE fingerprint_circuits SET state = 'CLOSED', consecutive_failures = 0, open_until_ms = 0, last_failed_base_sha = '', updated_at_ms = ? WHERE repo_id = ? AND fault_fingerprint = ?`, nowMs, repoID, fingerprint)
	return err
}

func (s *Store) GetRun(runID string) (*Run, error) {
	return getRunQuery(s.reader, runID)
}

func (s *Store) GetCard(cardIDOrPrefix string) (DecisionCard, error) {
	q := strings.TrimSpace(cardIDOrPrefix)
	if q == "" {
		return DecisionCard{}, ErrNotFound
	}
	escaped := escapeLikeLiteral(q)
	row := s.reader.QueryRow(
		`SELECT card_id, run_id, repo_id, branch, fault_fingerprint, rev, card_kind, status, risk_level,
		        base_commit_sha, patch_commit_sha, patch_sha256, patch_diff, changed_files, added_lines, deleted_lines,
		        coalesced_count, trigger_summary, root_cause, gate_integrity_badge, gate_command, gate_exit_code,
		        gate_duration_ms, gate_output_excerpt, worktree_path, apply_outcome, decided_by, decided_at_ms,
		        created_at_ms, updated_at_ms
		 FROM decision_cards
		 WHERE card_id = ? OR card_id LIKE ? ESCAPE '\' OR card_id LIKE ? ESCAPE '\'
		 ORDER BY CASE WHEN card_id = ? THEN 0 ELSE 1 END ASC, created_at_ms DESC LIMIT 1`,
		q, escaped+"%", "%"+escaped, q,
	)
	return scanCard(row)
}

func escapeLikeLiteral(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func (s *Store) ListCards(statusFilter string, limit int) ([]DecisionCard, error) {
	return s.ListCardsForRepo("", statusFilter, limit)
}

// ListCardsForRepo lists decision cards, optionally filtered to a single repo_id (empty = all repos).
func (s *Store) ListCardsForRepo(repoID, statusFilter string, limit int) ([]DecisionCard, error) {
	if limit <= 0 {
		limit = 50
	}
	var (
		where []string
		args  []any
	)
	if strings.TrimSpace(repoID) != "" {
		where = append(where, "repo_id = ?")
		args = append(args, repoID)
	}
	if statusFilter != "" && statusFilter != "ALL" {
		where = append(where, "status = ?")
		args = append(args, statusFilter)
	}
	query := `SELECT card_id, run_id, repo_id, branch, fault_fingerprint, rev, card_kind, status, risk_level,
		        base_commit_sha, patch_commit_sha, patch_sha256, patch_diff, changed_files, added_lines, deleted_lines,
		        coalesced_count, trigger_summary, root_cause, gate_integrity_badge, gate_command, gate_exit_code,
		        gate_duration_ms, gate_output_excerpt, worktree_path, apply_outcome, decided_by, decided_at_ms,
		        created_at_ms, updated_at_ms
		 FROM decision_cards`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY updated_at_ms DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.reader.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var cards []DecisionCard
	for rows.Next() {
		c, err := scanCard(rows)
		if err != nil {
			return nil, err
		}
		cards = append(cards, c)
	}
	return cards, nil
}

func (s *Store) ActiveRunIDs(repoID string) (map[string]bool, error) {
	rows, err := s.reader.Query(
		`SELECT run_id FROM runs
		 WHERE repo_id = ? AND status IN ('QUEUED', 'LEASED_RUNNING', 'VERIFYING_GATE', 'AWAITING_APPROVAL', 'DIAGNOSED_BLOCKED', 'APPLYING')`,
		repoID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	active := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		active[id] = true
	}
	return active, nil
}

func (s *Store) Stats(nowMs int64) (DaemonStats, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	st := DaemonStats{DroppedByReason: make(map[string]int64)}
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM debounce_buckets`).Scan(&st.ActiveBuckets)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM runs WHERE status = 'QUEUED'`).Scan(&st.QueuedRuns)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM runs WHERE status IN ('LEASED_RUNNING', 'VERIFYING_GATE', 'APPLYING')`).Scan(&st.RunningRuns)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM runs WHERE status = 'AWAITING_APPROVAL'`).Scan(&st.AwaitingApproval)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM runs WHERE status = 'DIAGNOSED_BLOCKED'`).Scan(&st.DiagnosedBlocked)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM decision_cards WHERE status = 'PENDING'`).Scan(&st.PendingCards)
	_ = s.reader.QueryRow(`SELECT COALESCE(SUM(cost_usd_micros), 0) FROM usage_ledger WHERE recorded_at_ms >= ?`, nowMs-24*3600*1000).Scan(&st.Rolling24hCostMicro)
	_ = s.reader.QueryRow(`SELECT COUNT(*) FROM fingerprint_circuits WHERE state = 'OPEN' AND open_until_ms > ?`, nowMs).Scan(&st.OpenCircuits)

	rows, err := s.reader.Query(`SELECT drop_reason, total_count FROM dropped_events_stat`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var r string
			var c int64
			if err := rows.Scan(&r, &c); err == nil {
				st.DroppedByReason[r] = c
				st.DroppedEventsTotal += c
			}
		}
	}
	return st, nil
}

func checkAndAdvanceFingerprintCircuitTx(tx *sql.Tx, repoID, fp, baseSHA string, nowMs int64) (bool, error) {
	var state string
	var openUntil int64
	var lastFailedSHA string
	err := tx.QueryRow(
		`SELECT state, open_until_ms, last_failed_base_sha
		 FROM fingerprint_circuits WHERE repo_id = ? AND fault_fingerprint = ?`,
		repoID, fp,
	).Scan(&state, &openUntil, &lastFailedSHA)
	if errors.Is(err, sql.ErrNoRows) || state == string(CircuitClosed) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if state == string(CircuitHalfOpen) {
		// Only one probe run allowed while HALF_OPEN; check if probe is already running
		var activeProbes int
		_ = tx.QueryRow(
			`SELECT COUNT(*) FROM runs WHERE repo_id = ? AND fault_fingerprint = ? AND status IN ('QUEUED', 'LEASED_RUNNING', 'VERIFYING_GATE')`,
			repoID, fp,
		).Scan(&activeProbes)
		return activeProbes == 0, nil
	}
	// state == OPEN: requires BOTH backoff expiration AND a new baseline commit SHA (or unknown SHA) to enter HALF_OPEN!
	if nowMs < openUntil {
		return false, nil
	}
	if lastFailedSHA != "" && baseSHA != "" && baseSHA == lastFailedSHA {
		return false, nil
	}
	_, err = tx.Exec(
		`UPDATE fingerprint_circuits SET state = 'HALF_OPEN', updated_at_ms = ? WHERE repo_id = ? AND fault_fingerprint = ?`,
		nowMs, repoID, fp,
	)
	if err != nil {
		return false, err
	}
	return true, nil
}

func recordFingerprintFailureTx(tx *sql.Tx, repoID, fp, baseSHA string, threshold, baseBackoffSec int, nowMs int64) error {
	if threshold <= 0 {
		threshold = 3
	}
	if baseBackoffSec <= 0 {
		baseBackoffSec = 300
	}
	var curState string
	var curFails int
	err := tx.QueryRow(
		`SELECT state, consecutive_failures FROM fingerprint_circuits WHERE repo_id = ? AND fault_fingerprint = ?`,
		repoID, fp,
	).Scan(&curState, &curFails)
	if errors.Is(err, sql.ErrNoRows) {
		curState = string(CircuitClosed)
		curFails = 0
	} else if err != nil {
		return err
	}

	nextFails := curFails + 1
	nextState := curState
	var openUntil int64
	if curState == string(CircuitHalfOpen) || nextFails >= threshold {
		nextState = string(CircuitOpen)
		exp := nextFails - threshold
		if exp < 0 {
			exp = 0
		}
		if exp > 6 {
			exp = 6
		}
		backoffMs := int64(baseBackoffSec) * 1000 * (1 << exp)
		const maxBackoffMs = 24 * 3600 * 1000
		if backoffMs > maxBackoffMs {
			backoffMs = maxBackoffMs
		}
		openUntil = nowMs + backoffMs
	}

	_, err = tx.Exec(
		`INSERT INTO fingerprint_circuits(repo_id, fault_fingerprint, state, consecutive_failures, open_until_ms, last_failed_base_sha, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(repo_id, fault_fingerprint) DO UPDATE SET
		   state = excluded.state,
		   consecutive_failures = excluded.consecutive_failures,
		   open_until_ms = excluded.open_until_ms,
		   last_failed_base_sha = excluded.last_failed_base_sha,
		   updated_at_ms = excluded.updated_at_ms`,
		repoID, fp, nextState, nextFails, openUntil, baseSHA, nowMs,
	)
	return err
}

func appendReservoirHeadTail(existing []EventSample, incoming EventSample) []EventSample {
	if len(existing) == 0 {
		return []EventSample{incoming}
	}
	if len(existing) == 1 {
		return []EventSample{existing[0], incoming}
	}
	if len(existing) == 2 {
		return []EventSample{existing[0], existing[1], incoming}
	}
	// Keep Head[0] + latest 2 Tail samples
	return []EventSample{existing[0], existing[len(existing)-1], incoming}
}

type rowScanner interface {
	Scan(dest ...any) error
}

func getRunTx(tx *sql.Tx, runID string) (*Run, error) {
	return scanRun(tx.QueryRow(runSelectCols+` WHERE run_id = ?`, runID))
}

func getRunQuery(db *sql.DB, runID string) (*Run, error) {
	return scanRun(db.QueryRow(runSelectCols+` WHERE run_id = ?`, runID))
}

const runSelectCols = `SELECT run_id, repo_id, branch, source_kind, concurrency_key, fault_fingerprint,
	correlation_id, causation_id, hop_count, status, base_commit_sha, candidate_commit_sha, worktree_path,
	coalesced_count, title, exception_type, samples_json, refine_feedback, lease_owner, lease_expires_at_ms,
	last_heartbeat_at_ms, fencing_token, recovery_attempts, max_recovery_attempts, self_heal_attempts,
	turns_used, cost_usd_micros, superseded_by_run_id, failure_reason, created_at_ms, updated_at_ms FROM runs`

func scanRun(s rowScanner) (*Run, error) {
	var r Run
	var statusStr, samplesJSON string
	err := s.Scan(
		&r.RunID, &r.RepoID, &r.Branch, &r.SourceKind, &r.ConcurrencyKey, &r.FaultFingerprint,
		&r.CorrelationID, &r.CausationID, &r.HopCount, &statusStr, &r.BaseCommitSHA, &r.CandidateCommitSHA, &r.WorktreePath,
		&r.CoalescedCount, &r.Title, &r.ExceptionType, &samplesJSON, &r.RefineFeedback, &r.LeaseOwner, &r.LeaseExpiresAtMs,
		&r.LastHeartbeatAtMs, &r.FencingToken, &r.RecoveryAttempts, &r.MaxRecoveryAttempts, &r.SelfHealAttempts,
		&r.TurnsUsed, &r.CostUSDMicros, &r.SupersededByRunID, &r.FailureReason, &r.CreatedAtMs, &r.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.Status = RunStatus(statusStr)
	_ = json.Unmarshal([]byte(samplesJSON), &r.Samples)
	return &r, nil
}

func getCardTx(tx *sql.Tx, cardID string) (DecisionCard, error) {
	row := tx.QueryRow(
		`SELECT card_id, run_id, repo_id, branch, fault_fingerprint, rev, card_kind, status, risk_level,
		        base_commit_sha, patch_commit_sha, patch_sha256, patch_diff, changed_files, added_lines, deleted_lines,
		        coalesced_count, trigger_summary, root_cause, gate_integrity_badge, gate_command, gate_exit_code,
		        gate_duration_ms, gate_output_excerpt, worktree_path, apply_outcome, decided_by, decided_at_ms,
		        created_at_ms, updated_at_ms
		 FROM decision_cards WHERE card_id = ?`,
		cardID,
	)
	return scanCard(row)
}

func scanCard(s rowScanner) (DecisionCard, error) {
	var c DecisionCard
	var kindStr, statusStr string
	err := s.Scan(
		&c.CardID, &c.RunID, &c.RepoID, &c.Branch, &c.FaultFingerprint, &c.Rev, &kindStr, &statusStr, &c.RiskLevel,
		&c.BaseCommitSHA, &c.PatchCommitSHA, &c.PatchSHA256, &c.PatchDiff, &c.ChangedFiles, &c.AddedLines, &c.DeletedLines,
		&c.CoalescedCount, &c.TriggerSummary, &c.RootCause, &c.GateIntegrityBadge, &c.GateCommand, &c.GateExitCode,
		&c.GateDurationMs, &c.GateOutputExcerpt, &c.WorktreePath, &c.ApplyOutcome, &c.DecidedBy, &c.DecidedAtMs,
		&c.CreatedAtMs, &c.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DecisionCard{}, ErrNotFound
	}
	if err != nil {
		return DecisionCard{}, err
	}
	c.CardKind = CardKind(kindStr)
	c.Status = CardStatus(statusStr)
	return c, nil
}

func NewID(prefix string) string {
	var rnd [5]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s_%011x_%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(rnd[:]))
}
