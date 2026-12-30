package agent_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dorokuma/nightwatch/internal/agent"
	"github.com/dorokuma/nightwatch/internal/config"
)

func TestScrubUntrustedEnv_AndExecEngine_ZeroCredentialLeakage(t *testing.T) {
	baseEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"GITHUB_TOKEN" + "=" + "dummy-write-token",
		"SSH_AUTH_SOCK=/tmp/ssh-agent.sock",
		"AWS_SECRET_ACCESS_KEY" + "=" + "dummy-aws-value",
		"NIGHTWATCH_WEBHOOK_SECRET" + "=" + "dummy-webhook-value",
		"ANTHROPIC_API_KEY" + "=" + "dummy-llm-value",
	}
	scrubbed := agent.ScrubUntrustedEnv(baseEnv, "/tmp/nw-test", nil)
	joined := strings.Join(scrubbed, "\n")

	for _, forbidden := range []string{"GITHUB_TOKEN=", "SSH_AUTH_SOCK=", "AWS_SECRET_ACCESS_KEY=", "NIGHTWATCH_WEBHOOK_SECRET="} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("expected %s stripped from untrusted agent env, got:\n%s", forbidden, joined)
		}
	}
	if !strings.Contains(joined, "ANTHROPIC_API_KEY"+"="+"dummy-llm-value") {
		t.Fatalf("expected explicit LLM API key preserved")
	}

	// Verify ExecEngine writes taint-isolated prompt file and parses structured diagnosis output
	wtDir := t.TempDir()
	tmpDir := filepath.Join(wtDir, ".nw-tmp")
	eng := &agent.ExecEngine{
		Command:           `cat "$NIGHTWATCH_PROMPT_FILE" > seen_prompt.txt && printf '{"root_cause":"src/app.go:12 nil deref","commit_summary":"fix(app): guard nil"}' > "$NIGHTWATCH_DIAGNOSIS_OUT"`,
		DefaultCostMicros: 120_000,
	}
	res, err := eng.Propose(context.Background(), agent.ProposeRequest{
		RunID:          "nw_test_1",
		Attempt:        1,
		WorktreePath:   wtDir,
		TmpDir:         tmpDir,
		Branch:         "main",
		BaseCommitSHA:  "abc1234",
		Title:          "CI panic",
		CoalescedCount: 5,
		EventSamples:   []string{"panic: runtime error: invalid memory address"},
		VerifyCmd:      "make check",
		ProtectedPaths: []string{"Makefile"},
	})
	if err != nil {
		t.Fatalf("ExecEngine.Propose failed: %v", err)
	}
	if res.RootCause != "src/app.go:12 nil deref" || res.CommitSummary != "fix(app): guard nil" {
		t.Fatalf("unexpected propose result: %+v", res)
	}
	promptBytes, err := os.ReadFile(filepath.Join(wtDir, "seen_prompt.txt"))
	if err != nil || !strings.Contains(string(promptBytes), "<tainted_event_data_") {
		t.Fatalf("expected nonce-fenced tainted_event_data in prompt, got: %s", string(promptBytes))
	}
}

