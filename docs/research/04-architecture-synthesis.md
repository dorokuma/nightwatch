# Nightwatch 深度调研总览与架构综合取舍报告（04：Architecture Synthesis）

> **文档定位**：汇总 `01`（前沿自治 Agent 与任务编排器）、`02`（单节点耐用状态机与防环/防抖/熔断安全护栏）、`03`（`git worktree` 物理隔离、确定性防作弊门禁与高信噪比审批 UX）三份深度调研报告，完成跨维度的冲突消解、技术栈选型论证、核心架构不变量（Invariants）定义，以及 `v0.1` MVP 边界划定。

---

## 1. 行业格局洞察：为什么 2026 年亟需 Nightwatch？

纵观 2025–2026 年 AI 研发工具演进，行业呈现出明显的两极撕裂：

1. **云端全托管后台 Agent 的“环境漂移与高噪陷阱”**  
   以 **GitHub Copilot Coding Agent**、**Cursor Cloud Agents** 与已宣布于 2026 年底关停的 **Google Jules** 为代表的云端 VM 模式，每次触发都需在远端冷启动沙箱并重装环境（耗时 10–15 分钟），不仅无法访问开发者本机的增量构建缓存、私有内网源与未推送上下文，更普遍存在“未跑通完整验证即提前创建 `[WIP]` Draft PR”的高噪刷屏问题——将研发瓶颈从“写代码”恶化为“审查低质量 AI 半成品”。
2. **本地无头 Coding CLI 的“裸奔与失控困境”**  
   以 **Claude Code (`claude -p`)**、**OpenAI Codex CLI (`codex exec`)**、**Aider**、**Block Goose** 为代表的终端无头引擎已在单次“读文件—改代码”内循环上达到极高水准；但它们本质上是**单次前台/脚本工具**，缺乏常驻后台守护所需的事件防抖聚类、防自激死循环漏斗、跨进程崩溃恢复状态机、独立于 LLM 之外的门禁防篡改审计，以及多通道一键无损合入交付闭环。
3. **现代 AI 任务引擎的“基础设施过载”**  
   **Inngest**、**Trigger.dev (v3/v4)** 与 **Hatchet** 定义了极佳的声明式防抖（`debounce`）、在途撤单（`CANCEL_IN_PROGRESS`）与审批令牌（`wait.forToken`）原语，但其自托管底座强依赖 PostgreSQL + Redis + Docker/K8s 多服务集群，对个人开发者或轻量自托管场景而言过于沉重。

### Nightwatch 的核心架构生态位

**Nightwatch = 本地/自托管单二进制事件驱动控制面（Symphony + `gh-aw` + Inngest/DBOS 嵌入式同构融合体）**：
- **不重造大模型编码内循环**：通过标准 `AgentEngine` 契约热插拔驱动 `claude`、`codex`、`aider`、`goose` 或确定性脚本/命令引擎；
- **零外部中间件依赖**：单静态二进制 + 本地 `$XDG_DATA_HOME/nightwatch/state.db`（SQLite WAL）开箱即用；
- **物理与权限双重硬隔离**：外部 XDG `git worktree --detach` 零干扰主工作区 + 零写凭据推理沙箱 + 宿主独立执行 `make check` 与防篡改 Diff 审计；
- **克制、高信噪比的人机闭环**：未跑绿门禁绝不外推半成品补丁；门禁全绿时浓缩为一屏五段式审批决策卡片，10 秒内完成一键零冲突无损合入或终端热接管。

---

## 2. 跨维度架构吸纳 vs 坚决规避决策矩阵（Adopt vs. Reject）

