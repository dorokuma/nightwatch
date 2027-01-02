package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

var (
	// ErrPRWorkflowCASConflict is returned when ApplyPRDecisionCAS observes a rev or head SHA mismatch.
	ErrPRWorkflowCASConflict = errors.New("pr workflow CAS conflict: rev or pr_head_sha changed")
	// ErrPRWorkflowProtectedPathLocked is returned when a BLOCKED_PROTECTED_PATH workflow attempts
	// any transition other than REJECTED or CLOSED_UPSTREAM.
	ErrPRWorkflowProtectedPathLocked = errors.New("pr workflow is terminally blocked by protected path policy (only REJECTED or CLOSED_UPSTREAM allowed)")
	// ErrPRWorkflowTerminalLocked is returned when a workflow already in a final state attempts
	// to transition out of it.
	ErrPRWorkflowTerminalLocked = errors.New("pr workflow is in a terminal state and cannot transition")
	// ErrRepoLockHeld is returned when another active workflow holds the repo exclusive lock.
	ErrRepoLockHeld = errors.New("repo exclusive lock is held by another active workflow")
	// ErrPromptNotActive is returned when consuming a prompt that is not PENDING or has expired.
	ErrPromptNotActive = errors.New("pending prompt is not active (consumed, superseded, or expired)")
	// ErrRevMismatch is returned when a CAS operation observes a stale rev or pr_head_sha.
	ErrRevMismatch = errors.New("pr workflow rev or head sha mismatch")
)

// PR workflow states (v0.2 Phase 1 durable state machine).
const (
	PRStateDiscovered                 = "DISCOVERED"
	PRStatePreparingWorktree          = "PREPARING_WORKTREE"
	PRStatePreGateCheck               = "PRE_GATE_CHECK"
	PRStateAuditing                   = "AUDITING"
	PRStateAwaitingTGAnswer           = "AWAITING_TG_ANSWER"
	PRStateAwaitingTGDecision         = "AWAITING_TG_DECISION"
	PRStateRefining                   = "REFINING"
	PRStateApprovedQueued             = "APPROVED_QUEUED"
	PRStateMerging                    = "MERGING"
	PRStateReleasing                  = "RELEASING"
	PRStateDeploying                  = "DEPLOYING"
	PRStateDeployed                   = "DEPLOYED"
	PRStateBlockedProtected           = "BLOCKED_PROTECTED_PATH"
	PRStateBlocked                    = "BLOCKED"
	PRStateRejected                   = "REJECTED"
	PRStateClosedUpstream             = "CLOSED_UPSTREAM"
	PRStateFailed                     = "FAILED"
	PRStateCompleted                  = "COMPLETED"
	PRPromptStatusPending             = "PENDING"
	PRPromptStatusConsumed            = "CONSUMED"
	PRPromptStatusSuperseded          = "SUPERSEDED"
	PRPromptStatusExpired             = "EXPIRED"
	PRDeployStateStagingOK            = "STAGING_OK"
	PRDeployStateSnapshotted          = "SNAPSHOTTED"
	PRDeployStateSwapped              = "SWAPPED"
	PRDeployStateProbing              = "PROBING"
	PRDeployStateSoaking              = "SOAKING"
	PRDeployStateSucceeded            = "SUCCEEDED"
	PRDeployStateRollingBack          = "ROLLING_BACK"
	PRDeployStateRolledBack           = "ROLLED_BACK"
	PRDeployStateRollbackFailedManual = "ROLLBACK_FAILED_MANUAL"
	PRReleaseStatePlanned             = "PLANNED"
	PRReleaseStateStagedLocal         = "STAGED_LOCAL"
	PRReleaseStatePushed              = "PUSHED"
	PRReleaseStatePublished           = "RELEASE_PUBLISHED"
	PRReleaseStateVerified            = "VERIFIED"
	PRReleaseStateFailed              = "FAILED"
	defaultGateTier                   = "C"
	defaultMessagesJSON               = "[]"
	defaultDeploySnapshotState        = "STAGING_OK"
)

// prWorkflowNonTerminalStates are the states eligible for Head-Drift preemption.
var prWorkflowNonTerminalStates = map[string]bool{
	PRStateDiscovered:         true,
	PRStatePreparingWorktree:  true,
	PRStatePreGateCheck:       true,
	PRStateAuditing:           true,
	PRStateAwaitingTGAnswer:   true,
	PRStateAwaitingTGDecision: true,
	PRStateRefining:           true,
	PRStateApprovedQueued:     true,
}

// prWorkflowTerminalStates are the locked/terminal states whose pr_head_sha is immutable and
// which invalidate in-flight worker fencing tokens upon entry.
var prWorkflowTerminalStates = map[string]bool{
	PRStateBlockedProtected: true,
	PRStateRejected:         true,
	PRStateClosedUpstream:   true,
	PRStateCompleted:        true,
	PRStateFailed:           true,
}

func isPRWorkflowTerminalState(state string) bool {
	return prWorkflowTerminalStates[state]
}

// prWorkflowFinalStates are the locked final states from which NO transition is permitted.
// BLOCKED_PROTECTED_PATH is excluded because it may still resolve to REJECTED or CLOSED_UPSTREAM.
var prWorkflowFinalStates = map[string]bool{
	PRStateRejected:       true,
	PRStateClosedUpstream: true,
	PRStateCompleted:      true,
	PRStateFailed:         true,
}

func isPRWorkflowFinalState(state string) bool {
	return prWorkflowFinalStates[state]
}

// extractBootUUIDFromOwner extracts the boot UUID segment from a lease owner of the form
// "<prefix>:<bootUUID>:<worker>" (or treats a bare value without ':' as the boot UUID).
func extractBootUUIDFromOwner(owner string) string {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return ""
	}
	parts := strings.Split(owner, ":")
	if len(parts) >= 2 {
		return strings.TrimSpace(parts[1])
	}
	return owner
}

// PRWorkflow is one row of the durable pr_workflows table (1 PR = 1 row).
type PRWorkflow struct {
	WorkflowID         string
	RepoID             string
	PRNumber           int
	RemoteRepo         string
	PRTitle            string
	PRAuthor           string
	PRAuthorAssoc      string
	IsExternal         bool
	BaseBranch         string
	BaseSHA            string
	HeadBranch         string
	PRHeadSHA          string
	ApprovedHeadSHA    string
	Rev                int
	State              string
	GateTier           string
	AuditWorktreePath  string
	TGChatID           int64
	TGThreadID         int64
	TGDecisionMsgID    int64
	TGProgressMsgID    int64
	TGReportDocMsgID   int64
	GoGateEvidenceJSON string
	AuditReportJSON    string
	WaiverDecisionJSON string
	SessionPath        string
	MessagesJSON       string
	ProposedSemver     string
	LeaseOwner         string
	LeaseExpiresAtMs   int64
	LastHeartbeatAtMs  int64
	FencingToken       int64
	CostUSDMicros      int64
	TopicCloseDueMs    int64
	FailureReason      string
	CreatedAtMs        int64
	UpdatedAtMs        int64
}

// PendingPrompt persists a ForceReply / topic-scoped pending answer context.
type PendingPrompt struct {
	PromptID        string
	TGChatID        int64
	TGThreadID      int64
	TGUserID        int64
	PromptMsgID     int64
	TargetKind      string
	TargetID        string
	ExpectedRev     int
	ExpectedHeadSHA string
	Status          string
	ExpiresAtMs     int64
	CreatedAtMs     int64
}

// ReleaseRecord is the idempotent release ledger row.
type ReleaseRecord struct {
	ReleaseID        string
	WorkflowID       string
	RepoID           string
	AdapterMode      string
	PrevVersion      string
	NextVersion      string
	TagName          string
	MergeCommitSHA   string
	ReleaseCommitSHA string
	State            string
	ReleaseURL       string
	AssetsSHA256JSON string
	ErrorDetail      string
	CreatedAtMs      int64
	UpdatedAtMs      int64
}

// DeploySnapshot is the transactional deploy snapshot & deterministic rollback ledger row.
type DeploySnapshot struct {
	SnapshotID         string
	WorkflowID         string
	ReleaseID          string
	RepoID             string
	Strategy           string
	State              string
	PreDeployRefSHA    string
	TargetRefSHA       string
	ExpectedVersion    string
	TargetsBackupJSON  string
	SwapEpochSec       int64
	PreRestarts        int64
	HealthReportJSON   string
	RollbackReportJSON string
	StartedAtMs        int64
	CompletedAtMs      int64
}

