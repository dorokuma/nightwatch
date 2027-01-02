package sandbox

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
)

// Stage holds the one-shot 0700 staging root accessible only to this stage's private UID.
type Stage struct {
	Root       string
	Work       string
	Bin        string
	RoleBin    string
	Gomodcache string
	Run        string
	Out        string
	UID        int
	GID        int
	Tools      map[string]bool
	GoModules  []string
	cleaned    bool
}

// StageOptions configures the staged worktree and whitelisted host tools.
type StageOptions struct {
	// SourceDir is the read-only PR worktree snapshot to copy into <stage>/work.
	SourceDir string
	// CopyWorktree skips worktree copying when false (used by UDS/pig-only smoke tests).
	CopyWorktree bool
	// Tools selects which whitelisted host binaries to stage. Empty means all available.
	Tools []string
	// RelayBinary is an explicit static binary path for staged nw-relay.
	RelayBinary string
	// ExecutablePath overrides os.Executable() for staging nw-relay.
	ExecutablePath string
	// AllowedTools restricts staging to a configured whitelist (failure if requested tool absent).
	AllowedTools []string
	// NoTools skips staging host binaries entirely (used by visual rendering stages that
	// only need the read-only OS toolchain already mounted by bwrap).
	NoTools bool
}

// AllStageableTools enumerates the single-file host tool whitelist.
var AllStageableTools = []string{
	"staticcheck", "herdr-app", "node", "verifier-expect-fail", "pig", "nw-relay",
}

var stageToolHostPaths = map[string][]string{
	"staticcheck":          {"/root/go/bin/staticcheck"},
	"herdr-app":            {"/root/.local/share/herdr-app/herdr-app"},
	"verifier-expect-fail": {"/root/.local/bin/verifier-expect-fail"},
	"pig":                  {"/root/.local/opt/pig/official/pig"},
}

// ErrOutsideRepoSymlink is returned when a worktree copy encounters a symlink escaping the repo root.
var ErrOutsideRepoSymlink = errors.New("symlink points outside worktree")

