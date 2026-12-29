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

// Run executes deterministic host & repository readiness checks for every enabled repo so users never hit silent failures.
func Run(ctx context.Context, cfg config.Config) Report {
	effective := cfg.EffectiveRepos()
	primaryPath := cfg.Repo.Path
	if len(effective) > 0 {
		primaryPath = effective[0].Path
	}
	probe := ProbeRepo(ctx, primaryPath)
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

	// 2. Config invariants & external StateDir isolation (Invariant 1)
	if err := cfg.NormalizeAndValidate(); err != nil {
		add(CheckItem{Name: "config_invariants", Status: StatusFail, Detail: err.Error(), Remediation: "Ensure daemon.state_dir is outside every repo.path and deploy health probes are declared"})
	} else {
		add(CheckItem{Name: "state_isolation", Status: StatusPass, Detail: fmt.Sprintf("state_dir=%s (outside repo trees, autonomy_mode=%s, enabled_repos=%d)", cfg.Daemon.StateDir, cfg.Daemon.AutonomyMode, len(effective))})
	}

	// 3. Configured Agent Engine availability (global)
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

	// 4. Per-repo readiness checks (repo git, verification gate, playbooks, deploy admission)
	multi := len(cfg.Repos) > 0
	for _, repo := range effective {
		rc := cfg
		if effCfg, err := cfg.RuntimeConfigForRepo(repo.RepoID()); err == nil {
			rc = effCfg
		}
		suffix := ""
		if multi {
			suffix = ":" + repo.Name
		}

		cmdRepo := exec.CommandContext(ctx, "git", "-C", repo.Path, "rev-parse", "--is-inside-work-tree")
		if out, err := cmdRepo.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "true" {
			add(CheckItem{Name: "repo_git" + suffix, Status: StatusFail, Detail: repo.Path + " is not a Git repository", Remediation: "Run inside a Git repo or set repo.path in nightwatch.toml"})
		} else {
			probeRepo := probe
			if multi {
				probeRepo = ProbeRepo(ctx, repo.Path)
			}
			detail := fmt.Sprintf("valid Git repo (%s, stack=%s)", repo.Path, probeRepo.Stack)
			if probeRepo.RemoteRepoSlug != "" {
				detail += ", origin=" + probeRepo.RemoteRepoSlug
			}
			add(CheckItem{Name: "repo_git" + suffix, Status: StatusPass, Detail: detail})
		}

		if strings.HasPrefix(strings.TrimSpace(rc.Gate.VerifyCmd), "make") {
			if _, err := os.Stat(filepath.Join(repo.Path, "Makefile")); err != nil {
				add(CheckItem{Name: "verification_gate" + suffix, Status: StatusWarn, Detail: "verify_cmd uses 'make' but no Makefile found in repo root", Remediation: fmt.Sprintf("Add a Makefile or set gate.verify_cmd = %q", probe.RecommendedGate)})
			} else {
				add(CheckItem{Name: "verification_gate" + suffix, Status: StatusPass, Detail: fmt.Sprintf("verify_cmd=%q (baseline_check=%v, protected_paths=%d)", rc.Gate.VerifyCmd, rc.Gate.BaselineCheck, len(rc.Gate.ProtectedPaths))})
			}
		} else {
			add(CheckItem{Name: "verification_gate" + suffix, Status: StatusPass, Detail: fmt.Sprintf("verify_cmd=%q (baseline_check=%v)", rc.Gate.VerifyCmd, rc.Gate.BaselineCheck)})
		}

		pbDir := repo.PlaybooksDir
		if !filepath.IsAbs(pbDir) {
			pbDir = filepath.Join(repo.Path, pbDir)
		}
		if entries, err := os.ReadDir(pbDir); err == nil {
			mdCount := 0
			for _, e := range entries {
				if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
					mdCount++
				}
			}
			add(CheckItem{Name: "playbooks" + suffix, Status: StatusPass, Detail: fmt.Sprintf("%d repo playbook(s) discovered under %s (host-firewalled)", mdCount, repo.PlaybooksDir)})
		} else {
			add(CheckItem{Name: "playbooks" + suffix, Status: StatusPass, Detail: "no optional repo playbooks directory (using host nightwatch.toml defaults)"})
		}

		if repo.Deploy.Enabled {
			soak := repo.Healthcheck.SoakSec
			if repo.Deploy.SoakSec > soak {
				soak = repo.Deploy.SoakSec
			}
			probeKind := "http_url"
			if strings.TrimSpace(repo.Healthcheck.HTTPURL) == "" {
				probeKind = "probe_cmd"
			}
			add(CheckItem{Name: "deploy_admission" + suffix, Status: StatusPass, Detail: fmt.Sprintf("deploy.enabled=true with %s health probe (soak_sec=%d)", probeKind, soak)})
		}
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
