<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/hero-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/hero-light.svg">
  <img src="assets/hero-light.svg" width="100%" alt="nightwatch: repository signals, isolated repair, verified delivery">
</picture>

<p align="center"><strong>Your repository's night shift. A single-binary Go daemon that repairs defects in isolated Git worktrees and drives multi-repo PR audit, Telegram approval, release, and verified deployment.</strong></p>

**English** · [简体中文](README.zh-CN.md)

[Features](#features) · [Quick Start](#quick-start) · [PR Delivery Pipeline](#pr-delivery-pipeline) · [Autonomy Modes](#autonomy-modes) · [Commands](#commands) · [Configuration](#configuration) · [Deployment](#deployment) · [Security and Limitations](#security-and-limitations) · [Development](#development)

</div>

Repairs and PR checks stay outside your active working directory. Verified fixes can land on the target branch, open a pull request, or wait for your decision in Telegram. Approved PRs can merge locally after checks pass, cut a GitHub Release, deploy with full backups and health probes, and roll back automatically if checks fail.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/flow-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/flow-light.svg">
  <img src="assets/flow-light.svg" width="100%" alt="Watch signals, isolate a Git worktree, repair and verify, then apply, open a PR or request Telegram approval">
</picture>

## Features

| Defect repair | PR audit, release, and deploy |
| :--- | :--- |
| **Keep your workspace clean**<br>Repairs run in external detached Git worktrees. Nightwatch never switches branches or touches uncommitted edits in your main checkout. | **Review every PR in its own Telegram topic**<br>Poll open GitHub PRs across multiple repositories with ETag caching. Each PR gets one Telegram Forum Topic with a single summary card and a full Markdown audit attachment. |
| **Verify before trusting**<br>Check a clean baseline to filter transient failures. Protected-path checks and test-tampering checks run around your verification command. | **Audit untrusted PR code in a non-root sandbox**<br>On Linux, PR checks and independent review roles run inside a network-isolated `bwrap` sandbox (`--unshare-all`) with a host-side Unix socket LLM relay (ephemeral UIDs `62000-64999` via `setpriv` when running as `root`, or `--unshare-user` when non-root). |
| **Run one static binary**<br>Embedded SQLite, `CGO_ENABLED=0`, and outbound Telegram polling. No Docker cluster, Redis, or public IP is needed for Telegram control. | **Ship locally first, deploy with rollback**<br>Squash-merge, bump versions, and run release checks locally before pushing anything. Back up target paths before deploy, run health and soak checks, and roll back automatically if probes fail. |

## Quick Start

### Prerequisites

- Git 2.38 or newer
- Go 1.26.4+ when building from source (see [go.mod](go.mod))
- At least one coding agent CLI installed locally (`agy`, `pig`, `claude`, or `codex`)
- Linux `bwrap` (bubblewrap) for sandboxed PR audits and `pig` / `pi` autopilot isolation
- Optional: authenticated GitHub CLI (`gh`) when using `autopilot.pr_mode = true`

### 1. Build and run the local sandbox demo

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

Run `init` inside a repository you want Nightwatch to watch, then run `doctor` to check Git, coding agent CLIs, and your verification command.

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

Add your numeric Telegram user ID to `delivery.telegram.allowed_user_ids` in `nightwatch.toml`, verify connectivity, and start the daemon:

```bash
nightwatch telegram test
nightwatch daemon
```

## PR Delivery Pipeline

Configure multiple repositories under `[[repos]]` in `nightwatch.toml` (instead of `[repo]`) and enable `delivery.telegram.forum_topics_enabled = true` in a Telegram Forum supergroup:

1. **Discover**: Nightwatch polls each enabled repository's open PRs using `NIGHTWATCH_GITHUB_READ_TOKEN` (Read PAT only) and opens one Telegram Forum Topic per PR.
2. **Audit**: Each PR head SHA is checked in an isolated non-root `bwrap` sandbox without internet access. Protected-path hits block shipping immediately; otherwise Nightwatch posts one Decision Card with a full `.md` audit report.
3. **Decide in Telegram**: Approve with inline buttons or `/approve <rev>`, request another revision with Refine, switch version bump (`patch`, `minor`, `major`, `skip_release`) with `/bump`, or reject with `/reject`. New commits pushed to the PR automatically invalidate prior approvals and re-run the audit.
4. **Release**: After approval, Nightwatch squash-merges in an isolated worktree, updates `VERSION` and `CHANGELOG.md`, and runs your release check locally before touching `origin`. It supports both script-built asset uploads (`script_assets`) and tag-triggered CI releases (`tag_triggers_ci`) using a separate `NIGHTWATCH_GITHUB_WRITE_TOKEN`.
5. **Deploy and verify**: Target files and directories are backed up before swapping (`archive_install`, `binary_swap`, or `command`). Health probes and soak checks verify the new version; any failure restores the backup and re-verifies the old version automatically. An Emergency Rollback button remains available on the deployed PR card, and completed topics archive automatically after 24 hours.

## Autonomy Modes

Switch defect-repair autonomy modes at any time with `nightwatch mode <mode>` or `/mode` in Telegram.

- **`propose` (default)**: Verify a patch and send a Decision Card for approval, refinement, rejection, or undo.
- **`autopilot`**: Assess risk, re-verify on the latest `HEAD`, and deliver low-risk fixes automatically. Higher-risk changes still need approval.
- **`shadow`**: Repair and verify silently in isolated worktrees without notifying or modifying the target branch.
- **`diagnose`**: Run the agent read-only for a root-cause report without editing files.

| Auto-apply | Auto-PR | Telegram approval |
| :--- | :--- | :--- |
| **Best for** low-risk fixes on branches that allow direct updates. | **Best for** branch-protected repositories reviewed through GitHub. | **Best for** hands-on review before a fix or PR ships. |
| **Delivery**: `autopilot` with `pr_mode = false` updates the target branch. Remote push is opt-in via `auto_push`. | **Delivery**: `autopilot` with `pr_mode = true` pushes a fix branch and opens a PR using authenticated `gh`. | **Delivery**: `propose` and PR workflows send a verified card with inline approve, refine, reject, and rollback controls. |
| **Controls**: Risk and change-size limits, fresh-base verification, and default post-apply checks with rollback. | **Controls**: Risk limits and fresh-base verification before publishing. Auto-merge is opt-in. | **Controls**: Verification before approval, numeric user allowlist, head-SHA locking, and conflict checks. |

## Commands

### CLI

| Command | Description |
| :--- | :--- |
| `nightwatch init` | Inspect the repository and generate `nightwatch.toml` plus a starter playbook. |
| `nightwatch doctor` | Check Git version, available coding agent CLIs, verification command, and config hygiene. |
| `nightwatch demo [--autopilot]` | Run a self-contained walkthrough in a temporary sandbox repository. |
| `nightwatch daemon [--config PATH]` | Start the background daemon, watchers, PR pipeline, local webhook server, and Telegram bot. |
| `nightwatch telegram test` | Verify Telegram credentials, register bot commands, and send a test message. |
| `nightwatch mode [name]` | Show or change the active autonomy mode (`shadow`, `diagnose`, `propose`, `autopilot`). |
| `nightwatch status` | Show daemon health, recent runs, autopilot metrics, and budget usage. |
| `nightwatch cards` / `show <id>` | List pending or completed Decision Cards, or inspect one card in full. |
| `nightwatch approve <id>` / `undo <id>` | Apply a verified Decision Card to the target branch, or revert a previously applied card. |
| `nightwatch refine <id> -m "..."` | Send follow-up instructions to iterate on a patch inside its existing worktree. |
| `nightwatch emit` / `run-once` | Submit a manual event or process queued work once without keeping the daemon running. |

### Telegram Bot

Bot commands register automatically when `nightwatch telegram test` or `nightwatch daemon` starts:

- **General**: `/status` · `/digest` · `/memory` · `/cards` · `/card <id>` · `/prs` · `/trace` · `/doctor` · `/mode` · `/pause` · `/resume` · `/emit <desc>` · `/flush` · `/circuits` · `/reset`
- **Active cards & PR topics**: `/approve <id-or-rev>` · `/reject` · `/bump <patch|minor|major|skip_release>` · `/refine <id> <guidance>` · `/undo <id>` · `/cancel <run-id>`

## Configuration

Copy [nightwatch.example.toml](nightwatch.example.toml) or run `nightwatch init`. Minimal single-repository setup:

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
<summary>Multi-repo PR pipeline, sandbox, and environment variables</summary>

- **Multi-repo targets (`[[repos]]`)**: Mutually exclusive with `[repo]`. Each entry configures `[repos.pr_poll]`, `[repos.audit]`, `[repos.release]` (`script_assets` or `tag_triggers_ci`), `[repos.deploy]` (`archive_install`, `binary_swap`, or `command` plus required `target_paths`), and `[repos.healthcheck]` (`http_url` or `probe_cmd`).
- **PR audit sandbox (`[sandbox]`)**: Configures Linux `bwrap` isolation (`fail_closed = true`, `tmpfs_size_mb`, `ro_bind_paths`, `allowed_tools = []`). Network isolation (`--unshare-all`) is always active for PR audits; host-side UDS LLM forwarding reads `NIGHTWATCH_LLM_UPSTREAM_URL` and `NIGHTWATCH_LLM_API_KEY` without passing them into the sandbox.
- **Separated GitHub tokens (`[credentials]`)**: `NIGHTWATCH_GITHUB_READ_TOKEN` (read-only PR polling and fetching) and `NIGHTWATCH_GITHUB_WRITE_TOKEN` (post-approval push and GitHub Releases). When release or deploy is enabled with `enforce_token_separation = true`, both variables must be set to distinct values.
- **Proxy fallback (`[network]`)**: `proxy_fallback_chain` sets an ordered proxy list with loopback bypass (`["direct"]` for direct-only; leaving `[]` uses built-in local proxy fallback).
- **Telegram Forum Topics (`[delivery.telegram]`)**: Set `forum_topics_enabled = true`, optional `general_thread_id`, `close_topic_after_hours = 24`, and `max_msgs_per_minute = 20`.
- **Proactive watchers (`[watchers.health_probe]`, `[watchers.log_tail]`, `[watchers.github_actions]`)**: Poll repository health on `HEAD` changes, tail local error logs across rotations, or poll failed GitHub Actions runs without webhooks.
- **Webhook ingress and budgets (`[daemon]`, `[budget]`, `[debounce]`)**: Listens on `127.0.0.1:7420` for signed GitHub (`/webhooks/github`), Sentry (`/webhooks/sentry`), GitLab (`/webhooks/gitlab`), and Standard Webhooks (`/v1/events`) payloads, with per-run, hourly, and daily spend caps plus circuit breakers.
- **Other environment variables**: `NIGHTWATCH_TELEGRAM_BOT_TOKEN`, `NIGHTWATCH_TELEGRAM_CHAT_ID`, `NIGHTWATCH_GITHUB_TOKEN` (legacy Actions watcher fallback), and `XDG_DATA_HOME` (default state directory `$XDG_DATA_HOME/nightwatch`, kept outside repository paths).

See [nightwatch.example.toml](nightwatch.example.toml) for all keys and defaults.

</details>

## Deployment

Ready-to-use systemd unit templates live in [deploy/nightwatch.service](deploy/nightwatch.service) and [deploy/nightwatch-alert@.service](deploy/nightwatch-alert@.service):

```bash
install -m 0755 bin/nightwatch /usr/local/bin/nightwatch
install -m 0644 deploy/nightwatch.service /etc/systemd/system/nightwatch.service
install -m 0644 deploy/nightwatch-alert@.service /etc/systemd/system/nightwatch-alert@.service
systemctl daemon-reload && systemctl enable --now nightwatch
```

The template defaults to a dedicated `nightwatch` service user (unprivileged `bwrap --unshare-user`, without root-only `setpriv` ephemeral UIDs). Keep secrets in `/etc/nightwatch/nightwatch.env` (mode `0600`) and run only one daemon instance per `daemon.state_dir`. If your PR audit tools live under `/root` or you need per-stage ephemeral UIDs (`62000-64999`), see the unit comments in [deploy/nightwatch.service](deploy/nightwatch.service) before switching to `User=root`.

## Security and Limitations

- **Single-user Telegram allowlist**: Anyone whose numeric Telegram user ID appears in `delivery.telegram.allowed_user_ids` can trigger repairs and approve PR releases and deployments. If the list is empty, all incoming Telegram commands and button taps are rejected.
- **Protected control files**: Autonomous runs and PR pre-gates block modifications to `Makefile`, `GNUmakefile`, `.github/**`, `.gitlab-ci.yml`, `nightwatch.toml`, `.nightwatch/**`, `.pig/**`, `.gemini/**`, `AGENTS.md`, `CLAUDE.md`, `.env*`, and `.gitmodules`.
- **Two distinct `bwrap` sandboxes**: PR audits use a strict non-root, network-isolated (`--unshare-all`) Linux `bwrap` sandbox with no host credentials. Defect-repair runs with `pig` / `pi` use a lighter PID + read-only-root `bwrap` wrapper (masking `~/.ssh`, `~/.aws`, `~/.config/gh`, `~/.docker`, `~/.git-credentials`, `~/.netrc`, and `/etc/nightwatch`) while keeping network access for the coding agent CLI.
- **Pre-approval vs post-approval trust boundary**: Before approval, PR code runs inside the network-isolated PR sandbox. After you approve a PR, release and deploy scripts (`release-check.sh`, `install_cmd`, `rollback_cmd`) run under the daemon's own OS user (with stripped child environments and short-lived git askpass files); review changes to repository release or install scripts before approving.
- **Platform support for sandboxing**: Linux `bwrap` is required for sandboxed PR audits and `pig` / `pi` autopilot isolation. On macOS, `agy` and `codex` use their native sandboxes; `pig` / `pi`, `claude`, and custom `exec` engines require `autopilot.allow_unsandboxed_engine = true` for autopilot mode.
- **Single-active daemon**: Do not point two running `nightwatch daemon` processes at the same `daemon.state_dir`. Startup recovery treats leases from other boot IDs as crashed runs.
- **Local HTTP status endpoints**: `/v1/status` and `/v1/cards` only accept loopback requests. Put a TLS reverse proxy in front of `daemon.listen_addr` if exposing signed webhook endpoints externally.

## Development

`make check` is the single verification gate for this repository:

```bash
make check             # gofmt, go vet, go test -race -count=1 ./..., and CGO_ENABLED=0 build
make release-check     # Verify VERSION, LICENSE, CHANGELOG, CI workflow, hygiene, and --version
make release-artifacts # Cross-compile static linux/darwin amd64/arm64 binaries and SHA256SUMS
```

Further documentation:

- [Architecture Overview](docs/ARCHITECTURE.md)
- [Domain Glossary](CONTEXT.md)
- [Architecture Decision Records](docs/adr/)
- [Research Notes](docs/research/)
- [Changelog](CHANGELOG.md)

## License

[MIT](LICENSE)