// prepareStage creates a one-shot 0755 staging root (preferring /var/tmp on disk to avoid
// filling RAM /tmp tmpfs) and populates its whitelisted contents.
func (r *Runner) prepareStage(opts StageOptions) (*Stage, func(), error) {
	base := "/var/tmp"
	if info, err := os.Stat(base); err != nil || !info.IsDir() {
		base = os.TempDir()
		if base == "" {
			base = "/tmp"
		}
	}
	root, err := os.MkdirTemp(base, "nw-sandbox-")
	if err != nil {
		return nil, nil, fmt.Errorf("create stage root: %w", err)
	}
	cleanup := func() {
		_ = os.RemoveAll(root)
	}
	stageUID := pickEphemeralSandboxUID()
	stageGID := stageUID
	if os.Geteuid() != 0 {
		stageGID = os.Getegid()
	}

	// Keep stage root private (0700, owned by this stage's unique ephemeral UID when root)
	// so neither other local UIDs nor shared UID 65534 (nobody) nor concurrent stages can
	// list/read private PR source trees, diffs, or reach the LLM UDS socket under /var/tmp.
	if os.Geteuid() == 0 {
		if err := os.Chown(root, stageUID, stageGID); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("chown stage root: %w", err)
		}
	}
	if err := os.Chmod(root, 0o700); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("chmod stage root: %w", err)
	}
	st := &Stage{Root: root, UID: stageUID, GID: stageGID, Tools: make(map[string]bool)}
	// Keep run/bin/role-bin/gomodcache owned by root (0755 inside the 0700 stage root) so the
	// sandbox UID can traverse/read/exec them and connect to the 0600 UDS socket, while NEVER
	// being able to unlink or replace pig-bootstrap.sh or models.json.
	for _, sub := range []string{"bin", "role-bin", "work", "gomodcache", "run", "gocache", "home", "xdg"} {
		dir := filepath.Join(root, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("create stage %s: %w", sub, err)
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("chmod stage %s: %w", sub, err)
		}
		if os.Geteuid() == 0 && (sub == "gocache" || sub == "home" || sub == "xdg") {
			if err := os.Chown(dir, stageUID, stageGID); err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("chown stage %s: %w", sub, err)
			}
		}
	}
	st.Bin = filepath.Join(root, "bin")
	st.RoleBin = filepath.Join(root, "role-bin")
	st.Work = filepath.Join(root, "work")
	st.Gomodcache = filepath.Join(root, "gomodcache")
	st.Run = filepath.Join(root, "run")
	st.Out = filepath.Join(root, "out")
	// Dedicated 0700 output directory owned by this stage's ephemeral UID so only
	// ExecWithOutputDir can bind it writable at /out; Runner.Exec never mounts it.
	if err := os.MkdirAll(st.Out, 0o700); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("create stage out: %w", err)
	}
	if err := os.Chmod(st.Out, 0o700); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("chmod stage out: %w", err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(st.Out, stageUID, stageGID); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("chown stage out: %w", err)
		}
	}

	if !opts.NoTools {
		if err := stageToolsIntoDir(st.Bin, opts.Tools, opts, st.Tools, false); err != nil {
			cleanup()
			return nil, nil, err
		}
	}

	if opts.CopyWorktree {
		if strings.TrimSpace(opts.SourceDir) == "" {
			cleanup()
			return nil, nil, errors.New("SourceDir is required when CopyWorktree=true")
		}
		chownUID, chownGID := -1, -1
		if os.Geteuid() == 0 {
			chownUID, chownGID = stageUID, stageGID
		}
		if err := stageWorktreeCopy(opts.SourceDir, st.Work, chownUID, chownGID); err != nil {
			cleanup()
			return nil, nil, err
		}
		mods, err := stageGoModuleSubset(opts.SourceDir, st.Gomodcache)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		st.GoModules = mods
	}

	return st, cleanup, nil
}

func resolveStageToolSource(tool string, opts StageOptions) (string, bool, error) {
	switch tool {
	case "staticcheck", "herdr-app", "verifier-expect-fail", "pig":
		candidates := stageToolHostPaths[tool]
		if tool == "herdr-app" {
			if resolved, err := filepath.EvalSymlinks("/root/.local/bin/herdr-app"); err == nil {
				candidates = append([]string{resolved}, candidates...)
			}
		}
		for _, c := range candidates {
			if info, err := os.Stat(c); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
				return c, true, nil
			}
		}
		return "", false, nil
	case "node":
		return resolveRealNode()
	case "nw-relay":
		if strings.TrimSpace(opts.RelayBinary) != "" {
			if info, err := os.Stat(opts.RelayBinary); err == nil && info.Mode().IsRegular() {
				return opts.RelayBinary, true, nil
			}
		}
		exe := opts.ExecutablePath
		if exe == "" {
			var err error
			exe, err = os.Executable()
			if err != nil {
				return "", false, fmt.Errorf("resolve nightwatch executable for nw-relay: %w", err)
			}
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		if info, err := os.Stat(exe); err == nil && info.Mode().IsRegular() {
			return exe, true, nil
		}
		return "", false, nil
	default:
		return "", false, fmt.Errorf("tool %q is not in the single-file host whitelist", tool)
	}
}

// resolveRealNode never returns a mise shim (shell script), only a real ELF binary.
func resolveRealNode() (string, bool, error) {
	matches, err := filepath.Glob("/root/.local/share/mise/installs/node/*/bin/node")
	if err == nil {
		sort.Sort(sort.Reverse(sort.StringSlice(matches)))
		for _, m := range matches {
			if info, err := os.Stat(m); err == nil && info.Mode().IsRegular() && isELFFile(m) {
				return m, true, nil
			}
		}
	}
	if found, err := exec.LookPath("node"); err == nil {
		if resolved, err := filepath.EvalSymlinks(found); err == nil {
			found = resolved
		}
		if info, err := os.Stat(found); err == nil && info.Mode().IsRegular() && isELFFile(found) && !isMiseShim(found) {
			return found, true, nil
		}
	}
	return "", false, nil
}

