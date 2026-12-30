package audit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/jev"
	"github.com/dorokuma/nightwatch/internal/policy"
	"github.com/dorokuma/nightwatch/internal/sandbox"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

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
	Tier              string       `json:"tier"`
	MustFix           []string     `json:"must_fix"`
	ShouldFix         []string     `json:"should_fix"`
	NonBugfix         []string     `json:"non_bugfix"`
	ConsiderInbox     []string     `json:"consider_inbox"`
	ProtectedPathsHit []string     `json:"protected_paths_hit,omitempty"`
	GoEvidenceSummary string       `json:"go_evidence_summary"`
	ReviewerVerdict   string       `json:"reviewer_verdict"`
	OracleVerdict     string       `json:"oracle_verdict"`
	JevChecks         []jev.Result `json:"jev_checks,omitempty"`
	MarkdownReport    string       `json:"markdown_report"`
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
		evidence := GoGateEvidence{
			VerifyPassed:      false,
			ExitCode:          126,
			VerifyCmd:         "",
			Tier:              tier,
			ProtectedPathsHit: pre.ProtectedPathsHit,
			Summary:           "PRE-GATE BLOCKED: protected control-plane paths touched; zero PR code or LLM executed",
			MustFix:           []string{"protected control-plane path modification blocked"},
		}
		report := AuditReport{
			Tier:              tier,
			MustFix:           []string{"protected control-plane path modification blocked"},
			ProtectedPathsHit: pre.ProtectedPathsHit,
			GoEvidenceSummary: evidence.Summary,
			ReviewerVerdict:   "BLOCKED_PRE_GATE",
			MarkdownReport: renderAuditMarkdown(markdownInput{Tier: tier, Evidence: evidence, Report: AuditReport{
				Tier: tier, MustFix: evidence.MustFix, ProtectedPathsHit: pre.ProtectedPathsHit,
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
				Summary:      "Tier A docs-only: skipped build verify_cmd; reviewer-only gate",
			}
		} else {
			verifyArgs := []string{"/bin/sh", "-c", verifyCmd}
			execRes, err := o.Sandbox.Exec(ctx, st, "/work", verifyArgs, nil, 20*time.Minute)
			if err != nil && ctx.Err() != nil {
				// Graceful daemon shutdown / parent cancellation: abort cleanly without writing
				// a bogus verify_passed=false MustFix.
				return out, ctx.Err()
			}
			secrets := o.Cfg.CollectSecretValues()
			if err != nil {
				scrubbedErr := gate.ScrubSecrets(err.Error(), secrets)
				evidence = GoGateEvidence{
					VerifyPassed: false, ExitCode: -1, VerifyCmd: verifyCmd, Tier: tier,
					Summary: "sandbox execution failed: " + scrubbedErr,
					MustFix: []string{"sandbox execution failed: " + scrubbedErr},
				}
			} else {
				combined := gate.ScrubSecrets(execRes.Stdout+execRes.Stderr, secrets)
				tail := gate.ExtractTailFirstExcerpt(combined, "sandbox.log", 4000)
				evidence = GoGateEvidence{
					VerifyPassed: execRes.ExitCode == 0 && !execRes.TimedOut,
					ExitCode:     execRes.ExitCode,
					VerifyCmd:    verifyCmd,
					Tier:         tier,
					Summary:      gate.ScrubSecrets(GateEvidenceSummary(execRes, tier, pre.ProtectedPathsHit), secrets),
					TailExcerpt:  tail,
					DurationMs:   execRes.DurationMs,
				}
				if !evidence.VerifyPassed {
					evidence.MustFix = []string{fmt.Sprintf("go gate verify_passed=false (exit=%d): deterministic %s failed", execRes.ExitCode, verifyCmd)}
				}
			}
		}
	} else {
		scrubbedErr := gate.ScrubSecrets(stageErr.Error(), o.Cfg.CollectSecretValues())
		evidence = GoGateEvidence{
			VerifyPassed: false, ExitCode: -1, VerifyCmd: verifyCmd, Tier: tier,
			Summary: "sandbox staging failed: " + scrubbedErr,
			MustFix: []string{"sandbox staging failed: " + scrubbedErr},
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
		o.runRoles(ctx, st, wf, tier, diffText, &report)
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		// Re-enforce Iron Rule 1: model output can NEVER clear a deterministic Go failure.
		if !evidence.VerifyPassed {
			report.MustFix = appendUnique(report.MustFix, evidence.MustFix...)
		}
		o.runJevChecks(ctx, &report, diffText, evidence)
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	report.MarkdownReport = renderAuditMarkdown(markdownInput{Tier: tier, Evidence: evidence, Report: report})

	evJSON, _ := json.Marshal(evidence)
	repJSON, _ := json.Marshal(report)
	evStr, repStr := string(evJSON), string(repJSON)
	if err := o.Store.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken,
		store.PRWorkflowAuditPatch{
			GateTier:           &tier,
			GoGateEvidenceJSON: &evStr,
			AuditReportJSON:    &repStr,
		}, 0); err != nil {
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
	Tier     string
	Evidence GoGateEvidence
	Report   AuditReport
}

func (o *Orchestrator) prepareStage(sourceDir string) (*sandbox.Stage, func(), error) {
	// Stage ONLY build/verify tools for deterministic Stage 3 Exec; pig and nw-relay are
	// staged separately into st.RoleBin AFTER Exec finishes so PR code can never touch them.
	execTools := []string{"staticcheck", "herdr-app", "node", "verifier-expect-fail"}
	return o.Sandbox.PrepareWorktreeStage(sourceDir, execTools, sandbox.StageOptions{})
}

func (o *Orchestrator) runRoles(ctx context.Context, st *sandbox.Stage, wf store.PRWorkflow, tier, diffText string, report *AuditReport) {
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
			report.MustFix = appendUnique(report.MustFix, "audit role runtime staging failed (fail-closed): "+err.Error())
			return
		}
		sockPath := filepath.Join(st.Run, "nw-llm.sock")
		upBase, upKey := o.resolveUpstream()
		proxy, pErr := sandbox.StartHostLLMProxy(sandbox.HostLLMProxyConfig{
			SocketPath:      sockPath,
			UpstreamBaseURL: upBase,
			AllowedModels:   allowedModels,
			MaxRequests:     60,
			UpstreamKey:     upKey,
			SocketUID:       st.UID,
			SocketGID:       st.GID,
		})
		if pErr != nil {
			report.ReviewerVerdict = "DEGRADED"
			if tier == "C" {
				report.OracleVerdict = "DEGRADED"
			}
			report.MustFix = appendUnique(report.MustFix, "host LLM UDS proxy start failed (fail-closed): "+pErr.Error())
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
			Message:    "Audit PR #" + fmt.Sprintf("%d", wf.PRNumber) + " at " + wf.PRHeadSHA + " for correctness, safety, and non-bugfix changes.",
			Stage:      st,
			Sandbox:    o.Sandbox,
			Timeout:    5 * time.Minute,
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
			reason := "empty assistant output"
			if err != nil {
				reason = err.Error()
			} else if !resp.Settled {
				reason = "role stream did not reach agent_settled"
			}
			// Mandatory audit role failure MUST lock MustFix (blocking both pa and pw) so an
			// unaudited PR can never slip through approval even on Tier A.
			report.MustFix = appendUnique(report.MustFix, fmt.Sprintf("audit role %s degraded (fail-closed): %s", r.name, reason))
			continue
		}
		if r.name == "reviewer" {
			report.ReviewerVerdict = "COMPLETED"
		} else {
			report.OracleVerdict = "COMPLETED"
		}
		mergeRoleFindings(resp.Text, report)
	}
}