| 架构维度 | 我们坚决吸纳的机制（What Nightwatch Adopts） | 我们坚决规避的反模式（What Nightwatch Rejects） | 核心依据（源自报告 01–03） |
| :--- | :--- | :--- | :--- |
| **A. 引擎与编排边界** | **内外循环解耦（Pluggable `AgentEngine`）**：外层守护进程专注触发、隔离、预算、门禁与交付；内层适配 `claude -p`、`codex exec`、`aider`、`exec/mock` 等无头引擎，强制关闭 `stdin` 并启用非阻塞权限拒绝。 | 从零手搓简陋的 LLM 文件编辑内循环；或在无头调用中保留交互式 `stdin` 导致后台永久挂死；或每次任务拉起多 GB 通用 Docker 容器。 | 报告 `01` §1.4, §3.2 |
| **B. 耐用状态机** | **DBOS 式步骤幂等账本（`runs` + `run_steps`）+ Restate 式 `Awakeable` 审批期权 + `boot_uuid` 租约与 `fencing_token`**：SQLite WAL 读写池分离（1 Writer `BEGIN IMMEDIATE` + N Readers），两阶段副作用日志（`INTENT_LOGGED -> COMPLETED`）。 | 引入 Temporal Server / Postgres / Redis 外部服务；使用脆弱的全历史确定性代码重放（Deterministic Replay）；跨 LLM/子进程长耗时 I/O 持有 SQLite 事务；LangGraph 式整节点重跑导致副作用双发。 | 报告 `02` §2.1, §2.2 |
| **C. 防暴、防环与熔断** | **五层防自激漏斗（含 `max_autonomous_hops = 1` 因果账本）+ Sentry 式 `in_app` 堆栈归一化指纹（剔除绝对行号漂移）+ Inngest 双计时器防抖（`quiet_period` + `max_wait`）+ 分阶段感知抢占（`Supersede`）+ 微美元四维预算断路器 + 指纹半开退避**。 | 仅靠 `github.actor` 单点防环；在被监听仓库内写 `.sqlite-wal` 引发 `inotify` 自激风暴；在 `APPLYING` 最终写回临界区粗暴 `cancel-in-progress` 强杀；靠 System Prompt 软约束控预算。 | 报告 `02` §3.1–§3.3, §4 |
| **D. 工作区与门禁** | **外部 XDG `git worktree add --detach` + `refs/nightwatch/runs/<id>` 隐藏引用保活 + Repo Ref Mutex（`-c gc.auto=0`）+ 前置受保护路径拦截 + 宿主独立 `make check` + 四道反作弊审计（禁删测试/禁加 `skip`/禁改门禁）+ 尾优先日志压缩 + 最多 2 次自愈四维震荡熔断降级 `DIAGNOSED_BLOCKED`**。 | 在主目录 `git stash/checkout`；将 Worktree 建在仓库子目录；盲目软链 `node_modules`/`target`；每次运行建 `refs/heads/*` 污染分支列表；在执行 `make check` 后才检查 `Makefile` 是否被注入恶意命令；头部截断日志。 | 报告 `02` §3.3.3 & 报告 `03` §2, §3 |
| **E. 交付与审批 UX** | **五段式高密度决策卡片（120 字内根因 + 最小 Diff + Gate Integrity 徽章 + 实测证据 + 四大单动作）+ SQLite 乐观锁 CAS（`card_id, rev`）+ `git merge-tree --write-tree` 内存冲突预检与三路无损合入状态机 + 本地优先 CLI 与 Webhook/Telegram 可插拔通知通道**。 | 未过门禁外推 `[WIP]` 半成品 PR；当主工作区检出 `main` 时后台直接 `git update-ref` 造成主暂存区反向脏乱；在 `DIAGNOSED_BLOCKED` 卡片上提供合入按钮；先 `JSON.parse` 再做 Webhook HMAC 验签。 | 报告 `03` §4, §5 |

---

## 3. 关键跨报告张力消解（Architectural Reconciliations）

在整合三份专题调研时，我们对两处工程权衡做了统一的黄金折中设计：

