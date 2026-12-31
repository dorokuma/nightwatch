package policy

import (
	"strings"
	"testing"

	"github.com/dorokuma/nightwatch/internal/config"
)

func TestEvaluatePRPreGate_ProtectedPathTieringAndNoDowngrade(t *testing.T) {
	repo := config.RepoTargetConfig{
		Audit: config.PRAuditConfig{
			GateTier:        "auto",
			MaxChangedFiles: 20,
			MaxChangedLines: 500,
			ProtectedPaths:  config.DefaultProtectedPaths(),
		},
	}

	// 1. Protected path hit -> terminal BlockedProtected + Tier C.
	blocked := EvaluatePRPreGate(PRDiffSummary{
		TouchedPaths: []string{"internal/app.go", ".github/workflows/ci.yml"},
		IsExternal:   true,
	}, repo)
	if !blocked.BlockedProtected || len(blocked.ProtectedPathsHit) == 0 || blocked.Tier != "C" {
		t.Fatalf("expected protected path block, got %+v", blocked)
	}

	// 2. Pure docs/SVG -> Tier A.
	docRes := EvaluatePRPreGate(PRDiffSummary{
		TouchedPaths: []string{"README.md", "docs/guide.md", "docs/diagram.png", "assets/hero-dark.svg"},
		AddedLines:   30,
	}, repo)
	if docRes.BlockedProtected || docRes.Tier != "A" || docRes.ComputedTier != "A" {
		t.Fatalf("expected Tier A for docs-only PR, got %+v", docRes)
	}

	// 2b. Regression: executable code or scripts under docs/, or executable bit/shebang, MUST NOT qualify for Tier A!
	for _, nonDoc := range []string{"docs/main.go", "docs/ci.sh", "docs/tool.py"} {
		res := EvaluatePRPreGate(PRDiffSummary{TouchedPaths: []string{nonDoc}, AddedLines: 5}, repo)
		if res.Tier == "A" || res.ComputedTier == "A" {
			t.Fatalf("executable path %q under docs/ must NOT be Tier A, got %+v", nonDoc, res)
		}
	}
	for _, execCase := range []struct {
		name string
		diff string
	}{
		{"new_100755_shebang", "new file mode 100755\n+#!/bin/sh\n+echo hi\n"},
		{"existing_100755_binary", "diff --git a/docs/tool.txt b/docs/tool.txt\nindex 1111111..2222222 100755\nBinary files a/docs/tool.txt and b/docs/tool.txt differ\n"},
		{"existing_100755_context_shebang", "diff --git a/docs/tool.txt b/docs/tool.txt\nindex 1111111..2222222 100755\n #!/bin/sh\n-echo old\n+echo new\n"},
		{"symlink_120000", "diff --git a/docs/tool.txt b/docs/tool.txt\nindex 5708ced..81b8195 120000\n--- a/docs/tool.txt\n+++ b/docs/tool.txt\n@@ -1 +1 @@\n-../evil.sh\n+/tmp/other\n"},
		{"gitlink_160000", "diff --git a/docs/tool.txt b/docs/tool.txt\nnew file mode 160000\nindex 0000000..1111111\n"},
		{"deleted_symlink_120000", "diff --git a/docs/tool.txt b/docs/tool.txt\ndeleted file mode 120000\nindex 5708ced..0000000\n--- a/docs/tool.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-../evil.sh\n"},
		{"deleted_exec_100755", "diff --git a/docs/tool.txt b/docs/tool.txt\ndeleted file mode 100755\nindex 5708ced..0000000\n"},
	} {
		execDoc := EvaluatePRPreGate(PRDiffSummary{
			TouchedPaths: []string{"docs/tool.txt"},
			UnifiedDiff:  execCase.diff,
			AddedLines:   2,
		}, repo)
		if execDoc.Tier == "A" || execDoc.ComputedTier == "A" {
			t.Fatalf("case %s: executable doc must NOT be Tier A, got %+v", execCase.name, execDoc)
		}
	}

	// 3. Regular code change -> Tier B.
	regRes := EvaluatePRPreGate(PRDiffSummary{
		TouchedPaths: []string{"internal/math/calc.go"},
		UnifiedDiff:  "+return a + b\n",
		AddedLines:   10,
	}, repo)
	if regRes.BlockedProtected || regRes.Tier != "B" {
		t.Fatalf("expected Tier B for routine code PR, got %+v", regRes)
	}

	// 4. High-risk concurrency / security / external > 200 lines -> Tier C, never downgraded by explicit "A".
	repoExplicitA := repo
	repoExplicitA.Audit.GateTier = "A"
	concRes := EvaluatePRPreGate(PRDiffSummary{
		TouchedPaths: []string{"internal/cache/cache.go"},
		UnifiedDiff:  "+var mu sync.Mutex\n+go func() {}()\n",
		AddedLines:   20,
	}, repoExplicitA)
	if concRes.Tier != "C" || len(concRes.HighRiskSignals) == 0 {
		t.Fatalf("expected Tier C monotonic non-downgrade despite explicit A, got %+v", concRes)
	}

	// 5. Explicit B raises docs-only A up to B.
	repoExplicitB := repo
	repoExplicitB.Audit.GateTier = "B"
	raised := EvaluatePRPreGate(PRDiffSummary{TouchedPaths: []string{"README.md"}}, repoExplicitB)
	if raised.Tier != "B" || raised.ComputedTier != "A" {
		t.Fatalf("expected explicit B floor over computed A, got %+v", raised)
	}
}

