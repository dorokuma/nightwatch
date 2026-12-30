# Nightwatch 架构设计蓝图（Architecture Blueprint v0.2）

> **一句话定位**：Nightwatch 是一个零外部集群依赖、单静态二进制（Go + SQLite WAL）的事件驱动研发自治与 PR 全链路交付守护进程。它在不打扰开发者主工作区的前提下，同时覆盖两类后台闭环：一是消费 CI/日志/健康信号在外部隔离 `git worktree` 中自动修复缺陷；二是跨多仓自动发现 GitHub PR，在非 root 无网 `bwrap` 沙箱中执行确定性门禁与多角色审计，经 Telegram Forum Topics（`1 PR = 1 Topic`）由人拍板后，完成本地先行验证合入、GitHub Release 发布与带全路径快照、健康/稳定期探针及旧版复检回滚的事务化生产部署。

---

## 1. 核心架构不变量（System Invariants）

Nightwatch 的所有模块实现与测试断言必须无条件满足以下六大不变量：

1. **Invariant 1 — 主工作区神圣不可侵犯（Zero Main-Worktree Pollution）**  
   后台排查、补丁生成、门禁测试及失败回滚全程在主仓库目录树之外（默认 `$XDG_DATA_HOME/nightwatch/worktrees/<repo_id>/<run_id>`）的游离 `git worktree --detach` 中执行；严禁修改主工作区 `HEAD`、`.git/index`、未提交缓冲区，严禁在验证与导出前向 `refs/heads/*` 创建垃圾分支。
2. **Invariant 2 — 自治单跳防自激闭环（Single-Hop Autonomous DAG）**  
   凡命中内部工作路径（L1）、Bot 身份签名（L2）、`X-Nightwatch-Run-ID` / `[skip nightwatch]` 水印（L3）、本地因果产物账本 `hop_count >= max_autonomous_hops`（默认 `1`，L4）或指纹冷却窗口（L5）的事件，必须在摄取入口被确定性静默丢弃。
3. **Invariant 3 — 耐用可恢复且外部副作用至多一次（Durable Single-Node Execution）**  
   所有状态变更经由本地 SQLite WAL（`1 Writer BEGIN IMMEDIATE + N Readers`）配合 `boot_uuid` 租约与单调递增 `fencing_token` 提交；外部通知与分支写回通过 `run_steps` 两阶段意图账本（`INTENT_LOGGED -> COMPLETED`）保护，任意时刻进程 `SIGKILL` 重启后零丢单、零双发，且处于 `AWAITING_APPROVAL` 挂起期消耗 `0%` CPU。
4. **Invariant 4 — 未过双阶确定性门禁绝不交付补丁（Dual-Stage Deterministic Gate）**  
   无头 Agent 引擎零写凭据运行，无权自判成功。宿主必须在执行门禁命令**之前**通过 **Pre-Gate 受保护路径审计**（防篡改 `Makefile`/`.github/**` 触发宿主机 RCE），在 `make check` 返回退出码 `0` **之后**通过 **Post-Gate 反奖励作弊审计**（禁删测试文件、禁增 `.skip`/`t.Skip`/`nolint` 等跳过指令、校验爆炸半径与基线线性历史），方可进入 `AWAITING_APPROVAL`。
5. **Invariant 5 — 有界预算与防震荡干净降级（Bounded Budget & Clean Escalation）**  
   受四维微美元硬预算断路器、指纹半开退避断路器与最多 `2` 次自愈重试（总计 $\le 3$ 次门禁）约束；一旦触发错误指纹重复/乒乓震荡、Tree OID 循环或爆炸半径越界，立即 `git reset --hard base_sha` 清理残次改动，降级为不含合入按钮的 `DIAGNOSED_BLOCKED` 诊断卡。
6. **Invariant 6 — 零冲突无损合入（Zero-Touch Safe Merge）**  
   人类触发 `Approve` 时，先通过 SQLite 乐观锁 CAS（`card_id, expected_rev`）防跨通道双点，再用 `git merge-tree --write-tree` 做零工作树内存冲突预检，并结合 `git worktree list --porcelain` 三路分流（未检出分支走原子 `update-ref`；主工作区当前检出分支在零脏文件交集下走安全 `--ff-only`；存在交集或代码冲突自动降级物化 `refs/heads/nightwatch/fix-<short_id>`）。

---

## 2. 端到端系统拓扑图（End-to-End Topology）

