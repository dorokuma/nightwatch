package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/jev"
	"github.com/dorokuma/nightwatch/internal/policy"
	"github.com/dorokuma/nightwatch/internal/sandbox"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/visual"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

// sandboxStagePreparer is the narrow seam used by Orchestrator.prepareStage.
type sandboxStagePreparer interface {
	PrepareWorktreeStage(sourceDir string, tools []string, opts sandbox.StageOptions) (*sandbox.Stage, func(), error)
}

// PRBodyFetcher is the narrow seam used to fetch a PR description body via the read-only
// GitHub API. Failures always degrade silently and never block the audit.
type PRBodyFetcher interface {
	FetchPRBody(ctx context.Context, repo config.RepoTargetConfig, prNumber int, readToken string) (string, error)
}

// Orchestrator executes the deterministic Go evidence plane + sandboxed multi-role audit.
type Orchestrator struct {
	Cfg        config.Config
	Store      *store.Store
	Sandbox    *sandbox.Runner
	RoleRunner RoleRunner
	JevClient  *jev.Client
	// GitEnvBase overrides os.Environ() for Stage 1 isolation (tests).
	GitEnvBase []string
	// AllowedModels is the UDS proxy model whitelist shared with the sandbox.
	AllowedModels []string
	// UpstreamBaseURL is the host-side upstream LLM endpoint (never exposed to sandbox).
	UpstreamBaseURL string
	// UpstreamKey is the host-only upstream key injected by HostLLMProxy.
	UpstreamKey string
	// PRBodyFetcher overrides the default read-only GitHub PR body fetcher (tests).
	PRBodyFetcher PRBodyFetcher
	// VisualHTTPClient overrides the proxy-fallback HTTP client used for author media (tests).
	VisualHTTPClient *http.Client
	// stagePreparer is a test-only seam for injecting deterministic Stage 3 preparation failures.
	stagePreparer sandboxStagePreparer
}

// GoGateEvidence is the authoritative deterministic gate plane persisted as GoGateEvidenceJSON.
type GoGateEvidence struct {
	VerifyPassed      bool     `json:"verify_passed"`
	ExitCode          int      `json:"exit_code"`
	VerifyCmd         string   `json:"verify_cmd"`
	Tier              string   `json:"tier"`
	ProtectedPathsHit []string `json:"protected_paths_hit,omitempty"`
	Summary           string   `json:"summary"`
	MustFix           []string `json:"must_fix,omitempty"`
	TailExcerpt       string   `json:"tail_excerpt,omitempty"`
	DurationMs        int64    `json:"duration_ms"`
}

// AuditReport is the merged multi-role + deterministic report persisted as AuditReportJSON.
type AuditReport struct {
	Tier              string             `json:"tier"`
	Summary           string             `json:"summary,omitempty"`
	ProposedSemver    string             `json:"proposed_semver,omitempty"`
	MustFix           []string           `json:"must_fix"`
	ShouldFix         []string           `json:"should_fix"`
	NonBugfix         []string           `json:"non_bugfix"`
	ConsiderInbox     []string           `json:"consider_inbox"`
	ProtectedPathsHit []string           `json:"protected_paths_hit,omitempty"`
	GoEvidenceSummary string             `json:"go_evidence_summary"`
	ReviewerVerdict   string             `json:"reviewer_verdict"`
	OracleVerdict     string             `json:"oracle_verdict"`
	ReviewerSummary   string             `json:"reviewer_summary,omitempty"`
	OracleSummary     string             `json:"oracle_summary,omitempty"`
	ReviewerDetails   string             `json:"reviewer_details,omitempty"`
	OracleDetails     string             `json:"oracle_details,omitempty"`
	JevChecks         []jev.Result       `json:"jev_checks,omitempty"`
	VisualStoryboard  *visual.Storyboard `json:"visual_storyboard,omitempty"`
	VisualArtifacts   []visual.Artifact  `json:"visual_artifacts,omitempty"`
	VisualNotes       []string           `json:"visual_notes,omitempty"`
	MarkdownReport    string             `json:"markdown_report"`
}

// Outcome summarizes one PR audit run.
type Outcome struct {
	WorkflowID string
	State      string
	GateTier   string
	Evidence   GoGateEvidence
	Report     AuditReport
}