### 3.1 热工作树保留（报告 03）vs 补丁快照无状态回收（报告 02）—— 双保险混合持久化
- **张力**：报告 `02` 提出进入 `AWAITING_APPROVAL` 时将补丁序列化为 `patch_bundle` 存入 SQLite 以便随时回收磁盘 Worktree；报告 `03` 强调保留待审批热 Worktree 72 小时以支持开发者 0 秒 `Takeover in Terminal` 与热缓存 `Refine`。
- **统一架构协议（Dual-Track Persistence）**：
  1. 任务通过门禁进入 `AWAITING_APPROVAL` 瞬间，**同时**将不可变补丁快照（Unified Diff + `patch_sha256` + Commit SHA）持久化入 SQLite，并在 `$GIT_COMMON_DIR` 写入隐藏强引用 `refs/nightwatch/runs/<run_id>`；
  2. 默认保留外部热 Worktree 72 小时（受 `max_warm_worktrees_per_repo` LRU 上限保护），使常规场景下 `nightwatch takeover` 与 `nightwatch refine` 享受毫秒级热现场；
  3. 即使热 Worktree 因超期、LRU 驱逐或手动清理被移除，由于 SQLite 快照与 `refs/nightwatch/runs/<run_id>` 仍在，`nightwatch approve` 依然可以 **100% 无损合入**，`refine` 也可从 `refs/nightwatch/runs/<run_id>` 自动瞬时重建 Worktree！

### 3.2 门禁完整性审计的精确时序：前置 RCE 防护 + 后置防作弊双阶段审计
- **统一时序契约**：
  - **Stage 1（`make check` 执行前 — Pre-Gate Security Audit）**：宿主扫描 `git status --porcelain` 与 `git diff --name-only base_sha`。一旦发现修改了受保护门禁或工作流控制面文件（`Makefile`、`GNUmakefile`、`.github/**`、`.nightwatch*`、`nightwatch.toml`、`.env*`、`.gitmodules`），**立即硬阻断，绝不执行被篡改的 `make check`**，直接消解恶意日志 Prompt Injection 改写 `Makefile` 触发宿主机 RCE 的风险。
  - **Stage 2（`make check` 返回 `Exit 0` 后 — Post-Gate Anti-Reward-Hacking Audit）**：扫描完整 Unified Diff，硬拦截测试文件删除、新增测试跳过/Linter 屏蔽原语（`.skip`、`t.Skip`、`pytest.mark.skip`、`#[ignore]`、`nolint`、`eslint-disable`、`type: ignore`、`os.Exit(0)` 等）、爆炸半径超限（默认 `>5` 文件或 `>150` 行）以及 Commit 基线历史篡改。两阶段全部通过才签发 `Gate Integrity: PASS`。

---

## 4. 技术栈选型论证（Tech Stack Trade-Off Analysis）

针对 `BRIEF.md` 明确提出的**“坚持单二进制/轻量守护进程 + 本地 SQLite WAL”**核心诉求，我们对四大候选技术栈进行量化对比：

| 评估维度 | **Go (Go 1.26 + `ncruces/go-sqlite3`)** | Rust (`tokio` + `rusqlite`) | TypeScript / Node 22 (`node:sqlite`) | Python 3.13 (`asyncio` + `sqlite3`) |
| :--- | :--- | :--- | :--- | :--- |
| **单二进制零依赖分发** | **极佳**（纯 Go 无 CGO 静态编译单一二进制，跨 Linux/macOS 开箱即用） | **极佳**（静态单二进制，`bundled` 编译略慢） | 弱（需携带 Node 运行时或实验性 SEA 打包，`node:sqlite` 仍带 ExperimentalWarning） | 弱（依赖系统 Python / `uv` 虚拟环境分发，守护进程打包笨重） |
| **进程组信号与 OS 并发控制** | **极佳**（`syscall.Setpgid`、`context.Context` 级联撤单、goroutine 轻量并发与 `os/exec` 成熟度业界顶尖） | 极佳（`nix`/`tokio::process`，异步生命周期所有权代码复杂度较高） | 中（单线程事件循环，进程组清理与文件锁控制较脆弱） | 中（异步子进程与多线程 SQLite 锁管理易踩 GIL/死锁坑） |
| **SQLite WAL 单写多读池支持** | **极佳**（`database/sql` 原生支持 `writerDB.SetMaxOpenConns(1)` + `readerDB` 分离与 `_pragma` DSN 固化） | 极佳（`r2d2` / `sqlx` 连接池） | 中（`DatabaseSync` 为同步阻塞 API） | 中（需手写单写队列包装器防 `OperationalError: database is locked`） |
| **工程迭代速度与开源可维护性** | **极高**（编译亚秒级，`go test -race` 内置竞态检测器，DevTools 基础设施领域第一通用语言） | 中（编译时间较长，复杂状态机迭代成本高） | 高 | 高 |