```mermaid
flowchart TB
    subgraph Sources["外部与本地事件源"]
        WH["HTTP Webhook (CI Failed / Sentry / Custom HMAC)"]
        CLI_EMIT["CLI / Log Pipe (nightwatch emit)"]
    end

    subgraph Guard["1. 摄取、防环与防抖治理层 (internal/ingest + internal/store)"]
        FUNNEL["5-Layer Anti-Loop Funnel\n(Path -> Bot Actor -> Trailer -> Hop>=1 Ledger -> Cooldown)"]
        FP["Sentry-Style Fault Fingerprinter\n(in_app Frames + Line-Drift Immunity + Noise Scrub)"]
        DEB["Dual-Timer Debounce Bucket\n(quiet_period + max_wait + Head/Tail Reservoir Sampling)"]
        SUPER["Phase-Aware Supersede & Pre-Flight Budget/Circuit Check"]
    end

    subgraph Engine["2. SQLite WAL 耐用状态机与工作区执行层 (internal/store + worktree + agent + gate)"]
        FSM[("SQLite WAL Durable Store\n(1 Writer BEGIN IMMEDIATE + N Readers)\nruns / run_steps / decision_cards / circuits")]
        WT["Isolated Worktree Manager\n($XDG_DATA_HOME/worktrees --detach + lock + refs/nightwatch/runs/*)"]
        AE["Pluggable AgentEngine Seam\n(Zero-Cred Env Scrub + PGID Timeout)\nAdapters: agy | pig | pi | claude | codex | exec"]
        GATE["Dual-Stage Verification Gate\nStage 1: Pre-Gate Protected Paths\nExec: make check + Secret Scrubber + Tail Extract\nStage 2: Post-Gate Anti-Tamper & 4D Thrash Guard"]
    end

    subgraph UX["3. 高信噪比交付与多通道控制面 (internal/delivery + cmd/nightwatch)"]
        CARD["5-Section Decision Card & CAS State\n(VERIFIED_READY vs DIAGNOSED_BLOCKED)"]
        APPLY["Zero-Touch Git Applier\n(git merge-tree --write-tree + 3-Way Safe Apply)"]
        CH["Pluggable Channels\nCLI Inbox | JSONL Sink | Standard HMAC Webhook | Telegram Bot"]
    end

    WH & CLI_EMIT --> FUNNEL --> FP --> DEB --> SUPER --> FSM
    FSM <--> WT
    WT --> AE --> GATE
    GATE -- "Retry (<=2) with Tail Feedback" --> AE
    GATE -- "Verified Green OR Escalated Blocked" --> CARD
    CARD --> CH
    CH -- "Approve / Reject / Refine / Takeover (CAS rev)" --> APPLY
    APPLY --> FSM
```

---

## 3. 深层模块划分与契约接缝（Deep Modules & Seams）

遵循 **Deep Modules（小接口、深实现、接缝即测试面）** 设计原则，代码库划分为高内聚模块与单一命令入口：