// Run executes Stage 1..4 for one claimed PRWorkflow. A Head-Drift fencing mismatch is returned
// as store.ErrFencingTokenMismatch so the daemon aborts cleanly.
func (o *Orchestrator) Run(ctx context.Context, wf store.PRWorkflow, repo config.RepoTargetConfig, readToken string) (Outcome, error) {
	out := Outcome{WorkflowID: wf.WorkflowID}
	workRoot := o.Cfg.PRWorktreesRootFor(wf.RepoID)
	if err := os.MkdirAll(workRoot, 0o755); err != nil {
		return out, fmt.Errorf("create PR worktrees root: %w", err)
	}
	wfID := sanitizeID(wf.WorkflowID)
	// Scope both the worktree path and isolated ref by fencing_token so a stale worker's
	// deferred cleanup after Head-Drift preemption can NEVER touch the successor's slot.
	slotID := fmt.Sprintf("%s-f%d", wfID, wf.FencingToken)
	wtDir := filepath.Join(workRoot, "pr-"+slotID)
	ref := "refs/nightwatch/pr-audit/" + slotID

	// Persist audit_worktree_path BEFORE git worktree add so concurrent orphan GC
	// always sees this active worktree; fencing mismatch also aborts immediately before git I/O.
	wtPath := wtDir
	if err := o.Store.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken,
		store.PRWorkflowAuditPatch{AuditWorktreePath: &wtPath}, 0); err != nil {
		return out, err
	}

	// Stage 1: isolated detached checkout of head_sha (never touches main worktree / refs/heads).
	env, envCleanup, err := worktree.IsolatedGitEnv(o.gitEnvBase(), readToken, false)
	if err != nil {
		return out, err
	}
	defer envCleanup()
	defer cleanupIsolatedCheckout(repo.Path, wtDir, ref, env)
	if err := checkoutIsolated(ctx, repo.Path, wtDir, ref, wf.PRNumber, wf.PRHeadSHA, env); err != nil {
		return out, err
	}
	headSHA, err := gitOutput(ctx, wtDir, env, "rev-parse", "HEAD")
	if err != nil {
		return out, err
	}
	if strings.TrimSpace(headSHA) != strings.TrimSpace(wf.PRHeadSHA) {
		return out, fmt.Errorf("isolated checkout HEAD %s != PR head %s", headSHA, wf.PRHeadSHA)
	}
	touched, diffText, err := extractDiff(ctx, repo.Path, wtDir, env, wf.BaseBranch, wf.BaseSHA, wf.PRHeadSHA)
	if err != nil {
		return out, fmt.Errorf("extract PR diff (fail-closed): %w", err)
	}
	added, deleted := countDiffLines(diffText)
	summary := policy.PRDiffSummary{
		TouchedPaths: touched,
		UnifiedDiff:  diffText,
		AddedLines:   added,
		DeletedLines: deleted,
		IsExternal:   wf.IsExternal,
		PRTitle:      wf.PRTitle,
	}

	// Stage 2: deterministic Pre-Gate protected path & A/B/C tiering.
	pre := policy.EvaluatePRPreGate(summary, repo)
	tier := pre.Tier
	if tier == "" {
		tier = "B"
	}
	out.GateTier = tier
	if pre.BlockedProtected {
		blockedMustFix := []string{"本次改动触碰了受保护的关键配置或控制文件（如构建脚本、持续集成或发布配置），系统已自动拦截，禁止合入；请先移除这类改动再重新提交。"}
		evidence := GoGateEvidence{
			VerifyPassed:      false,
			ExitCode:          126,
			VerifyCmd:         "",
			Tier:              tier,
			ProtectedPathsHit: pre.ProtectedPathsHit,
			Summary:           "前置安全检查已拦截：改动触碰受保护的关键文件，未运行代码、测试或 AI 审查。",
			MustFix:           blockedMustFix,
		}
		report := AuditReport{
			Tier:              tier,
			Summary:           "本次改动触碰了受保护的关键配置或控制文件（如构建脚本、持续集成或发布配置），系统已自动拦截，禁止合入；请先移除这类改动再重新提交。",
			MustFix:           append([]string{}, blockedMustFix...),
			ProtectedPathsHit: pre.ProtectedPathsHit,
			GoEvidenceSummary: evidence.Summary,
			ReviewerVerdict:   "BLOCKED_PRE_GATE",
			MarkdownReport: renderAuditMarkdown(markdownInput{Workflow: wf, Tier: tier, Evidence: evidence, Report: AuditReport{
				Tier: tier, Summary: "本次改动触碰了受保护的关键配置或控制文件，系统已自动拦截，禁止合入；请先移除这类改动再重新提交。", MustFix: evidence.MustFix, ProtectedPathsHit: pre.ProtectedPathsHit,
				GoEvidenceSummary: evidence.Summary,
			}}),
		}
		evJSON, _ := json.Marshal(evidence)
		repJSON, _ := json.Marshal(report)
		evStr, repStr := string(evJSON), string(repJSON)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if err := o.Store.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken,
			store.PRWorkflowAuditPatch{GateTier: &tier, GoGateEvidenceJSON: &evStr, AuditReportJSON: &repStr}, 0); err != nil {
			return out, err
		}
		if _, err := o.Store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken, store.PRStateBlockedProtected,
			"protected control-plane path", 0); err != nil {
			return out, err
		}
		out.State = store.PRStateBlockedProtected
		out.Evidence = evidence
		out.Report = report
		return out, nil
	}

	// Stage 3: Go deterministic evidence plane (IRON RULE 1: Go runs verify_cmd, never the model).
	explicitVerify := strings.TrimSpace(repo.Audit.VerifyCmd)
	verifyCmd := explicitVerify
	if verifyCmd == "" {
		verifyCmd = "make check"
	}
	var evidence GoGateEvidence
	st, cleanup, stageErr := o.prepareStage(wtDir)
	if stageErr == nil {
		defer cleanup()
		if tier == "A" && explicitVerify == "" {
			evidence = GoGateEvidence{
				VerifyPassed: true,
				ExitCode:     0,
				VerifyCmd:    "",
				Tier:         tier,
				Summary:      "纯文档改动（低风险），免跑编译测试",
			}
		} else {
			verifyArgs := []string{"/bin/sh", "-c", verifyCmd}
			execRes, err := o.Sandbox.Exec(ctx, st, "/work", verifyArgs, nil, 20*time.Minute)
			if err != nil && ctx.Err() != nil {
				// Graceful daemon shutdown / parent cancellation: abort cleanly without writing
				// a bogus verify_passed=false MustFix.
				return out, ctx.Err()
			}
			redactList := o.Cfg.CollectSecretValues()
			if err != nil {
				scrubbedErr := gate.ScrubSecrets(err.Error(), redactList)
				evidence = GoGateEvidence{
					VerifyPassed: false, ExitCode: -1, VerifyCmd: verifyCmd, Tier: tier,
					Summary: "沙箱执行异常：" + scrubbedErr,
					MustFix: []string{"沙箱构建测试未能正常启动：" + scrubbedErr},
				}
			} else {
				combined := gate.ScrubSecrets(execRes.Stdout+execRes.Stderr, redactList)
				tail := gate.ExtractTailFirstExcerpt(combined, "sandbox.log", 4000)
				passed := execRes.ExitCode == 0 && !execRes.TimedOut
				sec := float64(execRes.DurationMs) / 1000.0
				evSummary := fmt.Sprintf("测试与构建全部通过（耗时 %.1f 秒）", sec)
				if !passed {
					if execRes.TimedOut {
						evSummary = fmt.Sprintf("测试与构建超时未通过（耗时 %.1f 秒）", sec)
					} else {
						evSummary = fmt.Sprintf("测试与构建未通过（退出码 %d，耗时 %.1f 秒）", execRes.ExitCode, sec)
					}
				}
				evidence = GoGateEvidence{
					VerifyPassed: passed,
					ExitCode:     execRes.ExitCode,
					VerifyCmd:    verifyCmd,
					Tier:         tier,
					Summary:      evSummary,
					TailExcerpt:  tail,
					DurationMs:   execRes.DurationMs,
				}
				if !evidence.VerifyPassed {
					evidence.MustFix = []string{fmt.Sprintf("自动化测试命令 %s 未通过（退出码 %d），不能直接合入", verifyCmd, execRes.ExitCode)}
				}
			}
		}
	} else {
		scrubbedErr := gate.ScrubSecrets(stageErr.Error(), o.Cfg.CollectSecretValues())
		evidence = GoGateEvidence{
			VerifyPassed: false, ExitCode: -1, VerifyCmd: verifyCmd, Tier: tier,
			Summary: "沙箱环境准备失败：" + scrubbedErr,
			MustFix: []string{"沙箱环境准备失败：" + scrubbedErr},
		}
	}

	// Stage 4: sandboxed multi-role audit. Even if Go verify_cmd failed, reviewer still runs for
	// diagnostic findings, while Go's deterministic evidence.MustFix stays locked in report.MustFix.
	report := AuditReport{
		Tier:              tier,
		MustFix:           append([]string{}, evidence.MustFix...),
		NonBugfix:         policy.DetectNonBugfixItems(summary),
		ProtectedPathsHit: pre.ProtectedPathsHit,
		GoEvidenceSummary: evidence.Summary,
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if stageErr == nil {
		o.runRoles(ctx, st, wf, tier, diffText, &report, repo.Audit.EffectiveRoleTimeout())
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		// Re-enforce Iron Rule 1: model output can NEVER clear a deterministic Go failure.
		if !evidence.VerifyPassed {
			report.MustFix = appendUnique(report.MustFix, evidence.MustFix...)
		}
		report.Summary = buildExecutiveSummary(wf, report, evidence)
		o.runJevChecks(ctx, &report, diffText, evidence)
		if repo.Audit.VisualPreviewEnabled() {
			if o.Store != nil {
				curWF, gErr := o.Store.GetPRWorkflowByID(wf.WorkflowID)
				if gErr != nil {
					return out, gErr
				}
				if curWF.FencingToken != wf.FencingToken {
					return out, store.ErrFencingTokenMismatch
				}
			}
			o.buildVisualArtifacts(ctx, wf, repo, st, wtDir, env, touched, readToken, &report)
		}
	}
	// Even when sandbox stage preparation fails and no LLM role can run, persist a clear
	// Chinese blocking summary so the decision card never shows an empty executive summary.
	if strings.TrimSpace(report.Summary) == "" {
		report.Summary = buildExecutiveSummary(wf, report, evidence)
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	proposedSemver := normalizeProposedSemver(report.ProposedSemver, wf.ProposedSemver, len(report.NonBugfix) > 0, tier)
	report.ProposedSemver = proposedSemver
	report.MarkdownReport = renderAuditMarkdown(markdownInput{Workflow: wf, Tier: tier, Evidence: evidence, Report: report})

	evJSON, _ := json.Marshal(evidence)
	repJSON, _ := json.Marshal(report)
	evStr, repStr := string(evJSON), string(repJSON)
	patch := store.PRWorkflowAuditPatch{
		GateTier:           &tier,
		GoGateEvidenceJSON: &evStr,
		AuditReportJSON:    &repStr,
	}
	if strings.TrimSpace(wf.ProposedSemver) == "" && proposedSemver != "" {
		patch.ProposedSemver = &proposedSemver
	}
	if err := o.Store.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, patch, 0); err != nil {
		return out, err
	}
	if _, err := o.Store.TransitionPRWorkflowFenced(wf.WorkflowID, wf.FencingToken,
		store.PRStateAwaitingTGDecision, "", 0); err != nil {
		return out, err
	}
	out.State = store.PRStateAwaitingTGDecision
	out.Evidence = evidence
	out.Report = report
	return out, nil
}

