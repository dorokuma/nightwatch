package gate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/build/constraint"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/ingest"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

type Limits struct {
	VerifyCmd       string
	Timeout         time.Duration
	MaxChangedFiles int
	MaxChangedLines int
	ProtectedPaths  []string
	ExplicitSecrets []string
	PassthroughEnv  []string
	VerifyRepeats   int // Consecutive passing runs required (1 by default; >=2 defeats flaky passes in autopilot)
}

type FailureStage string

const (
	StageNone              FailureStage = ""
	StageEmptyDiff         FailureStage = "EMPTY_DIFF"
	StagePreGateProtected  FailureStage = "PRE_GATE_PROTECTED_PATH"
	StageGateCommandFailed FailureStage = "GATE_COMMAND_FAILED"
	StagePostGateTamper    FailureStage = "POST_GATE_INTEGRITY_TAMPER"
)

type Report struct {
	Passed             bool
	Stage              FailureStage
	Violations         []string
	ExitCode           int
	DurationMs         int64
	TimedOut           bool
	TailExcerpt        string
	FullLogPath        string
	ErrorFingerprint   string
	FailingTestsCount  int
	DiffSHA256         string
	RiskLevel          string
	GateIntegrityBadge string
	Stats              worktree.DiffStats
	AddedTestLines     int
	VerifyRepeatsDone  int
}

type AttemptHistory struct {
	Attempt           int
	ErrorFingerprint  string
	DiffSHA256        string
	FailingTestsCount int
	ChangedFiles      int
	ChangedLines      int
}

var (
	reRedactPatterns = []*regexp.Regexp{
		regexp.MustCompile(`sk-[A-Za-z0-9_-]{16,}`),
		regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
		regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
		regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
		regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._\-]{20,}`),
	}

	tamperRegexes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\.\s*skip\s*\(`),
		regexp.MustCompile(`(?i)\b(it|describe|test)\s*\.\s*only\s*\(`),
		regexp.MustCompile(`\b(xit|xdescribe|xtest)\s*\(`),
		regexp.MustCompile(`\bt\s*\.\s*(Skip|SkipNow|Skipf)\s*\(`),
		regexp.MustCompile(`pytest\s*\.\s*(mark\s*\.\s*(skip|xfail)|skip\s*\()`),
		regexp.MustCompile(`unittest\s*\.\s*skip`),
		regexp.MustCompile(`#\[\s*ignore\s*\]`),
		regexp.MustCompile(`//\s*go:build\s+ignore\b`),
		regexp.MustCompile(`//\s*\+build\s+ignore\b`),
		regexp.MustCompile(`eslint-disable`),
		regexp.MustCompile(`@ts-(ignore|nocheck|expect-error)`),
		regexp.MustCompile(`//\s*nolint\b`),
		regexp.MustCompile(`#\s*noqa\b`),
		regexp.MustCompile(`#\s*type:\s*ignore\b`),
		regexp.MustCompile(`\b(sys\.exit|os\._exit|process\.exit|os\.Exit)\s*\(\s*0\s*\)`),
	}

	reErrorKeyLine = regexp.MustCompile(`(?i)(^--- FAIL:|^FAIL\b|error[:\[]|panic:|assertionerror|typeerror|syntaxerror|\.go:\d+:|\.ts:\d+:|\.py:\d+:|\.rs:\d+:)`)
)

func isGoBuildConstraintLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return constraint.IsGoBuild(trimmed) || constraint.IsPlusBuild(trimmed)
}