```text
nightwatch/
├── cmd/nightwatch/          # 单一二进制 CLI（init/doctor/demo/daemon/telegram test/mode/memory/trace/approve/undo/refine/takeover）
├── internal/
│   ├── config/              # TOML 声明式配置解析、环境变量密钥注入、四级自治模式（shadow/diagnose/propose/autopilot）与安全边界校验
│   ├── ingest/              # 污点清洗、五层防自激漏斗、抗行号漂移指纹、原生 GitHub/Sentry/GitLab Webhook 验签解析
│   ├── watcher/             # 零人工主动感知器（隔离 Worktree HealthProbe、偏移持久化 LogTail、GitHub Actions 轮询、v0.2 ETag GitHub PR 轮询）
│   ├── playbook/            # 仓库级 .nightwatch/playbooks/*.md 声明式 Playbook 解析与宿主安全防火墙（只紧不松，永不可提权至 autopilot）
│   ├── policy/              # 纯确定性 Autopilot 策略与量化风险评分引擎（0..100 分值、路径防火墙、爆炸半径、速率上限、评审阈值）
│   ├── store/               # SQLite WAL 单写多读池、防抖桶、耐用 FSM、步骤账本、情景修复记忆（fix_memory）、自动合入台账与自动维护
│   ├── worktree/            # 外部游离 Git Worktree、-pgid 执行器、Bors 最新基线内存合并复验、Post-Apply 独立验证、三路无损合入与秒级撤回
│   ├── agent/               # AgentEngine 窄接口 + agy/pig/pi/claude/codex/exec + 跨引擎自动容灾（FallbackEngine）+ 只读对抗 Diff 评审
│   ├── gate/                # Pre-Gate 受保护路径审计、多次连绿防抖执行（verify_repeats）、Secret Scrubber、Post-Gate 防作弊与 4D 震荡检测
│   ├── delivery/            # 五段式决策卡片、富格式 Telegram HTML 卡片、Forum Topics + 高密度 PR 决策卡 + 隔离意图分类器、ForceReply Refine、全套斜杠指令（含 /prs /digest /memory）与长轮询控制面
│   ├── sandbox/             # Linux 非 root 无网 bwrap 沙箱（root 宿主走 setpriv 62000-64999 临时 UID；非 root 宿主走 --unshare-user）+ overlayfs 工作层 + 宿主侧 UDS LLM 转发代理
│   ├── audit/               # PR 零信任审计编排：Go 确定性 Pre-Gate + 沙箱构建验证 + 多角色 reviewer/oracle（pig --mode rpc）+ 非 LLM jev 分诊
│   ├── release/             # 本地先行验证 squash 合入（纯英文 ASCII Conventional Commit）、SemVer/CHANGELOG 升级、Mode A（script_assets）与 Mode B1（tag_triggers_ci）发版引擎
│   ├── deploy/              # 事务化部署引擎（archive_install / binary_swap / command）：全路径快照、多跳防逃逸 tar 解压、HTTP/命令探针、稳定期观测与旧版健康复检原子回滚
│   ├── jev/                 # 非 LLM 分类器客户端（contract_lint / return_triage / gate_scan，失败降级人工核验不阻塞）
│   ├── netutil/             # 代理回退链 HTTP 客户端（强制回环直连绕过）
│   ├── doctor/              # 宿主机与仓库确定性体检（Git >= 2.38、agy/pig 引擎探测、门禁校验、栈自动探测）
│   └── daemon/              # 无头主调度循环、基线抖动盾、8 环零介入 Autopilot 闭环编排、PR 审计/发版/部署工作协程、启动恢复、孤儿清理与低噪日报
├── deploy/                  # systemd 服务模板（nightwatch.service 与 nightwatch-alert@.service）
└── docs/                    # 调研报告 (research/01..06)、架构决策记录 (adr/0001..0004) 与本文档
```

### 3.1 `internal/ingest` — 事件净化、五层防环与故障指纹深层模块

- **对外窄接口（Interface）**：
  - `EvaluateInbound(event TriggerEvent, history CausalityLookup) IngestVerdict`：一站式完成污点字符清洗（剥离零宽控制字符与危险 ANSI 转义）、五层防环漏斗裁决（返回 `Allowed` 或精确的 `DropReason`）、`ConcurrencyKey` 推导以及 32 字符归一化 `FaultFingerprint` 计算。
- **内部隐藏复杂度（Deep Implementation）**：
  1. **五层防环漏斗**：L1 内部工件路径（`.git/`、`worktrees/`、`*.sqlite*`、`*.log`）过滤 -> L2 Bot Actor/Author（`nightwatch[bot]`、`dependabot[bot]` 等）过滤 -> L3 Git Commit Trailers（`X-Nightwatch-Run-ID`、`Generated-By: nightwatch`、`[skip nightwatch]`）与隐藏 HTML 水印识别 -> L4 查询 `autonomous_artifacts` 表校验 `hop_count >= max_autonomous_hops (1)` -> L5 冷却期抑制。
  2. **跨语言堆栈归一化指纹**：自动解析 Go、Python、TypeScript/Node.js、Rust 报错堆栈，区分 `in_app` 业务帧与第三方库帧（`node_modules/`、`site-packages/`、`/pkg/mod/`），剥离 ISO 时间戳、UUID、十六进制指针地址、临时路径与绝对行号漂移，输出高稳定性的 `FaultFingerprint`。

### 3.2 `internal/store` — SQLite WAL 耐用状态机、防抖桶与双断路器深层模块

- **对外窄接口（Interface）**：
  - 防抖与抢占：`IngestIntoDebounce(...)`、`FlushDueBuckets(now)`、`SupersedeStaleRuns(concurrencyKey, newBaseSHA)`；
  - 租约与耐用生命周期：`RecoverOrphansOnBoot(currentBootUUID)`、`ClaimNextQueuedRun(workerOwner, leaseTTL)`、`HeartbeatRun(runID, fencingToken, leaseTTL)`、`RecordStepIntent(...)`、`CompleteStep(...)`、`TransitionRun(...)`；
  - 预算与指纹断路器：`CheckPreFlightBudgetAndCircuit(...)`、`RecordUsageAndOutcome(...)`；
  - 决策卡片 CAS：`CreateDecisionCard(...)`、`ApplyCardDecisionCAS(cardID, expectedRev, intent)`。