type markdownInput struct {
	Workflow store.PRWorkflow
	Tier     string
	Evidence GoGateEvidence
	Report   AuditReport
}

func (o *Orchestrator) prepareStage(sourceDir string) (*sandbox.Stage, func(), error) {
	if o.stagePreparer != nil {
		return o.stagePreparer.PrepareWorktreeStage(sourceDir, []string{"staticcheck", "herdr-app", "node", "verifier-expect-fail"}, sandbox.StageOptions{})
	}
	// Stage ONLY build/verify tools for deterministic Stage 3 Exec; pig and nw-relay are
	// staged separately into st.RoleBin AFTER Exec finishes so PR code can never touch them.
	execTools := []string{"staticcheck", "herdr-app", "node", "verifier-expect-fail"}
	return o.Sandbox.PrepareWorktreeStage(sourceDir, execTools, sandbox.StageOptions{})
}

func (o *Orchestrator) runRoles(ctx context.Context, st *sandbox.Stage, wf store.PRWorkflow, tier, diffText string, report *AuditReport, roleTimeout time.Duration) {
	runner := o.RoleRunner
	usingSandboxPig := runner == nil
	if usingSandboxPig {
		runner = SandboxPigRoleRunner{}
	}
	allowedModels := o.AllowedModels
	if len(allowedModels) == 0 {
		allowedModels = []string{"group/reviewer", "group/oracle"}
	}
	if usingSandboxPig {
		if err := o.Sandbox.StageRoleTools(st, []string{"pig", "nw-relay"}); err != nil {
			report.ReviewerVerdict = "DEGRADED"
			if tier == "C" {
				report.OracleVerdict = "DEGRADED"
			}
			report.MustFix = appendUnique(report.MustFix, "审计沙箱工具准备失败（已自动拦截）："+err.Error())
			return
		}
		sockPath := filepath.Join(st.Run, "nw-llm.sock")
		upBase, upKey := o.resolveUpstream()
		proxy, pErr := sandbox.StartHostLLMProxy(sandbox.HostLLMProxyConfig{
			SocketPath:      sockPath,
			UpstreamBaseURL: upBase,
			AllowedModels:   allowedModels,
			MaxRequests:     120,
			UpstreamKey:     upKey,
			SocketUID:       st.UID,
			SocketGID:       st.GID,
		})
		if pErr != nil {
			report.ReviewerVerdict = "DEGRADED"
			if tier == "C" {
				report.OracleVerdict = "DEGRADED"
			}
			report.MustFix = appendUnique(report.MustFix, "宿主机模型代理启动失败（已自动拦截）："+pErr.Error())
			return
		}
		defer proxy.Close()
	}
	modelFor := func(role string) string {
		for _, m := range allowedModels {
			if strings.Contains(strings.ToLower(m), role) {
				return m
			}
		}
		return allowedModels[0]
	}
	roles := []struct {
		name     string
		contract string
		promptFn func(string, string, string, string) string
	}{
		{"reviewer", LoadRoleContract("reviewer"), ReviewerPrompt},
	}
	if tier == "C" {
		roles = append(roles, struct {
			name     string
			contract string
			promptFn func(string, string, string, string) string
		}{"oracle", LoadRoleContract("oracle"), OraclePrompt})
	}
	refineSuffix := FormatRefineNotes(wf.MessagesJSON, o.Cfg.CollectSecretValues())
	for _, r := range roles {
		req := RoleRequest{
			Role:       r.name,
			Model:      modelFor(r.name),
			RolePrompt: r.promptFn(r.contract, tier, wf.PRTitle, diffText) + refineSuffix,
			Message:    fmt.Sprintf("请使用只读工具 read/grep/find/ls 查阅 /work 中 PR #%d（提交 %s）的完整改动与调用方，按系统契约仅输出一个纯中文 JSON 审计结果块。", wf.PRNumber, wf.PRHeadSHA),
			Stage:      st,
			Sandbox:    o.Sandbox,
			Timeout:    roleTimeout,
		}
		resp, err := runner.RunRole(ctx, req)
		if ctx.Err() != nil {
			return
		}
		if err != nil || !resp.Settled || strings.TrimSpace(resp.Text) == "" {
			if r.name == "reviewer" {
				report.ReviewerVerdict = "DEGRADED"
			} else {
				report.OracleVerdict = "DEGRADED"
			}
			reason := "模型返回空内容"
			if err != nil {
				reason = err.Error()
			} else if !resp.Settled {
				reason = "审计流未正常结束"
			}
			// Mandatory audit role failure MUST lock MustFix (blocking both pa and pw) so an
			// unaudited PR can never slip through approval even on Tier A.
			report.MustFix = appendUnique(report.MustFix, fmt.Sprintf("%s 审计异常降级（已自动拦截，需重试）：%s", roleLabelZH(r.name), reason))
			continue
		}
		mergeRoleFindings(r.name, resp.Text, report)
	}
}

