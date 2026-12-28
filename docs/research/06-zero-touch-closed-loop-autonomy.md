# Nightwatch 全自动零介入闭环工程调研与落地设计（06：Zero-Touch Closed-Loop Autonomy）

> **调研目标**：针对「人工零介入（Zero Human-in-the-Loop）的纯自动化闭环研发流水线」，系统调研 2024–2026 年全球最具生产验证价值的全自动闭环开源项目、大厂工业级系统与前沿论文，提炼**既能实现真正人工零介入、又绝不沦为“失控 YOLO 盲提”**的核心架构规律，并直接设计落地为 Nightwatch `autonomy_mode = "autopilot"` 完整闭环内核。

---

## 1. 全网标杆全自动闭环系统全景拆解（2024–2026）

| 标杆体系 / 代表项目 | 核心闭环机制 | 生产级核心经验（值得吸纳） | 社区/生产致命翻车教训（必须规避） |
| :--- | :--- | :--- | :--- |
| **Meta SapFix & Sapienz**（大厂首创大规模生产自动修 Bug） | 崩溃探测 → 历史补丁模板/变异生成 → 双向测试验证 → 自动提交/回滚 | ① **双向 Fail-to-Pass 验证**：先在干净基线上证实故障复现，再验证补丁后通过，根绝假修复；② **自动 Revert 优先策略**：当复杂修复不可靠时，快速确定性回退优于强行修补 | 依赖重型基础设施与专有测试集群，中小仓库无法直接复刻 |
| **Google Passerine & AutoFix**（*Evaluating Agent-based Program Repair at Google*） | 机器/人工故障单 → 隔离沙箱代理修复 → 风险自适应分级验证 → 溯源自动回滚 | ① **Stakes-Adaptive Verification（风险自适应门禁）**：根据改动风险分值动态收紧验证深度与放行门槛；② **Origin-Traced Rollbacks**：每次自动合入绑定精确前置 SHA 与因果谱系，出事秒级精准回退 | 纯 LLM 自评（Self-Reported Success）在企业仓库中存在显著 Verifier Gap，必须以独立宿主执行门禁为准 |
| **Bors-NG（"Not Rocket Science Rule"）& Mergify Speculative Merge Queue** | 拉取待合入补丁 → **基于最新 `main` 实时变基/三路合并** → 隔离复测组合态 → 全绿才原子前推 | ① **绝不让并发漂移把主干合红**：补丁在旧基线上跑绿不算数，若合入前 `HEAD` 已被他人前推，必须在隔离态对合并后新树重跑验证门禁；② 失败立即剥离，零主干污染 | 传统云端合并队列强依赖 GitHub/GitLab 托管环境，本地仓库缺少同等原子保障 |
| **Renovate `automerge` & Intuit / Argo Rollouts** | 连续扫描 → 策略引擎风险评分 → 限速自动合入 → **金丝雀/合入后持续健康检查 → 异常秒级自动回滚** | ① **显式确定性策略防火墙**：按路径白/黑名单（拒绝自动改 `migrations/**`/`auth/**`/锁文件）、文件/行数爆炸半径、风险等级、速率配额（每小时/每天自动合入上限）决定是否免审；② **Post-Apply 持续验证 + 自动回滚**：合入绝非终点，合入后验证不通过立即自动回滚 | 若缺少每小时/每日自动合入速率闸门（Velocity Cap），上游持续异常时可能引发连续自动提交雪崩 |
| **Nx Cloud Self-Healing CI / OpenHands / Composio AO / Ralph Wiggum Loops / `gh-aw`** | CI 失败监听 → 无头 Agent 自动修补 → 重复跑测 → 自动推送/合入 | ① **主动持续感知（零人工触发）**：不仅被动等 Webhook，更能主动轮询 CI、监听日志流与定时健康探针；② `gh-aw` 默认只读沙箱 + Safe Outputs 显式权限边界 | ① **无限重试风暴（Ralph Wiggum 抖动死循环）** 烧干 Token 与历史；② **Goodhart's Law 测试造假**（删断言、加 `.skip`/`nolint`）；③ **Automation Bias（自动化盲信）** 与单模型关联盲区 |
| **Reflexion / ExpeL / Verified Episodic Fix Memory**（前沿代理持续学习） | 历史故障与修复轨迹持久化 → 下次同类故障检索注入经验 | ① **区分正/负情景记忆**：将「合入且通过后验」沉淀为正面修复范式，将「门禁拦截/自动回滚」沉淀为高优先级**负面避坑警告**；② **后验校验写回（Verified Writeback）** | 若允许 Agent 随意写记忆而不经确定性后验检验，会引发 **Memory Drift（错误经验自我强化）** |
| **Adversarial Dual-Review & Repeat-Pass Verification**（2025–2026 研究共识） | 主 Agent 修复 + 宿主多次重跑防抖 + 独立只读对抗评审（Critic） | ① **多次连绿（Repeat Verification）**：对 `autopilot` 补丁连续跑 N 次门禁（对抗偶发假绿）；② **对抗评审仅具否决权（Veto-Only）**：独立只读评审只负责挑错打分与提意见，永远无法绕过确定性门禁 | 同源单模型 LLM-as-a-Judge 存在相关盲区与宽松偏差，因此对抗评审绝不能替代确定性规则，而应作为额外收紧层并支持跨引擎（如 `agy` 修复 + `pig` 评审或失败自动跨引擎切换） |

