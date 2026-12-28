# Single-Binary Go Daemon with Embedded SQLite WAL Durable FSM

Status: accepted

Nightwatch compiles to a single CGO-free Go binary (`go 1.26` + `github.com/ncruces/go-sqlite3` v0.25 with `wazero` precompiled WASM embed) using an explicit SQLite WAL finite state machine (`1 Writer BEGIN IMMEDIATE + N Readers`), `boot_uuid` leases with monotonic Fencing Tokens, and a DBOS-inspired Step Journal instead of Temporal, Redis/Postgres queues, or LangGraph-style node checkpointing. We selected the precompiled-WASM `ncruces/go-sqlite3` v0.25 over Go-transpiled drivers (`modernc.org/sqlite` and `ncruces/go-sqlite3` v0.39's `go-sqlite3-wasm/v6`) after empirical verification on <1 GiB hosts showed >2 GiB Go compiler RSS under `go vet` / `go test -race`, whereas precompiled-WASM `wazero` preserves 100% zero-CGO static builds while compiling and passing `-race` in seconds under <250 MiB RAM.

## Considered Options

- **Temporal / Inngest / Hatchet self-hosted stacks**: Rejected because requiring Docker Compose, PostgreSQL, or Redis kills adoption for a personal/self-hosted dev daemon, and Temporal's full-history deterministic replay breaks easily across rapid CLI upgrades.
- **LangGraph-style super-step state snapshots**: Rejected because resuming after an interrupt re-executes the entire node from the top (duplicating pre-interrupt external side effects) and lacks built-in lease supervision or crash orphan recovery.
- **Python or Node.js daemon**: Rejected because runtime packaging is fragile compared to a static Go binary with native Unix process-group (`setpgid`) control and built-in `-race` concurrency verification.