type roleAuditPayload struct {
	Verdict          string             `json:"verdict"`
	Summary          string             `json:"summary"`
	ProposedSemver   string             `json:"proposed_semver"`
	MustFix          []string           `json:"must_fix"`
	ShouldFix        []string           `json:"should_fix"`
	NonBugfix        []string           `json:"non_bugfix"`
	ConsiderInbox    []string           `json:"consider_inbox"`
	DetailsMD        string             `json:"details_md"`
	VisualStoryboard *visual.Storyboard `json:"visual_storyboard"`
}

func roleLabelZH(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "reviewer":
		return "审查员"
	case "oracle":
		return "红队谋士"
	default:
		return role
	}
}

func containsRawToolMarkup(text string) bool {
	// Only exact raw tool-leak markers; discussing the DSML abbreviation in prose is fine.
	for _, marker := range []string{"｜DSML｜", "|DSML|", "<｜DSML｜", "<|DSML|", "<tool_call>", "<invoke name="} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func hasValidRoleFields(p roleAuditPayload) bool {
	return strings.TrimSpace(p.Verdict) != ""
}

// decodeStrictRoleJSON strictly decodes exactly one top-level JSON object with no trailing
// non-whitespace tokens, so a quoted nested example can never be re-decoded as the answer.
// Duplicate keys at any nesting level (compared case-insensitively, so "must_fix" and
// "MUST_FIX" collide) also fail closed: Go's decoder silently keeps the last value, which
// would let a forged second key overwrite the first one's blocking findings.
func decodeStrictRoleJSON(s string) (roleAuditPayload, bool) {
	dec := json.NewDecoder(strings.NewReader(s))
	var p roleAuditPayload
	if err := dec.Decode(&p); err != nil {
		return roleAuditPayload{}, false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return roleAuditPayload{}, false
	}
	if hasDuplicateJSONKeys(s) {
		return roleAuditPayload{}, false
	}
	return p, true
}

// hasDuplicateJSONKeys reports whether any JSON object inside s repeats a key, compared
// case-insensitively so "must_fix" and "MUST_FIX" collide. Nested objects and arrays are
// scanned recursively; a repeated key whose value is null or [] is still a duplicate.
func hasDuplicateJSONKeys(s string) bool {
	dec := json.NewDecoder(strings.NewReader(s))
	return scanJSONValueForDuplicateKeys(dec)
}

// foldJSONKey normalizes each rune of s to the smallest rune in its unicode.SimpleFold
// orbit, reproducing the equivalence classes Go's encoding/json uses to match struct
// fields (foldName / strings.EqualFold). This makes "muſt_fix" (U+017F LATIN SMALL
// LETTER LONG S) collide with "must_fix" exactly as encoding/json does, so a forged
// long-s alias can no longer overwrite a blocking must_fix entry while slipping past
// duplicate-key detection. The orbit walk is O(orbit size) per rune (orbits are tiny),
// keeping the whole scan O(n) with no quadratic degradation.
func foldJSONKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		// Mirror encoding/json foldRune: walk the SimpleFold orbit until the successor
		// is <= the current rune, which is the orbit minimum.
		for {
			r2 := unicode.SimpleFold(r)
			if r2 <= r {
				b.WriteRune(r2)
				break
			}
			r = r2
		}
	}
	return b.String()
}

// scanJSONValueForDuplicateKeys consumes exactly one JSON value from dec and reports whether
// any object level within it contains a repeated key.
func scanJSONValueForDuplicateKeys(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return false
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return true
			}
			key, ok := keyTok.(string)
			if !ok {
				return true
			}
			folded := foldJSONKey(key)
			if seen[folded] {
				return true
			}
			seen[folded] = true
			if scanJSONValueForDuplicateKeys(dec) {
				return true
			}
		}
		closeTok, err := dec.Token()
		if err != nil {
			return true
		}
		if d, ok := closeTok.(json.Delim); !ok || d != '}' {
			return true
		}
		return false
	case '[':
		for dec.More() {
			if scanJSONValueForDuplicateKeys(dec) {
				return true
			}
		}
		closeTok, err := dec.Token()
		if err != nil {
			return true
		}
		if d, ok := closeTok.(json.Delim); !ok || d != ']' {
			return true
		}
		return false
	default:
		return false
	}
}