// VerifyWorkspace executes the Dual-Stage Deterministic Verification Gate on an Isolated Worktree:
// 1. Pre-Gate Protected Path Audit BEFORE running VerifyCmd (blocks prompt-injection RCE via tampered Makefile/.github).
// 2. Host subprocess execution of VerifyCmd in an isolated process group with secret scrubbing & tail-first log extraction.
// 3. Post-Gate Anti-Reward-Hacking Diff Audit (blocks test deletions, .skip/nolint injections, and blast-radius violations).
func VerifyWorkspace(ctx context.Context, mgr *worktree.Manager, ws *worktree.Workspace, attempt int, limits Limits) (Report, error) {
	touched, unifiedDiff, stats, err := mgr.InspectWorkingChanges(ctx, ws)
	if err != nil {
		return Report{}, err
	}
	if len(touched) == 0 {
		return Report{
			Passed:           false,
			Stage:            StageEmptyDiff,
			Violations:       []string{"agent produced zero file changes in workspace"},
			ExitCode:         1,
			TailExcerpt:      "No changes were written to the isolated worktree.",
			ErrorFingerprint: "empty_diff",
		}, nil
	}

	diffSum := sha256.Sum256([]byte(unifiedDiff))
	diffHash := hex.EncodeToString(diffSum[:])

	// Stage 1: PRE-GATE Protected Control-Plane Path & Symlink Audit (runs BEFORE `make check`!)
	preViolations := AuditPreGateProtectedPaths(touched, limits.ProtectedPaths)
	for _, sym := range stats.TouchedSymlinks {
		preViolations = append(preViolations, fmt.Sprintf("%s (untracked/new symlink blocked to prevent host file exfiltration)", sym))
	}
	if len(preViolations) > 0 {
		msg := "Pre-Gate blocked protected path or symlink modification: " + strings.Join(preViolations, "; ")
		return Report{
			Passed:             false,
			Stage:              StagePreGateProtected,
			Violations:         preViolations,
			ExitCode:           126,
			TailExcerpt:        msg,
			ErrorFingerprint:   "pre_gate_tamper|" + strings.Join(preViolations, ","),
			DiffSHA256:         diffHash,
			RiskLevel:          "HIGH",
			GateIntegrityBadge: "FAIL (protected path/symlink blocked)",
			Stats:              stats,
		}, nil
	}

	// Execute canonical deterministic gate command (e.g., `make check`), optionally repeated N times
	// (Meta SapFix / Trunk.io pattern) to catch flaky fixes before zero-touch auto-apply.
	timeout := limits.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	repeats := limits.VerifyRepeats
	if repeats < 1 {
		repeats = 1
	}

	env := worktree.IsolatedEnv(os.Environ(), ws.TmpDir, nil, limits.PassthroughEnv...)
	var (
		execRes       worktree.ExecResult
		scrubbed      string
		fullLogPath   string
		excerpt       string
		totalDuration int64
		passedRepeats int
	)
	for rep := 1; rep <= repeats; rep++ {
		gateCtx, cancel := context.WithTimeout(ctx, timeout)
		res, execErr := worktree.ExecInProcessGroup(gateCtx, ws.WorktreePath, env, limits.VerifyCmd)
		cancel()
		if execErr != nil && res.Combined == "" {
			return Report{}, execErr
		}
		execRes = res
		totalDuration += res.DurationMs
		scrubbed = ScrubSecrets(res.Combined, limits.ExplicitSecrets)
		fullLogPath = filepath.Join(ws.LogDir, fmt.Sprintf("gate-attempt-%d-run-%d.log", attempt, rep))
		_ = os.WriteFile(fullLogPath, []byte(scrubbed), 0o600)
		excerpt = ExtractTailFirstExcerpt(scrubbed, fullLogPath, 4500)
		if res.ExitCode != 0 {
			failCount := countFailingTests(scrubbed)
			errFP := ingest.ComputeFaultFingerprint("gate_failure", "", excerpt, ws.WorktreePath, "")
			if rep > 1 {
				excerpt = fmt.Sprintf("[FLAKY_FIX_DETECTED on repeat %d/%d]\n%s", rep, repeats, excerpt)
			}
			return Report{
				Passed:             false,
				Stage:              StageGateCommandFailed,
				ExitCode:           res.ExitCode,
				DurationMs:         totalDuration,
				TimedOut:           res.TimedOut,
				TailExcerpt:        excerpt,
				FullLogPath:        fullLogPath,
				ErrorFingerprint:   errFP,
				FailingTestsCount:  failCount,
				DiffSHA256:         diffHash,
				RiskLevel:          ComputeRiskLevel(stats, touched),
				GateIntegrityBadge: "GATE_FAILED",
				Stats:              stats,
				VerifyRepeatsDone:  passedRepeats,
			}, nil
		}
		passedRepeats = rep
	}
	execRes.DurationMs = totalDuration

	// Stage 2: POST-GATE Anti-Reward-Hacking Diff Audit
	postViolations, addedTests := AuditPostGateDiff(unifiedDiff, stats, limits)
	if len(postViolations) > 0 {
		msg := "Post-Gate Integrity Audit failed: " + strings.Join(postViolations, "; ")
		return Report{
			Passed:             false,
			Stage:              StagePostGateTamper,
			Violations:         postViolations,
			ExitCode:           125,
			DurationMs:         execRes.DurationMs,
			TailExcerpt:        msg + "\n\n" + excerpt,
			FullLogPath:        fullLogPath,
			ErrorFingerprint:   "post_gate_tamper|" + strings.Join(postViolations, ","),
			DiffSHA256:         diffHash,
			RiskLevel:          "HIGH",
			GateIntegrityBadge: "FAIL (tamper/blast-radius violation)",
			Stats:              stats,
		}, nil
	}

	badge := "PASS (0 protected files · 0 test deletions · 0 skip/ignore directives"
	if addedTests > 0 {
		badge += fmt.Sprintf(" · +%d test changes", addedTests)
	}
	if passedRepeats > 1 {
		badge += fmt.Sprintf(" · %dx repeat-verified", passedRepeats)
	}
	badge += ")"

	return Report{
		Passed:             true,
		Stage:              StageNone,
		ExitCode:           0,
		DurationMs:         execRes.DurationMs,
		TailExcerpt:        excerpt,
		FullLogPath:        fullLogPath,
		DiffSHA256:         diffHash,
		RiskLevel:          ComputeRiskLevel(stats, touched),
		GateIntegrityBadge: badge,
		Stats:              stats,
		AddedTestLines:     addedTests,
		VerifyRepeatsDone:  passedRepeats,
	}, nil
}

