# Pluggable Headless Agent Engines Separated from Host Dual-Stage Verification Gate

Status: accepted

Nightwatch treats headless coding CLIs (`agy --print`, `pig --mode json`, `claude -p`, `codex exec`, or custom command adapters) as untrusted, zero-credential patch proposers behind a narrow `AgentEngine` seam, while Nightwatch itself deterministically enforces a Pre-Gate Protected Path Audit, executes `make check`, and runs a Post-Gate Anti-Reward-Hacking Diff Audit before allowing any Run to reach `AWAITING_APPROVAL`.

## Consequences

- Prevents prompt-injected logs or issues from mutating `Makefile` or `.github/workflows/**` to achieve host RCE during gate execution (Pre-Gate check blocks before `make check` runs).
- Prevents reward-hacking agents from passing `make check` by deleting test files or injecting `.skip` / `t.Skip` / `nolint` directives (Post-Gate check blocks after `make check` exits `0`).