func isELFFile(p string) bool {
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return magic[0] == 0x7f && magic[1] == 'E' && magic[2] == 'L' && magic[3] == 'F'
}

func isMiseShim(p string) bool {
	lower := strings.ToLower(p)
	return strings.Contains(lower, "/mise/shims/") || strings.Contains(lower, "mise-installs")
}

// stageToolsIntoDir copies each requested whitelisted binary directly into a stage-private
// directory as 0555. When requireAll is true (used by StageRoleTools), any missing or
// whitelist-excluded tool returns an explicit fail-closed error instead of silently skipping.
func stageToolsIntoDir(dstDir string, requested []string, opts StageOptions, staged map[string]bool, requireAll bool) error {
	if len(requested) == 0 {
		requested = AllStageableTools
	}
	allowed := make(map[string]bool)
	for _, t := range opts.AllowedTools {
		allowed[strings.TrimSpace(t)] = true
	}
	toolSet := make(map[string]bool)
	for _, t := range requested {
		t = strings.TrimSpace(t)
		if t == "" || toolSet[t] {
			continue
		}
		toolSet[t] = true
		if len(allowed) > 0 && !allowed[t] {
			if requireAll {
				return fmt.Errorf("required tool %q is excluded by sandbox allowed_tools", t)
			}
			continue
		}
		src, ok, err := resolveStageToolSource(t, opts)
		if err != nil {
			return err
		}
		if !ok {
			if requireAll {
				return fmt.Errorf("required tool %q not found on host", t)
			}
			continue
		}
		dst := filepath.Join(dstDir, t)
		if err := copyRegularFile(src, dst, 0o555); err != nil {
			return fmt.Errorf("stage tool %s from %s: %w", t, src, err)
		}
		if staged != nil {
			staged[t] = true
		}
	}
	return nil
}

// StageRoleTools stages read-only role runtime tools (e.g. pig, nw-relay) into st.RoleBin
// AFTER deterministic Exec finishes, failing closed if any requested role tool is absent
// or excluded by AllowedTools.
func (r *Runner) StageRoleTools(st *Stage, tools []string) error {
	if st == nil || strings.TrimSpace(st.RoleBin) == "" {
		return errors.New("stage RoleBin is required")
	}
	opts := StageOptions{
		Tools:          tools,
		AllowedTools:   r.Cfg.AllowedTools,
		ExecutablePath: r.ExecutablePath,
		RelayBinary:    r.RelayBinary,
	}
	return stageToolsIntoDir(st.RoleBin, tools, opts, st.Tools, true)
}

func copyRegularFile(src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, perm)
}