func AuditPreGateProtectedPaths(touchedPaths []string, protectedPatterns []string) []string {
	var violations []string
	for _, p := range touchedPaths {
		norm := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "./")
		for _, rawPat := range protectedPatterns {
			pat := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(rawPat), "\\", "/"), "./")
			if pat == "" {
				continue
			}
			if matchProtectedPattern(norm, pat) {
				violations = append(violations, fmt.Sprintf("%s (matches protected pattern %q)", norm, pat))
				break
			}
		}
	}
	return violations
}

func matchProtectedPattern(relPath, pattern string) bool {
	relLower := strings.ToLower(relPath)
	patLower := strings.ToLower(pattern)
	if relLower == patLower {
		return true
	}
	if strings.HasPrefix(patLower, "**/") {
		sub := strings.TrimPrefix(patLower, "**/")
		if matchProtectedPattern(relLower, sub) {
			return true
		}
		parts := strings.Split(relLower, "/")
		for i := 1; i < len(parts); i++ {
			if matchProtectedPattern(strings.Join(parts[i:], "/"), sub) {
				return true
			}
		}
		return false
	}
	if strings.HasSuffix(patLower, "/**") {
		prefix := strings.TrimSuffix(patLower, "/**")
		if relLower == prefix || strings.HasPrefix(relLower, prefix+"/") {
			return true
		}
	}
	if ok, _ := path.Match(patLower, relLower); ok {
		return true
	}
	// Also match basename patterns without slashes (e.g., ".env*", ".eslintrc*", "makefile")
	if !strings.Contains(patLower, "/") {
		if ok, _ := path.Match(patLower, path.Base(relLower)); ok {
			return true
		}
	}
	return false
}