- **内部隐藏复杂度（Deep Implementation）**：
  - **双池连接拓扑**：`writerDB` 强制 `SetMaxOpenConns(1)` 且所有写操作封装在 `BEGIN IMMEDIATE` 短事务中；`readerDB` 支持并发只读查询；固化 `journal_mode=WAL`、`synchronous=NORMAL`、`busy_timeout=5000`、`foreign_keys=ON`。
  - **蓄水池防抖桶**：维护 `first_seen_ms`、`fire_at_ms = min(now + quiet_period, first_seen + max_wait)`、`coalesced_count` 及首尾代表性样本 JSON，兼顾 500:1 风暴折叠与零饥饿发车。
  - **四维微美元账本 + 指纹三态断路器**：使用整数微美元（`1 USD = 1,000,000 micros`）消除浮点累积误差；指纹连续失败 `K` 次进入 `OPEN` 指数退避，且仅在退避到期 **并检测到新人类基线 Commit**（或人工强制解锁）时转入 `HALF_OPEN`。

### 3.3 `internal/worktree` — 隔离 Git 工作树与零破坏合入深层模块

- **对外窄接口（Interface）**：
  - `Prepare(ctx, repoPath, runID, baseRef) (*Workspace, error)`
  - `ExecInGroup(ctx, dir, env, cmd) (ExecResult, error)`
  - `ResetClean(ctx, ws)` / `CommitCandidate(ctx, ws, meta) (commitSHA, treeOID, diffText, stats, error)`
  - `Teardown(ctx, ws)` / `ReconcileOrphans(ctx, repoPath, activeRunIDs)`
  - `ApplyZeroTouch(ctx, repoPath, targetBranch, patchSHA, runShortID) (ApplyOutcome, error)`
- **内部隐藏复杂度（Deep Implementation）**：
  - 按 `repoPath` 维护进程内 `RepoRefMutex` 并统一注入 `-c gc.auto=0 -c maintenance.auto=0` 根治并发 `.git/packed-refs.lock` 争用；
  - 外部目录 `--detach` 检出 + `git worktree lock` + `refs/nightwatch/runs/<run_id>` 保活 + 可选 `setup_cmd` 水合与槽位端口环境变量（`PORT=0`、`TMPDIR`）注入；
  - 独立进程组 `syscall.Setpgid` 执行与撤单级联清理（`SIGTERM(-pgid) -> grace -> SIGKILL(-pgid)`）；
  - `ApplyZeroTouch` 基于 `git merge-tree --write-tree` 与 `git worktree list --porcelain` 实现三路零破坏合入与自动冲突分支降级。

### 3.4 `internal/agent` — 可插拔无头 Coding Agent 接缝（Real Seam with Multiple Adapters）

- **接缝接口（Seam Interface）**：
  ```go
  type Engine interface {
      Name() string
      Propose(ctx context.Context, req ProposeRequest) (ProposeResult, error)
  }
  ```
- **具体适配器（Adapters）**：
  1. `agy`（默认一等公民）：封装 `agy --print ... --output-format json --json-schema ... --mode auto|plan --sandbox --disable-slash-commands`（在 `diagnose` 只读模式下自动切为 `--mode plan`，支持 `model` 与 `effort` 覆盖）；
  2. `pig` / `pi`（一等公民）：封装 `pig --mode json --no-session -p ...` 并流式解析 JSONL 事件流与 `$NIGHTWATCH_DIAGNOSIS_OUT`；
  3. `claude` / `codex` / `exec`：兼容 Claude Code、Codex CLI 及自定义脚本引擎；
  4. `FuncEngine`：确定性本地测试替身（支持在集成测试中模拟一次修复成功、首轮失败次轮自愈、篡改 `Makefile`、注入 `.skip` 作弊、无限震荡等全谱系场景）。
- **零写凭据清洗**：所有外部子进程启动前强制关闭 `stdin`（`/dev/null`），并通过 `ScrubbedEnv` 剥离 `GITHUB_TOKEN`、`GH_TOKEN`、`SSH_AUTH_SOCK`、`AWS_*` 及生产 `.env` 密钥。

### 3.5 `internal/gate` — 双阶防作弊验证门禁与四维防震荡裁判

- **对外窄接口（Interface）**：
  - `VerifyCandidate(ctx, VerifyInput) (GateReport, error)`
  - `EvaluateThrashing(history []AttemptSnapshot, current GateReport, limits Limits) (shouldStop bool, reason string)`
