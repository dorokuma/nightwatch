# Nightwatch 竞品产品设计全景拆解与代际跃升蓝图（05：Peer Product-Design Benchmark）

> **调研目标**：在执行初次提交前，对 2025–2026 年同类型最具潜力的 **22 款标杆产品**开展产品设计、用户体验（UX）、信任爬坡机制与社区真实痛点（GitHub Issues / HN / Reddit / 安全披露）的全面拆解，精准定位同行结构性短板，制定将 Nightwatch 打造成**同类佼佼者（Best-in-Class）**的七大代际跃升特性并直接落地进代码库。

---

## 1. 同类竞品四大象限全景对比矩阵（2025–2026）

| 产品象限与代表 | 核心杀手级设计亮点 | 社区高频血泪痛点与致命短板 | Nightwatch 如何实现代际超越 |
| :--- | :--- | :--- | :--- |
| **一、本地并行 Worktree 驾驶舱**<br>Conductor (`conductor.build`) · Superset (`Paradev`) · Crystal (`Nimbalyst`) · Vibe Kanban | 自动环境探针与 `setup.sh` 水合、Diff-First 行内评论回流、一屏 Terminal Takeover、零门槛 `npx` 看板 | ① **纯人工触发**（无事件驱动 CI/日志自治）；② **严重审阅疲劳**（无确定性验证门禁，用户被迫盲审海量半成品 Diff）；③ Electron 内存黑洞、商业收购停服/闭源焦虑与僵尸 Worktree 吃光 SSD；④ Superset 默认权限过激 | 保持 **单静态 Go 二进制（零 Electron/零云代理）+ 外部游离 Worktree + 确定性双阶防作弊门禁**；同时吸收 **60 秒零摩擦 Onboarding（`init`/`doctor`/`demo`）+ 内嵌轻量本地 Web Diff 驾驶舱 + 行内 `Refine` 回流** |
| **二、大厂异步自治与 Playbook**<br>OpenAI Symphony · Codex Desktop App · Claude Code Automation · AWS Kiro Hooks | `WORKFLOW.md` 随仓版本化契约、Proof-of-Work 交接、Kiro 自然语言 Hook 构建器与 `command`（0 Token）vs `agent` 分层、Claude Remote Control | ① Symphony 默认 `approval_policy: never` + 不可信 Issue 拼接引发严重 **Indirect Prompt Injection**；② Kiro `FileSave` 与 Claude `Stop` Hook 屡发 **自激死循环与静默失败黑盒**，且频繁出现改测试/加 `|| true` 造假绿；③ Codex 桌面端配额瞬间烧干、夜间崩溃与会话永久死锁 | 推出**受宿主安全防火墙约束的 `.nightwatch/playbooks/*.md`**（Playbook 仅能收紧、永不可放宽宿主预算与受保护路径红线）；**`nightwatch trace`** 彻底消灭静默黑盒；**5 层防环（`hop=1`）+ Pre/Post 双阶防作弊审计**根绝假绿与注入 RCE |
| **三、云端自治自愈与高信噪比流控**<br>Sentry Seer · Datadog Bits AI SRE · Resolve AI · Linear for Agents · Trunk.io · Graphite Diamond · Renovate · Composio AO | **Sentry Seer** 分级停止点（RCA / Plan / PR）；**Resolve/Bits AI** Shadow Mode 影子评分卡与证据链；**Linear** `<10s` 确认 + 实时结构化 `plan` 列表 + 硬 `stop` 中止；**Trunk.io** 抖动单测拦截；**Composio** `ci-failed`/`changes-requested` 反应 | ① 云 SaaS 强绑定、昂贵遥测与公开 DSN 注入风险（如 Sentry CVE-2026-90999）；② Composio 单体 YAML 多仓冲突、无 Concurrency Key 并发竞态、Flaky 测试反复烧钱；③ 缺少本地零破坏 `git merge-tree` 合入与一键回滚 | 内置 **三级自治爬坡模式（`shadow` / `diagnose` / `propose`）** + **Pre-Agent 基线复现抖动盾（Flake Shield：基线已绿则 0 Token 直接归类 `NON_REPRODUCIBLE_FLAKY`）** + **原生零胶水 GitHub/Sentry/GitLab Webhook 解析与自动关闭已解决旧卡** |
| **四、高口碑单二进制 DevTools 控制台**<br>Inngest Dev Server · River UI · Temporal CLI · PocketBase · Stripe CLI · Lazygit | 单二进制 `go:embed` 本地 Web UI、单一多路复用 SSE 事件流、Step DAG 回放、`doctor` 诊断与 `demo` 30 秒顿悟时刻、Vim 风格单键操作（`j/k/a/x/r/t`） | 通用任务队列或 Git GUI，不具备编程 Agent 沙箱隔离、故障指纹防抖、门禁防作弊与多通道审批闭环 | 在 `bin/nightwatch` 单二进制内通过 `//go:embed` 内嵌 **防 DNS Rebinding / CSRF 加固的 `127.0.0.1` 暗黑工程驾驶舱（含 5 大视图与统一 SSE 流）** + 零公网 IP **Telegram Long-Polling 双向审批** |

