package policy

import (
	"bufio"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
)

// PRDiffSummary is the deterministic, pre-LLM summary extracted from base..head.
type PRDiffSummary struct {
	TouchedPaths []string
	UnifiedDiff  string
	AddedLines   int
	DeletedLines int
	IsExternal   bool
	PRTitle      string
	PRBody       string
}

// PRPreGateResult holds the deterministic pre-gate verdict and audit tier.
type PRPreGateResult struct {
	BlockedProtected  bool     `json:"blocked_protected"`
	ProtectedPathsHit []string `json:"protected_paths_hit,omitempty"`
	Tier              string   `json:"tier"`
	HighRiskSignals   []string `json:"high_risk_signals,omitempty"`
	ExplicitTier      string   `json:"explicit_tier,omitempty"`
	ComputedTier      string   `json:"computed_tier"`
}

var (
	svgAssetPattern     = regexp.MustCompile(`^assets/[^/]+\.svg$`)
	reConcurrencySignal = regexp.MustCompile(`(?:\bsync\.Mutex\b|\bgo\s+func\s*\(|\batomic\.|\bchan\s+)`)
	reExportSignal      = regexp.MustCompile(`(?m)^\+func\s+[A-Z]|^[+]type\s+[A-Z]|^[+]const\s+[A-Z]|^[+]var\s+[A-Z]`)
	reNonBugfixTitle    = regexp.MustCompile(`(?i)\b(feat|feature|refactor|style|perf|ui|layout|css|design|docs|chore|build)\s*(\([^)]*\))?\s*:`)
	reCSSSignal         = regexp.MustCompile(`(?i)\.(css|scss|less|sass|html|vue|svelte|svg|tsx|jsx)$`)
	reLayoutSignal      = regexp.MustCompile(`(?i)(layout|style|theme|component|ui)/`)
	reExecModeLine      = regexp.MustCompile(`(?m)^(new file mode|deleted file mode|new mode|old mode|index [0-9a-f]+\.\.[0-9a-f]+) (100755|120000|160000)\b`)
	reShebangLine       = regexp.MustCompile(`(?m)^[+ ]#!`)
)

// EvaluatePRPreGate runs the deterministic protected-path firewall and A/B/C tiering.
// Tier is monotonically non-decreasing relative to repo.Audit.GateTier (never downgrades risk).
func EvaluatePRPreGate(summary PRDiffSummary, repo config.RepoTargetConfig) PRPreGateResult {
	protected := repo.Audit.ProtectedPaths
	if len(protected) == 0 {
		protected = config.DefaultProtectedPaths()
	}
	hits := gate.AuditPreGateProtectedPaths(summary.TouchedPaths, protected)
	res := PRPreGateResult{
		BlockedProtected:  len(hits) > 0,
		ProtectedPathsHit: hits,
		ExplicitTier:      strings.ToUpper(strings.TrimSpace(repo.Audit.GateTier)),
	}
	if res.BlockedProtected {
		// Protected hits are terminal; tier stays at the highest risk level.
		res.Tier = "C"
		res.ComputedTier = "C"
		return res
	}

	var signals []string
	allDocs := len(summary.TouchedPaths) > 0
	for _, raw := range summary.TouchedPaths {
		p := normalizePRPath(raw)
		if p == "" {
			continue
		}
		if !isDocOrCommentOrSVGPath(p) {
			allDocs = false
		}
		lower := strings.ToLower(p)
		for _, kw := range []string{"migration", "schema", ".sql", "auth", "secret", "token", "cred", "sandbox", "security", "policy", "gate", "config", "deploy", "release", ".github"} {
			if strings.Contains(lower, kw) {
				signals = appendUniquePR(signals, "path:"+kw+":"+p)
			}
		}
	}
	deletedFile := strings.Contains(summary.UnifiedDiff, "deleted file mode ")
	if deletedFile {
		signals = appendUniquePR(signals, "deleted_file")
	}
	// Any non-regular/executable git mode (100755 executable, 120000 symlink, 160000 gitlink)
	// or shebang line (added `+#!` or preserved context ` #!`) disqualifies Tier A.
	if reExecModeLine.MatchString(summary.UnifiedDiff) || reShebangLine.MatchString(summary.UnifiedDiff) {
		allDocs = false
	}
	if repo.Audit.MaxChangedFiles > 0 && len(summary.TouchedPaths) > repo.Audit.MaxChangedFiles {
		signals = appendUniquePR(signals, "max_changed_files_exceeded")
	}
	if repo.Audit.MaxChangedLines > 0 && summary.AddedLines+summary.DeletedLines > repo.Audit.MaxChangedLines {
		signals = appendUniquePR(signals, "max_changed_lines_exceeded")
	}
	if reConcurrencySignal.MatchString(summary.UnifiedDiff) {
		signals = appendUniquePR(signals, "concurrency_primitive")
	}
	if summary.IsExternal && summary.AddedLines+summary.DeletedLines > 200 {
		signals = appendUniquePR(signals, "external_large_diff")
	}
	res.HighRiskSignals = signals

	computed := "B"
	if allDocs {
		computed = "A"
	} else if len(signals) > 0 {
		computed = "C"
	}
	res.ComputedTier = computed
	res.Tier = maxPRTier(computed, res.ExplicitTier)
	return res
}