// extractRoleJSON extracts the unique valid roleAuditPayload from text. Multiple valid
// fenced blocks or multiple valid top-level JSON objects are ambiguous and fail closed.
// Every JSON-looking fence (opening language json, case-insensitive, or a block starting
// with '{') must strict-decode with valid role fields, and when fences are present any bare
// JSON object or verdict/must_fix payload outside the single valid fence fails closed too.
func extractRoleJSON(text string) (roleAuditPayload, bool) {
	// 1. Scan Markdown fenced blocks forward by line, so a triple-backtick code sample inside
	// a JSON string never closes the fence (valid JSON must escape newlines as \n).
	var fencedValid []roleAuditPayload
	var outsideLines []string
	fenceCount := 0
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(trimmed, "```") {
			outsideLines = append(outsideLines, lines[i])
			continue
		}
		restOfLine := strings.TrimSpace(strings.TrimPrefix(trimmed, "```"))
		langIsJSON := strings.HasPrefix(strings.ToLower(restOfLine), "json")
		// Single-line fence: ```json {...}```
		if strings.HasSuffix(restOfLine, "```") && strings.TrimSpace(strings.TrimSuffix(restOfLine, "```")) != "" {
			block := strings.TrimSpace(strings.TrimSuffix(restOfLine, "```"))
			if strings.HasPrefix(strings.ToLower(block), "json") {
				block = strings.TrimSpace(block[4:])
			}
			fenceCount++
			if langIsJSON || strings.HasPrefix(block, "{") {
				p, ok := decodeStrictRoleJSON(block)
				if !ok || !hasValidRoleFields(p) {
					return roleAuditPayload{}, false
				}
				fencedValid = append(fencedValid, p)
			}
			continue
		}
		// Multi-line fence: collect until an exact closing ``` line; an unclosed fence fails closed.
		var body []string
		closed := false
		for i++; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "```" {
				closed = true
				break
			}
			body = append(body, lines[i])
		}
		if !closed {
			return roleAuditPayload{}, false
		}
		fenceCount++
		block := strings.TrimSpace(strings.Join(body, "\n"))
		if strings.HasPrefix(strings.ToLower(block), "json") {
			block = strings.TrimSpace(block[4:])
		}
		if langIsJSON || strings.HasPrefix(block, "{") {
			p, ok := decodeStrictRoleJSON(block)
			if !ok || !hasValidRoleFields(p) {
				return roleAuditPayload{}, false
			}
			fencedValid = append(fencedValid, p)
		}
	}
	if fenceCount > 0 {
		if len(fencedValid) != 1 {
			return roleAuditPayload{}, false
		}
		// Oracle M-R3-1: a bare JSON object or verdict/must_fix payload outside the single
		// valid fence is an ambiguous second answer and fails closed. Normal Chinese lead-in
		// prose (e.g. 以下是本次审计结果：) never contains a {...} JSON object or the
		// "verdict"/"must_fix" keys, so it is unaffected.
		outside := strings.Join(outsideLines, "\n")
		if outsideHasJSONPayload(outside) {
			return roleAuditPayload{}, false
		}
		return fencedValid[0], true
	}
	// 2. No fences: strictly decode exactly one top-level object spanning the first '{'
	// and the last '}' of the whole text. Never skip past a malformed outer object to
	// harvest an embedded APPROVE object from inside its quoted strings.
	first := strings.IndexByte(text, '{')
	last := strings.LastIndexByte(text, '}')
	if first < 0 || last <= first {
		return roleAuditPayload{}, false
	}
	p, ok := decodeStrictRoleJSON(text[first : last+1])
	if !ok || !hasValidRoleFields(p) {
		return roleAuditPayload{}, false
	}
	return p, true
}

// outsideHasJSONPayload reports whether text outside the single valid fence carries a bare
// JSON object or a verdict/must_fix payload, which would make the answer ambiguous.
func outsideHasJSONPayload(outside string) bool {
	lower := strings.ToLower(outside)
	if strings.Contains(lower, "\"verdict\"") || strings.Contains(lower, "\"must_fix\"") {
		return true
	}
	for idx := 0; idx < len(outside); {
		pos := strings.IndexByte(outside[idx:], '{')
		if pos < 0 {
			break
		}
		pos += idx
		var obj map[string]any
		if json.NewDecoder(strings.NewReader(outside[pos:])).Decode(&obj) == nil {
			return true
		}
		idx = pos + 1
	}
	return false
}

func mergeRoleFindings(role, text string, report *AuditReport) {
	text = strings.TrimSpace(text)
	label := roleLabelZH(role)
	markDegraded := func(reason string) {
		if role == "reviewer" {
			report.ReviewerVerdict = "DEGRADED"
		} else {
			report.OracleVerdict = "DEGRADED"
		}
		report.MustFix = appendUnique(report.MustFix, fmt.Sprintf("%s 审计未产出有效结论（已自动拦截，防误放行）：%s", label, reason))
	}
	if text == "" {
		markDegraded("返回为空")
		return
	}
	if containsRawToolMarkup(text) {
		markDegraded("模型输出了未执行的原始工具标签，请重试审计")
		return
	}
	parsed, ok := extractRoleJSON(text)
	if !ok {
		markDegraded("返回内容无法解析为结构化审计结果，请点击「提修改意见」重试")
		return
	}
	upperVerdict := strings.ToUpper(strings.TrimSpace(parsed.Verdict))
	if strings.TrimSpace(parsed.Summary) != "" {
		if role == "reviewer" {
			report.ReviewerSummary = strings.TrimSpace(parsed.Summary)
		} else {
			report.OracleSummary = strings.TrimSpace(parsed.Summary)
		}
	}
	if strings.TrimSpace(parsed.DetailsMD) != "" {
		if role == "reviewer" {
			report.ReviewerDetails = strings.TrimSpace(parsed.DetailsMD)
		} else {
			report.OracleDetails = strings.TrimSpace(parsed.DetailsMD)
		}
	}
	switch upperVerdict {
	case "APPROVE", "OK", "ALL CLEAR":
		// Allowed clean verdicts; any must_fix carried by the response is still merged so a
		// self-contradictory APPROVE can never drop a blocking finding.
		cleanMustFix := appendUnique(nil, parsed.MustFix...)
		report.MustFix = appendUnique(report.MustFix, cleanMustFix...)
	case "CHANGES_REQUESTED", "REJECT":
		cleanMustFix := appendUnique(nil, parsed.MustFix...)
		if len(cleanMustFix) == 0 {
			msg := strings.TrimSpace(parsed.Summary)
			if msg == "" {
				msg = "存在需修复问题，建议修改后再合入"
			}
			cleanMustFix = append(cleanMustFix, label+"要求先修改："+msg)
		}
		report.MustFix = appendUnique(report.MustFix, cleanMustFix...)
	default:
		// Any verdict outside the strict whitelist (empty, PENDING, INSUFFICIENT_EVIDENCE,
		// unknown text, etc.) fails closed; Summary stays as reference only, never clears the block.
		markDegraded("审计结论不在允许白名单内（" + upperVerdict + "），无法确认可合并")
		return
	}
	if role == "reviewer" {
		report.ReviewerVerdict = "COMPLETED"
	} else {
		report.OracleVerdict = "COMPLETED"
	}
	if strings.TrimSpace(parsed.ProposedSemver) != "" && report.ProposedSemver == "" {
		switch strings.ToLower(strings.TrimSpace(parsed.ProposedSemver)) {
		case "patch", "minor", "major", "skip_release":
			report.ProposedSemver = strings.ToLower(strings.TrimSpace(parsed.ProposedSemver))
		}
	}
	// Visual storyboard: reviewer takes priority; oracle is adopted only when reviewer
	// produced none. This never affects MustFix or any approval gate.
	if normalized, ok := visual.NormalizeStoryboard(parsed.VisualStoryboard); ok {
		if role == "reviewer" {
			report.VisualStoryboard = normalized
		} else if role == "oracle" && report.VisualStoryboard == nil {
			report.VisualStoryboard = normalized
		}
	}
	report.ShouldFix = appendUnique(report.ShouldFix, parsed.ShouldFix...)
	report.NonBugfix = appendUnique(report.NonBugfix, parsed.NonBugfix...)
	report.ConsiderInbox = appendUnique(report.ConsiderInbox, parsed.ConsiderInbox...)
}