- **内部隐藏复杂度（Deep Implementation）**：
  1. **Pre-Gate 受保护路径硬拦截**：在运行 `make check` 前比对工作区全部变更路径（含未追踪文件），拦截 `Makefile`、`GNUmakefile`、`.github/**`、`.gitlab-ci.yml`、`.nightwatch*`、`nightwatch.toml`、`AGENTS.md`、`.env*`、`.gitmodules` 及 Linter 裁判配置修改；
  2. **宿主门禁运行、Secret Scrubber 与尾优先提取**：独立进程组运行 `verify_cmd`（默认 `make check`），脱敏高熵密钥（`sk-*`、`ghp_*`、`AKIA*` 及显式敏感值），保留关键报错帧与末尾汇总输出；
  3. **Post-Gate 反奖励作弊审计**：硬拦截测试文件删除、新增跳过/屏蔽指令（`.skip(`、`it.only(`、`t.Skip(`、`pytest.mark.skip`、`#[ignore]`、`eslint-disable`、`// nolint`、`# type: ignore`、`os.Exit(0)`、`sys.exit(0)` 等）及基线分叉改写；
  4. **确定性爆炸半径打分与 4D 震荡熔断**：自动计算 `LOW / MEDIUM / HIGH` 风险徽章；检测错误指纹停滞/A-B-A 乒乓震荡、Tree OID 重复与文件/行数爆炸半径越界。

### 3.6 `internal/delivery` & `internal/daemon` — 高信噪比卡片、多通道投递与守护主循环

- **五段式高密度卡片**：严格区分 `VERIFIED_READY`（含 `Approve & Apply`）与 `DIAGNOSED_BLOCKED`（物理禁用合入按钮，仅提供根因、复现证据、指纹静音与终端接管路径）；
- **多通道适配器接缝（`Channel` Seam）**：
  1. `JSONLSinkChannel`：持久化写入本地 `cards.jsonl` 与可选终端格式化输出；
  2. `WebhookChannel`：遵循 Standard Webhooks 规范（`webhook-id`、`webhook-timestamp`、`v1,<Base64 HMAC-SHA256>` 原始字节流签名与入站 300s 防重放验签）；
  3. `TelegramChannel`：HTML 等宽 Diff 卡片 + `< 64 Bytes` 紧凑 `callback_data`（`nw:<act>:<short_id>:<rev>`）Inline Keyboard + 原地按钮刷新。
- **守护主循环（`daemon.Supervisor`）**：统一协调启动孤儿恢复、防抖桶定时刷出、有界 Worker 池（支持 `context.CancelFunc` 实时响应 `Supersede` 撤单）、租约心跳续期与入站 HTTP HMAC Webhook Server。
- **v0.2 Phase 2A PR 控制面**：`internal/watcher/github_prs.go` 使用 `netutil.NewHTTPClient` 代理回退链与 Read-PAT（`ResolveGitHubReadToken`，绝不回退写 token），通过 SQLite cursor `watcher:github_prs:etag:<repoID>` 发送 `If-None-Match` 并在 `HTTP 304` 零开销返回；`per_page=50` 分页（`Link: rel="next"`，上限 5 页）、过滤 Draft 与 Labels、按 `author_association` + fork 判定 `IsExternal`，完整列表下消失的 PR 经单查 `GET /repos/<slug>/pulls/<number>` 确证 `state == "closed"` 后触发 `CLOSED_UPSTREAM`。
  Forum Topics 参数：`[delivery.telegram] forum_topics_enabled`、`general_thread_id`、`close_topic_after_hours=24`、`max_msgs_per_minute=20`；`CreateForumTopic`/`EditForumTopic`/`CloseForumTopic`/`ReopenForumTopic` 与 `SendHTMLInThread`/`SendDocumentInThread` 均走滑动窗口限流与 HTTP 429 `parameters.retry_after` 有界退避（≤3 次、单次 ≤30s）。每张 PR 决策卡按钮门控硬编码于 Go 严格状态白名单：`AWAITING_TG_DECISION` 按 `ParseError`/`ProtectedPathsHit`/`MustFix`/waiver 门控渲染（解析错误或保护路径命中仅 `px`）、`BLOCKED_PROTECTED_PATH` 仅 `px`、`DEPLOYED` 仅 `pd`、`PREPARING_WORKTREE`/`PRE_GATE_CHECK`/`AUDITING`/`REFINING` 仅 `pk`、其余全部状态返回 `nil`；自然语言批准意图仅弹预填 1-tap Inline 确认按钮，绝不直接改写状态。审计卡控在 `ApplyPRDecisionCASWithGuard` 的单一 `BEGIN IMMEDIATE` 事务内原子重读并重跑 `AuditReportJSON`/`GoGateEvidenceJSON` 门控，解析失败或保护路径命中或 `verify_passed=false` 一律 Fail-Closed。

### 3.7 多仓 Watcher 继承、过滤红线与凭据隔离