---

## 2. 为什么“真正可靠的人工零介入”必须是 8 环完整闭环？

社区大量“全自动 Coding Bot”之所以只能当玩具，根本原因在于它们只做了 **Trigger → LLM → Auto-Commit** 这 3 步（缺少上游主动感知、缺少中游策略防火墙与变基复验、缺少下游合入后验与自动回滚、缺少跨会话避坑记忆）。

吸纳上述全部工业级最佳实践后，Nightwatch 确立了**端到端 8 环纯自动化闭环架构（`autonomy_mode = "autopilot"`）**：

1. **主动零介入感知层（`internal/watcher`）**：无需人工 `emit`、无需公网 Webhook/ngrok，Daemon 内置三大主动探针（Cursor 持久化于 SQLite WAL）：
   - **Health Probe Watcher**：监听目标分支 `HEAD` 变动或周期性在隔离游离 Worktree 中执行廉价健康/测试探针，主干一旦变红立即自发立案（零主工作区污染）；
   - **Log Tail Watcher**：增量追踪本地应用/服务日志文件（支持日志轮转与字节偏移持久化），正则捕获 panic/error/exception 栈块自动入漏斗；
   - **GitHub Actions CI Poller**：纯出站轮询 GitHub REST API `/actions/runs?status=failure`，NAT 内网零暴露端口即可自动捕捉失败 CI 并修复。
2. **防环 + 抖动盾 + 双向 Fail-to-Pass 验证**：
   - 保持 L1–L5 防自激单跳红线（`max_autonomous_hops = 1`），配合基线复现检测（`baseline_check`）确保故障确实可复现（Fail-to-Pass），偶发 Flake 0 Token 静默跳过。
3. **验证写回式情景修复记忆（SQLite `fix_memory`）+ 跨引擎自动容灾（`agy` ⇄ `pig`）**：
   - 执行前按 `repo_id` + 故障指纹/文件路径检索历史已验证经验（正面成功模式 + 高优先级回滚警示），注入安全隔离的上下文段；
   - 原生支持 `agent.fallback_engine`（例如主引擎 `agy` 超时/限流/报错时自动无缝切换至 `pig` 继续完成闭环，无需人工切引擎）。
4. **双阶防作弊门禁 + 多次连绿防抖 + 只读对抗 Diff 评审**：
   - Pre-Gate 受保护路径拦截 + `make check` 连续 `verify_repeats` 次全绿 + Post-Gate 反测试篡改审计；
   - 可选独立只读对抗评审（`AgentReviewer`，如 `agy --mode plan` / `pig` / 自定义审查器），对最小 Diff 给出 `{approved, confidence, risk_flags, reason}` 结构化裁决；若评审打回且仍有自愈轮次，**自动将评审意见反馈回下一轮修复**（无需人工介入 `Refine`）。