func buildExecutiveSummary(wf store.PRWorkflow, report AuditReport, ev GoGateEvidence) string {
	// Blocking outcomes always win: never surface an optimistic model summary above a gate block.
	if !ev.VerifyPassed || len(report.MustFix) > 0 {
		var reasons []string
		if !ev.VerifyPassed {
			reasons = append(reasons, "自动化体检未通过")
		}
		if len(report.MustFix) > 0 {
			reasons = append(reasons, fmt.Sprintf("发现 %d 项必须先修的问题", len(report.MustFix)))
		}
		summary := fmt.Sprintf("PR #%d 已被自动拦截：%s，当前不可直接合入。", wf.PRNumber, strings.Join(reasons, "、"))
		if len(report.MustFix) > 0 {
			if first := strings.TrimSpace(report.MustFix[0]); first != "" {
				summary += "核心阻断原因：" + truncateRunesForJev(first) + "。"
			}
		}
		summary += "请负责人点击「提修改意见」要求先修复，或点击「拒绝」；修复完成后再重新复审。"
		return summary
	}
	var parts []string
	if strings.TrimSpace(report.ReviewerSummary) != "" {
		parts = append(parts, report.ReviewerSummary)
	}
	if strings.TrimSpace(report.OracleSummary) != "" && report.OracleSummary != report.ReviewerSummary {
		parts = append(parts, "红队复核："+report.OracleSummary)
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	// Deterministic Chinese fallback when a mock or degraded run produced no LLM summary.
	if len(report.NonBugfix) > 0 {
		return fmt.Sprintf("PR #%d 自动化测试已通过，但包含 %d 项非修故障改动（新功能或界面变化），请确认下方清单后再决定是否点「接受上述改动并上线」。", wf.PRNumber, len(report.NonBugfix))
	}
	return fmt.Sprintf("PR #%d 自动化测试与审查均已通过，无阻断问题，可直接点击「批准合并、发版并部署」。", wf.PRNumber)
}

func normalizeProposedSemver(modelSemver, existingSemver string, hasNonBugfix bool, tier string) string {
	for _, cand := range []string{existingSemver, modelSemver} {
		switch strings.ToLower(strings.TrimSpace(cand)) {
		case "patch", "minor", "major", "skip_release":
			return strings.ToLower(strings.TrimSpace(cand))
		}
	}
	if tier == "A" && !hasNonBugfix {
		return "skip_release"
	}
	if hasNonBugfix {
		return "minor"
	}
	return "patch"
}

func appendUnique(dst []string, items ...string) []string {
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" {
			continue
		}
		found := false
		for _, existing := range dst {
			if existing == it {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, it)
		}
	}
	return dst
}

func (o *Orchestrator) resolveUpstream() (baseURL, apiKey string) {
	baseURL = strings.TrimSpace(o.UpstreamBaseURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("NIGHTWATCH_LLM_UPSTREAM_URL"))
	}
	if baseURL == "" {
		baseURL = jev.DefaultBaseURL
	}
	apiKey = strings.TrimSpace(o.UpstreamKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("NIGHTWATCH_LLM_API_KEY"))
	}
	if apiKey == "" {
		apiKey = jev.DefaultAuthKey
	}
	return baseURL, apiKey
}

func buildRoleNarrative(summary, details string, findings []string) string {
	var parts []string
	if s := strings.TrimSpace(summary); s != "" {
		parts = append(parts, s)
	}
	if d := strings.TrimSpace(details); d != "" {
		parts = append(parts, d)
	}
	for _, f := range findings {
		if f = strings.TrimSpace(f); f != "" {
			parts = append(parts, "- "+f)
		}
	}
	return strings.Join(parts, "\n")
}

