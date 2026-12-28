package playbook

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/ingest"
)

// Playbook defines a repo-checked declarative workflow contract under `.nightwatch/playbooks/*.md`
// (inspired by OpenAI Symphony WORKFLOW.md + AWS Kiro Agent Hooks), strictly bounded by the Host Security Firewall.
type Playbook struct {
	Name                string
	FilePath            string
	SourceKinds         []string
	BranchGlob          string
	LogPattern          string
	PreCommand          string // Optional 0-token deterministic triage filter (exit 0 => proceed; non-zero => skip LLM)
	VerifyCmd           string
	AutonomyMode        string // Can only tighten host mode: shadow > diagnose > propose
	MaxChangedFiles     int
	MaxChangedLines     int
	MaxSelfHealAttempts int
	MaxRunCostUSD       float64
	Instructions        string // Markdown body injected as trusted repo guidance (still behind host invariants)
}

// EffectivePolicy is the host-firewalled result of combining nightwatch.toml with a matched Playbook.
// A Playbook can ONLY tighten (never weaken) budgets, blast-radius limits, autonomy ceiling, or protected paths.
type EffectivePolicy struct {
	PlaybookName        string
	PreCommand          string
	VerifyCmd           string
	AutonomyMode        string
	MaxChangedFiles     int
	MaxChangedLines     int
	MaxSelfHealAttempts int
	MaxRunCostUSD       float64
	Instructions        string
}

func LoadDir(repoPath, playbooksRelDir string) ([]Playbook, error) {
	if strings.TrimSpace(playbooksRelDir) == "" {
		playbooksRelDir = ".nightwatch/playbooks"
	}
	dir := playbooksRelDir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repoPath, dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read playbooks dir %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	var out []Playbook
	for _, name := range names {
		full := filepath.Join(dir, name)
		raw, readErr := os.ReadFile(full)
		if readErr != nil {
			return nil, fmt.Errorf("read playbook %s: %w", full, readErr)
		}
		pb, parseErr := Parse(string(raw), full)
		if parseErr != nil {
			return nil, fmt.Errorf("parse playbook %s: %w", full, parseErr)
		}
		out = append(out, pb)
	}
	return out, nil
}

func Parse(raw string, filePath string) (Playbook, error) {
	pb := Playbook{
		Name:     strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath)),
		FilePath: filePath,
	}
	norm := strings.ReplaceAll(raw, "\r\n", "\n")
	trimmed := strings.TrimSpace(norm)
	if !strings.HasPrefix(trimmed, "---\n") {
		pb.Instructions = trimmed
		return pb, nil
	}

	rest := trimmed[len("---\n"):]
	endIdx := strings.Index(rest, "\n---")
	if endIdx < 0 {
		return Playbook{}, fmt.Errorf("unterminated YAML frontmatter in %s", filePath)
	}
	front := rest[:endIdx]
	body := strings.TrimSpace(rest[endIdx+len("\n---"):])
	pb.Instructions = body

	for _, line := range strings.Split(front, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(line[:colon]))
		val := unquote(strings.TrimSpace(line[colon+1:]))

		switch key {
		case "name":
			if val != "" {
				pb.Name = val
			}
		case "source_kind", "source_kinds":
			pb.SourceKinds = parseStringList(val)
		case "branch_glob":
			pb.BranchGlob = val
		case "log_pattern":
			if val != "" {
				if _, err := regexp.Compile(val); err != nil {
					return Playbook{}, fmt.Errorf("invalid log_pattern regex %q: %w", val, err)
				}
				pb.LogPattern = val
			}
		case "pre_command":
			pb.PreCommand = val
		case "verify_cmd":
			pb.VerifyCmd = val
		case "autonomy_mode":
			pb.AutonomyMode = strings.ToLower(val)
		case "max_changed_files":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				pb.MaxChangedFiles = n
			}
		case "max_changed_lines":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				pb.MaxChangedLines = n
			}
		case "max_self_heal_attempts":
			if n, err := strconv.Atoi(val); err == nil && n >= 0 {
				pb.MaxSelfHealAttempts = n
			}
		case "max_run_cost_usd":
			if f, err := strconv.ParseFloat(val, 64); err == nil && f > 0 {
				pb.MaxRunCostUSD = f
			}
		}
	}
	return pb, nil
}