// stageWorktreeCopy copies regular files/directories and in-repo relative symlinks only,
// normalizing permissions so the stage's private non-root UID can traverse and read/execute.
func stageWorktreeCopy(srcRoot, dstRoot string, chownUID, chownGID int) error {
	srcRoot = filepath.Clean(srcRoot)
	info, err := os.Lstat(srcRoot)
	if err != nil {
		return fmt.Errorf("stat worktree source: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("worktree source %s is not a directory", srcRoot)
	}
	if err := os.MkdirAll(dstRoot, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dstRoot, 0o755); err != nil {
		return err
	}
	if chownUID > 0 {
		if err := os.Chown(dstRoot, chownUID, chownGID); err != nil {
			return err
		}
	}
	return filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dst := filepath.Join(dstRoot, rel)
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if filepath.IsAbs(target) {
				return fmt.Errorf("%w: %s -> %s", ErrOutsideRepoSymlink, rel, target)
			}
			resolved := filepath.Clean(filepath.Join(filepath.Dir(rel), target))
			if resolved == ".." || strings.HasPrefix(resolved, "../") || filepath.IsAbs(resolved) {
				return fmt.Errorf("%w: %s -> %s", ErrOutsideRepoSymlink, rel, target)
			}
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
			return nil
		case d.IsDir():
			// Stage a minimal .git directory (HEAD + objects + refs) so release gates that
			// inspect tags/history work on the isolated snapshot; exclude .git/config/hooks
			// to prevent host credentials or hook execution from leaking into the sandbox.
			if rel == ".git" {
				if err := os.MkdirAll(dst, 0o755); err != nil {
					return err
				}
				for _, name := range []string{"HEAD", "objects", "refs", "packed-refs"} {
					srcSub := filepath.Join(srcRoot, ".git", name)
					if _, statErr := os.Stat(srcSub); statErr != nil {
						continue
					}
					if fi, fiErr := os.Stat(srcSub); fiErr == nil && fi.IsDir() {
						if err := stageWorktreeCopy(srcSub, filepath.Join(dst, name), chownUID, chownGID); err != nil {
							return err
						}
					} else if fiErr == nil && fi.Mode().IsRegular() {
						if err := copyRegularFile(srcSub, filepath.Join(dst, name), 0o644); err != nil {
							return err
						}
						if chownUID > 0 {
							if err := os.Chown(filepath.Join(dst, name), chownUID, chownGID); err != nil {
								return err
							}
						}
					}
				}
				if err := os.Chmod(dst, 0o755); err != nil {
					return err
				}
				if chownUID > 0 {
					if err := os.Chown(dst, chownUID, chownGID); err != nil {
						return err
					}
				}
				return filepath.SkipDir
			}
			if strings.HasPrefix(rel, ".git/") {
				return filepath.SkipDir
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			if err := os.Chmod(dst, 0o755); err != nil {
				return err
			}
			if chownUID > 0 {
				if err := os.Chown(dst, chownUID, chownGID); err != nil {
					return err
				}
			}
			return nil
		case d.Type().IsRegular():
			if rel == ".git" {
				// Git worktree pointer file (`gitdir: /path/to/main/.git/worktrees/...`):
				// materialize a self-contained minimal .git directory (HEAD/objects/refs/packed-refs)
				// without config or hooks so sandboxed git commands never reference /root.
				if err := stageMinimalGitFromWorktreeFile(p, dst, chownUID, chownGID); err != nil {
					return err
				}
				return nil
			}
			st, err := os.Stat(p)
			if err != nil {
				return err
			}
			perm := st.Mode().Perm()
			// Normalize: owner rw, group/other r, preserving every execute bit.
			norm := (perm & 0o700) | 0o644
			if err := copyRegularFile(p, dst, norm); err != nil {
				return err
			}
			if chownUID > 0 {
				if err := os.Chown(dst, chownUID, chownGID); err != nil {
					return err
				}
			}
			return nil
		default:
			// Deny sockets, FIFOs, devices and other special files.
			return fmt.Errorf("unsupported file type in worktree: %s", rel)
		}
	})
}