func (o *Orchestrator) runJevChecks(ctx context.Context, report *AuditReport, diffText string, ev GoGateEvidence) {
	client := o.JevClient
	if client == nil {
		upBase, upKey := o.resolveUpstream()
		client = jev.NewClient(upBase, upKey)
	}
	reviewerNarrative := buildRoleNarrative(report.ReviewerSummary, report.ReviewerDetails, report.MustFix)
	if strings.TrimSpace(reviewerNarrative) == "" {
		reviewerNarrative = strings.TrimSpace(report.Summary) + "\n" + strings.TrimSpace(ev.Summary) + "\n" + truncateAudit(diffText, 4000)
	}
	payload := truncateAudit(reviewerNarrative, 12000)
	followups := strings.Join(append(append([]string{}, report.MustFix...), report.ShouldFix...), "\n")
	checks := []jev.Result{
		client.ReturnTriage(ctx, jev.TriageInput{Payload: payload}),
		client.ContractLint(ctx, jev.ContractLintInput{Role: "reviewer", Payload: payload}),
		client.GateScan(ctx, jev.GateScanInput{PayloadWithFollowups: payload + "\n[FOLLOWUPS]\n" + followups}),
	}
	if report.ReviewerVerdict == "COMPLETED" && report.OracleVerdict == "COMPLETED" {
		checks = append(checks, client.Disagreement(ctx, jev.DisagreementInput{
			ReportA: truncateRunesForJev(buildRoleNarrative(report.ReviewerSummary, report.ReviewerDetails, append(append([]string{}, report.MustFix...), report.NonBugfix...))),
			ReportB: truncateRunesForJev(buildRoleNarrative(report.OracleSummary, report.OracleDetails, append(append([]string{}, report.ShouldFix...), report.ConsiderInbox...))),
		}))
	}
	report.JevChecks = checks
}

func truncateRunesForJev(s string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= jev.MaxPayloadRunes {
		return string(r)
	}
	return string(r[:jev.MaxPayloadRunes])
}

func auditTierZH(tier string) string {
	switch strings.ToUpper(strings.TrimSpace(tier)) {
	case "A":
		return "低风险"
	case "B":
		return "中风险"
	case "C":
		return "高风险"
	default:
		return tier
	}
}

func jevVerdictZH(verdict jev.Verdict) string {
	upper := strings.ToUpper(strings.TrimSpace(string(verdict)))
	switch upper {
	case "NORMAL_DELIVERY":
		return "正常"
	case "ANOMALY":
		return "异常"
	case "UNCERTAIN":
		return "不确定"
	default:
		return string(verdict)
	}
}

func auditSemverZH(semver string) string {
	switch strings.ToLower(strings.TrimSpace(semver)) {
	case "patch":
		return "补丁版"
	case "minor":
		return "小版本"
	case "major":
		return "大版本"
	case "skip_release":
		return "仅合入不发版"
	default:
		return semver
	}
}

