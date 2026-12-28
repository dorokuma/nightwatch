# Nightwatch Domain Context

Nightwatch is a local-first and self-hosted event-driven development autopilot daemon that silently isolates repository faults, verifies candidate fixes through deterministic gates, and delivers high-signal human approval cards without polluting the developer's active workspace.

## Language

### Event & Storm Governance

**Trigger Event**:
An immutable inbound signal (CI failure, runtime error log, webhook payload, or local check failure) carrying provenance metadata and tainted payload text.
_Avoid_: Message, notification, request

**Fault Fingerprint**:
A deterministic hash derived from normalized `in_app` stack frames (excluding drift-prone line numbers, timestamps, UUIDs, and memory addresses) or parameterized error templates that groups identical underlying defects.
_Avoid_: Error hash, signature, issue key

**Debounce Bucket**:
A time-windowed accumulator keyed by repository, branch, and Fault Fingerprint that coalesces burst Trigger Events using both a trailing quiet period and a maximum wait ceiling before minting a single Run.
_Avoid_: Buffer, throttle queue, batcher

**Autonomous Hop**:
The integer generation depth (`hop_count`) of an event relative to an external human or system root cause; autonomous outputs carry `hop_count = 1` and are blocked from sparking secondary autonomous Runs (`max_autonomous_hops = 1`).
_Avoid_: Retry count, recursion depth

**Concurrency Key**:
A logical mutex scope (`repo + branch + trigger_kind`) ensuring at most one active Run diagnoses a given target while newer baseline commits supersede stale in-flight Runs.
_Avoid_: Lock name, queue key

### Durable Execution & Isolation

**Run**:
A durable, stateful autonomous investigation lifecycle backed by SQLite WAL that progresses from `QUEUED` through workspace verification to either `AWAITING_APPROVAL` or `DIAGNOSED_BLOCKED`.
_Avoid_: Job, task, thread, session

**Step Journal**:
An append-only per-Run ledger recording `INTENT_LOGGED` and `COMPLETED` milestones with idempotency keys so crash recovery resumes without re-executing external side effects.
_Avoid_: Audit log, history replay

**Fencing Token**:
A monotonically increasing integer issued whenever a worker acquires or recovers a Run lease, required on every state mutation to reject stale writes from delayed workers.
_Avoid_: Lock ID, version number

**Isolated Worktree**:
An ephemeral, locked `git worktree` checked out in detached-HEAD mode outside the main repository tree and anchored by a hidden `refs/nightwatch/runs/<run_id>` reference.
_Avoid_: Sandbox clone, temp folder, branch checkout

**Agent Engine**:
An interchangeable headless coding backend (such as `agy`, `pig`/`pi`, Claude Code, Codex CLI, or a scripted command runner) invoked with zero write credentials solely to propose edits inside an Isolated Worktree.
_Avoid_: LLM client, bot, copilot

### Verification & Delivery

**Verification Gate**:
The host-controlled deterministic referee combining a Pre-Gate Protected Path Audit, execution of the repository's canonical check command (`make check`), and a Post-Gate Anti-Reward-Hacking Diff Audit.
_Avoid_: Test runner, linter step, agent self-check

**Diagnosed Blocked**:
The clean terminal escalation state entered when bounded self-healing exhausts its attempts or trips anti-thrashing guards, resetting unverified edits while preserving root-cause and reproduction evidence.
_Avoid_: Failed patch, draft WIP

**Decision Card**:
A five-section, high-signal artifact summarizing provenance, one-line root cause, minimal diff with Gate Integrity badge, deterministic gate evidence, and one-action human controls (`Approve`, `Reject`, `Refine`, `Takeover`).
_Avoid_: Alert message, PR description, report

**Zero-Touch Apply**:
The host merge protocol that pre-checks conflicts in memory via `git merge-tree --write-tree` and applies an approved patch via atomic `update-ref`, safe `--ff-only`, or fallback branch materialization without corrupting the developer's active index or dirty files.
_Avoid_: Auto-commit, force merge
