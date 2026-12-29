package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/store"
)

func TestCLI_FullWorkflow_InitEmitRunOnceCardsTakeoverApprove(t *testing.T) {
	repoDir := t.TempDir()
	stateDir := t.TempDir()

	gitRun := func(args ...string) {
		t.Helper()
		full := append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
		cmd := exec.Command("git", full...)
		cmd.Dir = repoDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	gitRun("init", "-b", "main")
	gitRun("config", "user.name", "CLI User")
	gitRun("config", "user.email", "cli@example.com")

	_ = os.WriteFile(filepath.Join(repoDir, "Makefile"), []byte("check:\n\t@grep -q 'READY=true' app.env.cfg\n"), 0o644)
	_ = os.WriteFile(filepath.Join(repoDir, "app.env.cfg"), []byte("READY=false\n"), 0o644)
	gitRun("add", ".")
	gitRun("commit", "-m", "init repo")

	cfgPath := filepath.Join(repoDir, "nightwatch.toml")
	cfgContent := `
[repo]
name = "cli-demo"
path = "` + repoDir + `"
default_branch = "main"

[daemon]
state_dir = "` + stateDir + `"

[gate]
verify_cmd = "make check"

[agent]
engine = "exec"
command = "printf 'READY=true\n' > app.env.cfg && printf '{\"root_cause\":\"app.env.cfg:1 READY was false\",\"commit_summary\":\"fix(cfg): set READY=true\"}' > \"$NIGHTWATCH_DIAGNOSIS_OUT\""
`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	execCLI := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		code := runCLI(args, &out, &errBuf)
		if code != 0 {
			t.Fatalf("CLI %v exited %d:\nstdout: %s\nstderr: %s", args, code, out.String(), errBuf.String())
		}
		return out.String()
	}

	// 1. Emit event
	emitOut := execCLI("emit", "--config", cfgPath, "--source", "ci_failure", "--title", "Readiness check failed", "--log", "Error: READY=false in app.env.cfg")
	if !strings.Contains(emitOut, "Event coalesced") {
		t.Fatalf("unexpected emit output: %s", emitOut)
	}

	// 2. Run-once
	runOut := execCLI("run-once", "--config", cfgPath)
	if !strings.Contains(runOut, "Processed 1 run(s).") {
		t.Fatalf("unexpected run-once output: %s", runOut)
	}

	// 3. List cards as JSON
	cardsJSON := execCLI("cards", "--config", cfgPath, "--json")
	var cards []store.DecisionCard
	if err := json.Unmarshal([]byte(cardsJSON), &cards); err != nil || len(cards) != 1 {
		t.Fatalf("expected 1 card in JSON output, got err=%v raw=%s", err, cardsJSON)
	}
	cardID := cards[0].CardID

	// 4. Show card & print takeover path
	showOut := execCLI("show", cardID, "--config", cfgPath)
	if !strings.Contains(showOut, "app.env.cfg:1 READY was false") {
		t.Fatalf("unexpected show output:\n%s", showOut)
	}
	wtPath := strings.TrimSpace(execCLI("takeover", cardID, "--config", cfgPath, "--print-path"))
	if !strings.HasPrefix(wtPath, stateDir) {
		t.Fatalf("expected takeover path inside external stateDir %s, got %s", stateDir, wtPath)
	}

	// 5. Approve card -> verifies main repo file updated cleanly
	approveOut := execCLI("approve", cardID, "--config", cfgPath)
	if !strings.Contains(approveOut, "Approved "+cardID) {
		t.Fatalf("unexpected approve output: %s", approveOut)
	}
	appliedBytes, _ := os.ReadFile(filepath.Join(repoDir, "app.env.cfg"))
	if strings.TrimSpace(string(appliedBytes)) != "READY=true" {
		t.Fatalf("expected app.env.cfg updated in main repo, got %q", string(appliedBytes))
	}

	// 6. Status, trace, doctor, undo, and zero-config demo walkthrough
	statusOut := execCLI("status", "--config", cfgPath)
	if !strings.Contains(statusOut, "cli-demo") {
		t.Fatalf("unexpected status output: %s", statusOut)
	}
	traceOut := execCLI("trace", "--config", cfgPath)
	if !strings.Contains(traceOut, "ALLOWED") {
		t.Fatalf("unexpected trace output: %s", traceOut)
	}
	docOut := execCLI("doctor", "--config", cfgPath)
	if !strings.Contains(docOut, "Overall: READY") {
		t.Fatalf("unexpected doctor output: %s", docOut)
	}
	undoOut := execCLI("undo", cardID, "--config", cfgPath)
	if !strings.Contains(undoOut, "Undone "+cardID) {
		t.Fatalf("unexpected undo output: %s", undoOut)
	}
	revertedBytes, _ := os.ReadFile(filepath.Join(repoDir, "app.env.cfg"))
	if strings.TrimSpace(string(revertedBytes)) != "READY=false" {
		t.Fatalf("expected undo to restore app.env.cfg to READY=false, got %q", string(revertedBytes))
	}

	demoOut := execCLI("demo")
	if !strings.Contains(demoOut, "Anti-Loop Funnel") || !strings.Contains(demoOut, "Zero-Touch Apply") || !strings.Contains(demoOut, "100% preserved") {
		t.Fatalf("unexpected demo output:\n%s", demoOut)
	}

	apDemoOut := execCLI("demo", "--autopilot")
	if !strings.Contains(apDemoOut, "HealthProbeWatcher") || !strings.Contains(apDemoOut, "Post-Apply Verify") || !strings.Contains(apDemoOut, "100% preserved") {
		t.Fatalf("unexpected demo --autopilot output:\n%s", apDemoOut)
	}

	modeOut := execCLI("mode", "--config", cfgPath, "autopilot")
	if !strings.Contains(modeOut, "autopilot") {
		t.Fatalf("unexpected mode output: %s", modeOut)
	}
	memOut := execCLI("memory", "--config", cfgPath)
	if !strings.Contains(memOut, "No verified episodic fix memories") && !strings.Contains(memOut, "VERIFIED_LANDED") {
		t.Fatalf("unexpected memory output: %s", memOut)
	}
}