- **`log_tail.paths` 不继承**：v0.2 `[[repos]]` 多仓模式下全局 `[watchers.log_tail].paths` 不会自动 fan-out 到各仓；必须逐仓在 `[[repos.watchers.log_tail]]` 显式声明 `paths`，避免把 A 仓日志路径当作 B 仓游标读取。v0.1 单仓模式保持原样。
- **`github_actions.repo` 全局非空时仅匹配归一化等值仓**：多仓下若只设全局 `repo`，只有 `remote_repo` 归一化后与它等值（忽略协议/`.git`/大小写）的仓构建 `GitHubActionsPoller`；其它仓必须显式设置 `[[repos.watchers.github_actions]].repo`。
- **`github_prs` 独立按仓配置**：仅 `pr_poll.enabled = true` 且 `remote_repo` 非空的仓构建 `GitHubPRPoller`；`interval_sec < 5` 或缺少 `remote_repo` Fail-Closed。
- **凭据隔离**：Phase 2A 已交付并经测试固化 `worktree.IsolatedGitEnv`：按 `strings.ToUpper(key)` 大小写不敏感强剥离宿主机 `GIT_CONFIG_*`、`GH_*`、`GITHUB_*`、`SSH_*` 与 `GIT_DIR`、`GIT_WORK_TREE`、`GIT_INDEX_FILE`、`GIT_OBJECT_DIRECTORY`、`GIT_ALTERNATE_OBJECT_DIRECTORIES`、`GIT_COMMON_DIR`、`GIT_SSH`、`GIT_SSH_COMMAND`、`GIT_ASKPASS`、`GIT_TERMINAL_PROMPT`、`GIT_CREDENTIAL_HELPER`、`GIT_CONFIG_PARAMETERS`，仅注入干净强制值 `GIT_CONFIG_GLOBAL=/dev/null`、`GIT_CONFIG_SYSTEM=/dev/null`、`GIT_CONFIG_COUNT=0`、`GIT_TERMINAL_PROMPT=0`、独立 `0700` `GH_CONFIG_DIR`，并通过 `0700` 一次性 `GIT_ASKPASS` 脚本传递读 token（绝不拼入 CLI 参数或 remote URL）；Windows 上带 token 时直接报错拒绝构造无转义 `.bat` 脚本。Phase 2B/3 将把 `IsolatedGitEnv` 全面接入 PR 拉取/合并/发版子进程；当前 v0.1 `worktree.GHPRPublisher` 仍维持旧兼容路径，尚未全面接入该隔离环境。`config.CollectSecretValues` 汇总所有显式密钥供日志脱敏。

---

## 4. SQLite WAL 核心数据模型（Schema DDL Summary）

状态数据库默认位于 `$XDG_DATA_HOME/nightwatch/state.db`（与业务仓库完全物理隔离）：

| 表名 | 主键 / 唯一约束 | 核心职责 |
| :--- | :--- | :--- |
| `debounce_buckets` | `bucket_key` (`repo + branch + fingerprint`) | 双计时器滑动窗口防抖、风暴计数累加与首尾样本蓄水池采样 |
| `runs` | `run_id` | 耐用 FSM 状态、因果链（`correlation_id`, `causation_id`, `hop_count`）、租约（`lease_owner`, `lease_expires_at_ms`, `fencing_token`）、微美元预算消耗与工作树句柄 |
| `run_steps` | `(run_id, step_seq)` + `UNIQUE(idempotency_key)` | DBOS 式步骤完成缓存与外部副作用两阶段意图日志（`INTENT_LOGGED` / `COMPLETED`） |
| `decision_cards` | `card_id` | 乐观锁版本号 `rev`、五段式结构化卡片载荷、补丁快照 `patch_bundle`（防工作树超期驱逐丢数据）与审批状态 |
| `autonomous_artifacts` | `artifact_key` (`kind:value`, 如 `commit:<sha>`) | 记录 Nightwatch 自身生成的一切 Commit/Branch/PR 及其 `hop_count`，支撑 L4 间接因果环路拦截 |
| `fingerprint_circuits` | `(repo_id, fault_fingerprint)` | 指纹级连续失败计数、`CLOSED/OPEN/HALF_OPEN` 状态、`open_until_ms` 与 `last_failed_base_sha` |
| `suppressions` | `(repo_id, fault_fingerprint)` | 用户执行 `Reject & Mute` 或完成任务后的冷却静默截止时间 |
| `pr_workflows` | `workflow_id` + `UNIQUE(repo_id, pr_number)` | v0.2 PR 审计/审批/合入/发版/部署全生命周期状态、Head-Drift `rev`/`fencing_token`、TG Topic/卡片绑定与 24h 自动归档定时 |
| `pending_prompts` | `prompt_id` | 跨重启持久化的 Telegram `ForceReply` 补充意见/追问上下文（按 `expected_rev` + `expected_head_sha` 防错绑） |
| `repo_exclusive_locks` | `repo_id` | 单仓级发版/部署/回滚/GC 排他互斥锁（带单调 `fencing_token` 墓碑与 `(workflow_id, operation, holder_boot_uuid)` 防重入） |
| `release_records` | `release_id` | 本地验证与远端发版台账（`PLANNED -> STAGED_LOCAL -> PUSHED -> RELEASE_PUBLISHED -> VERIFIED / FAILED`） |
| `deploy_snapshots` | `snapshot_id` | 事务化部署全路径备份清单、探针/稳定期/回滚报告与跨世代 `pd` 校验依据 |

