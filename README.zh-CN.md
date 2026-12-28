<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/hero-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/hero-light.svg">
  <img src="assets/hero-light.svg" width="100%" alt="nightwatch：仓库信号、隔离修复与验证交付">
</picture>

<p align="center"><strong>你仓库的夜班值守。一个单文件 Go 守护进程，持续监听仓库健康、CI 失败和运行日志，在隔离的 Git worktree 里修复问题。</strong></p>

[English](README.md) · **简体中文**

[核心功能](#核心功能) · [快速开始](#快速开始) · [自治模式](#自治模式) · [常用命令](#常用命令) · [配置说明](#配置说明) · [安全与限制](#安全与限制) · [本地开发](#本地开发)

</div>

所有修复都在当前工作目录之外进行。通过检查的补丁可以直接合入目标分支、创建 Pull Request，或发到 Telegram 等你确认。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/flow-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/flow-light.svg">
  <img src="assets/flow-light.svg" width="100%" alt="监听信号、隔离 Git worktree、修复并验证，然后自动应用、创建 PR 或等待 Telegram 审批">
</picture>

## 核心功能

| 为夜间值守而设计 | 融入你的工作方式 |
| :--- | :--- |
| **不打扰你的工作区**<br>修复在仓库外的独立 Git worktree 中运行，不会在当前目录切换分支或暂存代码。 | **继续用熟悉的编程 Agent**<br>可选 `agy`、`pig`（`pi`）、`claude`、`codex` 或自定义命令。主引擎报错或配额不足时，可以切换到备用引擎。 |
| **先验证，再信任**<br>先在干净基线上检查，过滤偶发失败。校验命令前后还会检查受保护文件和测试篡改。 | **按你的方式交付**<br>低风险修复可以自动应用、通过 `gh` 创建 PR，或发送 Telegram 卡片供你批准、补充意见和撤销。 |
| **只运行一个静态二进制文件**<br>内置 SQLite，使用 `CGO_ENABLED=0` 和主动轮询 Telegram。无需 Docker 集群、Redis，也无需公网 IP 即可使用 Telegram。 | **给自动化加上边界**<br>费用上限、重试次数和防循环检查可以拦住重复失败。直接自动应用默认包含应用后复检和失败回滚。 |

## 快速开始

### 环境要求

- Git 2.38 及以上版本
- Go 1.26.4+（从源码构建时需要，见 [go.mod](go.mod)）
- 本机已安装至少一个编程 Agent CLI（`agy`、`pig`、`claude` 或 `codex`）
- 可选：启用自动提 PR 模式（`autopilot.pr_mode = true`）时需要已登录的 GitHub CLI（`gh`）；在 `autopilot` 模式下为 `pig` / `pi` 提供沙箱隔离时需要 Linux `bwrap`（bubblewrap）

### 1. 构建并体验本地沙箱演示

演示命令只在 `/tmp` 下创建临时仓库，不会改动你本机的其他仓库。

```bash
git clone https://github.com/dorokuma/nightwatch.git
cd nightwatch
make build
export PATH="$PWD/bin:$PATH"

nightwatch demo              # 在临时仓库中体验修复与审批
nightwatch demo --autopilot  # 体验无人值守的修复、验证与应用
```

### 2. 初始化目标仓库

进入需要托管的仓库目录，运行 `init` 生成配置，再用 `doctor` 检查 Git、编程 Agent CLI 和校验命令。

```bash
cd /path/to/your-repo
nightwatch init
nightwatch doctor
```

### 3. 接入 Telegram 并启动守护进程

Telegram 控制使用主动长轮询，所以即使在内网，也不需要暴露端口。

```bash
export NIGHTWATCH_TELEGRAM_BOT_TOKEN="<your-bot-token>"
export NIGHTWATCH_TELEGRAM_CHAT_ID="<your-chat-id>"
```

在 `nightwatch.toml` 的 `delivery.telegram.allowed_user_ids` 中填入你的数字 Telegram User ID，测试连通性后启动：

```bash
nightwatch telegram test
nightwatch daemon
```

## 自治模式

可随时通过 `nightwatch mode <模式>` 或在 Telegram 中发送 `/mode` 切换运行模式。

- **`propose`（默认）**：验证补丁后发送审批卡片，可以批准、补充意见继续修改、拒绝或撤销。
- **`autopilot`**：评估风险并在最新 `HEAD` 上重新验证，低风险修复会自动交付。风险较高的改动仍需要人工批准。
- **`shadow`**：在隔离 worktree 中静默修复和验证，不发送通知，也不修改目标分支。
- **`diagnose`**：以只读方式运行 Agent，只输出根因报告，不修改文件。

已通过验证的修复可以选择以下交付方式：

| 自动应用 | 自动提 PR | Telegram 审批 |
| :--- | :--- | :--- |
| **适用场景**：允许直接更新分支的低风险修复。 | **适用场景**：开启分支保护的仓库，或团队习惯在 GitHub 上评审。 | **适用场景**：补丁进入目标分支前，需要你亲自确认。 |
| **交付方式**：`autopilot` 模式且 `pr_mode = false` 时更新目标分支。远程推送需显式开启 `auto_push`。 | **交付方式**：`autopilot` 模式且 `pr_mode = true` 时推送修复分支，并通过已登录的 `gh` 创建 PR。 | **交付方式**：`propose` 模式发送验证通过的卡片。点击批准后应用，也可以继续修改、拒绝或撤销。 |
| **风险控制**：风险与改动规模上限、最新基线复验，默认在应用后复检并在失败时回滚。 | **风险控制**：发布前检查风险上限并做最新基线复验。合并规则由 GitHub 分支保护决定，自动合并默认关闭。 | **风险控制**：批准前完成验证，Telegram 用户 ID 白名单，以及应用前的冲突检查。 |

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

- **单用户白名单**：列入 `delivery.telegram.allowed_user_ids` 的数字 Telegram User ID 可以触发修复并批准补丁；该列表为空时，系统会拒绝所有来自 Telegram 的命令与按钮操作。
- **受保护控制文件**：自动任务禁止修改 `Makefile`、`GNUmakefile`、`.github/**`、`.gitlab-ci.yml`、`nightwatch.toml`、`.nightwatch/**`、`.pig/**`、`.gemini/**`、`AGENTS.md`、`CLAUDE.md`、`.env*` 与 `.gitmodules`。默认保护范围还包括其他构建和 linter 配置文件。
- **跨平台沙箱差异**：`autopilot` 模式会拒绝没有可识别沙箱的可写引擎，除非显式设置 `autopilot.allow_unsandboxed_engine = true`。`agy` 和 `codex` 使用各自的沙箱参数。`pig` / `pi` 在 Linux 上会使用可用的 `bwrap`，在 macOS 上则需要开启上述覆盖开关。`claude` 和自定义 `exec` 引擎同样需要覆盖开关，即使本机已安装 `bwrap`。隔离不能代替对敏感宿主机的访问控制。
- **本地状态接口**：`/v1/status` 与 `/v1/cards` 仅接受本机回环请求，请勿直接将 `daemon.listen_addr` 暴露到公网。
- **受保护分支仓库**：若远程仓库开启了分支保护规则，请启用 `autopilot.pr_mode = true`（需要宿主机已登录 `gh`），由 Nightwatch 推送分支并创建 PR，而不是直接推进主分支。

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