func TestCLI_MultiRepoRepoFlagRoutingFiltersAndApply(t *testing.T) {
	stateDir := t.TempDir()
	initRepo := func(name string) string {
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		gitRun := func(args ...string) {
			t.Helper()
			full := append([]string{"-c", "core.hooksPath=/dev/null"}, args...)
			cmd := exec.Command("git", full...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, string(out))
			}
		}
		gitRun("init", "-b", "main")
		gitRun("config", "user.name", "CLI Multi")
		gitRun("config", "user.email", "multi@example.com")
		_ = os.WriteFile(filepath.Join(dir, "Makefile"), []byte("check:\n\t@grep -q 'READY=true' app.cfg\n"), 0o644)
		_ = os.WriteFile(filepath.Join(dir, "app.cfg"), []byte("READY=false\n"), 0o644)
		gitRun("add", ".")
		gitRun("commit", "-m", "init "+name)
		return dir
	}
	alphaDir := initRepo("alpha")
	betaDir := initRepo("beta")
	cfgPath := filepath.Join(t.TempDir(), "nightwatch.toml")
	cfgContent := `
[[repos]]
name = "alpha"
path = "` + alphaDir + `"

[[repos]]
name = "beta"
path = "` + betaDir + `"

[daemon]
state_dir = "` + stateDir + `"

[gate]
verify_cmd = "make check"

[agent]
engine = "exec"
command = "printf 'READY=true\\n' > app.cfg && printf '{\"root_cause\":\"app.cfg READY false\",\"commit_summary\":\"fix(cfg): READY true\"}' > \"$NIGHTWATCH_DIAGNOSIS_OUT\""
`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	alphaRepo, _ := cfg.RepoByName("alpha")

	execCLI := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		code := runCLI(args, &out, &errBuf)
		if code != 0 {
			t.Fatalf("CLI %v exited %d:\nstdout: %s\nstderr: %s", args, code, out.String(), errBuf.String())
		}
		return out.String()
	}

	// emit without --repo in multi-repo mode MUST fail with a clear routing error
	var badOut, badErr bytes.Buffer
	if code := runCLI([]string{"emit", "--config", cfgPath, "--title", "ambiguous", "--log", "Error: no repo"}, &badOut, &badErr); code == 0 {
		t.Fatalf("expected emit without --repo to fail in multi-repo mode, stdout=%s", badOut.String())
	}

	emitOut := execCLI("emit", "--config", cfgPath, "--repo", "alpha", "--source", "ci_failure", "--title", "Alpha readiness failed", "--log", "Error: READY=false in app.cfg")
	if !strings.Contains(emitOut, "Event coalesced") {
		t.Fatalf("unexpected emit output: %s", emitOut)
	}
	execCLI("run-once", "--config", cfgPath)

	alphaCardsJSON := execCLI("cards", "--config", cfgPath, "--repo", "alpha", "--json")
	var alphaCards []store.DecisionCard
	if err := json.Unmarshal([]byte(alphaCardsJSON), &alphaCards); err != nil || len(alphaCards) != 1 {
		t.Fatalf("expected 1 alpha card, got err=%v raw=%s", err, alphaCardsJSON)
	}
	if alphaCards[0].RepoID != alphaRepo.RepoID() {
		t.Fatalf("expected alpha card RepoID %s, got %s", alphaRepo.RepoID(), alphaCards[0].RepoID)
	}
	betaCardsJSON := execCLI("cards", "--config", cfgPath, "--repo", "beta", "--json")
	var betaCards []store.DecisionCard
	if err := json.Unmarshal([]byte(betaCardsJSON), &betaCards); err != nil || len(betaCards) != 0 {
		t.Fatalf("expected 0 beta cards, got err=%v raw=%s", err, betaCardsJSON)
	}

	if statusAlpha := execCLI("status", "--config", cfgPath, "--repo", "alpha"); !strings.Contains(statusAlpha, "alpha") {
		t.Fatalf("unexpected alpha status output: %s", statusAlpha)
	}
	if statusMulti := execCLI("status", "--config", cfgPath); !strings.Contains(statusMulti, "alpha") || !strings.Contains(statusMulti, "beta") {
		t.Fatalf("expected multi-repo status summary, got: %s", statusMulti)
	}
	_ = execCLI("memory", "--config", cfgPath, "--repo", "alpha")
	_ = execCLI("circuit-reset", "--config", cfgPath, "--repo", "alpha")

	// Multi-repo circuit-reset without --repo/--all must fail with explicit guidance.
	var crOut, crErr bytes.Buffer
	if code := runCLI([]string{"circuit-reset", "--config", cfgPath}, &crOut, &crErr); code == 0 ||
		!strings.Contains(crErr.String(), "--repo <name> or --all") {
		t.Fatalf("expected multi-repo circuit-reset without --repo/--all to fail, code=%d stdout=%s stderr=%s", code, crOut.String(), crErr.String())
	}
	_ = execCLI("circuit-reset", "--config", cfgPath, "--all")

	// Approve applies ONLY into alpha's repo path; beta stays untouched.
	approveOut := execCLI("approve", alphaCards[0].CardID, "--config", cfgPath)
	if !strings.Contains(approveOut, "Approved "+alphaCards[0].CardID) {
		t.Fatalf("unexpected approve output: %s", approveOut)
	}
	alphaCfg, _ := os.ReadFile(filepath.Join(alphaDir, "app.cfg"))
	betaCfg, _ := os.ReadFile(filepath.Join(betaDir, "app.cfg"))
	if strings.TrimSpace(string(alphaCfg)) != "READY=true" {
		t.Fatalf("expected alpha app.cfg updated, got %q", string(alphaCfg))
	}
	if strings.TrimSpace(string(betaCfg)) != "READY=false" {
		t.Fatalf("expected beta app.cfg untouched, got %q", string(betaCfg))
	}
}
