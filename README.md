<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/hero-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/hero-light.svg">
  <img src="assets/hero-light.svg" width="100%" alt="nightwatch: repository signals, isolated repair, verified delivery">
</picture>

<p align="center"><strong>Your repository's night shift. A single-binary Go daemon that watches repository health, CI failures, and runtime logs, then repairs defects in isolated Git worktrees.</strong></p>

**English** · [简体中文](README.zh-CN.md)

[Features](#features) · [Quick Start](#quick-start) · [Autonomy Modes](#autonomy-modes) · [Commands](#commands) · [Configuration](#configuration) · [Security](#security-and-limitations) · [Development](#development)

</div>

Repairs stay outside your active working directory. Verified fixes can land on the target branch, open a pull request, or wait for your approval in Telegram.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/flow-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/flow-light.svg">
  <img src="assets/flow-light.svg" width="100%" alt="Watch signals, isolate a Git worktree, repair and verify, then apply, open a PR or request Telegram approval">
</picture>

## Features

| Built for the night shift | Built around your workflow |
| :--- | :--- |
| **Keep your workspace yours**<br>Repairs run in external detached Git worktrees. No branch switching or stashing in your active directory. | **Use your coding agent**<br>Choose `agy`, `pig` (`pi`), `claude`, `codex`, or a custom command. Configure a fallback engine for errors or quota limits. |
| **Verify before you trust**<br>Check a clean baseline to filter transient failures. Protected-file and test-tampering checks run around your verification command. | **Choose how fixes arrive**<br>Auto-apply low-risk fixes, open a PR via `gh`, or review a Telegram card with approval, refinement, and undo controls. |
| **Run one static binary**<br>Embedded SQLite, `CGO_ENABLED=0`, and outbound Telegram polling. No Docker cluster, Redis, or public IP needed for Telegram. | **Keep automation bounded**<br>Cost limits, retry limits, and anti-loop checks contain repeated failures. Direct auto-apply includes post-apply checks and rollback by default. |

## Quick Start

### Prerequisites

- Git 2.38 or newer
- Go 1.26.4+ (when building from source; see [go.mod](go.mod))
- At least one coding agent CLI installed locally (`agy`, `pig`, `claude`, or `codex`)
- Optional: authenticated GitHub CLI (`gh`) for pull-request mode (`autopilot.pr_mode = true`); Linux `bwrap` (bubblewrap) for sandboxing `pig` / `pi` in autopilot mode

### 1. Build and try the local sandbox demo

The demo creates a temporary repository in `/tmp` and makes no changes to your own repositories.

```bash
git clone https://github.com/dorokuma/nightwatch.git
cd nightwatch
make build
export PATH="$PWD/bin:$PATH"

nightwatch demo              # Repair and approval in a temporary repo
nightwatch demo --autopilot  # Hands-free fix, verify, and apply walkthrough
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

- **`propose` (default)**: Verify a patch and send a Decision Card for approval, refinement, rejection, or undo.
- **`autopilot`**: Assess risk, re-verify on the latest `HEAD`, and deliver low-risk fixes automatically. Higher-risk changes still need approval.
- **`shadow`**: Repair and verify silently in isolated worktrees without notifying or modifying the target branch.
- **`diagnose`**: Run the agent read-only for a root-cause report without editing files.

Choose a delivery path for verified fixes:

| Auto-apply | Auto-PR | Telegram approval |
| :--- | :--- | :--- |
| **Best for** low-risk fixes on branches that allow direct updates. | **Best for** branch-protected repositories and teams reviewing through GitHub. | **Best for** hands-on review before a fix reaches your branch. |
| **Delivery**: `autopilot` with `pr_mode = false` updates the target branch. Remote push is opt-in via `auto_push`. | **Delivery**: `autopilot` with `pr_mode = true` pushes a fix branch and opens a PR using authenticated `gh`. | **Delivery**: `propose` sends a verified card. Tap Approve to apply; Refine, Reject, and Undo stay available. |
| **Controls**: Risk and change-size limits, fresh-base verification, and default post-apply checks with rollback. | **Controls**: Risk limits and fresh-base verification before publishing. GitHub rules govern merging; auto-merge is opt-in. | **Controls**: Verification before approval, a numeric user allowlist, and conflict-aware apply. |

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
- **Protected control files**: Autonomous runs cannot modify `Makefile`, `GNUmakefile`, `.github/**`, `.gitlab-ci.yml`, `nightwatch.toml`, `.nightwatch/**`, `.pig/**`, `.gemini/**`, `AGENTS.md`, `CLAUDE.md`, `.env*`, or `.gitmodules`. Default protection also covers other build and linter configuration files.
- **Sandboxing across platforms**: `autopilot` refuses write-enabled engines without a recognized sandbox unless you explicitly set `autopilot.allow_unsandboxed_engine = true`. `agy` and `codex` use native sandbox flags. `pig` / `pi` use Linux `bwrap` when available; on macOS they require the override. `claude` and custom `exec` engines also require the override, even when `bwrap` is installed. Isolation is not permission to run untrusted code on a sensitive host.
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