// ParseGoModuleRequirements extracts module@version requirements from go.mod and go.sum,
// decoding Go's uppercase !x path escaping and stripping go.sum `/go.mod` suffixes.
func ParseGoModuleRequirements(goMod, goSum string) []string {
	seen := make(map[string]bool)
	add := func(mod, ver string) {
		mod = decodeGoModulePath(mod)
		ver = strings.TrimSuffix(strings.TrimSpace(ver), "/go.mod")
		if mod == "" || ver == "" || seen[mod+"@"+ver] {
			return
		}
		seen[mod+"@"+ver] = true
	}
	inRequire := false
	inReplace := false
	parseReplaceFields := func(fields []string) {
		arrow := -1
		for i, tok := range fields {
			if tok == "=>" {
				arrow = i
				break
			}
		}
		if arrow < 1 || arrow+1 >= len(fields) {
			return
		}
		rhs := fields[arrow+1:]
		// Local filesystem path replace (`replace mod => ./local` or `/abs/path`) has no
		// remote module version and must never be indexed past len(rhs) or fetched from GOMODCACHE.
		if len(rhs) < 2 || strings.HasPrefix(rhs[0], ".") || strings.HasPrefix(rhs[0], "/") {
			return
		}
		add(rhs[0], rhs[1])
	}
	sc := bufio.NewScanner(strings.NewReader(goMod))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if line == "require (" {
			inRequire = true
			continue
		}
		if line == "replace (" {
			inReplace = true
			continue
		}
		if (inRequire || inReplace) && line == ")" {
			inRequire = false
			inReplace = false
			continue
		}
		fields := strings.Fields(line)
		if inRequire && len(fields) >= 2 {
			add(fields[0], fields[1])
		} else if inReplace {
			parseReplaceFields(fields)
		} else if len(fields) >= 3 && fields[0] == "require" {
			add(fields[1], fields[2])
		} else if len(fields) >= 4 && fields[0] == "replace" {
			parseReplaceFields(fields[1:])
		}
	}
	sc = bufio.NewScanner(strings.NewReader(goSum))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 {
			add(fields[0], fields[1])
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func decodeGoModulePath(mod string) string {
	var b strings.Builder
	for i := 0; i < len(mod); i++ {
		if mod[i] == '!' && i+1 < len(mod) && mod[i+1] >= 'a' && mod[i+1] <= 'z' {
			b.WriteByte(mod[i+1] - 'a' + 'A')
			i++
			continue
		}
		b.WriteByte(mod[i])
	}
	return b.String()
}

// DetectGOMODCACHE probes the host Go module cache locations in priority order.
func DetectGOMODCACHE() string {
	candidates := []string{
		os.Getenv("GOMODCACHE"),
		"/root/go/pkg/mod",
		"/root/.agy-pro-home/go/pkg/mod",
	}
	for _, c := range candidates {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(c, "cache", "download")); err == nil && info.IsDir() {
			return c
		}
	}
	return ""
}

// stageGoModuleSubset copies only module@version directories required by this repo's go.mod/go.sum.
func stageGoModuleSubset(sourceDir, dstCache string) ([]string, error) {
	goModBytes, err := os.ReadFile(filepath.Join(sourceDir, "go.mod"))
	if err != nil {
		return nil, nil // Non-Go repository.
	}
	goSumBytes, _ := os.ReadFile(filepath.Join(sourceDir, "go.sum"))
	requirements := ParseGoModuleRequirements(string(goModBytes), string(goSumBytes))
	if len(requirements) == 0 {
		return nil, nil
	}
	hostCache := DetectGOMODCACHE()
	if hostCache == "" {
		return nil, fmt.Errorf("go.mod present but host GOMODCACHE not found (fail-closed, GOPROXY=off)")
	}
	var staged []string
	for _, req := range requirements {
		mod, ver, ok := strings.Cut(req, "@")
		if !ok || strings.Contains(mod, "..") || strings.Contains(ver, "..") || strings.ContainsAny(ver, "/\\") || filepath.IsAbs(mod) {
			continue
		}
		escaped := encodeGoModulePath(mod)
		// Stage the extracted module directory (strictly confined under hostCache).
		src := filepath.Clean(filepath.Join(hostCache, escaped+"@"+ver))
		if !strings.HasPrefix(src, filepath.Clean(hostCache)+string(filepath.Separator)) {
			continue
		}
		if info, err := os.Stat(src); err == nil && info.IsDir() {
			dst := filepath.Join(dstCache, escaped+"@"+ver)
			if err := copyReadOnlyTree(src, dst); err != nil {
				return nil, fmt.Errorf("stage module %s: %w", req, err)
			}
			staged = append(staged, req)
		}
		// Stage the download-cache metadata and zip so Go can materialize the module
		// into the writable GOCACHE/GOFLAGS=-mod=readonly workspace with GOPROXY=off.
		dlSrc := filepath.Join(hostCache, "cache", "download", escaped, "@v")
		if info, err := os.Stat(dlSrc); err == nil && info.IsDir() {
			dlDst := filepath.Join(dstCache, "cache", "download", escaped, "@v")
			if err := copyReadOnlyTree(dlSrc, dlDst); err != nil {
				return nil, fmt.Errorf("stage download cache %s: %w", req, err)
			}
		}
	}
	return staged, nil
}

