package doctor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/worktree"
)

type CheckStatus string

const (
	StatusPass CheckStatus = "PASS"
	StatusWarn CheckStatus = "WARN"
	StatusFail CheckStatus = "FAIL"
)

type CheckItem struct {
	Name        string      `json:"name"`
	Status      CheckStatus `json:"status"`
	Detail      string      `json:"detail"`
	Remediation string      `json:"remediation,omitempty"`
}

type RepoProbe struct {
	Stack            string   `json:"stack"`
	RecommendedGate  string   `json:"recommended_gate"`
	RecommendedSetup string   `json:"recommended_setup,omitempty"`
	DetectedEngines  []string `json:"detected_engines"`
	RemoteRepoSlug   string   `json:"remote_repo_slug,omitempty"`
}

type Report struct {
	OverallOK bool        `json:"overall_ok"`
	Probe     RepoProbe   `json:"probe"`
	Checks    []CheckItem `json:"checks"`
}

var reGitVer = regexp.MustCompile(`(\d+)\.(\d+)`)

// ProbeRepo inspects a repository and host PATH to auto-recommend Nightwatch settings (Conductor / Vibe Kanban onboarding UX).
func ProbeRepo(ctx context.Context, repoPath string) RepoProbe {
	probe := RepoProbe{
		Stack:           "generic",
		RecommendedGate: "make check",
	}
	mgr := worktree.NewManager()
	probe.RemoteRepoSlug = mgr.DetectRemoteRepoSlug(ctx, repoPath)

	has := func(rel string) bool {
		_, err := os.Stat(filepath.Join(repoPath, rel))
		return err == nil
	}

	switch {
	case has("go.mod"):
		probe.Stack = "go"
		if !has("Makefile") {
			probe.RecommendedGate = "go vet ./... && go test -race ./..."
		}
	case has("Cargo.toml"):
		probe.Stack = "rust"
		if !has("Makefile") {
			probe.RecommendedGate = "cargo test"
		}
	case has("package.json"):
		probe.Stack = "node"
		if has("pnpm-lock.yaml") {
			probe.RecommendedSetup = "pnpm install --frozen-lockfile --prefer-offline"
		}
		if !has("Makefile") {
			probe.RecommendedGate = "npm test"
		}
	case has("pyproject.toml") || has("pytest.ini"):
		probe.Stack = "python"
		if has("uv.lock") {
			probe.RecommendedSetup = "uv sync --frozen --offline"
		}
		if !has("Makefile") {
			probe.RecommendedGate = "pytest"
		}
	}

	for _, candidate := range []string{"agy", "pig", "pi", "claude", "codex", "aider", "goose", "opencode"} {
		if _, err := exec.LookPath(candidate); err == nil {
			probe.DetectedEngines = append(probe.DetectedEngines, candidate)
		}
	}
	return probe
}

