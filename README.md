<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg">
  <img alt="nightwatch logo" src="assets/logo-dark.svg" width="64" height="64">
</picture>

# nightwatch

**Single-binary Go daemon that watches repository health, CI failures, and runtime logs, repairs defects in isolated Git worktrees, and lands verified fixes automatically or via Telegram.**

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?style=flat-square&labelColor=18181b&logo=go)](go.mod)
[![Single Static Binary](https://img.shields.io/badge/Binary-Single%20Static%20(CGO%3D0)-22c55e?style=flat-square&labelColor=18181b)](#quick-start)
[![Autopilot & Telegram](https://img.shields.io/badge/Control-Autopilot%20%2B%20Telegram-818cf8?style=flat-square&labelColor=18181b)](#autonomy-modes)
[![License: MIT](https://img.shields.io/badge/License-MIT-fbbf24?style=flat-square&labelColor=18181b)](LICENSE)

[Features](#features) · [Quick Start](#quick-start) · [Autonomy Modes](#autonomy-modes) · [Commands](#commands) · [Configuration](#configuration) · [Security](#security-and-limitations) · [Development](#development)

**English** · [简体中文](README.zh-CN.md)

</div>

Your active working directory stays untouched while `nightwatch` works. Every fix runs in a separate Git worktree outside the repository, passes your verification command, and either lands via direct apply, opens a pull request, or waits for one-tap approval in Telegram.

```mermaid
flowchart LR
    Signals["Watchers & Webhooks"] --> Sandbox["Isolated Git Worktree"]
    Sandbox --> Agent["Coding Agent (agy / pig / claude / codex)"]
    Agent --> Verify["Verify Command & Review"]
    Verify --> Land["Direct Apply / Auto-PR / Telegram Approval"]
```

## Features

- **Zero working-tree interference**: Runs repairs in external detached Git worktrees, so uncommitted edits and active branches in your editor never get switched or stashed.
- **Bring your own coding agent**: Supports `agy`, `pig` (`pi`), `claude`, `codex`, or any custom CLI command, with automatic fallback to a secondary engine when the primary engine fails or hits quota limits.
- **Strict verification before landing**: Reproduces failures on a clean base commit first to skip transient flakes, blocks edits to protected config and CI files, rejects test tampering, and requires your verification command to pass.
- **Hands-free autopilot or Telegram approval**: Lands low-risk fixes automatically (either directly onto the target branch with post-apply verification and automatic rollback, or by opening a pull request via `gh`), or sends a structured summary card to Telegram for approval, refinement, or undo.
- **Single static binary**: Ships as a ~13 MB zero-CGO binary with an embedded SQLite database and outbound Telegram long polling, requiring no Docker cluster, Redis, or public webhook IP.

## Quick Start

### Prerequisites

- Git 2.38 or newer
- Go 1.26+ (when building from source)
- At least one coding agent CLI installed locally (`agy`, `pig`, `claude`, or `codex`)
- Optional: GitHub CLI (`gh`) when using pull-request mode (`autopilot.pr_mode = true`), and Linux `bwrap` (bubblewrap) for sandboxing engines without a built-in sandbox

### 1. Build and try the local sandbox demo

The demo creates a temporary repository in `/tmp` and makes no changes to your own repositories.

```bash
git clone https://github.com/dorokuma/nightwatch.git
cd nightwatch
make build

./bin/nightwatch demo              # Approval workflow in a temporary repo
./bin/nightwatch demo --autopilot  # Hands-free fix, verify, and apply walkthrough
```

### 2. Initialize a repository

Run `init` inside the repository you want Nightwatch to monitor, then run `doctor` to check Git, your coding agent CLI, and your verification command.

```bash
cd /path/to/your-repo
nightwatch init
nightwatch doctor
```

### 3. Connect Telegram and start the daemon

Telegram control uses outbound long polling, so it works behind NAT without exposing a port.

```bash
export NIGHTWATCH_TELEGRAM_BOT_TOKEN="<your-bot-token>"
export NIGHTWATCH_TELEGRAM_CHAT_ID="<your-chat-id>"
```

Add your numeric Telegram user ID to `delivery.telegram.allowed_user_ids` in `nightwatch.toml`, verify the connection, and start the daemon:

```bash
nightwatch telegram test
nightwatch daemon
```

## Autonomy Modes

Switch modes at any time with `nightwatch mode <mode>` or `/mode` in Telegram.

| Mode | Behavior |
| :--- | :--- |
| `shadow` | Diagnoses and verifies patches silently in isolated worktrees without notifying or modifying the target branch. |
| `diagnose` | Runs the coding agent in read-only mode to produce a root-cause report without editing files. |
| `propose` | Default mode. Verifies a patch and sends a Decision Card to Telegram with buttons to approve, refine, reject, or undo. |
| `autopilot` | Evaluates change risk, re-verifies on the latest `HEAD`, and lands low-risk fixes automatically via direct apply (with post-apply check and automatic rollback on failure) or via `gh` pull request (`pr_mode = true`). High-risk changes still escalate to Telegram. |

## Commands

### CLI

| Command | Description |
| :--- | :--- |
| `nightwatch init` | Inspect the repository and generate `nightwatch.toml` plus a starter playbook. |
| `nightwatch doctor` | Check Git version, available coding agent CLIs, verification command, and config hygiene. |
| `nightwatch demo [--autopilot]` | Run a self-contained walkthrough in a temporary sandbox repository. |
| `nightwatch daemon` | Start the background daemon, proactive watchers, local webhook server, and Telegram bot. |
| `nightwatch telegram test` | Verify Telegram credentials, register bot commands, and send a test message. |
| `nightwatch mode [name]` | Show or change the active autonomy mode (`shadow`, `diagnose`, `propose`, `autopilot`). |
| `nightwatch status` | Show daemon health, recent runs, autopilot metrics, and budget usage. |
| `nightwatch cards` / `show <id>` | List pending or completed Decision Cards, or inspect one card in full. |
| `nightwatch approve <id>` / `undo <id>` | Apply a verified Decision Card to the target branch, or revert a previously applied card. |
| `nightwatch refine <id> -m "..."` | Send follow-up instructions to iterate on a patch inside its existing worktree. |
| `nightwatch emit` / `run-once` | Submit a manual event or process queued work once without keeping the daemon running. |

### Telegram Bot

Once `nightwatch telegram test` or `nightwatch daemon` runs, these commands register automatically in your bot menu:

`/status` · `/digest` · `/memory` · `/cards` · `/card <id>` · `/trace` · `/doctor` · `/mode` · `/pause` · `/resume` · `/emit <desc>` · `/flush` · `/circuits` · `/reset` · `/cancel <run-id>` · `/refine <id> <guidance>` · `/approve <id>` · `/undo <id>`

## Configuration

Copy `nightwatch.example.toml` or run `nightwatch init` to create `nightwatch.toml` in your repository root. Most users only need to adjust these fields:

```toml
[repo]
name = "my-service"
path = "."
default_branch = "main"

[daemon]
autonomy_mode = "propose"       # shadow | diagnose | propose | autopilot

[gate]
verify_cmd = "make check"

[agent]
engine = "agy"                  # agy | pig | pi | claude | codex | exec
fallback_engine = "pig"

[delivery.telegram]
enabled = true
allowed_user_ids = ["123456789"]
```

<details>
<summary>Full configuration sections and environment variables</summary>

- **Environment variables**: `NIGHTWATCH_TELEGRAM_BOT_TOKEN`, `NIGHTWATCH_TELEGRAM_CHAT_ID`, `NIGHTWATCH_GITHUB_TOKEN` (or `GITHUB_TOKEN`), and `XDG_DATA_HOME` (default state directory is `$XDG_DATA_HOME/nightwatch`, which must stay outside `repo.path`).
- **Proactive watchers** (`[watchers.health_probe]`, `[watchers.log_tail]`, `[watchers.github_actions]`): Poll repository health on `HEAD` changes, tail local error logs across log rotations, or poll failed GitHub Actions runs without webhooks.
- **Webhook ingress** (`[daemon]`): Listens on `127.0.0.1:7420` by default for signed GitHub (`/webhooks/github`), Sentry (`/webhooks/sentry`), GitLab (`/webhooks/gitlab`), and Standard Webhooks (`/v1/events`) payloads. Each endpoint rejects unsigned or unconfigured requests.
- **Autopilot guardrails** (`[autopilot]`): Configure `max_risk_level`, `max_risk_score`, `max_changed_files`, `max_changed_lines`, `verify_repeats`, `deny_paths`, `allow_paths`, `max_hourly_auto_applies`, `post_apply_verify`, `auto_rollback_on_failure`, `auto_push`, `pr_mode`, `pr_draft`, `pr_auto_merge`, and optional read-only `reviewer_enabled`.
- **Budgets and limits** (`[budget]` and `[debounce]`): Cap per-run cost, hourly and daily spend, wall-clock timeout, self-heal attempts, and per-error circuit-breaker backoff.

See [nightwatch.example.toml](nightwatch.example.toml) for all keys and defaults.

</details>

## Security and Limitations

- **Single-user Telegram allowlist**: Anyone whose numeric Telegram user ID appears in `delivery.telegram.allowed_user_ids` can trigger repairs and approve patches on your machine. If the list is empty, all incoming Telegram commands and button taps are rejected.
- **Protected control files**: Autonomous runs cannot modify `Makefile`, `GNUmakefile`, `.github/**`, `.gitlab-ci.yml`, `nightwatch.toml`, `.nightwatch/**`, `.pig/**`, `.gemini/**`, `AGENTS.md`, `CLAUDE.md`, `.env*`, or `.gitmodules`.
- **Sandboxing across platforms**: In `autopilot` mode, write-enabled engines must run inside a sandbox unless you explicitly set `autopilot.allow_unsandboxed_engine = true`. `agy` uses its built-in `--sandbox` flag on Linux and macOS; `pig` and other CLI engines use Linux `bwrap` automatically on Linux and require `allow_unsandboxed_engine = true` on macOS.
- **Local HTTP status endpoints**: `/v1/status` and `/v1/cards` only accept loopback connections. Do not expose `daemon.listen_addr` directly to the public internet without a reverse proxy.
- **Branch-protected repositories**: Enable `autopilot.pr_mode = true` (requires `gh` authenticated on the host) instead of direct branch updates when your remote enforces branch protection rules.

## Development

`make check` is the single verification gate for the repository:

```bash
make check          # gofmt, go vet, go test -race -count=1 ./..., and CGO_ENABLED=0 build
make release-check  # Verify VERSION, LICENSE, CI workflow, and binary --version output
```

Further documentation:

- [Architecture Overview](docs/ARCHITECTURE.md)
- [Domain Glossary](CONTEXT.md)
- [Architecture Decision Records](docs/adr/)
- [Research Notes](docs/research/)
- [Changelog](CHANGELOG.md)

## License

[MIT](LICENSE)