func encodeGoModulePath(mod string) string {
	var b strings.Builder
	for _, r := range mod {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(byte(r - 'A' + 'a'))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func copyReadOnlyTree(src, dst string) error {
	// Keep staged host dirs 0755 and files 0644 so cleanup works even for non-root callers;
	// bwrap enforces kernel read-only immutability via --ro-bind inside the sandbox.
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			return os.Chmod(target, 0o755)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return copyRegularFile(p, target, 0o644)
	})
}

func stageMinimalGitFromWorktreeFile(gitFile, dstGitDir string, chownUID, chownGID int) error {
	raw, err := os.ReadFile(gitFile)
	if err != nil {
		return err
	}
	line := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(line, "gitdir:") {
		return nil
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(filepath.Dir(gitFile), gitDir)
	}
	commonDir := gitDir
	if rawCommon, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		c := strings.TrimSpace(string(rawCommon))
		if c != "" {
			if !filepath.IsAbs(c) {
				c = filepath.Join(gitDir, c)
			}
			commonDir = filepath.Clean(c)
		}
	}
	if err := os.MkdirAll(dstGitDir, 0o755); err != nil {
		return err
	}
	copyOne := func(src, dst string) error {
		fi, err := os.Stat(src)
		if err != nil {
			return nil
		}
		if fi.IsDir() {
			return stageWorktreeCopy(src, dst, chownUID, chownGID)
		}
		if fi.Mode().IsRegular() {
			if err := copyRegularFile(src, dst, 0o644); err != nil {
				return err
			}
			if chownUID > 0 {
				return os.Chown(dst, chownUID, chownGID)
			}
		}
		return nil
	}
	if err := copyOne(filepath.Join(gitDir, "HEAD"), filepath.Join(dstGitDir, "HEAD")); err != nil {
		return err
	}
	for _, name := range []string{"objects", "refs", "packed-refs"} {
		if err := copyOne(filepath.Join(commonDir, name), filepath.Join(dstGitDir, name)); err != nil {
			return err
		}
	}
	if err := os.Chmod(dstGitDir, 0o755); err != nil {
		return err
	}
	if chownUID > 0 {
		return os.Chown(dstGitDir, chownUID, chownGID)
	}
	return nil
}

// BwrapArgs composes the full bwrap argv for this staged execution.
func (st *Stage) BwrapArgs(cfg config.SandboxConfig, workdir string, command []string) []string {
	return st.bwrapArgsWithExtra(cfg, workdir, command, nil)
}

// bwrapArgsWithExtra composes BwrapArgs plus optional extra mount arguments inserted before
// --chdir. Runner.Exec passes nil so no writable host directory is ever mounted by default.
func (st *Stage) bwrapArgsWithExtra(cfg config.SandboxConfig, workdir string, command []string, extraMounts []string) []string {
	args := MandatoryArgs(cfg)
	// Mount /work via --overlay-src + --tmp-overlay so /work lives on its own overlayfs
	// superblock distinct from host-backed --ro-bind mounts (/opt/bin, /tmp/gomodcache).
	// Even for non-root callers or protected_hardlinks=0, link(2) from /opt/bin or
	// /tmp/gomodcache into /work fails at the kernel boundary with EXDEV, and st.Work on
	// host disk is never mutated by untrusted build/test code.
	args = append(args,
		"--overlay-src", st.Work,
		"--tmp-overlay", "/work",
		"--ro-bind", st.Bin, "/opt/bin",
		"--ro-bind", st.Gomodcache, "/tmp/gomodcache",
		"--tmpfs", "/tmp/gocache",
		"--tmpfs", "/tmp/home",
		"--tmpfs", "/tmp/xdg",
	)
	args = append(args, extraMounts...)
	// Optional restrictive ro-binds from config (never forbidden host paths).
	for _, extra := range cfg.ROBindPaths {
		host, guest, ok := strings.Cut(extra, ":")
		if !ok {
			host, guest = extra, extra
		}
		if ValidateBindSource(host) != nil {
			continue
		}
		args = append(args, "--ro-bind", host, guest)
	}
	if workdir == "" {
		workdir = "/work"
	}
	args = append(args, "--chdir", workdir, "--")
	args = append(args, command...)
	return args
}