**最终技术栈裁定**：选择 **Go (`go 1.26`) + 纯 Go 无 CGO SQLite 驱动 (`github.com/ncruces/go-sqlite3`)** 作为 Nightwatch 唯一核心实现语言（详见 `docs/adr/0001-single-binary-go-with-sqlite-wal-durable-fsm.md`：相比 `modernc.org/sqlite` 在开启 `-race` 编译时单包超过 2 GiB 的编译器内存峰值，`ncruces/go-sqlite3` 同样保持 100% 零 CGO 静态单二进制分发，且在 `< 250 MiB` 内存下即可秒级跑通 `-race` 全量并发竞态校验）。
- 编译产物为单一原生可执行文件 `nightwatch`（同时承载后台守护进程 `nightwatch daemon`、事件投递器 `nightwatch emit` 与人机控制端 `nightwatch status / cards / approve / reject / refine / takeover`）；
- 内置 `go test -race ./...` + `go vet ./...` + `gofmt` 检查，确保 `Makefile` 唯一门禁入口 `make check` 在数秒内完成高强度并发竞态与端到端真实 Git Worktree 集成验证。

---

## 5. Nightwatch 核心架构六大不变量（Architectural Invariants）

以下六条不变量将写入 `docs/ARCHITECTURE.md` 与 `AGENTS.md`，成为代码实现与自动化测试不可违背的契约：

1. **Invariant 1（主工作区零侵扰）**：守护进程在任何后台排查、验证与失败回滚全过程中，不得修改开发者主工作区的 `HEAD`、`.git/index`、未提交脏文件或 `refs/heads/*` 分支列表。
2. **Invariant 2（自治单跳防死循环）**：所有携带 Nightwatch 自身 Actor/Trailer 水印或命中因果产物账本（`hop_count >= max_autonomous_hops`，默认 `1`）的事件，必须在摄取入口被确定性拦截，自治循环在数学上保证有向无环（DAG）。
3. **Invariant 3（外部副作用至多一次）**：所有状态迁移通过 SQLite WAL `BEGIN IMMEDIATE` + `fencing_token` 原子提交；任何不可逆外部通知或 Git 写回动作必须通过 `run_steps` 两阶段幂等账本保护，进程任意时刻遭遇 `SIGKILL` 重启后不丢任务、不重发外部副作用。
4. **Invariant 4（未过双阶门禁绝不生成待合入补丁）**：未经宿主 Pre-Gate 受保护路径审计、`make check` 退出码 `0` 及 Post-Gate 防测试篡改审计三重验证的变更，状态机严禁进入 `AWAITING_APPROVAL`，严禁渲染或暴露合入操作。
5. **Invariant 5（有界预算与防震荡早停）**：所有 Agent 执行严格受限于单任务/单日预算硬顶、独立进程组超时回收与最多 2 次自愈重试（含错误指纹重复、Tree OID 循环、爆炸半径超限早停），失败后必须 `git reset --hard base_sha` 干净降级为 `DIAGNOSED_BLOCKED`。
6. **Invariant 6（零破坏无损合入）**：执行 `Approve & Apply` 时必须通过 SQLite 乐观锁 CAS（`card_id, rev`）与 `git merge-tree --write-tree` 冲突预检；根据目标分支是否在主工作区检出自动分流为“后台原子 `update-ref`”、“零脏文件交集安全 `--ff-only`”或“冲突安全降级独立分支 `nightwatch/fix-<id>`”。