func Match(playbooks []Playbook, ev ingest.TriggerEvent) *Playbook {
	for i := range playbooks {
		pb := &playbooks[i]
		if len(pb.SourceKinds) > 0 && !containsFold(pb.SourceKinds, ev.SourceKind) {
			continue
		}
		if pb.BranchGlob != "" && ev.Branch != "" {
			if ok, _ := path.Match(pb.BranchGlob, ev.Branch); !ok && pb.BranchGlob != "*" {
				continue
			}
		}
		if pb.LogPattern != "" {
			re, err := regexp.Compile(pb.LogPattern)
			if err != nil || !re.MatchString(ev.RawLog+"\n"+ev.Title) {
				continue
			}
		}
		return pb
	}
	return nil
}

// ApplyHostFirewall merges a repo Playbook against the host nightwatch.toml configuration while
// enforcing Nightwatch's non-negotiable rule: a repo playbook may only TIGHTEN safety ceilings, never weaken them.
func ApplyHostFirewall(host config.Config, pb *Playbook) EffectivePolicy {
	eff := EffectivePolicy{
		VerifyCmd:           host.Gate.VerifyCmd,
		AutonomyMode:        host.Daemon.AutonomyMode,
		MaxChangedFiles:     host.Gate.MaxChangedFiles,
		MaxChangedLines:     host.Gate.MaxChangedLines,
		MaxSelfHealAttempts: host.Budget.MaxSelfHealAttempts,
		MaxRunCostUSD:       host.Budget.MaxRunCostUSD,
	}
	if pb == nil {
		return eff
	}

	eff.PlaybookName = pb.Name
	eff.PreCommand = pb.PreCommand
	eff.Instructions = pb.Instructions

	// Host Security Firewall: a repo playbook may NEVER replace or weaken host.Gate.VerifyCmd!
	// (e.g. setting `verify_cmd: "true"` in a PR would turn the deterministic verification gate into a no-op).
	if pb.MaxChangedFiles > 0 && pb.MaxChangedFiles < eff.MaxChangedFiles {
		eff.MaxChangedFiles = pb.MaxChangedFiles
	}
	if pb.MaxChangedLines > 0 && pb.MaxChangedLines < eff.MaxChangedLines {
		eff.MaxChangedLines = pb.MaxChangedLines
	}
	if pb.MaxSelfHealAttempts > 0 && pb.MaxSelfHealAttempts < eff.MaxSelfHealAttempts {
		eff.MaxSelfHealAttempts = pb.MaxSelfHealAttempts
	}
	if pb.MaxRunCostUSD > 0 && pb.MaxRunCostUSD < eff.MaxRunCostUSD {
		eff.MaxRunCostUSD = pb.MaxRunCostUSD
	}
	// Autonomy strictness rank: shadow (4) > diagnose (3) > propose (2) > autopilot (1)
	// A repo playbook can tighten an autopilot host down to propose/diagnose/shadow,
	// but can NEVER escalate a propose/diagnose/shadow host up to autopilot!
	if autonomyRank(pb.AutonomyMode) > autonomyRank(eff.AutonomyMode) {
		eff.AutonomyMode = pb.AutonomyMode
	}
	return eff
}

func autonomyRank(mode string) int {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "shadow":
		return 4
	case "diagnose":
		return 3
	case "propose":
		return 2
	case "autopilot":
		return 1
	default:
		return 0
	}
}

func parseStringList(raw string) []string {
	clean := strings.TrimSpace(raw)
	clean = strings.TrimPrefix(clean, "[")
	clean = strings.TrimSuffix(clean, "]")
	var out []string
	for _, part := range strings.Split(clean, ",") {
		v := unquote(strings.TrimSpace(part))
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func unquote(s string) string {
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func containsFold(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}