// ExecWithOutputDir executes a command inside the non-root hardened bwrap sandbox with
// NIGHTWATCH_PREVIEW_DIR=/tmp/nw-preview (inside the --size bounded sandbox tmpfs) and
// XDG_CACHE_HOME=/tmp/xdg. A trusted wrapper enforces ulimit -f 16384 and harvests at most 8
// regular non-symlink .png/.gif/.mp4 files (<= 8 MiB each) from /tmp/nw-preview into a random hidden
// mount (/run/nw-out-<rand>) after the command exits. It returns the host path of outDir.
func (r *Runner) ExecWithOutputDir(ctx context.Context, st *Stage, workdir string, command []string, extraEnv []string, timeout time.Duration) (ExecResult, string, error) {
	if st == nil || strings.TrimSpace(st.Root) == "" {
		return ExecResult{}, "", errors.New("stage is required for ExecWithOutputDir")
	}
	if len(command) == 0 {
		return ExecResult{}, "", errors.New("command is required for ExecWithOutputDir")
	}
	if err := CheckAvailability(r.Cfg); err != nil {
		return ExecResult{}, "", err
	}
	if ctx.Err() != nil {
		return ExecResult{}, "", ctx.Err()
	}
	outDir, err := os.MkdirTemp(st.Root, "out-")
	if err != nil {
		return ExecResult{}, "", fmt.Errorf("create output dir: %w", err)
	}
	if err := os.Chmod(outDir, 0o700); err != nil {
		_ = os.RemoveAll(outDir)
		return ExecResult{}, "", err
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(outDir, st.UID, st.GID); err != nil {
			_ = os.RemoveAll(outDir)
			return ExecResult{}, "", err
		}
	}
	var randBytes [8]byte
	if _, err := rand.Read(randBytes[:]); err != nil {
		_ = os.RemoveAll(outDir)
		return ExecResult{}, "", fmt.Errorf("generate output mount nonce: %w", err)
	}
	guestOutDir := "/run/nw-out-" + hex.EncodeToString(randBytes[:])

	parentCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	env := CleanEnv(st.Tools["herdr-app"])
	env = append(env, "NIGHTWATCH_PREVIEW_DIR=/tmp/nw-preview", "XDG_CACHE_HOME=/tmp/xdg")
	env = append(env, extraEnv...)
	wrapper := fmt.Sprintf(`dst=%s
ulimit -f 16384
mkdir -p /tmp/nw-preview
"$@"
rc=$?
find "$dst" -mindepth 1 -delete 2>/dev/null || true
find /tmp/nw-preview -mindepth 1 -maxdepth 1 -type f -size +0c -size -8388609c \( -iname '*.png' -o -iname '*.gif' -o -iname '*.mp4' \) ! -name "$(printf '*\n*')" |
  LC_ALL=C sort | head -n 8 | while IFS= read -r f; do
    [ -n "$f" ] || continue
    [ -f "$f" ] && [ ! -L "$f" ] || continue
    cp -P -- "$f" "$dst/" 2>/dev/null || true
  done
exit "$rc"
`, guestOutDir)
	inner := append([]string{"env"}, env...)
	inner = append(inner, "/bin/sh", "-c", wrapper, "nw-preview-wrap")
	inner = append(inner, command...)
	mounts := []string{"--bind", outDir, guestOutDir}
	argv, err := ResolveCommandForUID(r.Cfg, st.bwrapArgsWithExtra(r.Cfg, workdir, inner, mounts), st.UID, st.GID)
	if err != nil {
		_ = os.RemoveAll(outDir)
		return ExecResult{}, "", err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	res := ExecResult{
		Stdout:     string(out),
		ExitCode:   0,
		DurationMs: time.Since(start).Milliseconds(),
	}
	if parentCtx.Err() != nil {
		res.ExitCode = -1
		res.Stderr = parentCtx.Err().Error()
		return res, outDir, parentCtx.Err()
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
			res.Stderr = err.Error()
		}
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
	}
	return res, outDir, nil
}