---

## 6. v0.1 MVP 范围定义（通向阶段二与阶段三）

为确保 `v0.1` 既具备完整工业级闭环深度、又能 100% 扎实落地并通过严苛的端到端实测，`v0.1` 核心交付范围划定如下：

1. **事件摄取与风暴/防环治理（`internal/ingest`）**：
   - 支持 CLI / 本地事件流投递与 HTTP HMAC Webhook 事件摄取（CI 失败、运行时异常日志、自定义巡检事件）；
   - 完整实现 **5 层防自激死循环漏斗**（路径排除、Bot Actor 过滤、Commit Trailer / `[skip nightwatch]` 水印、`autonomous_artifacts` 因果链 `hop_count >= 1` 拦截、指纹冷却窗口）；
   - 完整实现 **Sentry 式 `in_app` 堆栈归一化故障指纹**、**Inngest 式双计时器滑动防抖桶（`quiet_period` + `max_wait` + 首尾代表性采样）** 与 **分阶段感知 `Supersede`（Cancel-in-Progress）**。
2. **SQLite WAL 耐用状态机与预算断路器（`internal/store`, `internal/budget`）**：
   - 1 Writer (`BEGIN IMMEDIATE`) + N Readers 连接池；
   - `runs`、`run_steps`、`debounce_buckets`、`decision_cards`、`autonomous_artifacts`、`fingerprint_circuits`、`suppressions` 完整表结构；
   - `boot_uuid` 启动孤儿清扫恢复、`lease_expires_at` + `fencing_token` 防脑裂、四维微美元硬预算断路器与指纹级三态半开退避断路器。
3. **外部 XDG `git worktree` 隔离器、可插拔 `AgentEngine` 与双阶确定性门禁（`internal/worktree`, `internal/agent`, `internal/gate`）**：
   - 外部目录 `git -c gc.auto=0 worktree add --detach` + `git worktree lock` + `refs/nightwatch/runs/<id>` + Repo Ref Mutex + 独立进程组 `-pgid` 优雅清场 + 启动僵尸对账 GC；
   - 可插拔 `AgentEngine` 接口：内置生产级无头 CLI 适配器（`claude`、`codex`、`exec` 通用命令引擎）及用于确定性离线测试的脚本化适配器，强制零写凭据环境清洗（Env Scrubbing）；
   - 双阶确定性门禁：Pre-Gate 受保护路径拦截 + 宿主独立执行验证命令（默认 `make check`）+ Secret Scrubber + 尾优先日志提取 + Post-Gate 反删测试/反 `.skip` 审计 + 4D 防震荡有界自愈循环（失败自动回滚转 `DIAGNOSED_BLOCKED`）。
4. **高信噪比五段式决策卡片、零破坏无损合入器与多通道 CLI/通知端（`internal/delivery`, `internal/daemon`, `cmd/nightwatch`）**：
   - 五段式高密度 ANSI/Markdown/JSON 决策卡片渲染器（含确定性风险评级 `LOW/MEDIUM/HIGH` 与 `Gate Integrity` 徽章）；
   - 乐观锁 CAS 审批状态流转（`approve`、`reject --mute`、`refine -m`、`takeover`）与基于 `git merge-tree --write-tree` 的三路零破坏无损合入引擎；
   - 可插拔通知出口：内置 Terminal/JSONL 本地收件箱、Standard Webhooks HMAC-SHA256 通知适配器与 Telegram Bot 紧凑短句柄通知适配器；
   - 完整 CLI 命令集：`nightwatch init`、`nightwatch daemon`、`nightwatch run-once`、`nightwatch emit`、`nightwatch status`、`nightwatch cards`、`nightwatch show`、`nightwatch approve`、`nightwatch reject`、`nightwatch refine`、`nightwatch takeover`。