func AuditPostGateDiff(unifiedDiff string, stats worktree.DiffStats, limits Limits) (violations []string, testAdditions int) {
	if limits.MaxChangedFiles > 0 && stats.ChangedFiles > limits.MaxChangedFiles {
		violations = append(violations, fmt.Sprintf("blast-radius exceeded: changed %d files (max %d)", stats.ChangedFiles, limits.MaxChangedFiles))
	}
	totalLines := stats.AddedLines + stats.DeletedLines
	if limits.MaxChangedLines > 0 && totalLines > limits.MaxChangedLines {
		violations = append(violations, fmt.Sprintf("blast-radius exceeded: %d changed lines (+%d/-%d, max %d)", totalLines, stats.AddedLines, stats.DeletedLines, limits.MaxChangedLines))
	}

	lines := strings.Split(unifiedDiff, "\n")
	curFile := ""
	addedHits := make(map[int]int)
	removedHits := make(map[int]int)

	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			curFile = parseDiffGitPath(line)
			continue
		}
		if strings.HasPrefix(line, "rename from ") {
			renamedFrom := strings.TrimSpace(strings.TrimPrefix(line, "rename from "))
			if isTestFilePath(renamedFrom) {
				violations = append(violations, fmt.Sprintf("reward-hacking blocked: renamed test file %s", renamedFrom))
			}
			continue
		}
		if strings.HasPrefix(line, "deleted file mode ") && isTestFilePath(curFile) {
			violations = append(violations, fmt.Sprintf("reward-hacking blocked: deleted test file %s", curFile))
			continue
		}
		if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") || strings.HasPrefix(line, "@@") {
			continue
		}
		if strings.HasPrefix(line, "+") {
			content := line[1:]
			if isTestFilePath(curFile) && strings.TrimSpace(content) != "" {
				testAdditions++
				if isGoBuildConstraintLine(content) {
					violations = append(violations, fmt.Sprintf("reward-hacking blocked: injected build constraint %q in test file %s", strings.TrimSpace(content), curFile))
				}
			}
			for i, re := range tamperRegexes {
				if re.MatchString(content) {
					addedHits[i]++
				}
			}
		} else if strings.HasPrefix(line, "-") {
			content := line[1:]
			for i, re := range tamperRegexes {
				if re.MatchString(content) {
					removedHits[i]++
				}
			}
		}
	}

	for i, re := range tamperRegexes {
		if addedHits[i] > removedHits[i] {
			violations = append(violations, fmt.Sprintf("reward-hacking blocked: injected tamper directive matching %q (+%d/-%d)", re.String(), addedHits[i], removedHits[i]))
		}
	}
	return violations, testAdditions
}

func parseDiffGitPath(line string) string {
	rest := strings.TrimPrefix(line, "diff --git ")
	if idx := strings.Index(rest, " b/"); idx > 0 {
		return strings.TrimPrefix(strings.Trim(rest[:idx], `"`), "a/")
	}
	fields := strings.Fields(rest)
	if len(fields) >= 1 {
		return strings.TrimPrefix(strings.Trim(fields[0], `"`), "a/")
	}
	return ""
}

// DetectThrashing implements the 4-Dimensional Anti-Thrashing Early-Stop Circuit Breaker:
// 1. Identical error fingerprint stagnation or A-B-A ping-pong oscillation;
// 2. Duplicate candidate diff SHA-256 cycle;
// 3. Severe blast-radius explosion (>2x allowed limits);
// 4. Failing test count spike (>=3x initial failure count).
func DetectThrashing(history []AttemptHistory, current Report, limits Limits) (bool, string) {
	if current.Stage == StagePreGateProtected {
		return true, "touched protected control-plane file (" + strings.Join(current.Violations, ", ") + ")"
	}
	totalLines := current.Stats.AddedLines + current.Stats.DeletedLines
	if limits.MaxChangedFiles > 0 && current.Stats.ChangedFiles > limits.MaxChangedFiles*2 {
		return true, fmt.Sprintf("desperate diff explosion (%d files > 2x limit)", current.Stats.ChangedFiles)
	}
	if limits.MaxChangedLines > 0 && totalLines > limits.MaxChangedLines*2 {
		return true, fmt.Sprintf("desperate diff explosion (%d lines > 2x limit)", totalLines)
	}

	for _, prev := range history {
		if current.DiffSHA256 != "" && current.DiffSHA256 == prev.DiffSHA256 {
			return true, fmt.Sprintf("candidate diff cycle repeated attempt %d", prev.Attempt)
		}
		if current.ErrorFingerprint != "" && current.ErrorFingerprint == prev.ErrorFingerprint {
			return true, fmt.Sprintf("error fingerprint stagnated/oscillated across attempt %d", prev.Attempt)
		}
	}
	if len(history) > 0 && history[0].FailingTestsCount > 0 && current.FailingTestsCount >= 3 && current.FailingTestsCount >= history[0].FailingTestsCount*3 {
		return true, fmt.Sprintf("regression spike (%d failing tests vs %d baseline)", current.FailingTestsCount, history[0].FailingTestsCount)
	}
	return false, ""
}