---

## 5. v0.2 零信任 PR 审计、本地先行发版与事务化部署架构

### 5.1 非 root 无网 `bwrap` 沙箱与 UDS LLM 中继（`internal/sandbox` + `internal/audit`）

- **Pre-Gate 与提级**：在进入构建前由 Go 确定性扫描全部变更路径（支持 `-c core.quotePath=false`、`git mv`、可执行位/符号链接/子模块模式与 `.gitmodules` 隐藏检查）；命中受保护控制面路径直接进入终态 `BLOCKED_PROTECTED_PATH`（仅允许 `px` 拒绝）。
- **内核级隔离**：PR 构建/测试与多角色 `reviewer`/`oracle`（`pig --mode rpc`）运行在无网（`--unshare-all`）、独立 PID 命名空间、overlayfs 隔离工作目录（`--overlay-src ... --tmp-overlay /work`）的 `bwrap` 沙箱内。以 `root` 启动守护进程时，宿主通过 `setpriv --reuid/--regid` 为每阶段切换独立非 root 临时 UID（`62000-64999`）；以非 root 账号（如推荐模板 `User=nightwatch`）启动时，退回非特权 `bwrap --unshare-user` 在服务账号自身 UID 下隔离（不提供 62000-64999 跨阶段 UID 切分，且 v0.2.0 默认阶段工具定位尚需非 `/root` 可读路径或 `User=root`）。
- **零密钥入沙箱**：宿主机启动仅绑定私有 `0700` 目录 / `0600` 权限 Unix Domain Socket 的 LLM 转发代理，沙箱内仅见指向 UDS 的占位配置，真实上游 URL（`NIGHTWATCH_LLM_UPSTREAM_URL`）与 API Key（`NIGHTWATCH_LLM_API_KEY`）永不进入沙箱进程或环境变量。

### 5.2 本地先行发版与事务化部署（`internal/release` + `internal/deploy` + `internal/daemon/pr_ship_worker.go`）

1. **推送前零远端污染**：在独立 `release-worktrees/<repo>/rel-*` 中执行本地 squash 合入（纯英文 ASCII Conventional Commit）、SemVer/子模块 `VERSION` 与 `CHANGELOG.md` 升级、以及完整的本地 `make check` / `release-check.sh` 校验；同时预检宿主工作区干净、无其它 worktree 检出目标分支且本地分支相对 `origin/<base>` 无未推送分叉提交（`ErrHostBranchDiverged`）。全部通过后才创建短生命周期 `GIT_ASKPASS` 执行 `git push --atomic`（脚本执行期磁盘零 Write PAT 明文）。
2. **双发版适配器**：
   - **Mode A（`script_assets`）**：执行 `./scripts/release-check.sh --out <stagingDir>`，用 `os.Lstat` 与 `O_NOFOLLOW` 拒绝任何软链或非常规资产后直传 GitHub Release 并运行 `--published` 复验。
   - **Mode B1（`tag_triggers_ci`）**：执行本地 `./scripts/release-check.sh` 后原子推送分支与 tag，轮询 GitHub Release 直到 CI 产齐平台二进制与 `SHA256SUMS`。
