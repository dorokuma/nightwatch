package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