5. **确定性 Autopilot 策略与量化风险评分引擎（`internal/policy`）**：
   - 纯 Go 确定性评估 0–100 风险分、最大允许风险等级（`LOW`/`MEDIUM`）、文件/行数爆炸半径、敏感路径黑名单（`**/migrations/**`、`**/auth/**`、`go.mod`、`Dockerfile` 等）、可选白名单、对抗评审置信度阈值、每小时/每日自动合入速率上限（Velocity Cap）、以及主工作区零冲突/零脏文件重叠预览；
   - **高风险优雅降级**：若补丁已通过门禁但触碰高危策略（如修改鉴权目录或超出自动合入配额），绝不强行合入，自动平滑降级为 `AWAITING_APPROVAL` 卡片推送 Telegram 请求人工确认。
6. **Bors-NG 风格最新基线自动变基复验 + Zero-Touch Atomic Apply**：
   - 合入前检查目标分支 `HEAD` 是否在 Run 执行期间被他人前推；若已移动，自动在内存中 `git merge-tree --write-tree` 构造组合树，在隔离 Worktree 中**重跑一次完整验证门禁**确认组合态全绿后，再执行 `Zero-Touch Apply` 原子落地。
7. **合入后验（Post-Apply Verification / Soak）+ 失败秒级自动回滚（Auto-Rollback）**：
   - 补丁落地后（经可选 `soak_seconds` 观察窗），在独立干净游离 Worktree 中针对已落地的新 Commit SHA 执行 `post_apply_cmd`（默认复用 `verify_cmd`）；
   - **后验通过**：标记 `VERIFIED_LANDED`，写入正面 `fix_memory`，可选执行 `auto_push` 推送，向 Telegram 发送静默回执（附 `[↩️ Undo Apply]` 逃生舱按钮，人工零操作）；
   - **后验失败**：**毫秒级自动调用 `UndoZeroTouchApply` 无损回滚至 `pre_apply_ref_sha`**，卡片标为 `AUTO_ROLLED_BACK`，写入高优先级负面 `fix_memory` 警示，并立即打开该指纹熔断器防止重复踩坑，向 Telegram 推送高优回滚告警。
8. **守护进程自维护 + 低噪日报（Calm Digest）**：
   - 后台自动清理过期隔离 Worktree、旧隐藏 Ref 与过期日志表、自动 WAL Checkpoint；
   - 支持 Telegram `/digest` 与定时静默汇总播报，真正做到「正常全自动静默闭环，唯有异常/回滚/高危越界才打扰人类」。

---

## 3. 核心参考来源（Primary Sources）

1. Meta Engineering — *SapFix: End-to-End Automated Bug Fixing at Scale* (engineering.fb.com / Meta Research)
2. Google Research — *Evaluating Agent-based Program Repair at Google (Passerine)* (arXiv / research.google)
3. Graydon Hoare & Bors-NG — *The Not Rocket Science Rule of Software Engineering* (bors.tech)
4. Mergify Documentation — *Speculative Checks & Merge Queue Architecture* (mergify.com)
5. Mend Renovate Documentation — *Automerge & `minimumReleaseAge` Stability Guardrails* (docs.renovatebot.com)
6. Argo Project — *Argo Rollouts Progressive Delivery, AnalysisTemplates & Automated Rollback* (argoproj.github.io)
7. GitHub Next — *GitHub Agentic Workflows (`gh-aw`): Read-Only Sandboxes & Safe Outputs* (github.com/githubnext)
8. Nx Cloud — *Self-Healing CI Architecture & Autonomous Fix Loops* (nx.dev)
9. Shinn et al. / Zhao et al. — *Reflexion: Language Agents with Verbal Reinforcement Learning* & *ExpeL: LLM Agents Are Experiential Learners* (arXiv)
10. 2025–2026 Adversarial Verification & Judge Paradox Studies — *Bi-Directional Fail-to-Pass Verification & Deterministic Execution Gates* (arXiv / OpenReview)
