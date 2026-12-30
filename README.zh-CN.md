<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/hero-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/hero-light.svg">
  <img src="assets/hero-light.svg" width="100%" alt="nightwatch：仓库信号、隔离修复与验证交付">
</picture>

<p align="center"><strong>你仓库的夜班值守。一个单文件 Go 守护进程，既能在隔离 Git worktree 里自动修复故障，也能跨多仓自动审计 PR、在 Telegram 里审批后自动发版并带回滚部署。</strong></p>

[English](README.md) · **简体中文**

[核心功能](#核心功能) · [快速开始](#快速开始) · [PR 交付流程](#pr-交付流程) · [自治模式](#自治模式) · [常用命令](#常用命令) · [配置说明](#配置说明) · [部署方式](#部署方式) · [安全与限制](#安全与限制) · [本地开发](#本地开发)

</div>

所有故障修复与 PR 检查都在当前工作目录之外运行。通过验证的补丁可以直接更新分支、创建 PR，或发到 Telegram 等你拍板；获批的 PR 会先在本地跑完校验再合并发版，并带完整备份、健康检查和失败自动回滚完成部署。

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/flow-dark.svg">
  <source media="(prefers-color-scheme: light)" srcset="assets/flow-light.svg">
  <img src="assets/flow-light.svg" width="100%" alt="监听信号、隔离 Git worktree、修复并验证，然后自动应用、创建 PR 或等待 Telegram 审批">
</picture>

## 核心功能

| 故障自动修复 | 多仓 PR 审计、发版与部署 |
| :--- | :--- |
| **不打扰你的工作区**<br>修复在仓库外的独立 Git worktree 中运行，不会在当前目录切换分支，也不会动你的未提交改动。 | **每个 PR 独立一个 Telegram 话题**<br>跨多个仓库轮询开放 PR（支持 ETag 缓存）。每个 PR 对应一个 Telegram Forum 话题，只维护一张汇总卡片，并附带完整 Markdown 审计报告。 |
| **先验证，再信任**<br>先在干净基线上跑一次检查，过滤偶发报错。校验命令前后还会检查受保护文件和测试篡改。 | **非 root 无网沙箱审计 PR**<br>在 Linux 上，PR 构建测试与独立复审运行在断网 `bwrap` 沙箱（`--unshare-all`）中，模型请求经宿主机本地套接字转发（以 `root` 运行守护进程时通过 `setpriv` 分配 `62000-64999` 临时 UID，非 root 运行时走 `--unshare-user`）。 |
| **只运行一个静态二进制文件**<br>内置 SQLite，使用 `CGO_ENABLED=0` 和主动轮询 Telegram。无需 Docker 集群、Redis，也无需公网 IP。 | **本地先过检，部署带自动回滚**<br>先在隔离目录完成 squash 合并、版本号更新与发布检查，全绿后再推远端并创建 Release。部署前先全量备份目标路径，探针或稳定期失败会自动回滚并复检旧版。 |

## 快速开始

### 环境要求

- Git 2.38 及以上版本
- 从源码构建需要 Go 1.26.4+（见 [go.mod](go.mod)）
- 本机已安装至少一个编程 Agent CLI（`agy`、`pig`、`claude` 或 `codex`）
- Linux `bwrap`（bubblewrap），用于 PR 沙箱审计与 `pig` / `pi` 自动修复隔离
- 可选：启用自动提 PR（`autopilot.pr_mode = true`）时需要已登录的 GitHub CLI（`gh`）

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

Telegram 控制使用主动长轮询，即使在内网也不需要暴露端口。

```bash
export NIGHTWATCH_TELEGRAM_BOT_TOKEN="<your-bot-token>"
export NIGHTWATCH_TELEGRAM_CHAT_ID="<your-chat-id>"
```

在 `nightwatch.toml` 的 `delivery.telegram.allowed_user_ids` 中填入你的数字 Telegram User ID，测试连通性后启动：

```bash
nightwatch telegram test
nightwatch daemon
```

## PR 交付流程

在 `nightwatch.toml` 中使用 `[[repos]]` 配置多个仓库（替代单仓 `[repo]`），并在开启话题功能的 Telegram 超级群里启用 `delivery.telegram.forum_topics_enabled = true`：

1. **自动发现**：守护进程使用只读令牌 `NIGHTWATCH_GITHUB_READ_TOKEN` 轮询各仓开放 PR，并为每个 PR 创建独立 Telegram 话题。
2. **沙箱审计**：在无网非 root `bwrap` 沙箱里跑确定性检查与多角色代码审计。触碰受保护控制文件会直接拦截；审计完成后在话题里发出汇总决策卡片与 `.md` 全文报告。
3. **Telegram 决策**：用卡片按钮或 `/approve <rev>` 批准，点击 Refine 补充修改意见，用 `/bump` 切换版本号档位（`patch`、`minor`、`major`、`skip_release`），或用 `/reject` 拒绝。PR 推送新提交时，旧审批会自动作废并触发重审。
4. **本地验证与发版**：获批后，在隔离目录执行 squash 合并、同步更新 `VERSION` 与 `CHANGELOG.md` 并跑完整本地发布校验，全部通过后才使用独立写令牌 `NIGHTWATCH_GITHUB_WRITE_TOKEN` 推送分支与标签。支持脚本产物直传（`script_assets`）与打标签触发 CI 发版（`tag_triggers_ci`）两种模式。
5. **事务部署与回滚**：支持 `archive_install`、`binary_swap` 与 `command` 三种部署策略。换版前先完整备份目标路径，换版后运行健康探针与稳定期检查；任一失败都会自动恢复备份并重新检查旧版本是否健康。已部署卡片保留紧急回滚按钮，完成的话题在 24 小时后自动归档关闭。

## 自治模式

可随时通过 `nightwatch mode <模式>` 或在 Telegram 中发送 `/mode` 切换故障修复自治模式。

- **`propose`（默认）**：验证补丁后发送审批卡片，可以批准、补充意见继续修改、拒绝或撤销。
- **`autopilot`**：评估风险并在最新 `HEAD` 上重新验证，低风险修复会自动交付。风险较高的改动仍需要人工批准。
- **`shadow`**：在隔离 worktree 中静默修复和验证，不发送通知，也不修改目标分支。
- **`diagnose`**：以只读方式运行 Agent，只输出根因报告，不修改文件。

| 自动应用 | 自动提 PR | Telegram 审批 |
| :--- | :--- | :--- |
| **适用场景**：允许直接更新分支的低风险修复。 | **适用场景**：开启分支保护、习惯在 GitHub 评审的仓库。 | **适用场景**：补丁或 PR 交付前需要你亲自确认。 |
| **交付方式**：`autopilot` 模式且 `pr_mode = false` 时更新目标分支。远程推送需显式开启 `auto_push`。 | **交付方式**：`autopilot` 模式且 `pr_mode = true` 时推送修复分支，并通过已登录的 `gh` 创建 PR。 | **交付方式**：`propose` 模式与 PR 流程发送验证卡片，通过按钮完成批准、追问、拒绝或回滚。 |
| **风险控制**：风险与改动规模上限、最新基线复验，默认在应用后复检并在失败时回滚。 | **风险控制**：发布前检查风险上限并做最新基线复验。自动合并默认关闭。 | **风险控制**：批准前完成验证、数字用户白名单、提交哈希校验与冲突检查。 |

## 常用命令

### 命令行

| 命令 | 说明 |
| :--- | :--- |
| `nightwatch init` | 探测仓库技术栈并生成 `nightwatch.toml` 与初始剧本。 |
| `nightwatch doctor` | 检查 Git 版本、可用 Agent CLI、校验命令与配置完整性。 |
| `nightwatch demo [--autopilot]` | 在临时沙箱仓库中完整跑一遍修复与验证流程。 |
| `nightwatch daemon [--config PATH]` | 启动守护进程、主动监听器、PR 交付流水线、本地 Webhook 服务与 Telegram 机器人。 |
| `nightwatch telegram test` | 检查 Telegram 凭据、注册斜杠命令并发送测试消息。 |
| `nightwatch mode [模式]` | 查看或切换自治模式（`shadow`、`diagnose`、`propose`、`autopilot`）。 |
| `nightwatch status` | 查看守护进程状态、近期任务、自动合入统计与费用消耗。 |
| `nightwatch cards` / `show <id>` | 列出待处理或历史审批卡片，或查看单张卡片详情。 |
| `nightwatch approve <id>` / `undo <id>` | 将通过校验的卡片合入目标分支，或撤销已应用的改动。 |
| `nightwatch refine <id> -m "..."` | 附带修改意见，在原有 worktree 中继续迭代补丁。 |
| `nightwatch emit` / `run-once` | 手动提交一条故障事件，或单次处理队列中的任务后退出。 |

### Telegram 机器人命令

运行 `nightwatch telegram test` 或 `nightwatch daemon` 时会自动注册以下菜单命令：

- **全局管理**：`/status` · `/digest` · `/memory` · `/cards` · `/card <id>` · `/prs` · `/trace` · `/doctor` · `/mode` · `/pause` · `/resume` · `/emit <描述>` · `/flush` · `/circuits` · `/reset`
- **卡片与 PR 话题操作**：`/approve <编号或版本号>` · `/reject` · `/bump <patch|minor|major|skip_release>` · `/refine <编号> <意见>` · `/undo <编号>` · `/cancel <任务编号>`

## 配置说明

在仓库根目录执行 `nightwatch init` 或复制 [nightwatch.example.toml](nightwatch.example.toml) 为 `nightwatch.toml`。日常单仓配置通常只需修改以下几项：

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
<summary>多仓 PR 流水线、沙箱与环境变量说明</summary>

- **多仓配置（`[[repos]]`）**：与单仓 `[repo]` 二选一。每个仓库可单独配置 `[repos.pr_poll]`、`[repos.audit]`、`[repos.release]`（`script_assets` 或 `tag_triggers_ci`）、`[repos.deploy]`（`archive_install`、`binary_swap` 或 `command`，必填 `target_paths`）以及 `[repos.healthcheck]`（`http_url` 或 `probe_cmd`）。
- **PR 审计沙箱（`[sandbox]`）**：配置 Linux `bwrap` 隔离参数（`fail_closed = true`、`tmpfs_size_mb`、`ro_bind_paths`、`allowed_tools = []`）。PR 审计始终强制断网（`--unshare-all`），宿主机侧模型转发读取 `NIGHTWATCH_LLM_UPSTREAM_URL` 与 `NIGHTWATCH_LLM_API_KEY`，不向沙箱注入密钥。
- **读写令牌分离（`[credentials]`）**：`NIGHTWATCH_GITHUB_READ_TOKEN` 仅用于只读拉取与 PR 轮询，`NIGHTWATCH_GITHUB_WRITE_TOKEN` 仅用于审批后的远端推送与创建 Release。启用发版或部署且 `enforce_token_separation = true` 时，两个变量必须分别配置且值不同。
- **代理回退链（`[network]`）**：`proxy_fallback_chain` 指定按序代理列表并保持本机回环直连（填 `["direct"]` 表示仅直连，留空 `[]` 会使用内置本机代理回退链）。
- **Telegram 话题控制（`[delivery.telegram]`）**：配置 `forum_topics_enabled = true`、可选 `general_thread_id`、`close_topic_after_hours = 24` 与 `max_msgs_per_minute = 20`。
- **主动监听（`[watchers.health_probe]`、`[watchers.log_tail]`、`[watchers.github_actions]`）**：无需 Webhook 即可监听 `HEAD` 变更后的健康检查、追踪轮转日志文件，或轮询 GitHub Actions 失败记录。
- **Webhook 与预算限制（`[daemon]`、`[budget]`、`[debounce]`）**：默认监听 `127.0.0.1:7420`，支持带签名校验的 GitHub（`/webhooks/github`）、Sentry（`/webhooks/sentry`）、GitLab（`/webhooks/gitlab`）与 Standard Webhooks（`/v1/events`），并限制单次、每小时和每日花费上限与熔断退避。
- **其他环境变量**：`NIGHTWATCH_TELEGRAM_BOT_TOKEN`、`NIGHTWATCH_TELEGRAM_CHAT_ID`、`NIGHTWATCH_GITHUB_TOKEN`（旧版 Actions 监听器兜底）与 `XDG_DATA_HOME`（默认状态目录为 `$XDG_DATA_HOME/nightwatch`，须位于目标仓库之外）。

所有配置项与默认值见 [nightwatch.example.toml](nightwatch.example.toml)。

</details>

## 部署方式

项目提供了开箱即用的 systemd 模板 [deploy/nightwatch.service](deploy/nightwatch.service) 与 [deploy/nightwatch-alert@.service](deploy/nightwatch-alert@.service)：

```bash
install -m 0755 bin/nightwatch /usr/local/bin/nightwatch
install -m 0644 deploy/nightwatch.service /etc/systemd/system/nightwatch.service
install -m 0644 deploy/nightwatch-alert@.service /etc/systemd/system/nightwatch-alert@.service
systemctl daemon-reload && systemctl enable --now nightwatch
```

模板默认使用专用的低权限 `nightwatch` 系统用户（走非特权 `bwrap --unshare-user`，不使用仅限 root 的 `setpriv` 临时 UID 切分）。将令牌保存在权限为 `0600` 的 `/etc/nightwatch/nightwatch.env` 中，并确保同一个 `daemon.state_dir` 只运行一个守护进程实例。若 PR 审计阶段工具位于 `/root` 下或需要 `62000-64999` 临时 UID，请先阅读 [deploy/nightwatch.service](deploy/nightwatch.service) 注释后再决定是否改用 `User=root`。

## 安全与限制

- **单用户白名单**：列入 `delivery.telegram.allowed_user_ids` 的数字 Telegram User ID 可以触发修复并批准 PR 发版与部署；该列表为空时，系统会拒绝所有来自 Telegram 的命令与按钮操作。
- **受保护控制文件**：自动任务与 PR 前置检查都会拦截对 `Makefile`、`GNUmakefile`、`.github/**`、`.gitlab-ci.yml`、`nightwatch.toml`、`.nightwatch/**`、`.pig/**`、`.gemini/**`、`AGENTS.md`、`CLAUDE.md`、`.env*` 与 `.gitmodules` 的修改。
- **两套不同的 `bwrap` 沙箱**：PR 审计运行在严格断网（`--unshare-all`）、非 root、零宿主机凭据的 Linux `bwrap` 沙箱中；故障修复的 `pig` / `pi` 引擎使用轻量 PID 与只读根目录隔离（遮蔽 `~/.ssh`、`~/.aws`、`~/.config/gh`、`~/.docker`、`~/.git-credentials`、`~/.netrc` 与 `/etc/nightwatch`），但保留网络供编程 Agent CLI 调用上游模型。
- **审批前后的信任边界**：人工审批前，PR 代码运行在断网 PR 沙箱中。人工批准后，发版与部署脚本（`release-check.sh`、`install_cmd`、`rollback_cmd`）在守护进程同一系统用户下运行（子进程环境已剥离凭据且 git askpass 用完即删），因此批准前请确认仓库内的发版与安装脚本改动可信。
- **跨平台沙箱差异**：PR 沙箱审计与 `pig` / `pi` 自动修复隔离需要 Linux `bwrap`。在 macOS 上，`agy` 和 `codex` 使用各自沙箱；`pig` / `pi`、`claude` 与自定义 `exec` 引擎在 `autopilot` 模式下需要显式开启 `autopilot.allow_unsandboxed_engine = true`。
- **单实例约束**：不要把两个正在运行的 `nightwatch daemon` 指向同一个 `daemon.state_dir`，否则启动恢复会把另一个实例的在途任务误判为崩溃残留。
- **本地状态接口**：`/v1/status` 与 `/v1/cards` 仅接受本机回环请求；如需对外暴露带验签的 Webhook 接口，请在 `daemon.listen_addr` 前放置 TLS 反向代理。

## 本地开发

仓库以 `make check` 作为唯一验证入口：

```bash
make check             # 执行 gofmt、go vet、go test -race -count=1 ./... 与静态构建
make release-check     # 检查版本号、开源协议、更新日志、CI 配置、文档卫生与 --version 输出
make release-artifacts # 交叉编译 linux/darwin amd64/arm64 静态二进制与 SHA256SUMS
```

延伸文档：

- [架构设计](docs/ARCHITECTURE.md)
- [领域术语表](CONTEXT.md)
- [架构决策记录](docs/adr/)
- [前置调研报告](docs/research/)
- [更新日志](CHANGELOG.md)

## 开源协议

[MIT](LICENSE)