func mergeRoleFindings(text string, report *AuditReport) {
	text = strings.TrimSpace(text)
	if text == "" {
		report.ConsiderInbox = appendUnique(report.ConsiderInbox, "role returned empty findings payload (fail-closed)")
		return
	}
	// Prefer a fenced or inline JSON object carrying structured findings.
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start >= 0 && end > start {
		var parsed struct {
			Verdict       string   `json:"verdict"`
			MustFix       []string `json:"must_fix"`
			ShouldFix     []string `json:"should_fix"`
			NonBugfix     []string `json:"non_bugfix"`
			ConsiderInbox []string `json:"consider_inbox"`
		}
		if err := json.Unmarshal([]byte(text[start:end+1]), &parsed); err == nil {
			report.MustFix = appendUnique(report.MustFix, parsed.MustFix...)
			report.ShouldFix = appendUnique(report.ShouldFix, parsed.ShouldFix...)
			report.NonBugfix = appendUnique(report.NonBugfix, parsed.NonBugfix...)
			report.ConsiderInbox = appendUnique(report.ConsiderInbox, parsed.ConsiderInbox...)
			return
		}
	}
	// Free-form response: conservatively record as an observation, never as a pass claim.
	report.ConsiderInbox = append(report.ConsiderInbox, truncateAudit(text, 600))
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

func (o *Orchestrator) runJevChecks(ctx context.Context, report *AuditReport, diffText string, ev GoGateEvidence) {
	client := o.JevClient
	if client == nil {
		upBase, upKey := o.resolveUpstream()
		client = jev.NewClient(upBase, upKey)
	}
	payload := truncateAudit(diffText+"\n[GO_GATE] "+ev.Summary+"\n[FINDINGS] "+strings.Join(report.MustFix, "; "), 12000)
	followups := strings.Join(append(append([]string{}, report.MustFix...), report.ShouldFix...), "\n")
	checks := []jev.Result{
		client.ReturnTriage(ctx, jev.TriageInput{Payload: payload}),
		client.ContractLint(ctx, jev.ContractLintInput{Role: "reviewer", Payload: payload}),
		client.GateScan(ctx, jev.GateScanInput{PayloadWithFollowups: payload + "\n[FOLLOWUPS]\n" + followups}),
	}
	if report.ReviewerVerdict == "COMPLETED" && report.OracleVerdict == "COMPLETED" {
		checks = append(checks, client.Disagreement(ctx, jev.DisagreementInput{
			ReportA: report.ReviewerVerdict + " " + strings.Join(report.MustFix, "; "),
			ReportB: report.OracleVerdict + " " + strings.Join(report.ShouldFix, "; "),
		}))
	}
	report.JevChecks = checks
	for _, ch := range checks {
		if ch.Degraded {
			report.ConsiderInbox = append(report.ConsiderInbox, "jev_check "+ch.Task+" degraded (advisory only): "+ch.DegradeReason)
		}
	}
}

func renderAuditMarkdown(in markdownInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# PR Audit Report (Tier %s)\n\n", in.Report.Tier)
	fmt.Fprintf(&b, "## Deterministic Go Gate\n- verify_passed: `%t`\n- exit_code: `%d`\n- verify_cmd: `%s`\n- summary: %s\n\n",
		in.Evidence.VerifyPassed, in.Evidence.ExitCode, in.Evidence.VerifyCmd, in.Evidence.Summary)
	writeSection := func(title string, items []string) {
		b.WriteString("## " + title + "\n")
		if len(items) == 0 {
			b.WriteString("- none\n")
		}
		for _, it := range items {
			b.WriteString("- " + it + "\n")
		}
		b.WriteByte('\n')
	}
	writeSection("Must Fix", in.Report.MustFix)
	writeSection("Should Fix", in.Report.ShouldFix)
	writeSection("Non-Bugfix (waiver items)", in.Report.NonBugfix)
	writeSection("Consider Inbox", in.Report.ConsiderInbox)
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