func renderAuditMarkdown(in markdownInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# PR #%d 审计报告（%s）\n\n", in.Workflow.PRNumber, auditTierZH(in.Report.Tier))
	if strings.TrimSpace(in.Workflow.PRTitle) != "" {
		fmt.Fprintf(&b, "- **标题**：%s\n", strings.TrimSpace(in.Workflow.PRTitle))
	}
	if strings.TrimSpace(in.Workflow.PRAuthor) != "" {
		ext := ""
		if in.Workflow.IsExternal {
			ext = "（外部贡献者）"
		}
		fmt.Fprintf(&b, "- **提交者**：%s%s\n", strings.TrimSpace(in.Workflow.PRAuthor), ext)
	}
	if strings.TrimSpace(in.Report.ProposedSemver) != "" {
		fmt.Fprintf(&b, "- **推荐发版档位**：`%s`\n", auditSemverZH(in.Report.ProposedSemver))
	}
	b.WriteByte('\n')

	if strings.TrimSpace(in.Report.Summary) != "" {
		b.WriteString("## 一、白话总结与操作建议\n\n")
		b.WriteString(strings.TrimSpace(in.Report.Summary) + "\n\n")
	}

	b.WriteString("## 二、自动化测试与构建\n\n")
	statusText := "通过"
	if !in.Evidence.VerifyPassed {
		statusText = "未通过"
	}
	fmt.Fprintf(&b, "- **结论**：%s（%s）\n", statusText, in.Evidence.Summary)
	if in.Evidence.VerifyCmd != "" {
		fmt.Fprintf(&b, "- **校验命令**：`%s`（退出码 `%d`）\n", in.Evidence.VerifyCmd, in.Evidence.ExitCode)
	}
	b.WriteByte('\n')

	writeSection := func(title string, items []string) {
		b.WriteString("## " + title + "\n\n")
		if len(items) == 0 {
			b.WriteString("- 无\n\n")
			return
		}
		for _, it := range items {
			b.WriteString("- " + it + "\n")
		}
		b.WriteByte('\n')
	}
	writeSection("三、必须先修的问题（阻断合并）", in.Report.MustFix)
	writeSection("四、非修故障改动与界面/功能影响（需人工确认）", in.Report.NonBugfix)
	writeSection("五、建议优化项", in.Report.ShouldFix)
	writeSection("六、后续备忘", in.Report.ConsiderInbox)

	if strings.TrimSpace(in.Report.ReviewerDetails) != "" || strings.TrimSpace(in.Report.OracleDetails) != "" {
		b.WriteString("## 七、详细审计记录\n\n")
		if strings.TrimSpace(in.Report.ReviewerDetails) != "" {
			b.WriteString("### 审查员分析\n\n" + strings.TrimSpace(in.Report.ReviewerDetails) + "\n\n")
		}
		if strings.TrimSpace(in.Report.OracleDetails) != "" {
			b.WriteString("### 红队谋士对抗复核\n\n" + strings.TrimSpace(in.Report.OracleDetails) + "\n\n")
		}
	}

	if len(in.Report.JevChecks) > 0 {
		b.WriteString("## 八、辅助质检记录（jev）\n\n")
		for _, ch := range in.Report.JevChecks {
			if ch.Degraded {
				fmt.Fprintf(&b, "- `%s`：降级跳过（%s）\n", ch.Task, ch.DegradeReason)
			} else {
				fmt.Fprintf(&b, "- `%s`：%s（概率 `%.2f`）\n", ch.Task, jevVerdictZH(ch.Verdict), ch.Probability)
			}
		}
		b.WriteByte('\n')
	}

	b.WriteString("## 九、可视化预览与示意图\n\n")
	if len(in.Report.VisualArtifacts) == 0 && len(in.Report.VisualNotes) == 0 {
		b.WriteString("- 本次未附可视化预览。\n\n")
	} else {
		for _, art := range in.Report.VisualArtifacts {
			fmt.Fprintf(&b, "- %s（来源：%s）\n", art.Caption, visualSourceZH(art.Source))
		}
		for _, n := range in.Report.VisualNotes {
			fmt.Fprintf(&b, "- 说明：%s\n", n)
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (o *Orchestrator) gitEnvBase() []string {
	if len(o.GitEnvBase) > 0 {
		return o.GitEnvBase
	}
	return os.Environ()
}

func checkoutIsolated(ctx context.Context, repoPath, wtDir, ref string, prNumber int, headSHA string, env []string) error {
	// Self-heal any prior locked/missing worktree registration at wtDir before adding anew.
	_, _ = gitOutput(ctx, repoPath, env, "worktree", "unlock", wtDir)
	_, _ = gitOutput(ctx, repoPath, env, "worktree", "remove", "--force", "--force", wtDir)
	_ = os.RemoveAll(wtDir)
	_, _ = gitOutput(ctx, repoPath, env, "worktree", "prune")

	if _, err := gitOutput(ctx, repoPath, env, "cat-file", "-e", headSHA+"^{commit}"); err != nil {
		// Fetch PR head commit using isolated read-PAT environment when not already local.
		if prNumber > 0 {
			_, _ = gitOutput(ctx, repoPath, env, "fetch", "--no-tags", "origin", fmt.Sprintf("refs/pull/%d/head:%s", prNumber, ref))
		}
		if _, err2 := gitOutput(ctx, repoPath, env, "cat-file", "-e", headSHA+"^{commit}"); err2 != nil {
			if _, fErr := gitOutput(ctx, repoPath, env, "fetch", "--no-tags", "origin", headSHA); fErr != nil {
				return fmt.Errorf("fetch PR head %s: %w", headSHA, fErr)
			}
		}
	}
	if _, err := gitOutput(ctx, repoPath, env, "update-ref", ref, headSHA); err != nil {
		return fmt.Errorf("update isolated pr-audit ref: %w", err)
	}
	if _, err := gitOutput(ctx, repoPath, env, "worktree", "add", "--force", "--force", "--detach", wtDir, ref); err != nil {
		return fmt.Errorf("add isolated pr-audit worktree: %w", err)
	}
	_, _ = gitOutput(ctx, repoPath, env, "worktree", "lock", wtDir)
	return nil
}

func cleanupIsolatedCheckout(repoPath, wtDir, ref string, env []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = gitOutput(ctx, repoPath, env, "worktree", "unlock", wtDir)
	_, _ = gitOutput(ctx, repoPath, env, "worktree", "remove", "--force", "--force", wtDir)
	_ = os.RemoveAll(wtDir)
	_, _ = gitOutput(ctx, repoPath, env, "update-ref", "-d", ref)
	_, _ = gitOutput(ctx, repoPath, env, "worktree", "prune")
}

func gitOutput(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func extractDiff(ctx context.Context, repoPath, wtDir string, env []string, baseBranch, baseSHA, headSHA string) ([]string, string, error) {
	base := strings.TrimSpace(baseSHA)
	head := strings.TrimSpace(headSHA)
	if head == "" {
		return nil, "", fmt.Errorf("empty PR head SHA")
	}
	if base == "" {
		if strings.TrimSpace(baseBranch) != "" {
			if resolved, err := gitOutput(ctx, repoPath, env, "rev-parse", strings.TrimSpace(baseBranch)); err == nil {
				base = strings.TrimSpace(resolved)
			}
		}
		if base == "" {
			return nil, "", fmt.Errorf("empty base SHA (cannot compute pre-gate diff fail-closed)")
		}
	}
	if base == head {
		return nil, "", nil
	}
	if _, err := gitOutput(ctx, repoPath, env, "cat-file", "-e", base+"^{commit}"); err != nil {
		if _, fErr := gitOutput(ctx, repoPath, env, "fetch", "--no-tags", "origin", base); fErr != nil {
			return nil, "", fmt.Errorf("base commit %s unavailable locally and fetch failed: %w", base, fErr)
		}
	}
	// Disable path quoting, rename detection, AND submodule hiding/log formatting:
	// - `-c core.quotePath=false -z`: prevents non-ASCII quoting from bypassing Pre-Gate globs;
	// - `--no-renames`: prevents `git mv Makefile docs/notes.md` from dropping the source path;
	// - `-c diff.submodule=short --ignore-submodules=none`: prevents `.gitmodules` `ignore=all`
	//   or local `diff.submodule=log` from hiding 160000 gitlink changes from Pre-Gate/Tiering!
	filesOut, err := gitOutput(ctx, repoPath, env, "-c", "core.quotePath=false", "-c", "diff.submodule=short", "diff", "--ignore-submodules=none", "--no-renames", "--name-only", "-z", base, head)
	if err != nil {
		filesOut, err = gitOutput(ctx, wtDir, env, "-c", "core.quotePath=false", "-c", "diff.submodule=short", "diff", "--ignore-submodules=none", "--no-renames", "--name-only", "-z", base, head)
		if err != nil {
			return nil, "", fmt.Errorf("git diff --no-renames --name-only -z %s..%s: %w", base, head, err)
		}
	}
	var touched []string
	for _, entry := range strings.Split(filesOut, "\x00") {
		if entry != "" {
			touched = append(touched, entry)
		}
	}
	diffText, err := gitOutput(ctx, repoPath, env, "-c", "core.quotePath=false", "-c", "diff.submodule=short", "diff", "--ignore-submodules=none", "--no-renames", "--no-color", "--unified=3", base, head)
	if err != nil {
		diffText, err = gitOutput(ctx, wtDir, env, "-c", "core.quotePath=false", "-c", "diff.submodule=short", "diff", "--ignore-submodules=none", "--no-renames", "--no-color", "--unified=3", base, head)
		if err != nil {
			return nil, "", fmt.Errorf("git diff %s..%s: %w", base, head, err)
		}
	}
	return touched, diffText, nil
}

func countDiffLines(diff string) (int, int) {
	added, deleted := 0, 0
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			added++
		} else if strings.HasPrefix(line, "-") {
			deleted++
		}
	}
	return added, deleted
}

func sanitizeID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		var buf [6]byte
		_, _ = rand.Read(buf[:])
		return hex.EncodeToString(buf[:])
	}
	return b.String()
}

// GateEvidenceSummary mirrors sandbox.GateEvidenceSummary for orchestrator callers.
func GateEvidenceSummary(res sandbox.ExecResult, tier string, protectedHits []string) string {
	return sandbox.GateEvidenceSummary(res, tier, protectedHits)
}
