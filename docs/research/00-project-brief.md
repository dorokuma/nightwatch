# 项目立项与深度调研任务书：Nightwatch（事件驱动的研发后台自治守护进程）

## 1. 背景与核心目标

当前日常研发中存在大量打断心流的被动“碎活”：
- CI / GitHub Actions 挂掉后看日志修 lint、类型错误与回归单测；
- 监控/日志流冒出新异常堆栈需要初步定位根因与构造最小复现补丁；
- 依赖升级破坏兼容性、代码变更后文档/配置滞后；
- 多仓库异步维护需要定期巡检与收敛。

现有 Coding Agent 大多停留在“人追着喂 Prompt 的前台聊天模式”，而拖拽式低代码工作流玩具又过于笨重脆弱、缺乏工程级隔离与确定性验证。

我们要从零打造一个开源级 DevTools 产品 —— **Nightwatch**（暂定名，你可根据调研结论完善子模块命名）：
一个运行在开发者本机或自托管服务器上的**事件驱动后台研发自治守护进程（Event-Driven Dev Autopilot Daemon）**，用代码/声明式配置编排触发器，后台静默拉起隔离工作区完成“事件感知 -> 防抖与防环过滤 -> 隔离排查与写补丁 -> 强制门禁实测验证 -> 状态持久化挂起 -> 推送高信噪比审批/一键合并卡片”的完整闭环。

---

## 2. 第一阶段强制任务：全方位前沿深度调研（Deep Research First）

> **重要原则**：严禁跳过调研直接拍脑袋堆砌代码！必须先通过广泛、深入的外部搜索与优秀案例拆解，吃透 2025–2026 业界最前沿的架构实践、闪光点与血泪教训。

请至少围绕以下 **5 个核心维度** 展开深度调研，并将扎实的结构化调研成果落盘至 `docs/research/` 目录：

### 维度 A：前沿后台自治研发 Agent 与开源/商业标杆拆解
深入调研但不限于以下代表性系统/范式的设计机制与局限性：
- **OpenHands (OpenDevin)** 后台/Webhook/GitHub Action 触发架构与 Runtime 隔离设计；
- **GitHub Agentic Workflows (`gh-aw`) / Copilot Coding Agent / SWE-agent** 的 Issue/CI-to-PR 异步自治循环、权限收窄与防注入护栏；
- **Claude Code / Aider / Goose / Codex** 在 Headless / Daemon / Cron / Webhook 场景下的社区优秀编排实践；
- **Trigger.dev / Inngest / Hatchet** 等现代面向 AI Agent 的事件驱动后台任务系统如何处理并发、重试、超时与流式可观测性。

### 维度 B：轻量级耐用执行与状态机持久化（Single-Node Durable Execution）
- 对比 **Temporal / Restate / DBOS / LangGraph Checkpointer** 的核心思想：如何在**不强依赖沉重分布式集群**（坚持单二进制/轻量守护进程 + 本地 SQLite WAL）的前提下，实现长周期异步任务的 Crash Recovery（进程重启不丢上下文、不重复执行高危副作用）与 **Human-in-the-loop Checkpointing**（遇到高风险决策或歧义时优雅挂起，收到人机审批信号后精准续跑）。

### 维度 C：事件风暴治理、防死循环与预算熔断（Safety & Anti-Loop Guards）
- **防自激死循环（Infinite Loop Prevention）**：Agent 自动提交补丁或评论触发新的 Webhook / Git Hook / CI 事件时，如何从溯源签名、因果链 ID、冷却窗口上彻底杜绝死循环？
- **去重与防抖聚类（Debouncing & Fingerprinting）**：同一报错 1 分钟涌入 500 条日志或连续 5 次 push 触发 CI 失败时，如何做滑动窗口合并、取消过时在途任务（Cancel-in-progress）与故障指纹归并？
- **成本与爆炸半径熔断（Circuit Breakers）**：单任务/单日 Token 与调用次数预算上限、连续失败退避策略、Prompt Injection（如外部 Issue/日志夹带恶意指令）的信任边界隔离。

### 维度 D：隔离工作区与确定性验证门禁（Isolated Worktree & Verification Gate）
- 守护进程如何在不干扰开发者主工作区的前提下，自动管理临时 `git worktree` 或轻量沙箱生命周期？
- 如何强制执行“**未跑绿验证门禁（如 `make check` / 测试集）绝不打扰用户或外推高噪半成品**”的铁律，并在多次自愈失败后输出清晰的阻塞诊断而非胡乱修改？

### 维度 E：高信噪比交付体验（High-Signal Delivery & Approval UX）
- 开发者最讨厌低质量刷屏告警。研究最优秀的交付物结构：如何把一次后台自治排查浓缩成一张极高信噪比的**交互式决策卡片**（触发事件溯源、根因一句话判定、最小 Diff 摘要、验证命令真实输出证据、一键 Apply/Merge / 打回重做 / 接管终端入口），并支持 CLI TUI + Webhook/Telegram 等可插拔通知出口。

---

## 3. 从零推进的执行路线图

1. **阶段一：深度调研报告落盘（当前立即启动）**
   - 创建 `docs/research/`，输出系统化的前沿案例对比矩阵、关键机制拆解与“我们该吸纳什么 / 坚决规避什么”的架构取舍报告（如 `01-frontier-case-studies.md`、`02-architecture-synthesis.md`）。
2. **阶段二：架构蓝图与高标准工程建仓**
   - 基于调研结论敲定最优技术栈与模块边界，编写详尽的 `docs/ARCHITECTURE.md`、`AGENTS.md`、`Makefile`（唯一检查入口 `make check`）、`CHANGELOG.md` 与 `README.md`。
3. **阶段三：从零实现 v0.1 MVP 核心闭环并实测验绿**
   - 按模块化迭代从零实现核心守护引擎（事件摄取与指纹防抖/防环器 -> SQLite WAL 持久化耐用状态机 -> 隔离 Git Worktree 执行与门禁验证器 -> Human-in-the-loop 审批状态流转与结果卡片交付器 + CLI 控制端），配齐完备的自动化测试并确保 `make check` 100% 通过。