func migrateV4(db *sql.DB) error {
	ddl := `
CREATE TABLE IF NOT EXISTS pr_workflows (
	workflow_id TEXT PRIMARY KEY,
	repo_id TEXT NOT NULL,
	pr_number INTEGER NOT NULL,
	remote_repo TEXT NOT NULL DEFAULT '',
	pr_title TEXT NOT NULL DEFAULT '',
	pr_author TEXT NOT NULL DEFAULT '',
	pr_author_assoc TEXT NOT NULL DEFAULT '',
	is_external INTEGER NOT NULL DEFAULT 0,
	base_branch TEXT NOT NULL DEFAULT '',
	base_sha TEXT NOT NULL DEFAULT '',
	head_branch TEXT NOT NULL DEFAULT '',
	pr_head_sha TEXT NOT NULL DEFAULT '',
	approved_head_sha TEXT NOT NULL DEFAULT '',
	rev INTEGER NOT NULL DEFAULT 1,
	state TEXT NOT NULL,
	gate_tier TEXT NOT NULL DEFAULT 'C',
	audit_worktree_path TEXT NOT NULL DEFAULT '',
	tg_chat_id INTEGER NOT NULL DEFAULT 0,
	tg_thread_id INTEGER NOT NULL DEFAULT 0,
	tg_decision_msg_id INTEGER NOT NULL DEFAULT 0,
	tg_progress_msg_id INTEGER NOT NULL DEFAULT 0,
	tg_report_doc_msg_id INTEGER NOT NULL DEFAULT 0,
	go_gate_evidence_json TEXT NOT NULL DEFAULT '',
	audit_report_json TEXT NOT NULL DEFAULT '',
	waiver_decision_json TEXT NOT NULL DEFAULT '',
	session_path TEXT NOT NULL DEFAULT '',
	messages_json TEXT NOT NULL DEFAULT '[]',
	proposed_semver TEXT NOT NULL DEFAULT '',
	lease_owner TEXT NOT NULL DEFAULT '',
	lease_expires_at_ms INTEGER NOT NULL DEFAULT 0,
	last_heartbeat_at_ms INTEGER NOT NULL DEFAULT 0,
	fencing_token INTEGER NOT NULL DEFAULT 0,
	cost_usd_micros INTEGER NOT NULL DEFAULT 0,
	topic_close_due_ms INTEGER NOT NULL DEFAULT 0,
	failure_reason TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL,
	UNIQUE(repo_id, pr_number)
);
CREATE INDEX IF NOT EXISTS idx_pr_workflows_state_updated ON pr_workflows(state, updated_at_ms);
CREATE INDEX IF NOT EXISTS idx_pr_workflows_tg_thread ON pr_workflows(tg_chat_id, tg_thread_id);

CREATE TABLE IF NOT EXISTS pending_prompts (
	prompt_id TEXT PRIMARY KEY,
	tg_chat_id INTEGER NOT NULL DEFAULT 0,
	tg_thread_id INTEGER NOT NULL DEFAULT 0,
	tg_user_id INTEGER NOT NULL DEFAULT 0,
	prompt_msg_id INTEGER NOT NULL DEFAULT 0,
	target_kind TEXT NOT NULL DEFAULT '',
	target_id TEXT NOT NULL DEFAULT '',
	expected_rev INTEGER NOT NULL DEFAULT 0,
	expected_head_sha TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL DEFAULT 'PENDING',
	expires_at_ms INTEGER NOT NULL DEFAULT 0,
	created_at_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_pending_prompts_lookup ON pending_prompts(tg_chat_id, tg_user_id, status, expires_at_ms);

CREATE TABLE IF NOT EXISTS repo_exclusive_locks (
	repo_id TEXT PRIMARY KEY,
	workflow_id TEXT NOT NULL DEFAULT '',
	operation TEXT NOT NULL DEFAULT '',
	holder_boot_uuid TEXT NOT NULL DEFAULT '',
	fencing_token INTEGER NOT NULL DEFAULT 0,
	acquired_at_ms INTEGER NOT NULL DEFAULT 0,
	expires_at_ms INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS release_records (
	release_id TEXT PRIMARY KEY,
	workflow_id TEXT NOT NULL REFERENCES pr_workflows(workflow_id) ON DELETE CASCADE,
	repo_id TEXT NOT NULL,
	adapter_mode TEXT NOT NULL DEFAULT '',
	prev_version TEXT NOT NULL DEFAULT '',
	next_version TEXT NOT NULL DEFAULT '',
	tag_name TEXT NOT NULL DEFAULT '',
	merge_commit_sha TEXT NOT NULL DEFAULT '',
	release_commit_sha TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	release_url TEXT NOT NULL DEFAULT '',
	assets_sha256_json TEXT NOT NULL DEFAULT '',
	error_detail TEXT NOT NULL DEFAULT '',
	created_at_ms INTEGER NOT NULL,
	updated_at_ms INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS deploy_snapshots (
	snapshot_id TEXT PRIMARY KEY,
	workflow_id TEXT NOT NULL DEFAULT '',
	release_id TEXT NOT NULL DEFAULT '',
	repo_id TEXT NOT NULL DEFAULT '',
	strategy TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	pre_deploy_ref_sha TEXT NOT NULL DEFAULT '',
	target_ref_sha TEXT NOT NULL DEFAULT '',
	expected_version TEXT NOT NULL DEFAULT '',
	targets_backup_json TEXT NOT NULL DEFAULT '',
	swap_epoch_sec INTEGER NOT NULL DEFAULT 0,
	pre_restarts INTEGER NOT NULL DEFAULT 0,
	health_report_json TEXT NOT NULL DEFAULT '',
	rollback_report_json TEXT NOT NULL DEFAULT '',
	started_at_ms INTEGER NOT NULL DEFAULT 0,
	completed_at_ms INTEGER NOT NULL DEFAULT 0
);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("migrate v4 schema: %w", err)
	}
	return nil
}

const prWorkflowSelectCols = `SELECT workflow_id, repo_id, pr_number, remote_repo, pr_title, pr_author, pr_author_assoc,
	is_external, base_branch, base_sha, head_branch, pr_head_sha, approved_head_sha, rev, state, gate_tier,
	audit_worktree_path, tg_chat_id, tg_thread_id, tg_decision_msg_id, tg_progress_msg_id, tg_report_doc_msg_id,
	go_gate_evidence_json, audit_report_json, waiver_decision_json, session_path, messages_json, proposed_semver,
	lease_owner, lease_expires_at_ms, last_heartbeat_at_ms, fencing_token, cost_usd_micros, topic_close_due_ms,
	failure_reason, created_at_ms, updated_at_ms FROM pr_workflows`

func scanPRWorkflow(s rowScanner) (PRWorkflow, error) {
	var wf PRWorkflow
	var isExternal int
	err := s.Scan(
		&wf.WorkflowID, &wf.RepoID, &wf.PRNumber, &wf.RemoteRepo, &wf.PRTitle, &wf.PRAuthor, &wf.PRAuthorAssoc,
		&isExternal, &wf.BaseBranch, &wf.BaseSHA, &wf.HeadBranch, &wf.PRHeadSHA, &wf.ApprovedHeadSHA, &wf.Rev,
		&wf.State, &wf.GateTier, &wf.AuditWorktreePath, &wf.TGChatID, &wf.TGThreadID, &wf.TGDecisionMsgID,
		&wf.TGProgressMsgID, &wf.TGReportDocMsgID, &wf.GoGateEvidenceJSON, &wf.AuditReportJSON, &wf.WaiverDecisionJSON,
		&wf.SessionPath, &wf.MessagesJSON, &wf.ProposedSemver, &wf.LeaseOwner, &wf.LeaseExpiresAtMs,
		&wf.LastHeartbeatAtMs, &wf.FencingToken, &wf.CostUSDMicros, &wf.TopicCloseDueMs, &wf.FailureReason,
		&wf.CreatedAtMs, &wf.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PRWorkflow{}, ErrNotFound
	}
	if err != nil {
		return PRWorkflow{}, err
	}
	wf.IsExternal = isExternal != 0
	return wf, nil
}

func getPRWorkflowByIDTx(tx *sql.Tx, workflowID string) (PRWorkflow, error) {
	return scanPRWorkflow(tx.QueryRow(prWorkflowSelectCols+` WHERE workflow_id = ?`, workflowID))
}

func getPRWorkflowByRepoPRTx(tx *sql.Tx, repoID string, prNumber int) (PRWorkflow, error) {
	return scanPRWorkflow(tx.QueryRow(prWorkflowSelectCols+` WHERE repo_id = ? AND pr_number = ?`, repoID, prNumber))
}

// UpsertPRWorkflow inserts a newly discovered PR workflow or updates an existing one.
// Head-Drift preemption: if the existing workflow is in ANY non-terminal state and the incoming
// pr_head_sha differs, it atomically bumps rev & fencing_token, clears approved_head_sha, resets
// state to DISCOVERED, supersedes all PENDING prompts for the workflow, and returns drifted=true.
func (s *Store) UpsertPRWorkflow(wf PRWorkflow, nowMs int64) (PRWorkflow, bool, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if strings.TrimSpace(wf.RepoID) == "" {
		return PRWorkflow{}, false, errors.New("pr workflow repo_id is required")
	}
	if wf.PRNumber <= 0 {
		return PRWorkflow{}, false, errors.New("pr workflow pr_number must be > 0")
	}
	if strings.TrimSpace(wf.WorkflowID) == "" {
		wf.WorkflowID = NewID("prw")
	}
	if strings.TrimSpace(wf.State) == "" {
		wf.State = PRStateDiscovered
	}
	if strings.TrimSpace(wf.GateTier) == "" {
		wf.GateTier = defaultGateTier
	}
	if strings.TrimSpace(wf.MessagesJSON) == "" {
		wf.MessagesJSON = defaultMessagesJSON
	}
	if wf.Rev <= 0 {
		wf.Rev = 1
	}
	wf.CreatedAtMs = nowMs
	wf.UpdatedAtMs = nowMs

	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return PRWorkflow{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := getPRWorkflowByRepoPRTx(tx, wf.RepoID, wf.PRNumber)
	if errors.Is(err, ErrNotFound) {
		if _, err = tx.Exec(
			`INSERT INTO pr_workflows(
				workflow_id, repo_id, pr_number, remote_repo, pr_title, pr_author, pr_author_assoc, is_external,
				base_branch, base_sha, head_branch, pr_head_sha, approved_head_sha, rev, state, gate_tier,
				audit_worktree_path, tg_chat_id, tg_thread_id, tg_decision_msg_id, tg_progress_msg_id, tg_report_doc_msg_id,
				go_gate_evidence_json, audit_report_json, waiver_decision_json, session_path, messages_json, proposed_semver,
				lease_owner, lease_expires_at_ms, last_heartbeat_at_ms, fencing_token, cost_usd_micros, topic_close_due_ms,
				failure_reason, created_at_ms, updated_at_ms
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			wf.WorkflowID, wf.RepoID, wf.PRNumber, wf.RemoteRepo, wf.PRTitle, wf.PRAuthor, wf.PRAuthorAssoc, boolToInt(wf.IsExternal),
			wf.BaseBranch, wf.BaseSHA, wf.HeadBranch, wf.PRHeadSHA, wf.ApprovedHeadSHA, wf.Rev, wf.State, wf.GateTier,
			wf.AuditWorktreePath, wf.TGChatID, wf.TGThreadID, wf.TGDecisionMsgID, wf.TGProgressMsgID, wf.TGReportDocMsgID,
			wf.GoGateEvidenceJSON, wf.AuditReportJSON, wf.WaiverDecisionJSON, wf.SessionPath, wf.MessagesJSON, wf.ProposedSemver,
			wf.LeaseOwner, wf.LeaseExpiresAtMs, wf.LastHeartbeatAtMs, wf.FencingToken, wf.CostUSDMicros, wf.TopicCloseDueMs,
			wf.FailureReason, wf.CreatedAtMs, wf.UpdatedAtMs,
		); err != nil {
			return PRWorkflow{}, false, err
		}
		saved, err := getPRWorkflowByIDTx(tx, wf.WorkflowID)
		if err != nil {
			return PRWorkflow{}, false, err
		}
		if err = tx.Commit(); err != nil {
			return PRWorkflow{}, false, err
		}
		return saved, false, nil
	}
	if err != nil {
		return PRWorkflow{}, false, err
	}

	merged := existing
	if strings.TrimSpace(wf.RemoteRepo) != "" {
		merged.RemoteRepo = wf.RemoteRepo
	}
	if strings.TrimSpace(wf.PRTitle) != "" {
		merged.PRTitle = wf.PRTitle
	}
	if strings.TrimSpace(wf.PRAuthor) != "" {
		merged.PRAuthor = wf.PRAuthor
	}
	if strings.TrimSpace(wf.PRAuthorAssoc) != "" {
		merged.PRAuthorAssoc = wf.PRAuthorAssoc
	}
	if wf.IsExternal {
		merged.IsExternal = true
	}
	if strings.TrimSpace(wf.BaseBranch) != "" {
		merged.BaseBranch = wf.BaseBranch
	}
	if strings.TrimSpace(wf.BaseSHA) != "" {
		merged.BaseSHA = wf.BaseSHA
	}
	if strings.TrimSpace(wf.HeadBranch) != "" {
		merged.HeadBranch = wf.HeadBranch
	}
	if wf.TGChatID != 0 {
		merged.TGChatID = wf.TGChatID
	}
	if wf.TGThreadID != 0 {
		merged.TGThreadID = wf.TGThreadID
	}
	if wf.TGDecisionMsgID != 0 {
		merged.TGDecisionMsgID = wf.TGDecisionMsgID
	}
	if wf.TGProgressMsgID != 0 {
		merged.TGProgressMsgID = wf.TGProgressMsgID
	}
	if wf.TGReportDocMsgID != 0 {
		merged.TGReportDocMsgID = wf.TGReportDocMsgID
	}

	// Any state outside the 8 non-terminal states keeps its pr_head_sha immutable
	// (prevents unblocking, merge/release/deploy SHA mutation, or audit drift).
	stateLocked := !prWorkflowNonTerminalStates[existing.State]
	drifted := !stateLocked &&
		strings.TrimSpace(wf.PRHeadSHA) != "" &&
		wf.PRHeadSHA != existing.PRHeadSHA &&
		prWorkflowNonTerminalStates[existing.State]
	if drifted {
		merged.PRHeadSHA = wf.PRHeadSHA
		merged.Rev = existing.Rev + 1
		merged.FencingToken = existing.FencingToken + 1
		merged.ApprovedHeadSHA = ""
		merged.State = PRStateDiscovered
		merged.FailureReason = ""
		// Head-Drift preemption invalidates any in-flight worker lease.
		merged.LeaseOwner = ""
		merged.LeaseExpiresAtMs = 0
		merged.LastHeartbeatAtMs = 0
		// Head-Drift preemption cancels any stale 24h auto-close and report attachment,
		// and Evidence/worker context from the old head MUST NOT leak into the new head.
		merged.TopicCloseDueMs = 0
		merged.TGReportDocMsgID = 0
		merged.AuditReportJSON = ""
		merged.GoGateEvidenceJSON = ""
		merged.WaiverDecisionJSON = ""
		merged.ProposedSemver = ""
		merged.AuditWorktreePath = ""
		merged.SessionPath = ""
		merged.MessagesJSON = defaultMessagesJSON
		merged.GateTier = wf.GateTier
	} else if !stateLocked && strings.TrimSpace(wf.PRHeadSHA) != "" {
		merged.PRHeadSHA = wf.PRHeadSHA
	}
	merged.UpdatedAtMs = nowMs

	if _, err = tx.Exec(
		`UPDATE pr_workflows
		 SET remote_repo = ?, pr_title = ?, pr_author = ?, pr_author_assoc = ?, is_external = ?,
		     base_branch = ?, base_sha = ?, head_branch = ?, pr_head_sha = ?, approved_head_sha = ?,
		     rev = ?, state = ?, fencing_token = ?, failure_reason = ?,
		     lease_owner = ?, lease_expires_at_ms = ?, last_heartbeat_at_ms = ?,
		     tg_chat_id = ?, tg_thread_id = ?, tg_decision_msg_id = ?,
		     tg_progress_msg_id = ?, tg_report_doc_msg_id = ?, topic_close_due_ms = ?,
		     audit_report_json = ?, go_gate_evidence_json = ?, waiver_decision_json = ?, proposed_semver = ?,
		     audit_worktree_path = ?, session_path = ?, messages_json = ?, gate_tier = ?,
		     updated_at_ms = ?
		 WHERE workflow_id = ?`,
		merged.RemoteRepo, merged.PRTitle, merged.PRAuthor, merged.PRAuthorAssoc, boolToInt(merged.IsExternal),
		merged.BaseBranch, merged.BaseSHA, merged.HeadBranch, merged.PRHeadSHA, merged.ApprovedHeadSHA,
		merged.Rev, merged.State, merged.FencingToken, merged.FailureReason,
		merged.LeaseOwner, merged.LeaseExpiresAtMs, merged.LastHeartbeatAtMs,
		merged.TGChatID, merged.TGThreadID, merged.TGDecisionMsgID,
		merged.TGProgressMsgID, merged.TGReportDocMsgID, merged.TopicCloseDueMs,
		merged.AuditReportJSON, merged.GoGateEvidenceJSON, merged.WaiverDecisionJSON, merged.ProposedSemver,
		merged.AuditWorktreePath, merged.SessionPath, merged.MessagesJSON, merged.GateTier,
		merged.UpdatedAtMs, existing.WorkflowID,
	); err != nil {
		return PRWorkflow{}, false, err
	}
	if drifted {
		if _, err = tx.Exec(
			`UPDATE pending_prompts SET status = ? WHERE target_kind = 'pr_workflow' AND target_id = ? AND status = ?`,
			PRPromptStatusSuperseded, existing.WorkflowID, PRPromptStatusPending,
		); err != nil {
			return PRWorkflow{}, false, err
		}
	}
	saved, err := getPRWorkflowByIDTx(tx, existing.WorkflowID)
	if err != nil {
		return PRWorkflow{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return PRWorkflow{}, false, err
	}
	return saved, drifted, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) GetPRWorkflowByID(workflowID string) (PRWorkflow, error) {
	return scanPRWorkflow(s.reader.QueryRow(prWorkflowSelectCols+` WHERE workflow_id = ?`, workflowID))
}