func TestDetectNonBugfixItems_ExternalFeatureUIAndExports(t *testing.T) {
	// Internal PR emits no external non-bugfix items.
	if got := DetectNonBugfixItems(PRDiffSummary{IsExternal: false, PRTitle: "feat: add dark mode"}); len(got) != 0 {
		t.Fatalf("internal PR should not emit external NB items, got %v", got)
	}

	diff := `diff --git a/ui/theme.css b/ui/theme.css
new file mode 100644
--- /dev/null
+++ b/ui/theme.css
@@ -0,0 +1,2 @@
+body { color: #fff; }
diff --git a/internal/api/new_cmd.go b/internal/api/new_cmd.go
new file mode 100644
--- /dev/null
+++ b/internal/api/new_cmd.go
@@ -0,0 +1,3 @@
+func NewFeatureCommand() {}
`
	items := DetectNonBugfixItems(PRDiffSummary{
		IsExternal:  true,
		PRTitle:     "feat(ui): add dark theme and command",
		PRBody:      "This PR adds support for custom themes.",
		UnifiedDiff: diff,
	})
	if len(items) < 3 {
		t.Fatalf("expected multiple NB* items for external feature+UI PR, got %v", items)
	}
	joined := strings.Join(items, "\n")
	for _, want := range []string{"标题属于非修故障类型", "说明文字提及新增特性或重构（adds support for）", "ui/theme.css", "对外功能入口"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in non-bugfix items: %v", want, items)
		}
	}
	for _, item := range items {
		if strings.HasPrefix(item, "NB") {
			t.Fatalf("non-bugfix items must not embed NB1:/NB: prefixes, got %v", items)
		}
	}
}

func TestDetectNonBugfixItems_UISampleFileNotOccupiedByNonUIFile(t *testing.T) {
	// A non-UI Go file with CSS-looking '+' lines must not be reported as a UI sample;
	// uiSampleFile must capture the first actual UI asset encountered.
	diff := `diff --git a/internal/app/app.go b/internal/app/app.go
new file mode 100644
--- /dev/null
+++ b/internal/app/app.go
@@ -0,0 +1,2 @@
+var css = ".theme"
+var layout = "grid"
diff --git a/ui/theme.css b/ui/theme.css
--- a/ui/theme.css
+++ b/ui/theme.css
@@ -1 +1 @@
-old
+body { color: #fff; }
`
	items := DetectNonBugfixItems(PRDiffSummary{
		IsExternal:  true,
		PRTitle:     "fix: styling",
		UnifiedDiff: diff,
	})
	joined := strings.Join(items, "\n")
	if !strings.Contains(joined, "ui/theme.css") {
		t.Fatalf("expected ui/theme.css as UI sample, got %v", items)
	}
	if strings.Contains(joined, "internal/app/app.go）") {
		t.Fatalf("non-UI file leaked into UI sample text: %v", items)
	}
}