func TestNativeEngines_AgyAndPigFlagsAndJSONParsing(t *testing.T) {
	t.Run("agy engine enforces --sandbox --disable-slash-commands --json-schema and switches --mode plan on ReadOnly", func(t *testing.T) {
		wtDir := t.TempDir()
		tmpDir := filepath.Join(wtDir, ".nw-tmp")
		argsOut := filepath.Join(wtDir, "agy_args.txt")
		fakeAgy := filepath.Join(wtDir, "fake-agy")
		script := `#!/bin/sh
printf '%s\n' "$@" > "` + argsOut + `"
printf '{"structured_output":{"root_cause":"internal/auth.go:19 nil refresh","commit_summary":"fix(auth): guard nil"},"num_turns":3,"total_cost_usd":0.04}'
`
		if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		eng, err := agent.NewFromConfig(config.AgentConfig{
			Engine:  "agy",
			Command: fakeAgy,
			Model:   "helium",
			Effort:  "high",
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := eng.Propose(context.Background(), agent.ProposeRequest{
			RunID:        "nw_agy_1",
			Attempt:      1,
			WorktreePath: wtDir,
			TmpDir:       tmpDir,
			Title:        "auth test failed",
			VerifyCmd:    "make check",
			ReadOnly:     true,
		})
		if err != nil {
			t.Fatalf("agy propose failed: %v", err)
		}
		if res.RootCause != "internal/auth.go:19 nil refresh" || res.TurnsUsed != 3 || res.CostUSDMicros != 40_000 {
			t.Fatalf("unexpected agy parsed result: %+v", res)
		}

		argsRaw, _ := os.ReadFile(argsOut)
		argsStr := string(argsRaw)
		for _, mustFlag := range []string{"--print", "--output-format", "json", "--json-schema", "--mode", "plan", "--sandbox", "--disable-slash-commands", "--model", "helium", "--effort", "high"} {
			if !strings.Contains(argsStr, mustFlag) {
				t.Fatalf("expected agy invocation to contain %q, got:\n%s", mustFlag, argsStr)
			}
		}
	})

	t.Run("pig engine uses --mode json --no-session and parses JSONL stream", func(t *testing.T) {
		wtDir := t.TempDir()
		tmpDir := filepath.Join(wtDir, ".nw-tmp")
		argsOut := filepath.Join(wtDir, "pig_args.txt")
		fakePig := filepath.Join(wtDir, "fake-pig")
		script := `#!/bin/sh
printf '%s\n' "$@" > "` + argsOut + `"
printf '{"type":"session_start"}\n'
printf '{"type":"message_update","delta":"{\"root_cause\":\"pkg/calc.go:9 off-by-one\",\"commit_summary\":\"fix(calc): boundary\"}"}\n'
printf '{"type":"agent_settled","cost_usd":0.02}\n'
`
		if err := os.WriteFile(fakePig, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		eng, err := agent.NewFromConfig(config.AgentConfig{
			Engine:  "pig",
			Command: fakePig,
			Model:   "gemini-flash",
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := eng.Propose(context.Background(), agent.ProposeRequest{
			RunID:        "nw_pig_1",
			Attempt:      1,
			WorktreePath: wtDir,
			TmpDir:       tmpDir,
			Title:        "calc test failed",
			VerifyCmd:    "make check",
		})
		if err != nil {
			t.Fatalf("pig propose failed: %v", err)
		}
		if res.RootCause != "pkg/calc.go:9 off-by-one" || res.CommitSummary != "fix(calc): boundary" || res.CostUSDMicros != 20_000 {
			t.Fatalf("unexpected pig parsed result: %+v", res)
		}

		argsRaw, _ := os.ReadFile(argsOut)
		argsStr := string(argsRaw)
		for _, mustFlag := range []string{"--mode", "json", "--no-session", "-p", "--model", "gemini-flash"} {
			if !strings.Contains(argsStr, mustFlag) {
				t.Fatalf("expected pig invocation to contain %q, got:\n%s", mustFlag, argsStr)
			}
		}
	})

	t.Run("pig bwrap masks symlinked HOME .ssh target cleanly", func(t *testing.T) {
		if !agent.HasBwrap() {
			t.Skip("bwrap unavailable on this host")
		}
		if err := exec.Command("bwrap", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--unshare-pid", "--", "/bin/true").Run(); err != nil {
			t.Skipf("bwrap user/pid namespace unavailable in this environment: %v", err)
		}
		wtDir := t.TempDir()
		tmpDir := t.TempDir()
		realSSH := filepath.Join(t.TempDir(), "real-ssh")
		if err := os.MkdirAll(realSSH, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(realSSH, "canary"), []byte("HIDDEN"), 0o600); err != nil {
			t.Fatal(err)
		}
		fakeHome := t.TempDir()
		if err := os.Symlink(realSSH, filepath.Join(fakeHome, ".ssh")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", fakeHome)

		fakePig := filepath.Join(wtDir, "fake-pig-ssh")
		script := `#!/bin/sh
if [ -e "` + filepath.Join(fakeHome, ".ssh", "canary") + `" ]; then
  echo "CANARY_VISIBLE" >&2
  exit 77
fi
printf '{"type":"session_start"}\n'
printf '{"type":"message_update","delta":"{\"root_cause\":\"ok\",\"commit_summary\":\"fix: ok\"}"}\n'
printf '{"type":"agent_settled","cost_usd":0.01}\n'
`
		if err := os.WriteFile(fakePig, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		eng, err := agent.NewFromConfig(config.AgentConfig{Engine: "pig", Command: fakePig})
		if err != nil {
			t.Fatal(err)
		}
		res, err := eng.Propose(context.Background(), agent.ProposeRequest{
			RunID:        "nw_pig_symlink_ssh",
			Attempt:      1,
			WorktreePath: wtDir,
			TmpDir:       tmpDir,
			Title:        "symlink ssh test",
			VerifyCmd:    "true",
		})
		if err != nil {
			t.Fatalf("pig propose under symlinked HOME/.ssh failed: %v", err)
		}
		if res.RootCause != "ok" {
			t.Fatalf("unexpected result: %+v", res)
		}
	})
}
