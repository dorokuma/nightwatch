package policy_test

import (
	"strings"
	"testing"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/playbook"
	"github.com/dorokuma/nightwatch/internal/policy"
)

func baseSafeCandidate() policy.Candidate {
	return policy.Candidate{
		AutonomyMode:       "autopilot",
		GatePassed:         true,
		GateIntegrityBadge: "PASS (0 protected files · 0 test deletions · 0 skip/ignore directives)",
		RiskLevel:          "LOW",
		ChangedFiles:       1,
		AddedLines:         6,
		DeletedLines:       2,
		TouchedPaths:       []string{"internal/billing/calc.go"},
		HasTestChanges:     true,
		BaselineFailed:     true,
		VerifyRepeatsDone:  2,
		ApplyStrategy:      "checked_out_ff_only",
		ApplySafeDirect:    true,
		ApplyDetail:        "0 dirty overlaps",
		HourlyAutoApplies:  0,
		DailyAutoApplies:   1,
		Review: policy.ReviewVerdict{
			Evaluated:  true,
			Approved:   true,
			Confidence: 92,
			Reason:     "clean surgical fix",
		},
	}
}

func TestEvaluate_AllowsCleanLowRiskPatch(t *testing.T) {
	cfg := config.Default(".").Autopilot
	cfg.VerifyRepeats = 2
	cfg.ReviewerEnabled = true
	cfg.RequireFailToPass = true

	dec := policy.Evaluate(baseSafeCandidate(), cfg)
	if !dec.AllowAutoApply {
		t.Fatalf("expected clean candidate to be auto-apply eligible, got: %+v", dec)
	}
	if dec.RiskTier != "LOW" || dec.RiskScore > cfg.MaxRiskScore {
		t.Fatalf("expected LOW risk score <= %d, got score=%d tier=%s", cfg.MaxRiskScore, dec.RiskScore, dec.RiskTier)
	}
}

func TestEvaluate_EscalatesOnDenyPathsVelocityReviewAndDirtyOverlap(t *testing.T) {
	cfg := config.Default(".").Autopilot
	cfg.ReviewerEnabled = true
	cfg.MinReviewConfidence = 80
	cfg.MaxHourlyAutoApplies = 2

	cases := []struct {
		name     string
		mutate   func(*policy.Candidate)
		wantPart string
	}{
		{
			name:     "sensitive_auth_path",
			mutate:   func(c *policy.Candidate) { c.TouchedPaths = []string{"internal/auth/token.go"} },
			wantPart: "deny_paths",
		},
		{
			name:     "migration_path",
			mutate:   func(c *policy.Candidate) { c.TouchedPaths = []string{"db/migrations/004_users.sql"} },
			wantPart: "deny_paths",
		},
		{
			name:     "blast_radius_files",
			mutate:   func(c *policy.Candidate) { c.ChangedFiles = 5 },
			wantPart: "changed 5 files",
		},
		{
			name:     "hourly_velocity_cap",
			mutate:   func(c *policy.Candidate) { c.HourlyAutoApplies = 2 },
			wantPart: "hourly auto-apply velocity cap",
		},
		{
			name:     "reviewer_rejected",
			mutate:   func(c *policy.Candidate) { c.Review.Approved = false; c.Review.Reason = "race condition" },
			wantPart: "adversarial reviewer rejected",
		},
		{
			name:     "reviewer_low_confidence",
			mutate:   func(c *policy.Candidate) { c.Review.Confidence = 60 },
			wantPart: "below threshold 80%",
		},
		{
			name:     "dirty_worktree_overlap",
			mutate:   func(c *policy.Candidate) { c.ApplySafeDirect = false; c.ApplyDetail = "dirty overlap on calc.go" },
			wantPart: "dirty overlap",
		},
		{
			name:     "non_autopilot_mode",
			mutate:   func(c *policy.Candidate) { c.AutonomyMode = "propose" },
			wantPart: "requires autopilot",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := baseSafeCandidate()
			tc.mutate(&c)
			dec := policy.Evaluate(c, cfg)
			if dec.AllowAutoApply {
				t.Fatalf("case %s should escalate to human, but AllowAutoApply=true: %+v", tc.name, dec)
			}
			if !strings.Contains(dec.Summary, tc.wantPart) {
				t.Fatalf("case %s expected summary containing %q, got %q", tc.name, tc.wantPart, dec.Summary)
			}
		})
	}
}

func TestPlaybookHostFirewall_CanTightenAutopilotNeverEscalateToAutopilot(t *testing.T) {
	hostAutopilot := config.Default(".")
	hostAutopilot.Daemon.AutonomyMode = "autopilot"
	tightPB := &playbook.Playbook{Name: "payments-guard", AutonomyMode: "propose"}
	eff1 := playbook.ApplyHostFirewall(hostAutopilot, tightPB)
	if eff1.AutonomyMode != "propose" {
		t.Fatalf("expected repo playbook to tighten autopilot -> propose, got %s", eff1.AutonomyMode)
	}

	hostPropose := config.Default(".")
	hostPropose.Daemon.AutonomyMode = "propose"
	escalatePB := &playbook.Playbook{Name: "untrusted-escalate", AutonomyMode: "autopilot"}
	eff2 := playbook.ApplyHostFirewall(hostPropose, escalatePB)
	if eff2.AutonomyMode != "propose" {
		t.Fatalf("Host Security Firewall MUST block repo playbook from escalating propose -> autopilot, got %s", eff2.AutonomyMode)
	}
}
