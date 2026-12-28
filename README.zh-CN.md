<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/logo-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg">
  <img alt="nightwatch logo" src="assets/logo-dark.svg" width="64" height="64">
</picture>

# nightwatch

**单文件 Go 后台守护进程，持续监听仓库健康状态、CI 失败和运行日志，在隔离的 Git worktree 中自动修复并通过测试后直接合入、提 PR，或发到 Telegram 一键确认。**

[![Go 1.26+](https://img.shields.io/badge/Go-1.26%2B-00ADD8?style=flat-square&labelColor=18181b&logo=go)](go.mod)
[![单文件静态编译](https://img.shields.io/badge/%E4%BA%8C%E8%BF%9B%E5%88%B6-%E5%8D%95%E6%96%87%E4%BB%B6%E9%9D%99%E6%80%81%20(CGO%3D0)-22c55e?style=flat-square&labelColor=18181b)](#快速开始)
[![全自动与 Telegram](https://img.shields.io/badge/%E6%8E%A7%E5%88%B6-%E5%85%A8%E8%87%AA%E5%8A%A8%20%2B%20Telegram-818cf8?style=flat-square&labelColor=18181b)](#自治模式)
[![License: MIT](https://img.shields.io/badge/License-MIT-fbbf24?style=flat-square&labelColor=18181b)](LICENSE)

[核心功能](#核心功能) · [快速开始](#快速开始) · [自治模式](#自治模式) · [常用命令](#常用命令) · [配置说明](#配置说明) · [安全与限制](#安全与限制) · [本地开发](#本地开发)

[English](README.md) · **简体中文**

</div>

整个过程不会改动你正在编辑的主工作目录。所有修复都在仓库外部的独立 worktree 中完成，只有通过全部检查后，才会按你的配置自动应用、创建 Pull Request，或推送审批卡片到 Telegram。

```mermaid
flowchart LR
    Signals["事件监听与 Webhook"] --> Sandbox["外部隔离 Git Worktree"]
    Sandbox --> Agent["编程 Agent (agy / pig / claude / codex)"]
    Agent --> Verify["测试校验与独立复审"]
    Verify --> Land["自动应用 / 自动提 PR / Telegram 审批"]
```

## 核心功能

- **零干扰主工作区**：所有修复都在仓库外的独立 Git worktree 中运行，不会在当前工作目录切分支或暂存代码，编辑器里未保存的改动完全不受影响。
- **支持自带编程 Agent**：直接调用 `agy`、`pig`（`pi`）、`claude`、`codex` 或自定义命令，主引擎超时、报错或配额耗尽时自动切换到备用引擎。
- **严格的校验检查**：先在干净基线上复现故障以过滤偶发抖动，拦截对受保护配置和 CI 文件的修改，拒绝跳过或弱化测试的补丁，并要求通过你配置的校验命令。
- **自动合入或 Telegram 审批**：低风险修复可自动应用到目标分支（附带应用后复检与失败自动回滚），或通过 `gh` 自动推送分支并创建 PR；高风险改动会推送结构化卡片到 Telegram，支持一键通过、补充意见继续修改或撤销。
- **单文件零依赖部署**：编译产物为约 13 MB 的静态二进制文件，内置 SQLite 数据库，Telegram 控制采用主动长轮询，无需 Docker、Redis 或公网 IP。

## 快速开始

### 环境要求

- Git 2.38 及以上版本
- Go 1.26+（从源码构建时需要）
- 本机已安装至少一个编程 Agent CLI（`agy`、`pig`、`claude` 或 `codex`）
- 可选：启用自动提 PR 模式（`autopilot.pr_mode = true`）时需要已登录的 GitHub CLI（`gh`）；在 Linux 上使用无内置沙箱的引擎跑全自动模式时建议安装 `bwrap`（bubblewrap）

### 1. 构建并体验本地沙箱演示

演示命令只在 `/tmp` 下创建临时仓库，不会触碰你本机的任何代码仓库。

```bash
git clone https://github.com/dorokuma/nightwatch.git
cd nightwatch
make build

./bin/nightwatch demo              # 体验隔离修复与审批流程
./bin/nightwatch demo --autopilot  # 体验无人值守自动修复、复检与应用流程
```

### 2. 初始化目标仓库

进入需要托管的仓库目录，运行 `init` 生成配置，并用 `doctor` 检查环境。

```bash
cd /path/to/your-repo
nightwatch init
nightwatch doctor
```

### 3. 接入 Telegram 并启动守护进程

Telegram 机器人通过主动长轮询收发指令，内网机器也能直接使用，不需要公网域名或内网穿透。

```bash
export NIGHTWATCH_TELEGRAM_BOT_TOKEN="<your-bot-token>"
export NIGHTWATCH_TELEGRAM_CHAT_ID="<your-chat-id>"
```

在 `nightwatch.toml` 的 `delivery.telegram.allowed_user_ids` 中填入你自己的数字 Telegram User ID，测试连通性后即可启动：

```bash
nightwatch telegram test
nightwatch daemon
```

## 自治模式

可随时通过 `nightwatch mode <模式>` 或在 Telegram 中发送 `/mode` 切换运行模式。

| 模式 | 行为说明 |
| :--- | :--- |
| `shadow` | 静默演练模式。在隔离 worktree 中完成修复与校验，不发送通知，也不修改目标分支。 |
| `diagnose` | 只读诊断模式。以只读权限运行 Agent，只输出根因分析，不修改代码。 |
| `propose` | 默认模式。补丁通过校验后发送审批卡片到 Telegram，可一键通过、补充反馈重跑、拒绝或撤销。 |
| `autopilot` | 全自动模式。评估改动风险并在最新 `HEAD` 上重新校验，低风险补丁可自动合入（合入后再次校验，失败则自动回滚）或通过 `gh` 自动提 PR（`pr_mode = true`），高风险改动仍转交 Telegram 人工确认。 |

## 常用命令

### 命令行

| 命令 | 说明 |
| :--- | :--- |
| `nightwatch init` | 探测仓库技术栈并生成 `nightwatch.toml` 与初始剧本。 |
| `nightwatch doctor` | 检查 Git 版本、可用 Agent CLI、校验命令与配置完整性。 |
| `nightwatch demo [--autopilot]` | 在临时沙箱仓库中完整跑一遍修复与验证流程。 |
| `nightwatch daemon` | 启动后台守护进程、主动监听器、本地 Webhook 服务与 Telegram 机器人。 |
| `nightwatch telegram test` | 检查 Telegram 凭据、注册斜杠命令并发送测试消息。 |
| `nightwatch mode [模式]` | 查看或切换自治模式（`shadow`、`diagnose`、`propose`、`autopilot`）。 |
| `nightwatch status` | 查看守护进程状态、近期任务、自动合入统计与费用消耗。 |
| `nightwatch cards` / `show <id>` | 列出待处理或历史审批卡片，或查看单张卡片详情。 |
| `nightwatch approve <id>` / `undo <id>` | 将通过校验的卡片合入目标分支，或撤销已应用的改动。 |
| `nightwatch refine <id> -m "..."` | 附带修改意见，在原有 worktree 中继续迭代补丁。 |
| `nightwatch emit` / `run-once` | 手动提交一条故障事件，或单次处理队列中的任务后退出。 |

### Telegram 机器人命令

运行 `nightwatch telegram test` 或 `nightwatch daemon` 时会自动注册以下菜单命令：

`/status` · `/digest` · `/memory` · `/cards` · `/card <id>` · `/trace` · `/doctor` · `/mode` · `/pause` · `/resume` · `/emit <描述>` · `/flush` · `/circuits` · `/reset` · `/cancel <run-id>` · `/refine <id> <意见>` · `/approve <id>` · `/undo <id>`

## 配置说明

在仓库根目录执行 `nightwatch init` 或复制 `nightwatch.example.toml` 为 `nightwatch.toml`。日常使用通常只需修改以下几项：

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
<summary>完整配置分段与环境变量说明</summary>

- **环境变量**：支持 `NIGHTWATCH_TELEGRAM_BOT_TOKEN`、`NIGHTWATCH_TELEGRAM_CHAT_ID`、`NIGHTWATCH_GITHUB_TOKEN`（或 `GITHUB_TOKEN`）以及 `XDG_DATA_HOME`（默认状态目录为 `$XDG_DATA_HOME/nightwatch`，必须位于目标仓库外部）。
- **主动监听**（`[watchers.health_probe]`、`[watchers.log_tail]`、`[watchers.github_actions]`）：无需配置 Webhook，即可监听 `HEAD` 变更后的健康检查、追踪本地错误日志（支持日志轮转）或轮询 GitHub Actions 失败记录。
- **Webhook 接入**（`[daemon]`）：默认监听 `127.0.0.1:7420`，支持带签名校验的 GitHub（`/webhooks/github`）、Sentry（`/webhooks/sentry`）、GitLab（`/webhooks/gitlab`）及 Standard Webhooks（`/v1/events`），未配置密钥或签名错误时默认拒绝。
- **全自动安全边界**（`[autopilot]`）：可配置 `max_risk_level`、`max_risk_score`、`max_changed_files`、`max_changed_lines`、`verify_repeats`、`deny_paths`、`allow_paths`、`max_hourly_auto_applies`、`post_apply_verify`、`auto_rollback_on_failure`、`auto_push`、`pr_mode`、`pr_draft`、`pr_auto_merge`，以及可选的只读复审开关 `reviewer_enabled`。
- **费用与频率限制**（`[budget]` 与 `[debounce]`）：限制单次费用、每小时与每日上限、总超时时间、自动重试次数及连续失败后的熔断退避时间。

所有配置项与默认值见 [nightwatch.example.toml](nightwatch.example.toml)。

</details>

## 安全与限制

- **单用户白名单**：列入 `delivery.telegram.allowed_user_ids` 的数字 Telegram User ID 可以触发修复并批准补丁；该列表为空时，系统会默认拒绝所有来自 Telegram 的命令与按钮操作。
- **受保护控制文件**：自动任务禁止修改 `Makefile`、`GNUmakefile`、`.github/**`、`.gitlab-ci.yml`、`nightwatch.toml`、`.nightwatch/**`、`.pig/**`、`.gemini/**`、`AGENTS.md`、`CLAUDE.md`、`.env*` 与 `.gitmodules`。
- **跨平台沙箱差异**：在 `autopilot` 模式下，可写引擎默认要求运行在沙箱内，否则需显式开启 `autopilot.allow_unsandboxed_engine = true`。`agy` 在 Linux 和 macOS 上均使用自带的 `--sandbox`；`pig` 等外部 CLI 引擎在 Linux 上自动套用 `bwrap` 隔离，在 macOS 上需显式设置 `allow_unsandboxed_engine = true`。
- **本地状态接口**：`/v1/status` 与 `/v1/cards` 仅接受本机回环请求，请勿直接将 `daemon.listen_addr` 暴露到公网。
- **受保护分支仓库**：若远程仓库开启了分支保护规则，请启用 `autopilot.pr_mode = true`（需宿主机已登录 `gh`），由 Nightwatch 自动推送分支并创建 PR，而不是直接推进主分支。

## 本地开发

仓库以 `make check` 作为唯一验证入口：

```bash
make check          # 执行 gofmt、go vet、go test -race -count=1 ./... 与静态构建
make release-check  # 检查版本号、开源协议、CI 配置与二进制 --version 输出
```

延伸文档：

- [架构设计](docs/ARCHITECTURE.md)
- [领域术语表](CONTEXT.md)
- [架构决策记录](docs/adr/)
- [前置调研报告](docs/research/)
- [更新日志](CHANGELOG.md)

## 开源协议

[MIT](LICENSE)