3. **事务化部署与旧版健康复检（Iron Rule 7）**：
   - `archive_install` 使用逐段跟随软链的多跳防逃逸 tar 解压器（`resolveTarSymlinkInsideRoot`，建时与解压后双检）；`binary_swap` 先完成全路径备份快照，再在同文件系统私有 `0700` 目录以 `O_CREATE|O_EXCL|O_NOFOLLOW` 暂存并在打开的 fd 上 `Chmod(0o755)` 后原子 `rename`（绝不向构建命令暴露活目标路径环境变量）。
   - 换版后强制执行主动健康探针与稳定期（soak）观测；任一步失败触发独立 2 分钟 `context.Background()` 自动回滚（不受 Go 请求 ctx 取消打断；但宿主机进程退出或 `systemctl stop` 仍会终止在途回滚，须由 `BootRecover` 告警收敛），且仅当旧版本恢复后健康复验通过才记 `ROLLED_BACK`，否则升级 `ROLLBACK_FAILED_MANUAL` 最高级别告警。
   - Telegram `pd` 应急回滚受仓库排他锁、跨世代守卫（禁止旧 PR 快照覆写更新世代）、回滚前安全备份（`pre-rb-*`）与防上游关 PR 篡改守卫保护。

---

## 6. 运行拓扑不变量与安全威胁模型（Security & Operational Boundaries）

### 6.1 单活守护进程不变量（Single-Active Daemon Invariant）

- 每个 `daemon.state_dir` 及其下的 `state.db` 严格遵循**单活实例（Single-Active Daemon）**部署拓扑：同一时刻只能有一个 `nightwatch daemon` 进程持有该状态目录。
- `BootRecover` 会依据当前进程新生成的 `boot_uuid` 将残留的旧 `boot_uuid` 在途任务（`MERGING`/`RELEASING`/`DEPLOYING` 与孤儿审计任务）收敛为可重试或 `BLOCKED` 告警；因此严禁并发启动第二个指向同一 `state_dir` 的 `nightwatch daemon` 进程。

### 6.2 审批后发版/部署同 UID 残余边界（Post-Approval Same-UID Boundary）

- **审批前（PR 审计阶段）**：完全处于非 root 临时 UID 无网 `bwrap` 沙箱与 UDS 转发隔离之下，PR 不可信代码接触不到任何宿主机文件、GitHub PAT 或 LLM API Key。
- **审批后（人机确认后的发版与部署阶段）**：Nightwatch 会剥离发版/部署子进程环境变量中的凭据并将 `GIT_ASKPASS` 限定在瞬时 `fetch`/`push` 窗口（脚本运行期磁盘零 askpass 明文），但已获人类批准合入的仓库脚本（`release-check.sh`、`install_cmd`、`rollback_cmd`）在当前版本与守护进程同 UID 运行。在同 UID 边界下，操作系统不阻止子进程读取 `/proc/$PPID/environ`；因此**审批阶段必须确保仓内发版/安装脚本变动已通过受保护路径与人工审阅**，生产部署建议使用最小权限专用账号与细粒度单仓 Write PAT。

### 6.3 安全威胁模型总结

| 威胁向量 | 防御机制所在模块与代码硬边界 |
| :--- | :--- |
| **恶意 PR/报错日志 Prompt Injection 诱导篡改控制面触发宿主机 RCE** | `internal/gate` 与 `internal/audit` Pre-Gate 扫描全部变更路径（含 rename/symlink/submodule），命中受保护路径直接阻断（PR 进终态 `BLOCKED_PROTECTED_PATH`）。 |
| **PR 审计阶段窃取宿主机文件、GitHub PAT 或 LLM Key** | `internal/sandbox` 无网 `--unshare-all` + `--tmpfs /` + overlayfs + 宿主侧 UDS LLM 中继（沙箱内零凭据；`root` 启动时叠加 `setpriv` 62000-64999 临时 UID，非 root 推荐模板 `User=nightwatch` 走 `--unshare-user` 服务账号 UID，无跨阶段 UID 切分）。 |
| **Mode A 发版脚本或解压归档通过软链外泄/覆写宿主机文件** | `internal/release` 暂存资产逐段 `Lstat` + `O_NOFOLLOW`；`internal/deploy` tar 逐段软链解析（正逆序双检）+ `binary_swap` 私有 `0700` `O_EXCL|O_NOFOLLOW` 暂存与 fd 级 `Chmod`。 |
| **Agent 删单测或加 `.skip` 骗过退出码 `0`（Reward Hacking）** | `internal/gate` Post-Gate Diff 审计器硬拦截测试文件删除与跳过/静默原语净增。 |
| **自触发事件风暴或 LLM 多轮死循环刷爆账单** | `internal/ingest` 5 层防环（`max_autonomous_hops=1`）+ `internal/store` 微美元四维预算硬断路器 + 指纹半开退避断路器。 |
| **错误部署、旧卡 `pd` 误点或上游关 PR 破坏线上服务与回滚通道** | `internal/deploy` 全路径快照 + 健康/稳定期探针 + 独立 2 分钟回滚上下文与旧版复验；`internal/daemon` 跨世代守卫 + 上游关 PR 白名单防护。 |
