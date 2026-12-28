# Policy-Gated Zero-Touch Autopilot with Post-Apply Verification and Auto-Rollback

Status: accepted

Nightwatch adds `autonomy_mode = "autopilot"` as the top tier of its progressive trust ladder (`shadow` → `diagnose` → `propose` → `autopilot`), enabling true zero-human-intervention closed-loop remediation without relaxing any deterministic safety invariant.

## Decision

1. **Proactive Sensing Without Human Triggers (`internal/watcher`)**: Support optional outbound/local watchers (isolated-worktree Health Probe Watcher, offset-persisted Log Tail Watcher, and outbound GitHub Actions CI Poller) feeding directly into the existing 5-layer anti-loop funnel.
2. **Deterministic Auto-Apply Policy & Risk Gate (`internal/policy`)**: After a patch passes the Dual-Stage Gate (and optional `verify_repeats` + read-only adversarial diff review), a pure Go policy evaluator verifies quantitative risk score (`0..100`), risk ceiling (`LOW`/`MEDIUM`), blast-radius limits, sensitive path deny/allow firewalls, hourly/daily auto-apply velocity caps, and zero-overlap direct-apply preview. Any violation gracefully falls back to `AWAITING_APPROVAL` for human sign-off.
3. **Bors-Style Fresh-Base Re-Verification**: If target branch `HEAD` moved while the Run executed, Nightwatch merges the candidate onto fresh `HEAD` via `git merge-tree --write-tree` and re-verifies the combined tree in an isolated worktree before landing.
4. **Post-Apply Verification & Instant Auto-Rollback**: After Zero-Touch Apply lands, Nightwatch runs `post_apply_cmd` (or `verify_cmd`) against the landed commit in a clean detached worktree (zero main-worktree pollution). On failure, Nightwatch immediately executes `UndoZeroTouchApply`, marks the card `AUTO_ROLLED_BACK`, trips the fingerprint circuit breaker, and records a high-priority negative episodic memory lesson.
5. **Verified Episodic Fix Memory & Cross-Engine Failover**: Only post-apply-verified landings write positive lessons into SQLite `fix_memory`; rollbacks/blocks write negative warnings. Primary engine failures automatically failover to `agent.fallback_engine` (e.g., `agy` → `pig`).

## Consequences

- Delivers true hands-free closed-loop maintenance for bounded, verified, low-risk faults while keeping main working trees 100% unpolluted.
- Repo-checked `.nightwatch/playbooks/*.md` can still tighten `autopilot` down to `propose`/`diagnose`/`shadow` via the Host Security Firewall, but can never escalate a host out of `propose`/`diagnose`/`shadow` into `autopilot`.
- Prevents silent regression landing via Bors-style fresh-base re-verification, post-apply canary verification, instant deterministic rollback, and velocity rate limits.