// ListOpenPRNumbers returns PR numbers for workflows that are still in pre-ship open states
// (never MERGING/RELEASING/DEPLOYING/DEPLOYED/BLOCKED/terminal), so upstream PR closures on
// GitHub can never overwrite an in-flight ship or strip `pd` emergency rollback from a deployed PR.
func (s *Store) ListOpenPRNumbers(repoID string) ([]int, error) {
	rows, err := s.reader.Query(
		`SELECT pr_number FROM pr_workflows WHERE repo_id = ? AND state IN (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		repoID,
		PRStateDiscovered,
		PRStatePreparingWorktree,
		PRStatePreGateCheck,
		PRStateAuditing,
		PRStateAwaitingTGAnswer,
		PRStateAwaitingTGDecision,
		PRStateRefining,
		PRStateApprovedQueued,
		PRStateBlockedProtected,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) GetPRWorkflowByRepoPR(repoID string, prNumber int) (PRWorkflow, error) {
	return scanPRWorkflow(s.reader.QueryRow(prWorkflowSelectCols+` WHERE repo_id = ? AND pr_number = ?`, repoID, prNumber))
}

func (s *Store) GetPRWorkflowByThread(chatID, threadID int64) (PRWorkflow, error) {
	return scanPRWorkflow(s.reader.QueryRow(prWorkflowSelectCols+` WHERE tg_chat_id = ? AND tg_thread_id = ? ORDER BY updated_at_ms DESC LIMIT 1`, chatID, threadID))
}

// GetPRWorkflowBySuffix resolves a workflow by exact workflow_id first, then by exact trailing
// suffix of workflow_id. Zero matches returns ErrNotFound; >1 matches is an explicit ambiguity error.
func (s *Store) GetPRWorkflowBySuffix(suffix string) (PRWorkflow, error) {
	suffix = strings.TrimSpace(suffix)
	if suffix == "" {
		return PRWorkflow{}, ErrNotFound
	}
	if wf, err := s.GetPRWorkflowByID(suffix); err == nil {
		return wf, nil
	} else if !errors.Is(err, ErrNotFound) {
		return PRWorkflow{}, err
	}
	rows, err := s.reader.Query(prWorkflowSelectCols+` WHERE workflow_id LIKE '%' || ?`, suffix)
	if err != nil {
		return PRWorkflow{}, err
	}
	defer rows.Close()
	var matches []PRWorkflow
	for rows.Next() {
		wf, scanErr := scanPRWorkflow(rows)
		if scanErr != nil {
			return PRWorkflow{}, scanErr
		}
		if strings.HasSuffix(wf.WorkflowID, suffix) {
			matches = append(matches, wf)
		}
	}
	if err := rows.Err(); err != nil {
		return PRWorkflow{}, err
	}
	if len(matches) == 0 {
		return PRWorkflow{}, ErrNotFound
	}
	if len(matches) > 1 {
		return PRWorkflow{}, fmt.Errorf("ambiguous pr workflow suffix %q: %d matches (fail-closed)", suffix, len(matches))
	}
	return matches[0], nil
}

// PRWorkflowTGUpdate carries optional Telegram Forum Topic identifiers. Only non-nil fields are written.
type PRWorkflowTGUpdate struct {
	TGChatID             *int64
	TGThreadID           *int64
	TGProgressMsgID      *int64
	TGDecisionMsgID      *int64
	TGReportDocMsgID     *int64
	TopicCloseDueMs      *int64
	ExpectedFencingToken *int64
	ExpectedRev          *int
}

// UpdatePRWorkflowTG patches only explicitly supplied Telegram identifiers / topic-close deadline.
// When ExpectedFencingToken / ExpectedRev are supplied, the update is guarded by a matching
// WHERE clause so a slow stale request can never overwrite a newer generation's identifiers.
func (s *Store) UpdatePRWorkflowTG(wfID string, u PRWorkflowTGUpdate, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	var (
		sets      []string
		args      []any
		guards    []string
		guardArgs []any
	)
	appendField := func(col string, val *int64) {
		if val != nil {
			sets = append(sets, col+" = ?")
			args = append(args, *val)
		}
	}
	appendField("tg_chat_id", u.TGChatID)
	appendField("tg_thread_id", u.TGThreadID)
	appendField("tg_progress_msg_id", u.TGProgressMsgID)
	appendField("tg_decision_msg_id", u.TGDecisionMsgID)
	appendField("tg_report_doc_msg_id", u.TGReportDocMsgID)
	appendField("topic_close_due_ms", u.TopicCloseDueMs)
	if u.ExpectedFencingToken != nil {
		guards = append(guards, "fencing_token = ?")
		guardArgs = append(guardArgs, *u.ExpectedFencingToken)
	}
	if u.ExpectedRev != nil {
		guards = append(guards, "rev = ?")
		guardArgs = append(guardArgs, *u.ExpectedRev)
	}
	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at_ms = ?")
	args = append(args, nowMs, wfID)
	args = append(args, guardArgs...)
	where := ` WHERE workflow_id = ?`
	if len(guards) > 0 {
		where += " AND " + strings.Join(guards, " AND ")
	}
	res, err := s.writer.Exec(`UPDATE pr_workflows SET `+strings.Join(sets, ", ")+where, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if u.ExpectedFencingToken != nil || u.ExpectedRev != nil {
			var curFencing int64
			var curRev int
			if err := s.reader.QueryRow(`SELECT fencing_token, rev FROM pr_workflows WHERE workflow_id = ?`, wfID).Scan(&curFencing, &curRev); err != nil {
				return ErrNotFound
			}
			if u.ExpectedFencingToken != nil && curFencing != *u.ExpectedFencingToken {
				return ErrFencingTokenMismatch
			}
			if u.ExpectedRev != nil && curRev != *u.ExpectedRev {
				return ErrRevMismatch
			}
			// Concurrent deletion between the guarded UPDATE and the re-read.
			return ErrNotFound
		}
		return ErrNotFound
	}
	return nil
}

// SetPRWorkflowReportDocMsgIDIfCurrent atomically records tg_report_doc_msg_id on the writer
// connection iff fencing_token and audit_report_json still match and tg_report_doc_msg_id == 0.
// An in-flight semver bump (pb) only increments rev, so this writeback still succeeds and
// prevents duplicate visual/.md uploads during bounded drift compensation, while any genuine
// re-audit or Head-Drift (changed fencing_token or audit_report_json) is strictly rejected.
func (s *Store) SetPRWorkflowReportDocMsgIDIfCurrent(wfID string, fencingToken int64, expectedAuditReportJSON string, docMsgID int64, nowMs int64) error {
	if docMsgID <= 0 {
		return errors.New("tg_report_doc_msg_id must be > 0")
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	res, err := s.writer.Exec(
		`UPDATE pr_workflows
		 SET tg_report_doc_msg_id = ?, updated_at_ms = ?
		 WHERE workflow_id = ? AND fencing_token = ? AND audit_report_json = ? AND tg_report_doc_msg_id = 0`,
		docMsgID, nowMs, wfID, fencingToken, expectedAuditReportJSON,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var curFencing int64
		var curReport string
		var curDocID int64
		if err := s.reader.QueryRow(
			`SELECT fencing_token, audit_report_json, tg_report_doc_msg_id FROM pr_workflows WHERE workflow_id = ?`,
			wfID,
		).Scan(&curFencing, &curReport, &curDocID); err != nil {
			return ErrNotFound
		}
		if curFencing != fencingToken {
			return ErrFencingTokenMismatch
		}
		return ErrPRWorkflowCASConflict
	}
	return nil
}

// PRWorkflowVisualState summarizes a PR workflow's lifecycle state for visual directory GC.
type PRWorkflowVisualState struct {
	WorkflowID      string
	State           string
	TopicCloseDueMs int64
	UpdatedAtMs     int64
}

// ListPRWorkflowVisualStates returns the lifecycle fields of every PR workflow row without UI
// pagination truncation so maintenance visual GC never misclassifies active workflows as orphans.
func (s *Store) ListPRWorkflowVisualStates() ([]PRWorkflowVisualState, error) {
	rows, err := s.reader.Query(`SELECT workflow_id, state, topic_close_due_ms, updated_at_ms FROM pr_workflows`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PRWorkflowVisualState
	for rows.Next() {
		var item PRWorkflowVisualState
		if err := rows.Scan(&item.WorkflowID, &item.State, &item.TopicCloseDueMs, &item.UpdatedAtMs); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// PRWorkflowAuditPatch carries optional Phase 2 audit artifacts. Only non-nil fields are written.
type PRWorkflowAuditPatch struct {
	GateTier           *string
	AuditWorktreePath  *string
	GoGateEvidenceJSON *string
	AuditReportJSON    *string
	SessionPath        *string
	MessagesJSON       *string
	ProposedSemver     *string
	AddCostUSDMicros   *int64
}

// UpdatePRWorkflowAuditArtifacts atomically merges audit artifacts under a fencing-token guard.
// Terminal workflows are locked and AddCostUSDMicros is applied as an increment.
func (s *Store) UpdatePRWorkflowAuditArtifacts(wfID string, fencingToken int64, patch PRWorkflowAuditPatch, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := getPRWorkflowByIDTx(tx, wfID)
	if err != nil {
		return err
	}
	if cur.FencingToken != fencingToken {
		return ErrFencingTokenMismatch
	}
	if isPRWorkflowFinalState(cur.State) {
		return ErrPRWorkflowTerminalLocked
	}
	var (
		sets []string
		args []any
	)
	appendStr := func(col string, val *string) {
		if val != nil {
			sets = append(sets, col+" = ?")
			args = append(args, *val)
		}
	}
	appendStr("gate_tier", patch.GateTier)
	appendStr("audit_worktree_path", patch.AuditWorktreePath)
	appendStr("go_gate_evidence_json", patch.GoGateEvidenceJSON)
	appendStr("audit_report_json", patch.AuditReportJSON)
	appendStr("session_path", patch.SessionPath)
	appendStr("messages_json", patch.MessagesJSON)
	appendStr("proposed_semver", patch.ProposedSemver)
	// Rewriting gate evidence on an awaiting-decision workflow invalidates stale card buttons.
	if cur.State == PRStateAwaitingTGDecision &&
		((patch.AuditReportJSON != nil && *patch.AuditReportJSON != cur.AuditReportJSON) ||
			(patch.GoGateEvidenceJSON != nil && *patch.GoGateEvidenceJSON != cur.GoGateEvidenceJSON)) {
		sets = append(sets, "rev = rev + 1")
	}
	// Any new audit report invalidates a previously uploaded .md document attachment atomically,
	// even when the re-audit happens to produce a byte-identical report.
	if patch.AuditReportJSON != nil {
		sets = append(sets, "tg_report_doc_msg_id = 0")
	}
	if patch.AddCostUSDMicros != nil && *patch.AddCostUSDMicros != 0 {
		sets = append(sets, "cost_usd_micros = cost_usd_micros + ?")
		args = append(args, *patch.AddCostUSDMicros)
	}
	sets = append(sets, "updated_at_ms = ?")
	args = append(args, nowMs, wfID, fencingToken)
	res, err := tx.Exec(`UPDATE pr_workflows SET `+strings.Join(sets, ", ")+` WHERE workflow_id = ? AND fencing_token = ?`, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrFencingTokenMismatch
	}
	return tx.Commit()
}

// ClaimNextPRWorkflow claims the earliest eligible workflow in one transaction, bumping its fencing token.
func (s *Store) ClaimNextPRWorkflow(states []string, leaseOwner string, leaseTTL time.Duration, nowMs int64) (PRWorkflow, bool, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if len(states) == 0 {
		return PRWorkflow{}, false, nil
	}
	if leaseTTL <= 0 {
		leaseTTL = 5 * time.Minute
	}
	placeholders := make([]string, len(states))
	args := make([]any, 0, len(states)+3)
	for i, st := range states {
		placeholders[i] = "?"
		args = append(args, st)
	}
	args = append(args, nowMs, leaseOwner, nowMs+leaseTTL.Milliseconds(), nowMs)

	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return PRWorkflow{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var wfID string
	q := `SELECT workflow_id FROM pr_workflows
		  WHERE state IN (` + strings.Join(placeholders, ", ") + `)
		    AND (lease_expires_at_ms = 0 OR lease_expires_at_ms <= ?)
		  ORDER BY created_at_ms ASC, workflow_id ASC LIMIT 1`
	if err = tx.QueryRow(q, args[:len(states)+1]...).Scan(&wfID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PRWorkflow{}, false, nil
		}
		return PRWorkflow{}, false, err
	}
	if _, err = tx.Exec(
		`UPDATE pr_workflows
		 SET fencing_token = fencing_token + 1, lease_owner = ?, lease_expires_at_ms = ?, last_heartbeat_at_ms = ?, updated_at_ms = ?
		 WHERE workflow_id = ?`,
		leaseOwner, nowMs+leaseTTL.Milliseconds(), nowMs, nowMs, wfID,
	); err != nil {
		return PRWorkflow{}, false, err
	}
	wf, err := getPRWorkflowByIDTx(tx, wfID)
	if err != nil {
		return PRWorkflow{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return PRWorkflow{}, false, err
	}
	return wf, true, nil
}

// ClaimNextShippablePRWorkflow claims the earliest APPROVED_QUEUED workflow whose repository does
// NOT currently hold an unexpired repo_exclusive_locks row. Skipping locked repos in SQL prevents
// a long-running Mode B1 CI wait or emergency rollback on repo A from starving repo B and avoids
// repetitive claim+release write-transaction churn on contended locks.
func (s *Store) ClaimNextShippablePRWorkflow(leaseOwner string, leaseTTL time.Duration, nowMs int64) (PRWorkflow, bool, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if leaseTTL <= 0 {
		leaseTTL = 5 * time.Minute
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return PRWorkflow{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var wfID string
	err = tx.QueryRow(
		`SELECT workflow_id FROM pr_workflows
		 WHERE state = ?
		   AND (lease_expires_at_ms = 0 OR lease_expires_at_ms <= ?)
		   AND NOT EXISTS (
		     SELECT 1 FROM repo_exclusive_locks l
		     WHERE l.repo_id = pr_workflows.repo_id AND l.expires_at_ms > ?
		   )
		 ORDER BY created_at_ms ASC, workflow_id ASC LIMIT 1`,
		PRStateApprovedQueued, nowMs, nowMs,
	).Scan(&wfID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return PRWorkflow{}, false, nil
		}
		return PRWorkflow{}, false, err
	}
	if _, err = tx.Exec(
		`UPDATE pr_workflows
		 SET fencing_token = fencing_token + 1, lease_owner = ?, lease_expires_at_ms = ?, last_heartbeat_at_ms = ?, updated_at_ms = ?
		 WHERE workflow_id = ?`,
		leaseOwner, nowMs+leaseTTL.Milliseconds(), nowMs, nowMs, wfID,
	); err != nil {
		return PRWorkflow{}, false, err
	}
	wf, err := getPRWorkflowByIDTx(tx, wfID)
	if err != nil {
		return PRWorkflow{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return PRWorkflow{}, false, err
	}
	return wf, true, nil
}

// HeartbeatPRWorkflow renews a claimed workflow lease only when the fencing token still matches.
func (s *Store) HeartbeatPRWorkflow(wfID string, fencingToken int64, leaseTTL time.Duration, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if leaseTTL <= 0 {
		leaseTTL = 5 * time.Minute
	}
	res, err := s.writer.Exec(
		`UPDATE pr_workflows SET lease_expires_at_ms = ?, last_heartbeat_at_ms = ?, updated_at_ms = ?
		 WHERE workflow_id = ? AND fencing_token = ?`,
		nowMs+leaseTTL.Milliseconds(), nowMs, nowMs, wfID, fencingToken,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrFencingTokenMismatch
	}
	return nil
}

// ReleasePRWorkflowLease clears the lease on a claimed workflow when its fencing token still matches
// (e.g. when a per-repo exclusive lock is busy and the workflow should remain immediately retryable).
func (s *Store) ReleasePRWorkflowLease(wfID string, fencingToken int64) error {
	res, err := s.writer.Exec(
		`UPDATE pr_workflows SET lease_owner = '', lease_expires_at_ms = 0, updated_at_ms = ?
		 WHERE workflow_id = ? AND fencing_token = ?`,
		time.Now().UnixMilli(), wfID, fencingToken,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrFencingTokenMismatch
	}
	return nil
}

// ListPRWorkflowsDueForTopicClose returns workflows whose Forum Topic 24h auto-close deadline has elapsed.
func (s *Store) ListPRWorkflowsDueForTopicClose(nowMs int64, limit int) ([]PRWorkflow, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.reader.Query(
		prWorkflowSelectCols+` WHERE tg_thread_id > 0 AND topic_close_due_ms > 0 AND topic_close_due_ms <= ?
		  AND state IN ('DEPLOYED','COMPLETED','REJECTED','CLOSED_UPSTREAM')
		  ORDER BY topic_close_due_ms ASC LIMIT ?`, nowMs, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PRWorkflow
	for rows.Next() {
		wf, scanErr := scanPRWorkflow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, wf)
	}
	return out, rows.Err()
}

// MarkPRWorkflowTopicClosed clears the topic close deadline so the sweep does not repeat.
func (s *Store) MarkPRWorkflowTopicClosed(wfID string, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	res, err := s.writer.Exec(
		`UPDATE pr_workflows SET topic_close_due_ms = 0, updated_at_ms = ? WHERE workflow_id = ?`,
		nowMs, wfID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

const pendingPromptSelectCols = `SELECT prompt_id, tg_chat_id, tg_thread_id, tg_user_id, prompt_msg_id, target_kind, target_id,
	        expected_rev, expected_head_sha, status, expires_at_ms, created_at_ms FROM pending_prompts`

// FindActivePendingPromptByReply finds the newest still-PENDING, non-expired prompt for a chat/user/message reply.
func (s *Store) FindActivePendingPromptByReply(chatID string, userID, promptMsgID, nowMs int64) (PendingPrompt, error) {
	return scanPendingPrompt(s.reader.QueryRow(
		pendingPromptSelectCols+` WHERE tg_chat_id = ? AND tg_user_id = ? AND prompt_msg_id = ?
		   AND status = ? AND (expires_at_ms = 0 OR expires_at_ms > ?)
		   ORDER BY created_at_ms DESC, prompt_id DESC LIMIT 1`,
		chatID, userID, promptMsgID, PRPromptStatusPending, nowMs,
	))
}

// FindActivePendingPromptByThread finds the newest still-PENDING, non-expired prompt for a chat/user/thread.
func (s *Store) FindActivePendingPromptByThread(chatID string, userID, threadID, nowMs int64) (PendingPrompt, error) {
	return scanPendingPrompt(s.reader.QueryRow(
		pendingPromptSelectCols+` WHERE tg_chat_id = ? AND tg_user_id = ? AND tg_thread_id = ?
		   AND status = ? AND (expires_at_ms = 0 OR expires_at_ms > ?)
		   ORDER BY created_at_ms DESC, prompt_id DESC LIMIT 1`,
		chatID, userID, threadID, PRPromptStatusPending, nowMs,
	))
}

// ListPRWorkflows lists workflows ordered by most recently updated, optionally filtered by state.
func (s *Store) ListPRWorkflows(state string, limit int) ([]PRWorkflow, error) {
	if limit <= 0 {
		limit = 50
	}
	var (
		rows *sql.Rows
		err  error
	)
	if st := strings.TrimSpace(state); st != "" && st != "ALL" {
		rows, err = s.reader.Query(prWorkflowSelectCols+` WHERE state = ? ORDER BY updated_at_ms DESC LIMIT ?`, st, limit)
	} else {
		rows, err = s.reader.Query(prWorkflowSelectCols+` ORDER BY updated_at_ms DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PRWorkflow
	for rows.Next() {
		wf, err := scanPRWorkflow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, wf)
	}
	return out, nil
}

