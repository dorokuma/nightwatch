# Nightwatch 前沿深度调研报告索引（Phase 1 Deep Research）

本目录收录了 `Nightwatch`（事件驱动的研发后台自治守护进程）在正式架构设计与编码启动前完成的系统化前沿调研与工程取舍报告：

1. **`01-frontier-agents-and-orchestrators.md` — 维度 A：前沿后台自治研发 Agent、无头 CLI 编排与事件驱动任务引擎拆解**
   - 深入剖析 OpenHands (`EventStream` 与容器沙箱利弊)、`github/gh-aw`（只读推理容器 + Safe Outputs 确定性特权门禁）、GitHub Copilot Coding Agent、SWE-agent ACI 原则；
   - 拆解 Claude Code (`claude -p`)、OpenAI Codex CLI (`codex exec` + OS 内核沙箱)、Aider、Block Goose 以及 OpenAI Symphony / Composio AO 的“外层控制面 + 可互换无头引擎后端”架构收敛；
   - 对比 Inngest、Trigger.dev (v3/v4)、Hatchet 的声明式流控原语及其嵌入式 SQLite WAL 同构降维路径。
2. **`02-durable-execution-and-safety-guards.md` — 维度 B & C：单节点耐用执行、事件风暴治理与安全熔断架构**
   - 横向拆解 Temporal、Restate、DBOS Transact、LangGraph `SqliteSaver`，确立单二进制 + SQLite WAL（1 Writer `BEGIN IMMEDIATE` + N Readers、`run_steps` 幂等账本、`boot_uuid` 租约、`fencing_token`、`Awakeable` 零 CPU 挂起）蓝图；
   - 设计五层纵深防自激死循环漏斗（含 `max_autonomous_hops = 1` 因果产物账本）、Sentry 式 `in_app` 堆栈归一化故障指纹、Inngest 双计时器防抖、分阶段感知 `Supersede`、微美元四维硬预算断路器与双平面防注入信任隔离。
3. **`03-worktree-isolation-gates-and-ux.md` — 维度 D & E：隔离工作区生命周期、确定性验证门禁与高信噪比人机审批交付**
   - 详述外部 XDG `git worktree add --detach` + `refs/nightwatch/runs/<id>` 零分支污染协议、Repo Ref Mutex、零膨胀依赖水合、进程组 `-pgid` 回收与双层 TTL 孤儿对账 GC；
   - 建立防“奖励篡改（Reward Hacking）”的四道门禁完整性硬审计、尾优先诊断日志提取、四维震荡熔断降级 `DIAGNOSED_BLOCKED`；
   - 定义五段式高信噪比决策卡片、基于 `git merge-tree --write-tree` 的三路零破坏无损合入状态机，以及 SQLite CAS 驱动的本地优先 CLI 与 Webhook/Telegram 多通道双向适配规范。
4. **`04-architecture-synthesis.md` — 跨维度架构综合、张力消解与技术选型裁定**
   - 汇总五大维度的“吸纳 vs 规避”决策矩阵，统一热工作树保留与补丁快照双保险机制、Pre-Gate + Post-Gate 双阶段门禁时序，完成 Go (`go 1.26` + `github.com/ncruces/go-sqlite3`) 技术栈论证、六大架构不变量定义与 `v0.1` MVP 交付边界。
5. **`05-peer-product-design-benchmark.md` — 22 款同类标杆竞品产品设计全景拆解与产品收口决策**
   - 横向拆解 Conductor、Superset (Paradev)、Crystal (Nimbalyst)、Vibe Kanban、OpenAI Symphony、Codex Desktop、Claude Code Automation、AWS Kiro Hooks、OpenCode v2、Composio AO、Gas Town、Sentry Seer、Datadog Bits AI SRE、Resolve AI、Linear for Agents、Trunk/Graphite/Renovate、Inngest/River/Lazygit；
   - 收口确立「纯无头 CLI + 免公网 IP Telegram Bot 双向控制面 + 原生 `agy`/`pig` 引擎」极简产品形态。
6. **`06-zero-touch-closed-loop-autonomy.md` — 全网全自动零介入闭环系统深度调研与 8 环 Autopilot 架构落地**
   - 系统调研 Meta SapFix & Sapienz、Google Passerine & AutoFix、Bors-NG（Not Rocket Science Rule）、Mergify 推测合并队列、Renovate `automerge`、Argo Rollouts 自动金丝雀与回滚、`gh-aw`、Nx Cloud Self-Healing CI、Reflexion / ExpeL 情景修复记忆与对抗式 Diff 评审；
   - 确立 8 环人工零介入全自动闭环架构：主动无 Webhook 感知器（Health Probe / Log Tail / GitHub Actions 轮询）→ 防环/抖动盾/双向 Fail-to-Pass → 情景记忆检索 + 跨引擎容灾（`agy` ⇄ `pig`）→ 多次连绿 + 只读对抗评审 → 确定性风险评分策略防火墙 → Bors 风格最新基线变基复验 → 合入后验 + 异常秒级自动回滚 → 自维护与低噪日报。
