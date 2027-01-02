package audit

import (
	"encoding/json"
	"strings"

	"github.com/dorokuma/nightwatch/internal/gate"
)

// FallbackReviewerContract is used when /root/.pig/agent/agents/reviewer.md is absent.
const FallbackReviewerContract = `你是 Nightwatch 的只读 PR 审查员（reviewer），负责从代码质量、回归风险、交互与界面影响面审查改动，严禁修改文件或执行命令。`

// FallbackOracleContract is used when /root/.pig/agent/agents/oracle.md is absent.
const FallbackOracleContract = `你是 Nightwatch 的只读红队谋士（oracle），负责对高风险（C 档）PR 做对抗证伪：深挖安全边界、并发竞态、凭据泄露、受保护路径绕过、不可逆破坏与逻辑漏洞，严禁修改文件或执行命令。`

const sandboxJSONOutputSpec = `
==== 沙箱运行环境与输出硬契约（优先级高于外部角色文档中关于 bash / deliver_report 的说明） ====
1. 运行边界：你正处于无网只读 Linux 沙箱中，被审 PR 代码位于 /work。你拥有只读工具 read、grep、find、ls，可以自由阅读 /work 下的完整文件与调用方，绝不能只凭截断 diff 臆测；不要尝试调用 bash、exec_command、edit、write 或 deliver_report（沙箱内没有这些工具）。
2. 目标读者：项目负责人（可能不懂底层代码术语），会在手机 Telegram 上用 10 秒看你的结论并决定「批准上线」「仅合并」「提修改意见」还是「拒绝」。
3. 语言要求：**所有人类可读字段必须使用通俗、自然、精炼的简体中文（说人话！）**。禁止英文大段混杂、禁止在中文句子里夹带 (patch) / (minor) / (major) 等英文括号标注、禁止堆砌内部变量名、禁止输出 <｜DSML｜> 等工具标签。
4. 最终回复必须且仅输出一个 Markdown JSON 代码块（` + "```json ... ```" + `），包含以下字段：
   - "verdict": 仅限 "APPROVE"（可批准）、"CHANGES_REQUESTED"（有致命问题需先修改）或 "INSUFFICIENT_EVIDENCE"（证据不足无法下结论）
   - "summary": 2~4 句通俗中文大白话总结：① 这个 PR 到底改了什么功能/修了什么问题；② 对用户界面、交互或原有行为有什么可见变化；③ 你的明确建议（建议批准上线 / 建议确认非修故障改动后上线 / 建议先修某问题再合入）。
   - "proposed_semver": 推荐发版档位，仅限 "patch"（纯修 Bug）、"minor"（新增功能/界面改动）、"major"（破坏性变更）、"skip_release"（纯文档/无需发版）。
   - "must_fix": 字符串数组，必须先修复的致命缺陷/安全漏洞/功能破坏（纯中文写清问题与后果；无则 []）。
   - "should_fix": 字符串数组，建议优化但不至于立刻崩坏的问题（纯中文；无则 []）。
   - "non_bugfix": 字符串数组，如果 PR 包含任何「非修故障改动」（新功能、UI/样式/图标/布局/交互调整、性能优化或重构），逐条用纯中文讲清「改了什么」以及「对原有设计的影响」（无则 []）。
   - "consider_inbox": 字符串数组，值得留档备忘的长期改进建议（纯中文；无则 []）。
   - "details_md": 简洁清晰的中文详细核验说明（含关键文件与核查依据，写入 .md 附件供需要时查阅）。
   - "visual_storyboard": 可选对象，仅当 PR 涉及界面、布局、图标、样式、交互、快捷键或用户可见流程变化时填写，否则省略或设为 null。全部使用短小通俗中文并严格忠实于 /work 真实代码，不得编造代码里不存在的行为。结构：{"title":"主题（最多 42 字）","before_title":"改前标题","before_points":["改前要点"],"before_ui":["改前界面元素"],"after_title":"改后标题","after_points":["改后要点"],"after_ui":["改后界面元素"],"steps":[{"label":"步骤名","action":"用户操作","ui_state":["该步界面状态"],"highlight":"变化效果"}]}。before_points/after_points/before_ui/after_ui 各最多 5 条、每条最多 48 字；steps 最多 5 步。
`

// ReviewerPrompt builds the sandboxed read-only PR reviewer prompt.
func ReviewerPrompt(contract string, tier, title, diff string) string {
	if contract == "" {
		contract = FallbackReviewerContract
	}
	return contract + "\n" + sandboxJSONOutputSpec +
		"\n[审计档位] " + tier +
		"\n[PR 标题] " + title +
		"\n[变更差异摘录（完整代码请用 read/grep/find/ls 读取 /work）]\n" + truncateAudit(diff, 24000)
}

// OraclePrompt builds the Tier C sandboxed read-only adversarial oracle prompt.
func OraclePrompt(contract string, tier, title, diff string) string {
	if contract == "" {
		contract = FallbackOracleContract
	}
	return contract + "\n" + sandboxJSONOutputSpec +
		"\n[审计档位] " + tier +
		"\n[PR 标题] " + title +
		"\n[变更差异摘录（完整代码请用 read/grep/find/ls 读取 /work）]\n" + truncateAudit(diff, 24000)
}

func truncateAudit(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "\n...[已截断，请用 read 工具查看 /work 完整文件]..."
}

// FormatRefineNotes renders scrubbed, bounded operator refine notes from wf.MessagesJSON.
func FormatRefineNotes(messagesJSON string, secrets []string) string {
	raw := strings.TrimSpace(messagesJSON)
	if raw == "" || raw == "[]" {
		return ""
	}
	var entries []map[string]any
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return ""
	}
	var lines []string
	for _, e := range entries {
		text, _ := e["text"].(string)
		text = strings.TrimSpace(gate.ScrubSecrets(text, secrets))
		if text == "" {
			continue
		}
		lines = append(lines, "- "+text)
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n\n[负责人补充要求（请务必在本次中文总结与审计中重点回应）]\n" + truncateAudit(strings.Join(lines, "\n"), 2000)
}

// LoadRoleContract reads a host-side role contract file, returning "" when absent.
func LoadRoleContract(role string) string {
	path := "/root/.pig/agent/agents/" + role + ".md"
	data, err := readHostFile(path)
	if err != nil {
		return ""
	}
	return string(data)
}