// ListActivePRWorktreeBasenames returns the basenames of audit worktrees belonging to non-terminal
// PR workflows for repoID, so ReconcileOrphans never prunes an in-flight PR audit worktree.
func (s *Store) ListActivePRWorktreeBasenames(repoID string) (map[string]bool, error) {
	rows, err := s.reader.Query(
		`SELECT audit_worktree_path FROM pr_workflows
		 WHERE repo_id = ? AND audit_worktree_path != ''
		   AND state NOT IN ('BLOCKED_PROTECTED_PATH', 'REJECTED', 'CLOSED_UPSTREAM', 'COMPLETED', 'FAILED')`,
		repoID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	active := make(map[string]bool)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		base := filepath.Base(p)
		if base != "" && base != "." && base != string(filepath.Separator) {
			active[base] = true
		}
	}
	return active, nil
}

// ApplyPRDecisionCAS applies a deterministic decision transition guarded by BOTH rev and pr_head_sha.
// A workflow in BLOCKED_PROTECTED_PATH may ONLY transition to REJECTED or CLOSED_UPSTREAM.
func (s *Store) ApplyPRDecisionCAS(wfID string, expectedRev int, expectedHeadSHA string, nextState string, approvedHeadSHA string, waiverJSON string, proposedSemver string, nowMs int64) (PRWorkflow, error) {
	return s.ApplyPRDecisionCASWithGuard(wfID, expectedRev, expectedHeadSHA, nextState, approvedHeadSHA, waiverJSON, proposedSemver, nowMs, nil)
}