// Exec executes a command inside the non-root hardened bwrap sandbox over this Stage.
func (r *Runner) Exec(ctx context.Context, st *Stage, workdir string, command []string, extraEnv []string, timeout time.Duration) (ExecResult, error) {
	if err := CheckAvailability(r.Cfg); err != nil {
		return ExecResult{}, err
	}
	parentCtx := ctx
	if parentCtx.Err() != nil {
		return ExecResult{}, parentCtx.Err()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	env := CleanEnv(st.Tools["herdr-app"])
	env = append(env, extraEnv...)
	// bwrap --clearenv clears the environment; inject sandbox env via `env` wrapper
	// so --clearenv applies to bwrap itself while command receives only CleanEnv.
	inner := append([]string{"env"}, env...)
	inner = append(inner, command...)
	argv, err := ResolveCommandForUID(r.Cfg, st.BwrapArgs(r.Cfg, workdir, inner), st.UID, st.GID)
	if err != nil {
		return ExecResult{}, err
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	res := ExecResult{
		Stdout:     string(out),
		ExitCode:   0,
		DurationMs: time.Since(start).Milliseconds(),
	}
	if parentCtx.Err() != nil {
		res.ExitCode = -1
		res.Stderr = parentCtx.Err().Error()
		return res, parentCtx.Err()
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
			res.Stderr = err.Error()
		}
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
	}
	return res, nil
}

// PrepareWorktreeStage stages a PR worktree snapshot and returns its cleanup function.
func (r *Runner) PrepareWorktreeStage(sourceDir string, tools []string, opts StageOptions) (*Stage, func(), error) {
	opts.SourceDir = sourceDir
	opts.CopyWorktree = true
	opts.Tools = tools
	opts.AllowedTools = r.Cfg.AllowedTools
	opts.ExecutablePath = r.ExecutablePath
	opts.RelayBinary = r.RelayBinary
	return r.prepareStage(opts)
}

// PrepareToolStage stages whitelisted tools without copying a worktree (UDS / pig RPC only).
func (r *Runner) PrepareToolStage(tools []string, opts StageOptions) (*Stage, func(), error) {
	opts.CopyWorktree = false
	opts.Tools = tools
	opts.AllowedTools = r.Cfg.AllowedTools
	opts.ExecutablePath = r.ExecutablePath
	opts.RelayBinary = r.RelayBinary
	return r.prepareStage(opts)
}

// GateEvidenceSummary builds the deterministic host gate summary string for audit reports.
func GateEvidenceSummary(result ExecResult, tier string, protectedHits []string) string {
	status := "PASS"
	if result.ExitCode != 0 || result.TimedOut {
		status = "FAIL"
	}
	msg := fmt.Sprintf("go-gate tier=%s status=%s exit=%d duration_ms=%d", tier, status, result.ExitCode, result.DurationMs)
	if len(protectedHits) > 0 {
		msg += " protected_paths_hit=" + strings.Join(protectedHits, ",")
	}
	return msg
}