---

## 2. 竞品共性五大死穴 vs Nightwatch 既有架构护城河

调研表明，Nightwatch 当前已完成的底层引擎在五个最致命的工程深水区已领先同类同行一整代：

1. **零主工作区污染（完胜 Kiro / OpenCode / 原地修改工具）**：外部 XDG 游离 `git worktree --detach` + 隐藏 `refs/nightwatch/runs/<id>` + `git merge-tree --write-tree` 三路无损合入，绝不破坏开发者 IDE 未提交缓冲区，绝不产生垃圾分支。
2. **宿主独立双阶防作弊门禁（完胜 Symphony / Superset / Kiro / Auto-Claude）**：无头 Agent 零写凭据；Pre-Gate 在跑 `make check` 前硬拦截 `Makefile`/`.github/**`/`.nightwatch/**`（封死 Prompt Injection RCE）；Post-Gate 硬拦截删测试文件、净增 `.skip`/`t.Skip`/`nolint` 伪造假绿。
3. **五层防自激单跳 DAG + 微美元硬预算断路器（完胜 Kiro `FileSave` 死循环 / Composio Flaky 烧钱 / Codex 配额黑洞）**：`max_autonomous_hops = 1` 因果账本 + 500:1 双计时器防抖桶 + 整数微美元四维断路器 + 指纹级半开指数退避。
4. **单静态 Go 二进制 + SQLite WAL + `-pgid` 进程组清场（完胜 Electron 内存黑洞 / Gas Town 烤机与僵尸进程）**：16 MiB 单体二进制，挂起态 0% CPU，重启瞬时恢复孤儿任务。
5. **100% 本地优先、开源零隐藏云代理、BYO-Agent（完胜 Conductor 商业停服 / OpenCode 默认云代理争议）**：零外部集群、零隐秘数据中继，热插拔驱动 `claude`、`codex`、`exec` 等任意无头引擎。

---

## 3. 决定同类领跑地位的七大代际跃升设计规范（立即落地）

为了让 Nightwatch 不仅底层内核最强，更在**首 60 秒上手体验、渐进式信任爬坡、真实 Webhook 零胶水接入、全链路可观测性与桌面/移动端交互闭环**上全面领先同类产品，立即落地以下七大跃升模块：

### 跃升 1：原生零胶水 Webhook 解析器（GitHub Actions · Sentry · GitLab CI）
- **`POST /webhooks/github`**：校验原始字节流 `X-Hub-Signature-256`（`sha256=<hex>`），基于 `X-GitHub-Delivery` UUID 幂等去重；原生解析 `workflow_run`、`workflow_job`（精准提取失败 Step）、`check_run`（提取 `output.{title,summary,text}`）与 `pull_request_review`（`changes_requested`）；安全处理 `head_branch == null`（Fork PR / Tag）；当 `conclusion == "success"` 到达时**自动归档同分支过期待审批卡片（`SUPERSEDED`）**。
- **`POST /webhooks/sentry`**：校验原始字节流 `Sentry-Hook-Signature`（**纯小写十六进制，无 `sha256=` 前缀**）与 `Sentry-Hook-Timestamp`（±300s 防重放）；原生解析 `event_alert`、`issue`、`error`，兼容 Sentry `tags` 二元组数组（`[["environment","production"]]`）并提取由外到内排序的 `in_app` 栈帧；当 `issue` 收到 `action == "resolved"` 时自动关闭对应旧卡。
- **`POST /webhooks/gitlab`**：常量时间校验 `X-Gitlab-Token`，原生解析 `Job Hook`（强制过滤 `build_allow_failure == true` 与基础设施故障 `runner_system_failure`）与 `Pipeline Hook`。