// ApplyPRDecisionCASWithGuard re-reads the current PRWorkflow inside the SAME BEGIN IMMEDIATE
// writer transaction as the CAS update, then runs guard(cur) before any state mutation. This
// eliminates the TOCTOU window between a caller reading workflow state and applying a decision.
// A nil guard preserves the exact behavior of ApplyPRDecisionCAS.
func (s *Store) ApplyPRDecisionCASWithGuard(wfID string, expectedRev int, expectedHeadSHA string, nextState string, approvedHeadSHA string, waiverJSON string, proposedSemver string, nowMs int64, guard func(cur PRWorkflow) error) (PRWorkflow, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	nextState = strings.TrimSpace(nextState)
	if nextState == "" {
		return PRWorkflow{}, errors.New("next state must not be empty")
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return PRWorkflow{}, err
	}
	defer func() { _ = tx.Rollback() }()

	wf, err := getPRWorkflowByIDTx(tx, wfID)
	if err != nil {
		return PRWorkflow{}, err
	}
	if wf.Rev != expectedRev || wf.PRHeadSHA != expectedHeadSHA {
		return PRWorkflow{}, ErrPRWorkflowCASConflict
	}
	if guard != nil {
		if err := guard(wf); err != nil {
			return PRWorkflow{}, err
		}
	}
	if wf.State == PRStateBlockedProtected && nextState != PRStateRejected && nextState != PRStateClosedUpstream {
		return PRWorkflow{}, ErrPRWorkflowProtectedPathLocked
	}
	if isPRWorkflowFinalState(wf.State) {
		return PRWorkflow{}, ErrPRWorkflowTerminalLocked
	}
	waiver := wf.WaiverDecisionJSON
	if strings.TrimSpace(waiverJSON) != "" {
		waiver = waiverJSON
	}
	semver := wf.ProposedSemver
	if strings.TrimSpace(proposedSemver) != "" {
		semver = proposedSemver
	}
	// Entering any terminal/locked state (including pk -> BLOCKED) immediately invalidates
	// all in-flight worker tokens.
	fencingBump := 0
	if isPRWorkflowTerminalState(nextState) || nextState == PRStateBlocked {
		fencingBump = 1
	}
	res, err := tx.Exec(
		`UPDATE pr_workflows
		 SET state = ?, approved_head_sha = ?, waiver_decision_json = ?, proposed_semver = ?,
		     rev = rev + 1, fencing_token = fencing_token + ?, updated_at_ms = ?
		 WHERE workflow_id = ? AND rev = ?`,
		nextState, approvedHeadSHA, waiver, semver, fencingBump, nowMs, wfID, expectedRev,
	)
	if err != nil {
		return PRWorkflow{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return PRWorkflow{}, ErrPRWorkflowCASConflict
	}
	updated, err := getPRWorkflowByIDTx(tx, wfID)
	if err != nil {
		return PRWorkflow{}, err
	}
	if err = tx.Commit(); err != nil {
		return PRWorkflow{}, err
	}
	return updated, nil
}

// TransitionPRWorkflowFenced mutates a workflow state only when the caller holds the current fencing token.
func (s *Store) TransitionPRWorkflowFenced(wfID string, fencingToken int64, nextState string, failureReason string, nowMs int64) (PRWorkflow, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	nextState = strings.TrimSpace(nextState)
	if nextState == "" {
		return PRWorkflow{}, errors.New("next state must not be empty")
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return PRWorkflow{}, err
	}
	defer func() { _ = tx.Rollback() }()
	cur, err := getPRWorkflowByIDTx(tx, wfID)
	if err != nil {
		return PRWorkflow{}, err
	}
	if cur.FencingToken != fencingToken {
		return PRWorkflow{}, ErrFencingTokenMismatch
	}
	if cur.State == PRStateBlockedProtected && nextState != PRStateRejected && nextState != PRStateClosedUpstream {
		return PRWorkflow{}, ErrPRWorkflowProtectedPathLocked
	}
	if isPRWorkflowFinalState(cur.State) {
		return PRWorkflow{}, ErrPRWorkflowTerminalLocked
	}
	// Entering any terminal/locked state (including pk -> BLOCKED) immediately invalidates
	// all in-flight worker tokens.
	fencingBump := 0
	if isPRWorkflowTerminalState(nextState) || nextState == PRStateBlocked {
		fencingBump = 1
	}
	res, err := tx.Exec(
		`UPDATE pr_workflows
		 SET state = ?,
		     failure_reason = CASE WHEN ? != '' THEN ? ELSE failure_reason END,
		     rev = rev + 1,
		     fencing_token = fencing_token + ?,
		     updated_at_ms = ?
		 WHERE workflow_id = ? AND fencing_token = ?`,
		nextState, failureReason, failureReason, fencingBump, nowMs, wfID, fencingToken,
	)
	if err != nil {
		return PRWorkflow{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return PRWorkflow{}, ErrFencingTokenMismatch
	}
	updated, err := getPRWorkflowByIDTx(tx, wfID)
	if err != nil {
		return PRWorkflow{}, err
	}
	if err = tx.Commit(); err != nil {
		return PRWorkflow{}, err
	}
	return updated, nil
}

// RecoverOrphanPRWorkflows recovers lease-bearing PR workflows whose lease belongs to a previous
// daemon boot_uuid or has expired, resetting them to DISCOVERED with a bumped fencing token.
func (s *Store) RecoverOrphanPRWorkflows(currentBootUUID string, nowMs int64) ([]string, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		`SELECT workflow_id, state, lease_owner, lease_expires_at_ms, fencing_token
		 FROM pr_workflows
		 WHERE lease_owner != '' AND state IN ('PREPARING_WORKTREE', 'PRE_GATE_CHECK', 'AUDITING', 'REFINING', 'APPROVED_QUEUED')`,
	)
	if err != nil {
		return nil, err
	}
	type orphanWF struct {
		workflowID   string
		owner        string
		expiresAt    int64
		fencingToken int64
	}
	var targets []orphanWF
	for rows.Next() {
		var id, state, owner string
		var expires, fencingToken int64
		if scanErr := rows.Scan(&id, &state, &owner, &expires, &fencingToken); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		ownerBoot := extractBootUUIDFromOwner(owner)
		fromOldBoot := currentBootUUID != "" && owner != "" && ownerBoot != "" && ownerBoot != currentBootUUID
		// A zero lease_expires_at_ms means no lease deadline was set; never treat it as expired.
		expired := expires > 0 && expires <= nowMs
		if fromOldBoot || expired {
			targets = append(targets, orphanWF{workflowID: id, owner: owner, expiresAt: expires, fencingToken: fencingToken})
		}
	}
	_ = rows.Close()

	var recovered []string
	for _, t := range targets {
		res, execErr := tx.Exec(
			`UPDATE pr_workflows
			 SET state = ?, lease_owner = '', lease_expires_at_ms = 0, fencing_token = fencing_token + 1, updated_at_ms = ?
			 WHERE workflow_id = ? AND fencing_token = ? AND lease_owner = ?`,
			PRStateDiscovered, nowMs, t.workflowID, t.fencingToken, t.owner,
		)
		if execErr != nil {
			return nil, execErr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			recovered = append(recovered, t.workflowID)
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return recovered, nil
}

// AcquireRepoExclusiveLock acquires the per-repo merge/release/deploy mutex.
// Expired leases are safely taken over with a monotonically increasing fencing token.
func (s *Store) AcquireRepoExclusiveLock(repoID, workflowID, operation, holderBootUUID string, ttl time.Duration, nowMs int64) (int64, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if strings.TrimSpace(repoID) == "" {
		return 0, errors.New("repo_id is required")
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	expiresAt := nowMs + ttl.Milliseconds()

	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var holderWorkflow, holderOp, holderBoot string
	var token, expires int64
	err = tx.QueryRow(
		`SELECT workflow_id, operation, holder_boot_uuid, fencing_token, expires_at_ms FROM repo_exclusive_locks WHERE repo_id = ?`,
		repoID,
	).Scan(&holderWorkflow, &holderOp, &holderBoot, &token, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err = tx.Exec(
			`INSERT INTO repo_exclusive_locks(repo_id, workflow_id, operation, holder_boot_uuid, fencing_token, acquired_at_ms, expires_at_ms)
			 VALUES (?, ?, ?, ?, 1, ?, ?)`,
			repoID, workflowID, operation, holderBootUUID, nowMs, expiresAt,
		); err != nil {
			return 0, err
		}
		if err = tx.Commit(); err != nil {
			return 0, err
		}
		return 1, nil
	}
	if err != nil {
		return 0, err
	}

	if expires > nowMs {
		// Only the exact same workflow, operation, and invocation holder ID may refresh the lease.
		// A different operation (e.g. pd rollback vs ship) or different invocation must get ErrRepoLockHeld.
		if holderWorkflow != workflowID || holderOp != operation || holderBoot != holderBootUUID {
			return 0, ErrRepoLockHeld
		}
		if _, err = tx.Exec(
			`UPDATE repo_exclusive_locks SET operation = ?, holder_boot_uuid = ?, expires_at_ms = ? WHERE repo_id = ? AND fencing_token = ?`,
			operation, holderBootUUID, expiresAt, repoID, token,
		); err != nil {
			return 0, err
		}
		if err = tx.Commit(); err != nil {
			return 0, err
		}
		return token, nil
	}

	// Expired lease takeover (or same workflow re-acquiring after expiry): bump fencing token.
	newToken := token + 1
	if _, err = tx.Exec(
		`UPDATE repo_exclusive_locks
		 SET workflow_id = ?, operation = ?, holder_boot_uuid = ?, fencing_token = ?, acquired_at_ms = ?, expires_at_ms = ?
		 WHERE repo_id = ?`,
		workflowID, operation, holderBootUUID, newToken, nowMs, expiresAt, repoID,
	); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return newToken, nil
}

// HeartbeatRepoExclusiveLock renews a held lock only when the fencing token still matches.
func (s *Store) HeartbeatRepoExclusiveLock(repoID, workflowID string, fencingToken int64, ttl time.Duration, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`UPDATE repo_exclusive_locks SET expires_at_ms = ? WHERE repo_id = ? AND workflow_id = ? AND fencing_token = ?`,
		nowMs+ttl.Milliseconds(), repoID, workflowID, fencingToken,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrFencingTokenMismatch
	}
	return tx.Commit()
}

// ReleaseRepoExclusiveLock releases a lock only when the fencing token matches (rejects stale releases).
// The row is kept as a released tombstone (expires_at_ms=0) so fencing_token stays monotonic across releases.
func (s *Store) ReleaseRepoExclusiveLock(repoID, workflowID string, fencingToken int64) error {
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`UPDATE repo_exclusive_locks
		 SET workflow_id = '', operation = '', holder_boot_uuid = '', expires_at_ms = 0
		 WHERE repo_id = ? AND workflow_id = ? AND fencing_token = ? AND expires_at_ms > 0`,
		repoID, workflowID, fencingToken,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrFencingTokenMismatch
	}
	return tx.Commit()
}

func scanPendingPrompt(s rowScanner) (PendingPrompt, error) {
	var p PendingPrompt
	err := s.Scan(
		&p.PromptID, &p.TGChatID, &p.TGThreadID, &p.TGUserID, &p.PromptMsgID, &p.TargetKind, &p.TargetID,
		&p.ExpectedRev, &p.ExpectedHeadSHA, &p.Status, &p.ExpiresAtMs, &p.CreatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PendingPrompt{}, ErrNotFound
	}
	return p, err
}

// CreatePendingPrompt persists a ForceReply / topic-scoped pending prompt context.
func (s *Store) CreatePendingPrompt(p PendingPrompt, nowMs int64) (PendingPrompt, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if strings.TrimSpace(p.PromptID) == "" {
		p.PromptID = NewID("prm")
	}
	if strings.TrimSpace(p.Status) == "" {
		p.Status = PRPromptStatusPending
	}
	if p.CreatedAtMs <= 0 {
		p.CreatedAtMs = nowMs
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return PendingPrompt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if p.Status == PRPromptStatusPending {
		// Supersede any prior unconsumed PENDING prompt for the same target before inserting a new one.
		if _, err = tx.Exec(
			`UPDATE pending_prompts SET status = ? WHERE target_kind = ? AND target_id = ? AND status = ?`,
			PRPromptStatusSuperseded, p.TargetKind, p.TargetID, PRPromptStatusPending,
		); err != nil {
			return PendingPrompt{}, err
		}
	}
	if _, err = tx.Exec(
		`INSERT INTO pending_prompts(prompt_id, tg_chat_id, tg_thread_id, tg_user_id, prompt_msg_id, target_kind, target_id,
			expected_rev, expected_head_sha, status, expires_at_ms, created_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.PromptID, p.TGChatID, p.TGThreadID, p.TGUserID, p.PromptMsgID, p.TargetKind, p.TargetID,
		p.ExpectedRev, p.ExpectedHeadSHA, p.Status, p.ExpiresAtMs, p.CreatedAtMs,
	); err != nil {
		return PendingPrompt{}, err
	}
	if err = tx.Commit(); err != nil {
		return PendingPrompt{}, err
	}
	return p, nil
}

// ConsumePendingPrompt atomically transitions a PENDING prompt to CONSUMED (rejecting expired/inactive prompts).
func (s *Store) ConsumePendingPrompt(promptID string, nowMs int64) (PendingPrompt, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return PendingPrompt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	p, err := scanPendingPrompt(tx.QueryRow(
		`SELECT prompt_id, tg_chat_id, tg_thread_id, tg_user_id, prompt_msg_id, target_kind, target_id,
		        expected_rev, expected_head_sha, status, expires_at_ms, created_at_ms
		 FROM pending_prompts WHERE prompt_id = ?`, promptID,
	))
	if err != nil {
		return PendingPrompt{}, err
	}
	if p.Status != PRPromptStatusPending {
		return PendingPrompt{}, ErrPromptNotActive
	}
	if p.ExpiresAtMs > 0 && p.ExpiresAtMs <= nowMs {
		_, _ = tx.Exec(`UPDATE pending_prompts SET status = ? WHERE prompt_id = ? AND status = ?`, PRPromptStatusExpired, promptID, PRPromptStatusPending)
		_ = tx.Commit()
		return PendingPrompt{}, ErrPromptNotActive
	}
	res, err := tx.Exec(`UPDATE pending_prompts SET status = ? WHERE prompt_id = ? AND status = ?`, PRPromptStatusConsumed, promptID, PRPromptStatusPending)
	if err != nil {
		return PendingPrompt{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return PendingPrompt{}, ErrPromptNotActive
	}
	p.Status = PRPromptStatusConsumed
	if err = tx.Commit(); err != nil {
		return PendingPrompt{}, err
	}
	return p, nil
}

// SupersedePromptsForTarget marks all PENDING prompts for a target as SUPERSEDED.
func (s *Store) SupersedePromptsForTarget(targetKind, targetID string, _ int64) (int64, error) {
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(
		`UPDATE pending_prompts SET status = ? WHERE target_kind = ? AND target_id = ? AND status = ?`,
		PRPromptStatusSuperseded, targetKind, targetID, PRPromptStatusPending,
	)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

func scanReleaseRecord(s rowScanner) (ReleaseRecord, error) {
	var r ReleaseRecord
	err := s.Scan(
		&r.ReleaseID, &r.WorkflowID, &r.RepoID, &r.AdapterMode, &r.PrevVersion, &r.NextVersion, &r.TagName,
		&r.MergeCommitSHA, &r.ReleaseCommitSHA, &r.State, &r.ReleaseURL, &r.AssetsSHA256JSON, &r.ErrorDetail,
		&r.CreatedAtMs, &r.UpdatedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ReleaseRecord{}, ErrNotFound
	}
	return r, err
}

// UpsertReleaseRecord creates or updates an idempotent release ledger row.
func (s *Store) UpsertReleaseRecord(rec ReleaseRecord, nowMs int64) (ReleaseRecord, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if strings.TrimSpace(rec.ReleaseID) == "" {
		rec.ReleaseID = NewID("rel")
	}
	if strings.TrimSpace(rec.State) == "" {
		rec.State = PRReleaseStatePlanned
	}
	if rec.CreatedAtMs <= 0 {
		rec.CreatedAtMs = nowMs
	}
	rec.UpdatedAtMs = nowMs
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return ReleaseRecord{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec(
		`INSERT INTO release_records(release_id, workflow_id, repo_id, adapter_mode, prev_version, next_version, tag_name,
			merge_commit_sha, release_commit_sha, state, release_url, assets_sha256_json, error_detail, created_at_ms, updated_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(release_id) DO UPDATE SET
		   workflow_id = excluded.workflow_id,
		   repo_id = excluded.repo_id,
		   adapter_mode = excluded.adapter_mode,
		   prev_version = excluded.prev_version,
		   next_version = excluded.next_version,
		   tag_name = excluded.tag_name,
		   merge_commit_sha = excluded.merge_commit_sha,
		   release_commit_sha = excluded.release_commit_sha,
		   state = excluded.state,
		   release_url = excluded.release_url,
		   assets_sha256_json = excluded.assets_sha256_json,
		   error_detail = excluded.error_detail,
		   updated_at_ms = excluded.updated_at_ms`,
		rec.ReleaseID, rec.WorkflowID, rec.RepoID, rec.AdapterMode, rec.PrevVersion, rec.NextVersion, rec.TagName,
		rec.MergeCommitSHA, rec.ReleaseCommitSHA, rec.State, rec.ReleaseURL, rec.AssetsSHA256JSON, rec.ErrorDetail,
		rec.CreatedAtMs, rec.UpdatedAtMs,
	); err != nil {
		return ReleaseRecord{}, err
	}
	saved, err := scanReleaseRecord(tx.QueryRow(
		`SELECT release_id, workflow_id, repo_id, adapter_mode, prev_version, next_version, tag_name,
		        merge_commit_sha, release_commit_sha, state, release_url, assets_sha256_json, error_detail,
		        created_at_ms, updated_at_ms FROM release_records WHERE release_id = ?`, rec.ReleaseID,
	))
	if err != nil {
		return ReleaseRecord{}, err
	}
	if err = tx.Commit(); err != nil {
		return ReleaseRecord{}, err
	}
	return saved, nil
}

// GetReleaseRecord fetches a release ledger row by ID.

// GetReleaseRecord fetches a release ledger row by ID.
func (s *Store) GetReleaseRecord(releaseID string) (ReleaseRecord, error) {
	return scanReleaseRecord(s.reader.QueryRow(
		`SELECT release_id, workflow_id, repo_id, adapter_mode, prev_version, next_version, tag_name,
		        merge_commit_sha, release_commit_sha, state, release_url, assets_sha256_json, error_detail,
		        created_at_ms, updated_at_ms FROM release_records WHERE release_id = ?`, releaseID,
	))
}

const deploySnapshotSelectCols = `SELECT snapshot_id, workflow_id, release_id, repo_id, strategy, state,
	pre_deploy_ref_sha, target_ref_sha, expected_version, targets_backup_json, swap_epoch_sec, pre_restarts,
	health_report_json, rollback_report_json, started_at_ms, completed_at_ms FROM deploy_snapshots`

func scanDeploySnapshot(s rowScanner) (DeploySnapshot, error) {
	var d DeploySnapshot
	err := s.Scan(
		&d.SnapshotID, &d.WorkflowID, &d.ReleaseID, &d.RepoID, &d.Strategy, &d.State,
		&d.PreDeployRefSHA, &d.TargetRefSHA, &d.ExpectedVersion, &d.TargetsBackupJSON, &d.SwapEpochSec,
		&d.PreRestarts, &d.HealthReportJSON, &d.RollbackReportJSON, &d.StartedAtMs, &d.CompletedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return DeploySnapshot{}, ErrNotFound
	}
	return d, err
}

// CreateDeploySnapshot inserts a new deploy snapshot ledger row.
func (s *Store) CreateDeploySnapshot(snap DeploySnapshot, nowMs int64) (DeploySnapshot, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if strings.TrimSpace(snap.SnapshotID) == "" {
		snap.SnapshotID = NewID("dep")
	}
	if strings.TrimSpace(snap.State) == "" {
		snap.State = defaultDeploySnapshotState
	}
	if snap.StartedAtMs <= 0 {
		snap.StartedAtMs = nowMs
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return DeploySnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec(
		`INSERT INTO deploy_snapshots(snapshot_id, workflow_id, release_id, repo_id, strategy, state,
			pre_deploy_ref_sha, target_ref_sha, expected_version, targets_backup_json, swap_epoch_sec, pre_restarts,
			health_report_json, rollback_report_json, started_at_ms, completed_at_ms)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		snap.SnapshotID, snap.WorkflowID, snap.ReleaseID, snap.RepoID, snap.Strategy, snap.State,
		snap.PreDeployRefSHA, snap.TargetRefSHA, snap.ExpectedVersion, snap.TargetsBackupJSON, snap.SwapEpochSec,
		snap.PreRestarts, snap.HealthReportJSON, snap.RollbackReportJSON, snap.StartedAtMs, snap.CompletedAtMs,
	); err != nil {
		return DeploySnapshot{}, err
	}
	saved, err := scanDeploySnapshot(tx.QueryRow(deploySnapshotSelectCols+` WHERE snapshot_id = ?`, snap.SnapshotID))
	if err != nil {
		return DeploySnapshot{}, err
	}
	if err = tx.Commit(); err != nil {
		return DeploySnapshot{}, err
	}
	return saved, nil
}

// UpdateDeploySnapshot merges non-zero fields from snap into the persisted snapshot row.
func (s *Store) UpdateDeploySnapshot(snap DeploySnapshot, nowMs int64) (DeploySnapshot, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if strings.TrimSpace(snap.SnapshotID) == "" {
		return DeploySnapshot{}, errors.New("snapshot_id is required")
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return DeploySnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := scanDeploySnapshot(tx.QueryRow(deploySnapshotSelectCols+` WHERE snapshot_id = ?`, snap.SnapshotID))
	if err != nil {
		return DeploySnapshot{}, err
	}
	merged := existing
	if strings.TrimSpace(snap.WorkflowID) != "" {
		merged.WorkflowID = snap.WorkflowID
	}
	if strings.TrimSpace(snap.ReleaseID) != "" {
		merged.ReleaseID = snap.ReleaseID
	}
	if strings.TrimSpace(snap.RepoID) != "" {
		merged.RepoID = snap.RepoID
	}
	if strings.TrimSpace(snap.Strategy) != "" {
		merged.Strategy = snap.Strategy
	}
	if strings.TrimSpace(snap.State) != "" {
		merged.State = snap.State
	}
	if strings.TrimSpace(snap.PreDeployRefSHA) != "" {
		merged.PreDeployRefSHA = snap.PreDeployRefSHA
	}
	if strings.TrimSpace(snap.TargetRefSHA) != "" {
		merged.TargetRefSHA = snap.TargetRefSHA
	}
	if strings.TrimSpace(snap.ExpectedVersion) != "" {
		merged.ExpectedVersion = snap.ExpectedVersion
	}
	if strings.TrimSpace(snap.TargetsBackupJSON) != "" {
		merged.TargetsBackupJSON = snap.TargetsBackupJSON
	}
	if snap.SwapEpochSec > 0 {
		merged.SwapEpochSec = snap.SwapEpochSec
	}
	if snap.PreRestarts > 0 {
		merged.PreRestarts = snap.PreRestarts
	}
	if strings.TrimSpace(snap.HealthReportJSON) != "" {
		merged.HealthReportJSON = snap.HealthReportJSON
	}
	if strings.TrimSpace(snap.RollbackReportJSON) != "" {
		merged.RollbackReportJSON = snap.RollbackReportJSON
	}
	if snap.StartedAtMs > 0 {
		merged.StartedAtMs = snap.StartedAtMs
	}
	if snap.CompletedAtMs > 0 {
		merged.CompletedAtMs = snap.CompletedAtMs
	}
	if _, err = tx.Exec(
		`UPDATE deploy_snapshots
		 SET workflow_id = ?, release_id = ?, repo_id = ?, strategy = ?, state = ?, pre_deploy_ref_sha = ?,
		     target_ref_sha = ?, expected_version = ?, targets_backup_json = ?, swap_epoch_sec = ?, pre_restarts = ?,
		     health_report_json = ?, rollback_report_json = ?, started_at_ms = ?, completed_at_ms = ?
		 WHERE snapshot_id = ?`,
		merged.WorkflowID, merged.ReleaseID, merged.RepoID, merged.Strategy, merged.State, merged.PreDeployRefSHA,
		merged.TargetRefSHA, merged.ExpectedVersion, merged.TargetsBackupJSON, merged.SwapEpochSec, merged.PreRestarts,
		merged.HealthReportJSON, merged.RollbackReportJSON, merged.StartedAtMs, merged.CompletedAtMs, merged.SnapshotID,
	); err != nil {
		return DeploySnapshot{}, err
	}
	saved, err := scanDeploySnapshot(tx.QueryRow(deploySnapshotSelectCols+` WHERE snapshot_id = ?`, merged.SnapshotID))
	if err != nil {
		return DeploySnapshot{}, err
	}
	if err = tx.Commit(); err != nil {
		return DeploySnapshot{}, err
	}
	return saved, nil
}

// ListIncompleteDeploySnapshots lists deploy snapshots that have not reached a clean terminal state.
func (s *Store) ListIncompleteDeploySnapshots(limit int) ([]DeploySnapshot, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.reader.Query(
		deploySnapshotSelectCols+` WHERE state NOT IN (?, ?) ORDER BY started_at_ms ASC LIMIT ?`,
		PRDeployStateSucceeded, PRDeployStateRolledBack, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeploySnapshot
	for rows.Next() {
		d, err := scanDeploySnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

// RecoverStuckShippingPRWorkflows converges PR workflows left in MERGING/RELEASING/DEPLOYING
// after a daemon crash or shutdown:
//   - MERGING with NO pushed/published/verified release record is safely requeued to APPROVED_QUEUED;
//   - RELEASING/DEPLOYING (or MERGING after remote push) is parked in BLOCKED with an explicit
//     reason so it never silently stalls forever and BootRecover can alert the operator.
func (s *Store) RecoverStuckShippingPRWorkflows(bootUUID string, nowMs int64) (requeued []PRWorkflow, blocked []PRWorkflow, err error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	tx, err := s.writer.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(
		prWorkflowSelectCols+` WHERE state IN (?, ?, ?) ORDER BY created_at_ms ASC`,
		PRStateMerging, PRStateReleasing, PRStateDeploying,
	)
	if err != nil {
		return nil, nil, err
	}
	var candidates []PRWorkflow
	for rows.Next() {
		wf, sErr := scanPRWorkflow(rows)
		if sErr != nil {
			_ = rows.Close()
			return nil, nil, sErr
		}
		candidates = append(candidates, wf)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}

	for _, wf := range candidates {
		ownerBoot := extractBootUUIDFromOwner(wf.LeaseOwner)
		if ownerBoot != "" && ownerBoot == bootUUID && wf.LeaseExpiresAtMs > nowMs {
			continue
		}
		var pushedCount int
		_ = tx.QueryRow(
			`SELECT COUNT(1) FROM release_records WHERE workflow_id = ? AND state IN (?, ?, ?)`,
			wf.WorkflowID, PRReleaseStatePushed, PRReleaseStatePublished, PRReleaseStateVerified,
		).Scan(&pushedCount)

		if wf.State == PRStateMerging && pushedCount == 0 {
			if _, err := tx.Exec(
				`UPDATE pr_workflows
				 SET state = ?, fencing_token = fencing_token + 1, rev = rev + 1,
				     lease_owner = '', lease_expires_at_ms = 0, last_heartbeat_at_ms = 0, updated_at_ms = ?
				 WHERE workflow_id = ?`,
				PRStateApprovedQueued, nowMs, wf.WorkflowID,
			); err != nil {
				return nil, nil, err
			}
			if updated, gErr := getPRWorkflowByIDTx(tx, wf.WorkflowID); gErr == nil {
				requeued = append(requeued, updated)
			}
			continue
		}
		reason := fmt.Sprintf("interrupted during %s across daemon restart; inspect release/deploy ledger before retrying", wf.State)
		if _, err := tx.Exec(
			`UPDATE pr_workflows
			 SET state = ?, failure_reason = ?, fencing_token = fencing_token + 1, rev = rev + 1,
			     lease_owner = '', lease_expires_at_ms = 0, last_heartbeat_at_ms = 0, updated_at_ms = ?
			 WHERE workflow_id = ?`,
			PRStateBlocked, reason, nowMs, wf.WorkflowID,
		); err != nil {
			return nil, nil, err
		}
		if updated, gErr := getPRWorkflowByIDTx(tx, wf.WorkflowID); gErr == nil {
			blocked = append(blocked, updated)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return requeued, blocked, nil
}

// GetDeploySnapshot fetches one deploy snapshot ledger row by snapshot_id.
func (s *Store) GetDeploySnapshot(snapshotID string) (DeploySnapshot, error) {
	return scanDeploySnapshot(s.reader.QueryRow(deploySnapshotSelectCols+` WHERE snapshot_id = ?`, snapshotID))
}

// GetLatestDeploySnapshotByWorkflow fetches the most recent deploy snapshot for a workflow,
// optionally restricted to a specific state (empty matches any state).
func (s *Store) GetLatestDeploySnapshotByWorkflow(workflowID, state string) (DeploySnapshot, error) {
	if strings.TrimSpace(state) != "" {
		return scanDeploySnapshot(s.reader.QueryRow(
			deploySnapshotSelectCols+` WHERE workflow_id = ? AND state = ? ORDER BY started_at_ms DESC, rowid DESC LIMIT 1`,
			workflowID, state,
		))
	}
	return scanDeploySnapshot(s.reader.QueryRow(
		deploySnapshotSelectCols+` WHERE workflow_id = ? ORDER BY started_at_ms DESC, rowid DESC LIMIT 1`,
		workflowID,
	))
}

// GetLatestRestorableDeploySnapshotByWorkflow fetches the most recent deploy snapshot for a
// workflow that has mutated the host and can still be rolled back (prefers SUCCEEDED, then
// post-swap incomplete/failed-rollback states: SWAPPED/PROBING/SOAKING/ROLLING_BACK/ROLLBACK_FAILED_MANUAL).
func (s *Store) GetLatestRestorableDeploySnapshotByWorkflow(workflowID string) (DeploySnapshot, error) {
	return scanDeploySnapshot(s.reader.QueryRow(
		deploySnapshotSelectCols+` WHERE workflow_id = ?
		   AND state IN (?, ?, ?, ?, ?, ?)
		 ORDER BY started_at_ms DESC, rowid DESC LIMIT 1`,
		workflowID,
		PRDeployStateSucceeded,
		PRDeployStateSwapped,
		PRDeployStateProbing,
		PRDeployStateSoaking,
		PRDeployStateRollingBack,
		PRDeployStateRollbackFailedManual,
	))
}

// GetLatestActiveOrSucceededDeploySnapshotByRepo returns the latest deploy snapshot for repoID
// that currently represents the active or post-swap generation on disk (excludes pre-swap
// STAGING_OK/SNAPSHOTTED and already-reverted ROLLED_BACK snapshots). Used to block stale-generation
// `pd` rollbacks from clobbering a newer deployment.
func (s *Store) GetLatestActiveOrSucceededDeploySnapshotByRepo(repoID string) (DeploySnapshot, error) {
	return scanDeploySnapshot(s.reader.QueryRow(
		deploySnapshotSelectCols+` WHERE repo_id = ?
		   AND state IN (?, ?, ?, ?, ?, ?)
		 ORDER BY started_at_ms DESC, rowid DESC LIMIT 1`,
		repoID,
		PRDeployStateSucceeded,
		PRDeployStateSwapped,
		PRDeployStateProbing,
		PRDeployStateSoaking,
		PRDeployStateRollingBack,
		PRDeployStateRollbackFailedManual,
	))
}

// ListPrunableDeploySnapshots returns terminal (SUCCEEDED/ROLLED_BACK) deploy snapshots beyond
// the newest keepPerRepo retained per repo. Incomplete snapshots and the newest SUCCEEDED snapshot
// of each repo are NEVER returned for pruning.
func (s *Store) ListPrunableDeploySnapshots(keepPerRepo int) ([]DeploySnapshot, error) {
	if keepPerRepo < 1 {
		keepPerRepo = 5
	}
	rows, err := s.reader.Query(
		deploySnapshotSelectCols+` WHERE state IN (?, ?) ORDER BY repo_id ASC, started_at_ms DESC, rowid DESC`,
		PRDeployStateSucceeded, PRDeployStateRolledBack,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := make(map[string]int)
	keptSucceeded := make(map[string]bool)
	var prunable []DeploySnapshot
	for rows.Next() {
		snap, sErr := scanDeploySnapshot(rows)
		if sErr != nil {
			return nil, sErr
		}
		if snap.State == PRDeployStateSucceeded && !keptSucceeded[snap.RepoID] {
			keptSucceeded[snap.RepoID] = true
			counts[snap.RepoID]++
			continue
		}
		if counts[snap.RepoID] < keepPerRepo {
			counts[snap.RepoID]++
			continue
		}
		prunable = append(prunable, snap)
	}
	return prunable, rows.Err()
}
