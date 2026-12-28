package policy

import (
	"fmt"
	"path"
	"strings"

	"github.com/dorokuma/nightwatch/internal/config"
)

// ReviewVerdict holds the optional independent read-only adversarial diff review verdict.
// The reviewer is strictly veto-only: it can reject or lower confidence, never bypass deterministic gates.
type ReviewVerdict struct {
	Evaluated  bool     `json:"evaluated"`
	Approved   bool     `json:"approved"`
	Confidence int      `json:"confidence"` // 0..100
	RiskFlags  []string `json:"risk_flags,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	Engine     string   `json:"engine,omitempty"`
}

// Candidate summarizes all deterministic facts about a Gate-verified patch candidate.
type Candidate struct {
	AutonomyMode       string
	GatePassed         bool
	GateIntegrityBadge string
	RiskLevel          string // "LOW" | "MEDIUM" | "HIGH"
	ChangedFiles       int
	AddedLines         int
	DeletedLines       int
	TouchedPaths       []string
	HasTestChanges     bool
	BaselineFailed     bool // True when Pre-Agent baseline check proved the fault existed (bi-directional fail-to-pass)
	VerifyRepeatsDone  int
	ApplyStrategy      string // From worktree.PreviewApplyZeroTouch
	ApplySafeDirect    bool
	ApplyDetail        string
	HourlyAutoApplies  int
	DailyAutoApplies   int
	Review             ReviewVerdict
}

// Decision is the deterministic outcome of the Zero-Touch Autopilot Policy Engine.
type Decision struct {
	AllowAutoApply bool     `json:"allow_auto_apply"`
	RiskScore      int      `json:"risk_score"` // 0 (safest) .. 100 (highest risk)
	RiskTier       string   `json:"risk_tier"`  // "LOW" | "MEDIUM" | "HIGH"
	Reasons        []string `json:"reasons,omitempty"`
	Summary        string   `json:"summary"`
}

// ComputeRiskScore deterministically scores a candidate patch from 0 (lowest risk) to 100 (highest risk)
// based on blast radius, sensitive path exposure, test coverage signals, and adversarial review flags.
func ComputeRiskScore(c Candidate, cfg config.AutopilotConfig) (int, string) {
	score := 0
	totalLines := c.AddedLines + c.DeletedLines

	// Blast radius contribution (up to 45 pts)
	score += minInt(c.ChangedFiles*6, 24)
	score += minInt(totalLines/5, 21)

	// Path sensitivity contribution
	for _, p := range c.TouchedPaths {
		norm := normalizePath(p)
		if matchesAnyPattern(norm, cfg.DenyPaths) {
			score += 45
			break
		}
		lower := strings.ToLower(norm)
		if strings.Contains(lower, "config") || strings.Contains(lower, "schema") || strings.Contains(lower, "sql") {
			score += 12
		}
	}

	// Risk level floor from Gate
	switch strings.ToUpper(strings.TrimSpace(c.RiskLevel)) {
	case "HIGH":
		if score < 70 {
			score = 70
		}
	case "MEDIUM":
		if score < 35 {
			score = 35
		}
	}

	// Confidence credit for bi-directional fail-to-pass & regression test additions (small bounded credit)
	if c.HasTestChanges && score >= 5 {
		score -= 5
	}
	if c.BaselineFailed && score >= 5 {
		score -= 5
	}

	// Adversarial reviewer risk flags penalty
	if c.Review.Evaluated {
		if !c.Review.Approved {
			score += 40
		} else if c.Review.Confidence > 0 && c.Review.Confidence < 80 {
			score += (80 - c.Review.Confidence) / 2
		}
		score += minInt(len(c.Review.RiskFlags)*10, 25)
	}

	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}

	tier := "LOW"
	if score >= 65 || strings.EqualFold(c.RiskLevel, "HIGH") {
		tier = "HIGH"
	} else if score >= 35 || strings.EqualFold(c.RiskLevel, "MEDIUM") {
		tier = "MEDIUM"
	}
	return score, tier
}

// Evaluate deterministically decides whether a Gate-verified patch may be landed with ZERO human intervention
// or must gracefully escalate to human approval (`AWAITING_APPROVAL`).
func Evaluate(c Candidate, cfg config.AutopilotConfig) Decision {
	score, tier := ComputeRiskScore(c, cfg)
	var blockers []string

	if strings.ToLower(strings.TrimSpace(c.AutonomyMode)) != "autopilot" {
		blockers = append(blockers, fmt.Sprintf("autonomy_mode=%q (requires autopilot)", c.AutonomyMode))
	}
	if !c.GatePassed {
		blockers = append(blockers, "deterministic verification gate did not pass")
	}
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(c.GateIntegrityBadge)), "FAIL") {
		blockers = append(blockers, "gate integrity badge indicates violation: "+c.GateIntegrityBadge)
	}

	// Risk level & quantitative score ceiling
	maxLevel := strings.ToUpper(strings.TrimSpace(cfg.MaxRiskLevel))
	if maxLevel == "" {
		maxLevel = "LOW"
	}
	if riskRank(tier) > riskRank(maxLevel) {
		blockers = append(blockers, fmt.Sprintf("risk tier %s exceeds auto-apply ceiling %s", tier, maxLevel))
	}
	if cfg.MaxRiskScore > 0 && score > cfg.MaxRiskScore {
		blockers = append(blockers, fmt.Sprintf("risk score %d/100 exceeds ceiling %d", score, cfg.MaxRiskScore))
	}

	// Strict blast-radius caps (tighter than general gate caps)
	if cfg.MaxChangedFiles > 0 && c.ChangedFiles > cfg.MaxChangedFiles {
		blockers = append(blockers, fmt.Sprintf("changed %d files (autopilot max %d)", c.ChangedFiles, cfg.MaxChangedFiles))
	}
	totalLines := c.AddedLines + c.DeletedLines
	if cfg.MaxChangedLines > 0 && totalLines > cfg.MaxChangedLines {
		blockers = append(blockers, fmt.Sprintf("changed %d lines (autopilot max %d)", totalLines, cfg.MaxChangedLines))
	}

	// Sensitive path deny / allow firewall
	for _, p := range c.TouchedPaths {
		norm := normalizePath(p)
		if matchesAnyPattern(norm, cfg.DenyPaths) {
			blockers = append(blockers, fmt.Sprintf("path %q matches autopilot deny_paths firewall", norm))
		}
		if len(cfg.AllowPaths) > 0 && !matchesAnyPattern(norm, cfg.AllowPaths) {
			blockers = append(blockers, fmt.Sprintf("path %q is outside autopilot allow_paths", norm))
		}
	}

	// Bi-directional fail-to-pass requirement
	if cfg.RequireFailToPass && !c.BaselineFailed {
		blockers = append(blockers, "require_fail_to_pass enabled but baseline reproduction was not verified")
	}

	// Repeat flake verification requirement
	reqRepeats := cfg.VerifyRepeats
	if reqRepeats < 1 {
		reqRepeats = 1
	}
	if c.VerifyRepeatsDone < reqRepeats {
		blockers = append(blockers, fmt.Sprintf("verified %d/%d repeat runs required by autopilot", c.VerifyRepeatsDone, reqRepeats))
	}

	// Independent read-only adversarial diff review requirement
	if cfg.ReviewerEnabled {
		if !c.Review.Evaluated {
			blockers = append(blockers, "independent adversarial reviewer did not produce a verdict")
		} else {
			if !c.Review.Approved {
				reason := strings.TrimSpace(c.Review.Reason)
				if reason == "" {
					reason = "reviewer vetoed patch"
				}
				blockers = append(blockers, "adversarial reviewer rejected: "+reason)
			}
			minConf := cfg.MinReviewConfidence
			if minConf <= 0 {
				minConf = 75
			}
			if c.Review.Confidence < minConf {
				blockers = append(blockers, fmt.Sprintf("reviewer confidence %d%% below threshold %d%%", c.Review.Confidence, minConf))
			}
		}
	}

	// Auto-apply velocity rate limits (Renovate / Argo safety brake)
	if cfg.MaxHourlyAutoApplies > 0 && c.HourlyAutoApplies >= cfg.MaxHourlyAutoApplies {
		blockers = append(blockers, fmt.Sprintf("hourly auto-apply velocity cap reached (%d/%d)", c.HourlyAutoApplies, cfg.MaxHourlyAutoApplies))
	}
	if cfg.MaxDailyAutoApplies > 0 && c.DailyAutoApplies >= cfg.MaxDailyAutoApplies {
		blockers = append(blockers, fmt.Sprintf("daily auto-apply velocity cap reached (%d/%d)", c.DailyAutoApplies, cfg.MaxDailyAutoApplies))
	}

	// Zero-conflict & zero-dirty-overlap preview requirement
	if !c.ApplySafeDirect {
		detail := strings.TrimSpace(c.ApplyDetail)
		if detail == "" {
			detail = c.ApplyStrategy
		}
		blockers = append(blockers, "cannot safely direct-apply without touching developer worktree: "+detail)
	}

	if len(blockers) == 0 {
		return Decision{
			AllowAutoApply: true,
			RiskScore:      score,
			RiskTier:       tier,
			Summary:        fmt.Sprintf("AUTO-APPLY ELIGIBLE (risk=%d/100 %s, strategy=%s)", score, tier, c.ApplyStrategy),
		}
	}
	return Decision{
		AllowAutoApply: false,
		RiskScore:      score,
		RiskTier:       tier,
		Reasons:        blockers,
		Summary:        fmt.Sprintf("ESCALATED TO HUMAN (risk=%d/100 %s): %s", score, tier, strings.Join(blockers, "; ")),
	}
}

func riskRank(level string) int {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "LOW":
		return 1
	case "MEDIUM":
		return 2
	case "HIGH":
		return 3
	default:
		return 3
	}
}

func normalizePath(p string) string {
	return strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "./")
}

func matchesAnyPattern(relPath string, patterns []string) bool {
	for _, raw := range patterns {
		pat := normalizePath(raw)
		if pat == "" {
			continue
		}
		if matchGlob(relPath, pat) {
			return true
		}
	}
	return false
}

func matchGlob(relPath, pattern string) bool {
	if relPath == pattern {
		return true
	}
	// Support leading "**/" (e.g., "**/migrations/**", "**/auth/**")
	if strings.HasPrefix(pattern, "**/") {
		sub := strings.TrimPrefix(pattern, "**/")
		if matchGlob(relPath, sub) {
			return true
		}
		parts := strings.Split(relPath, "/")
		for i := 1; i < len(parts); i++ {
			if matchGlob(strings.Join(parts[i:], "/"), sub) {
				return true
			}
		}
		return false
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		if relPath == prefix || strings.HasPrefix(relPath, prefix+"/") {
			return true
		}
	}
	if ok, _ := path.Match(pattern, relPath); ok {
		return true
	}
	if !strings.Contains(pattern, "/") {
		if ok, _ := path.Match(pattern, path.Base(relPath)); ok {
			return true
		}
	}
	return false
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