### 跃升 2：受宿主防火墙约束的仓库级声明式 Playbooks（`.nightwatch/playbooks/*.md`）
- 支持在目标仓库内签入 YAML Frontmatter + Markdown 正文的 Playbook 契约（匹配 `source_kind`、`branch_glob`、`log_pattern`、可选 0 Token 确定性 `pre_command`、自定义 `verify_cmd` 与专属诊断指引）。
- **超越 OpenAI Symphony 的硬性安全防火墙**：
  1. `.nightwatch/**` 在 Pre-Gate 中绝对不可被自治 Run 修改；
  2. Playbook **只允许收紧、绝不允许放宽**宿主机 `nightwatch.toml` 的安全护栏（不能抬高 `max_changed_files`/`max_changed_lines`、不能解除受保护路径、不能调高预算上限或关闭防作弊审计）；
  3. 外部污点日志依然严格隔离在 Nonce `<tainted_event_data>` 边界内。

### 跃升 3：渐进式信任爬坡（`shadow` / `diagnose` / `propose`）+ 基线抖动盾（Flake Shield）
- **`autonomy_mode`（支持全局配置及 Web Cockpit 一键热切换）**：
  - `shadow`：静默完成完整隔离验证并写入本地 **Shadow Scorecard**（零外部通知打扰、物理禁止合入），供团队一周内审计真实准确率；
  - `diagnose`：完成基线复现与根因定位，输出只读诊断卡（不修改仓库代码）；
  - `propose`：完整自愈验证并推送可一键 `Zero-Touch Apply` 的 `VERIFIED_READY` 决策卡。
- **Pre-Agent 基线复现抖动盾（`gate.baseline_check`）**：在首次调用昂贵 `AgentEngine` 前，可选在干净 `base_sha` 工作树中先跑一次 `verify_cmd`——若退出码已为 `0`，直接判定为 **`NON_REPRODUCIBLE_FLAKY`**（消耗 **0 LLM 轮次、$0.00**），从源头根治 Flaky CI 引发的噪音与烧钱循环。

### 跃升 4：Linear 风格实时活动时间线、全事件审计追踪（`nightwatch trace`）、硬中止与一键 `Undo`
- 新增 SQLite WAL 表 `run_activities`（结构化记录 `plan` / `thought` / `action` / `elicitation` / `response` / `error`）与 `ingest_audit_log`（记录每一条事件的 L1–L5 放行/丢弃精确原因、指纹与关联 Run ID）。
- **`nightwatch trace`**：一秒查清任意事件“为何被防环/防抖/断路器/抖动盾拦截”，彻底消灭黑盒焦虑。
- **硬中止（`Stop / Cancel Run`）与全局总闸（`Pause / Resume Autonomy`）**：一键向在途 Run 的独立进程组发送 `-pgid` 级联终止并清理 Worktree；一键暂停/恢复全部后台自治调度。
- **合入前干跑预览（`ApplyPreview`）与一键撤回（`nightwatch undo <card-id>`）**：在点击 `Approve` 前预先展示将走 `atomic_update_ref`、`checked_out_ff_only` 还是 `fallback_branch`；合入时持久化 `pre_apply_ref_sha`，支持安全一键回退。

### 跃升 5：免公网 IP 双向 Telegram Long-Polling 守护协程
- `nightwatch daemon` 原生内置出站式 Telegram `getUpdates` 长轮询器（笔记本/NAT 内网零 ngrok、零公网 IP 即可双向审批），校验 `allowed_user_ids` 白名单 -> SQLite CAS 原子审批 -> 立即调 `answerCallbackQuery` 消除客户端转圈 -> 调 `editMessageText` 原地锁定卡片按钮状态。