func isDocOrCommentOrSVGPath(p string) bool {
	lower := strings.ToLower(p)
	base := path.Base(lower)
	if strings.HasSuffix(lower, ".md") ||
		svgAssetPattern.MatchString(lower) ||
		base == "license" || base == "license.md" || base == "license.txt" ||
		base == "changelog.md" {
		return true
	}
	// Under docs/, only explicit non-executable documentation/image extensions qualify for Tier A;
	// code or script files such as docs/main.go or docs/ci.sh MUST run deterministic verification.
	if strings.HasPrefix(lower, "docs/") {
		switch path.Ext(lower) {
		case ".txt", ".rst", ".adoc", ".png", ".jpg", ".jpeg", ".webp", ".svg":
			return true
		}
	}
	return false
}

func maxPRTier(a, b string) string {
	rank := func(t string) int {
		switch strings.ToUpper(strings.TrimSpace(t)) {
		case "A":
			return 1
		case "B":
			return 2
		case "C":
			return 3
		default:
			return 0
		}
	}
	if rank(b) > rank(a) {
		return strings.ToUpper(strings.TrimSpace(b))
	}
	if rank(a) > 0 {
		return strings.ToUpper(strings.TrimSpace(a))
	}
	return "B"
}

func normalizePRPath(p string) string {
	return strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "./")
}

func appendUniquePR(dst []string, item string) []string {
	for _, v := range dst {
		if v == item {
			return dst
		}
	}
	return append(dst, item)
}

// DetectNonBugfixItems identifies external-PR feature/UI/style/refactor/perf signals that
// must be enumerated as NB* waiver items in the approval card (forcing pw confirmation).
func DetectNonBugfixItems(summary PRDiffSummary) []string {
	var items []string
	if !summary.IsExternal {
		return items
	}
	if reNonBugfixTitle.MatchString(summary.PRTitle) {
		items = append(items, "NB1: non-bugfix conventional commit prefix in PR title ("+strings.TrimSpace(summary.PRTitle)+")")
	}
	var newSourceFiles, cssOrUI, exports int
	curFile := ""
	scanner := bufio.NewScanner(strings.NewReader(summary.UnifiedDiff))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "diff --git ") {
			curFile = parsePRDiffGitPath(line)
			continue
		}
		if strings.HasPrefix(line, "new file mode ") {
			p := normalizePRPath(curFile)
			if p != "" && !isPRTestFile(p) && !isDocOrCommentOrSVGPath(p) {
				newSourceFiles++
				if newSourceFiles <= 3 {
					items = append(items, "NB: added non-test source file "+p)
				}
			}
		}
		if isPRDocOrUIAsset(curFile) && strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			cssOrUI++
		}
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") && reExportSignal.MatchString(line) {
			exports++
		}
	}
	if cssOrUI > 0 {
		items = append(items, "NB: CSS/HTML/layout/SVG presentation changes ("+curFile+")")
	}
	if exports > 0 {
		items = append(items, "NB: new exported symbol/command/configuration added")
	}
	body := strings.ToLower(summary.PRBody)
	for _, kw := range []string{"new feature", "adds support for", "redesign", "refactor", "improves performance", "new option", "new config"} {
		if strings.Contains(body, kw) {
			items = append(items, "NB: PR description mentions "+kw)
			break
		}
	}
	// Stable NB* numbering for the approval card's per-item confirmation.
	out := make([]string, 0, len(items))
	for i, it := range items {
		if strings.HasPrefix(it, "NB1:") {
			out = append(out, it)
			continue
		}
		out = append(out, fmt.Sprintf("NB%d: %s", len(out)+1, strings.TrimPrefix(it, "NB: ")))
		if i > 10 {
			break
		}
	}
	return out
}

func isPRTestFile(p string) bool {
	lower := strings.ToLower(p)
	return strings.HasSuffix(lower, "_test.go") || strings.HasPrefix(lower, "tests/") ||
		strings.Contains(lower, "/tests/") || strings.Contains(lower, ".test.") || strings.Contains(lower, ".spec.")
}

func isPRDocOrUIAsset(p string) bool {
	if p == "" {
		return false
	}
	return reCSSSignal.MatchString(p) || reLayoutSignal.MatchString(normalizePRPath(p))
}

func parsePRDiffGitPath(line string) string {
	rest := strings.TrimPrefix(line, "diff --git ")
	if idx := strings.Index(rest, " b/"); idx > 0 {
		return strings.TrimPrefix(strings.Trim(rest[:idx], `"`), "a/")
	}
	fields := strings.Fields(rest)
	if len(fields) > 0 {
		return strings.TrimPrefix(strings.Trim(fields[0], `"`), "a/")
	}
	return ""
}