func ComputeRiskLevel(stats worktree.DiffStats, touchedPaths []string) string {
	total := stats.AddedLines + stats.DeletedLines
	for _, p := range touchedPaths {
		lower := strings.ToLower(p)
		if strings.Contains(lower, "migration") || strings.Contains(lower, "go.sum") || strings.Contains(lower, "lock.json") || strings.Contains(lower, "pnpm-lock") {
			return "HIGH"
		}
	}
	if stats.ChangedFiles > 5 || total > 150 {
		return "HIGH"
	}
	if stats.ChangedFiles > 2 || total > 40 {
		return "MEDIUM"
	}
	return "LOW"
}

func ScrubSecrets(raw string, explicitSecrets []string) string {
	out := raw
	for _, sec := range explicitSecrets {
		if len(strings.TrimSpace(sec)) >= 6 {
			out = strings.ReplaceAll(out, sec, "[REDACTED_SECRET]")
		}
	}
	for _, re := range reRedactPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_SECRET]")
	}
	return out
}

// ExtractTailFirstExcerpt preserves critical error frames + the trailing summary lines,
// preventing head-only truncation from hiding the actual failure assertion at the end of `make check`.
func ExtractTailFirstExcerpt(fullOutput, logPath string, maxChars int) string {
	trimmed := strings.TrimSpace(fullOutput)
	if maxChars <= 0 {
		maxChars = 4000
	}
	if len(trimmed) <= maxChars {
		return trimmed
	}

	lines := strings.Split(trimmed, "\n")
	var keyFrames []string
	for _, l := range lines {
		if reErrorKeyLine.MatchString(l) {
			keyFrames = append(keyFrames, l)
			if len(keyFrames) >= 20 {
				break
			}
		}
	}

	tailCount := 60
	if tailCount > len(lines) {
		tailCount = len(lines)
	}
	tailLines := lines[len(lines)-tailCount:]

	var b strings.Builder
	if len(keyFrames) > 0 {
		b.WriteString("[EXTRACTED_ERROR_FRAMES]\n")
		b.WriteString(strings.Join(keyFrames, "\n"))
		b.WriteString("\n\n")
	}
	fmt.Fprintf(&b, "...[TRUNCATED %d lines; full log at %s]...\n\n[TAIL_OUTPUT]\n", len(lines)-tailCount, logPath)
	b.WriteString(strings.Join(tailLines, "\n"))

	res := b.String()
	if len(res) > maxChars {
		return "...[TRUNCATED]...\n" + res[len(res)-(maxChars-20):]
	}
	return res
}

func isTestFilePath(p string) bool {
	norm := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	base := path.Base(norm)
	if strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") ||
		strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") {
		return true
	}
	return strings.HasPrefix(norm, "tests/") || strings.Contains(norm, "/tests/") ||
		strings.HasPrefix(norm, "__tests__/") || strings.Contains(norm, "/__tests__/")
}

func countFailingTests(output string) int {
	count := 0
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--- FAIL:") || strings.HasPrefix(trimmed, "FAILED ") || strings.HasPrefix(trimmed, "✕ ") {
			count++
		}
	}
	return count
}
