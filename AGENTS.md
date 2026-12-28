# AGENTS.md — Nightwatch Engineering Guide

Read `CONTEXT.md` first for ubiquitous domain terminology and `docs/ARCHITECTURE.md` for module seams and system invariants before modifying code.

## Single Verification Gate

`make check` is the **single authoritative verification gate** for this repository. Every change MUST leave `make check` 100% green:

```bash
make check
```

`make check` runs:
1. `gofmt` formatting verification across all Go source files (zero unformatted files allowed);
2. `go vet ./...` static analysis;
3. `go test -race -count=1 ./...` full race-enabled unit and real-Git-worktree integration test suite;
4. `go build -o bin/nightwatch ./cmd/nightwatch` binary compilation check.

## Non-Negotiable Architectural Invariants

1. **Zero Main-Worktree Pollution**: Never run `git checkout`, `git stash`, or create `refs/heads/*` branches on every run inside a target repository's main working tree. Isolated Worktrees MUST live outside the repository directory in detached-HEAD mode anchored by `refs/nightwatch/runs/<run_id>`, and `git update-ref refs/heads/<branch>` MUST NEVER be called when `<branch>` is currently checked out in the main working tree.
2. **Deterministic Safety Outside the LLM**: Anti-loop checks (`max_autonomous_hops = 1`), Pre-Gate protected path blocking (checked **before** executing `make check`), Post-Gate anti-test-tampering checks, and micro-USD budget circuit breakers MUST be enforced deterministically in Go code—never delegated to system prompts.
3. **SQLite WAL Concurrency Discipline**: Keep the writer pool pinned to `MaxOpenConns(1)` using `BEGIN IMMEDIATE` transactions, and NEVER hold an open SQLite transaction across external subprocess execution (`git`, `make check`, Agent Engine CLI) or HTTP network calls.
4. **Deep Modules & Testing at Seams**: Design deep modules (`internal/ingest`, `internal/store`, `internal/worktree`, `internal/agent`, `internal/gate`, `internal/delivery`, `internal/daemon`) with narrow interfaces. Write behavior-driven tests across module public interfaces using real temporary SQLite WAL databases and real temporary Git repositories rather than brittle internal mocks.
5. **Protected Control-Plane Paths**: Autonomous runs targeting a repository are forbidden from modifying `Makefile`, `.github/**`, `nightwatch.toml`, `.nightwatch/**`, `AGENTS.md`, or `.env*`.