// Run executes deterministic host & repository readiness checks so users never hit silent failures.
func Run(ctx context.Context, cfg config.Config) Report {
	probe := ProbeRepo(ctx, cfg.Repo.Path)
	rep := Report{OverallOK: true, Probe: probe}

	add := func(item CheckItem) {
		if item.Status == StatusFail {
			rep.OverallOK = false
		}
		rep.Checks = append(rep.Checks, item)
	}

	// 1. Git >= 2.38 (`git merge-tree --write-tree` support)
	if out, err := exec.CommandContext(ctx, "git", "--version").CombinedOutput(); err != nil {
		add(CheckItem{Name: "git", Status: StatusFail, Detail: "git not found in PATH", Remediation: "Install Git >= 2.38"})
	} else {
		verStr := strings.TrimSpace(string(out))
		m := reGitVer.FindStringSubmatch(verStr)
		major, minor := 0, 0
		if len(m) == 3 {
			major, _ = strconv.Atoi(m[1])
			minor, _ = strconv.Atoi(m[2])
		}
		if major > 2 || (major == 2 && minor >= 38) {
			add(CheckItem{Name: "git_version", Status: StatusPass, Detail: verStr + " (supports zero-worktree merge-tree --write-tree)"})
		} else {
			add(CheckItem{Name: "git_version", Status: StatusFail, Detail: verStr + " (< 2.38)", Remediation: "Upgrade Git to >= 2.38 for zero-touch merge-tree conflict pre-checks"})
		}
	}

	// 2. Target repository is a valid Git repository
	cmdRepo := exec.CommandContext(ctx, "git", "-C", cfg.Repo.Path, "rev-parse", "--is-inside-work-tree")
	if out, err := cmdRepo.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "true" {
		add(CheckItem{Name: "repo_git", Status: StatusFail, Detail: cfg.Repo.Path + " is not a Git repository", Remediation: "Run inside a Git repo or set repo.path in nightwatch.toml"})
	} else {
		detail := fmt.Sprintf("valid Git repo (%s, stack=%s)", cfg.Repo.Path, probe.Stack)
		if probe.RemoteRepoSlug != "" {
			detail += ", origin=" + probe.RemoteRepoSlug
		}
		add(CheckItem{Name: "repo_git", Status: StatusPass, Detail: detail})
	}

	// 3. External StateDir isolation (Invariant 1)
	if err := cfg.NormalizeAndValidate(); err != nil {
		add(CheckItem{Name: "config_invariants", Status: StatusFail, Detail: err.Error(), Remediation: "Ensure daemon.state_dir is outside repo.path"})
	} else {
		add(CheckItem{Name: "state_isolation", Status: StatusPass, Detail: fmt.Sprintf("state_dir=%s (outside repo tree, autonomy_mode=%s)", cfg.Daemon.StateDir, cfg.Daemon.AutonomyMode)})
	}

	// 4. Configured Agent Engine availability
	switch strings.ToLower(cfg.Agent.Engine) {
	case "exec":
		if strings.TrimSpace(cfg.Agent.Command) == "" {
			add(CheckItem{Name: "agent_engine", Status: StatusFail, Detail: "agent.engine=exec requires agent.command", Remediation: "Set agent.command in nightwatch.toml"})
		} else {
			add(CheckItem{Name: "agent_engine", Status: StatusPass, Detail: "exec engine configured"})
		}
	default:
		bin := cfg.Agent.Engine
		if cfg.Agent.Command != "" {
			bin = cfg.Agent.Command
		}
		if path, err := exec.LookPath(bin); err == nil {
			add(CheckItem{Name: "agent_engine", Status: StatusPass, Detail: fmt.Sprintf("%s found at %s", bin, path)})
		} else {
			rem := fmt.Sprintf("Install %q CLI in PATH or switch agent.engine to 'exec'", bin)
			if len(probe.DetectedEngines) > 0 {
				rem = fmt.Sprintf("Detected engines on host: %s — update agent.engine in nightwatch.toml", strings.Join(probe.DetectedEngines, ", "))
			}
			add(CheckItem{Name: "agent_engine", Status: StatusWarn, Detail: fmt.Sprintf("configured engine %q not found in PATH", bin), Remediation: rem})
		}
	}

	// 5. Verification Gate command sanity
	if strings.HasPrefix(strings.TrimSpace(cfg.Gate.VerifyCmd), "make") {
		if _, err := os.Stat(filepath.Join(cfg.Repo.Path, "Makefile")); err != nil {
			add(CheckItem{Name: "verification_gate", Status: StatusWarn, Detail: "verify_cmd uses 'make' but no Makefile found in repo root", Remediation: fmt.Sprintf("Add a Makefile or set gate.verify_cmd = %q", probe.RecommendedGate)})
		} else {
			add(CheckItem{Name: "verification_gate", Status: StatusPass, Detail: fmt.Sprintf("verify_cmd=%q (baseline_check=%v, protected_paths=%d)", cfg.Gate.VerifyCmd, cfg.Gate.BaselineCheck, len(cfg.Gate.ProtectedPaths))})
		}
	} else {
		add(CheckItem{Name: "verification_gate", Status: StatusPass, Detail: fmt.Sprintf("verify_cmd=%q (baseline_check=%v)", cfg.Gate.VerifyCmd, cfg.Gate.BaselineCheck)})
	}

	// 6. Repo Playbooks discovery
	pbDir := cfg.Repo.PlaybooksDir
	if !filepath.IsAbs(pbDir) {
		pbDir = filepath.Join(cfg.Repo.Path, pbDir)
	}
	if entries, err := os.ReadDir(pbDir); err == nil {
		mdCount := 0
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				mdCount++
			}
		}
		add(CheckItem{Name: "playbooks", Status: StatusPass, Detail: fmt.Sprintf("%d repo playbook(s) discovered under %s (host-firewalled)", mdCount, cfg.Repo.PlaybooksDir)})
	} else {
		add(CheckItem{Name: "playbooks", Status: StatusPass, Detail: "no optional repo playbooks directory (using host nightwatch.toml defaults)"})
	}

	return rep
}

func RenderText(r Report) string {
	var b strings.Builder
	b.WriteString("Nightwatch Doctor — Host & Repository Readiness\n")
	b.WriteString(strings.Repeat("=", 68) + "\n")
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "  [%-4s] %-20s %s\n", c.Status, c.Name, c.Detail)
		if c.Remediation != "" {
			fmt.Fprintf(&b, "         -> Fix: %s\n", c.Remediation)
		}
	}
	b.WriteString(strings.Repeat("-", 68) + "\n")
	if r.OverallOK {
		b.WriteString("Overall: READY (all required invariants passed)\n")
	} else {
		b.WriteString("Overall: ACTION REQUIRED (fix FAIL items above before running daemon)\n")
	}
	return b.String()
}