### 跃升 6：零 Electron、防 DNS Rebinding 加固的内嵌本地 Web Cockpit（`//go:embed` + 统一 SSE）
- 单二进制内置 `http://127.0.0.1:7420/` 暗黑工程控制台（零 npm 构建、零外部云代理、`< 30 MB` 内存）：
  - **严格本地安全防线**：默认仅监听 `127.0.0.1`，强校验 `Host` 白名单（拦截 DNS Rebinding），所有变更型 `POST` API 强制校验随 HTML 注入的随机 `X-Nightwatch-Token` CSRF 令牌；
  - **单一多路复用 SSE 流（`GET /api/events`）**：实时推送 Run 计划清单、活动事件、防抖桶倒计时、卡片决策与预算消耗；
  - **五大高效视图 + Vim 快捷键（`j/k/a/x/r/t/P`）**：Approval Inbox（带语法高亮 Diff、机器签章信任抬头、干跑合入预览、行内 `Refine`、一键 `Approve` / `Undo` / `Reject & Mute` / `Takeover`）、Live Run Timeline（含 `Stop` 与 `Replay`）、Event Funnel & Test Trigger Simulator（内置一键模拟 GitHub/Sentry/GitLab Webhook 面板）、Budgets / Circuits / Shadow Scorecard 面板、Doctor 健康体检面板。

### 跃升 7：60 秒“首张已验证卡片”三件套（`nightwatch init` 智能探针 · `nightwatch doctor` · `nightwatch demo`）
- **`nightwatch init`**：自动探测 Go/Node/Python/Rust 构建系统、`Makefile`、`git remote origin` 与本机已安装的无头引擎（`claude` / `codex` / `aider` / `goose`），生成量身定制的 `nightwatch.toml` 与示例 Playbook `.nightwatch/playbooks/ci-fix.md`。
- **`nightwatch doctor`**：确定性体检 Git 版本（检查是否 $\ge 2.38$ 支持 `git merge-tree --write-tree`）、无头引擎可用性、`verify_cmd`、`state_dir` 外置隔离、SQLite WAL 状态与孤儿工作树数量，输出一键修复建议。
- **`nightwatch demo`**：零配置 30 秒端到端真实演练沙箱——在临时目录构建真实 Git 仓库并注入单测 Bug，自动发射 **10 条并发报错风暴 + 1 条 Bot 自激回环事件**，现场演练 L2 防环丢弃 -> 10:1 防抖聚合 -> 隔离 Worktree -> 首轮失败次轮自愈 -> 双阶门禁全绿 -> 渲染五段式决策卡，绝不触碰用户任何真实仓库。

---

## 4. 产品落地架构收口决定（Telegram-First 无头极简主义 + 原生 `agy`/`pig`）

在完成竞品全量调研并进入交付收口阶段后，结合真实开发者的极简桌面工作流，对上述跃升 5/6/7 作出以下关键产品取舍（已在最终代码库中落实）：

1. **移除内嵌 Web UI，确立「纯无头 CLI + Telegram Bot 双向控制面」**：后台自治守护进程天然属于零干扰异步工作流，额外维护浏览器标签页（Web Cockpit）反而引入窗口切换噪音与本机 HTTP 攻击面。最终版本移除了 `internal/ui` 与 SSE 前端路由，将全部日常控制与实时感知收敛至 **零公网 IP Telegram Long-Polling Bot 控制面**：
   - **单消息原地进度演化（Zero-Spam Live Progress）**：单次 Run 全程只发 1 条静音状态消息，随执行阶段原地 `editMessageText`，终态直接演进为带内联按钮的五段式决策卡；
   - **原生 `ForceReply` 对话式 `Refine` 与原地 `Undo Apply`**：点按钮即可直接回复修改指令或一键无损撤回刚合入的补丁；
   - **完整斜杠指令菜单（`setMyCommands` 自动注册）**：`/status`、`/cards`、`/card`、`/trace`、`/mode`、`/pause`、`/resume`、`/doctor`、`/emit`、`/flush`、`/circuits`、`/reset`、`/cancel`、`/refine`、`/approve`、`/undo`、`/help`，所有回调与指令强制执行 `allowed_user_ids` 白名单鉴权。
2. **第一公民原生支持 `agy` 与 `pig` 编程引擎**：将 `agy`（Google Antigravity CLI：`--print --output-format json --json-schema --sandbox --disable-slash-commands`）设为默认首选引擎，并原生支持 `pig` / `pi`（Pi Coding Agent：`--mode json --no-session -p` JSONL 流式解析），同时保留 `claude`、`codex` 与通用 `exec` 适配器。
