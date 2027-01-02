package sandbox

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/dorokuma/nightwatch/internal/config"
)

const (
	noRootUID          = "65534"
	noRootGID          = "65534"
	ephemeralUIDMin    = 62000
	ephemeralUIDMax    = 64999
	defaultSetprivPath = "/usr/sbin/setpriv"
)

// pickEphemeralSandboxUID selects a random unused non-root, non-nobody UID in [62000, 64999]
// so each root-launched sandbox stage is isolated even from host UID 65534 (nobody) and from
// concurrent sandbox instances.
func pickEphemeralSandboxUID() int {
	if os.Geteuid() != 0 {
		return os.Geteuid()
	}
	used := make(map[int]bool)
	if f, err := os.Open("/etc/passwd"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			parts := strings.Split(sc.Text(), ":")
			if len(parts) >= 3 {
				if uid, err := strconv.Atoi(parts[2]); err == nil {
					used[uid] = true
				}
			}
		}
		_ = f.Close()
	}
	span := uint32(ephemeralUIDMax - ephemeralUIDMin + 1)
	var b [4]byte
	for i := 0; i < 64; i++ {
		if _, err := rand.Read(b[:]); err == nil {
			cand := ephemeralUIDMin + int(binary.BigEndian.Uint32(b[:])%span)
			if !used[cand] {
				return cand
			}
		}
	}
	for cand := ephemeralUIDMin; cand <= ephemeralUIDMax; cand++ {
		if !used[cand] {
			return cand
		}
	}
	return 65534
}

// ExecResult captures a sandboxed subprocess execution outcome without leaking host credentials.
type ExecResult struct {
	Stdout     string
	Stderr     string
	ExitCode   int
	DurationMs int64
	TimedOut   bool
}

// Runner executes commands inside the non-root hardened bwrap evidence sandbox.
type Runner struct {
	Cfg config.SandboxConfig
	// RelayBinary overrides the staged nw-relay path (defaults to <stage>/bin/nw-relay).
	RelayBinary string
	// ExecutablePath overrides os.Executable() when staging nw-relay.
	ExecutablePath string
}

// NewRunner constructs a sandbox Runner with hardened defaults.
func NewRunner(cfg config.SandboxConfig) *Runner {
	if cfg.BwrapPath == "" {
		cfg.BwrapPath = "bwrap"
	}
	if cfg.TmpfsSizeMB <= 0 {
		cfg.TmpfsSizeMB = 512
	}
	return &Runner{Cfg: cfg}
}

// ResolveCommand returns the argv prefix that executes the given bwrap argv as uid/gid 65534.
// When running as root, setpriv drops every capability and clears all supplementary groups so
// bwrap's uid_map is genuinely non-root (never 0).
func ResolveCommand(cfg config.SandboxConfig, bwrapArgs []string) ([]string, error) {
	return ResolveCommandForUID(cfg, bwrapArgs, 65534, 65534)
}

// ResolveCommandForUID returns the argv prefix executing bwrap under the given non-root UID/GID.
func ResolveCommandForUID(cfg config.SandboxConfig, bwrapArgs []string, uid, gid int) ([]string, error) {
	if runtime.GOOS != "linux" {
		return nil, fmt.Errorf("hardened bwrap sandbox requires Linux (got %s)", runtime.GOOS)
	}
	bwrapBin, err := resolveBwrap(cfg)
	if err != nil {
		return nil, err
	}
	argv := append([]string{bwrapBin}, bwrapArgs...)
	if os.Geteuid() == 0 {
		setpriv := defaultSetprivPath
		if _, err := os.Stat(setpriv); err != nil {
			return nil, fmt.Errorf("host is root but setpriv is unavailable at %s (fail-closed, no unsandboxed execution)", setpriv)
		}
		if uid <= 0 {
			uid = 65534
		}
		if gid <= 0 {
			gid = uid
		}
		return append([]string{
			setpriv,
			"--reuid=" + strconv.Itoa(uid),
			"--regid=" + strconv.Itoa(gid),
			"--clear-groups",
			"--inh-caps=-all",
			"--ambient-caps=-all",
			"--no-new-privs",
			"--",
		}, argv...), nil
	}
	return argv, nil
}

func resolveBwrap(cfg config.SandboxConfig) (string, error) {
	if runtime.GOOS != "linux" {
		return "", fmt.Errorf("hardened bwrap sandbox requires Linux (got %s)", runtime.GOOS)
	}
	if cfg.FailClosed && strings.EqualFold(strings.TrimSpace(cfg.Driver), "none") {
		return "", errors.New("sandbox driver=none is forbidden when fail_closed=true (refusing to run bare)")
	}
	p := strings.TrimSpace(cfg.BwrapPath)
	if p == "" {
		p = "bwrap"
	}
	if resolved, err := exec.LookPath(p); err == nil {
		return resolved, nil
	}
	if cfg.FailClosed {
		return "", fmt.Errorf("bwrap binary %q not found (fail-closed, refusing to run bare)", p)
	}
	return "", fmt.Errorf("bwrap binary %q not found", p)
}

// CheckAvailability enforces Fail-Closed host preconditions before any untrusted work starts.
func CheckAvailability(cfg config.SandboxConfig) error {
	if _, err := resolveBwrap(cfg); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if _, err := os.Stat(defaultSetprivPath); err != nil {
			return fmt.Errorf("host is root but %s is missing (fail-closed)", defaultSetprivPath)
		}
	}
	return nil
}

// MandatoryArgs builds the immutable hardened bwrap argument list shared by every execution.
// The caller supplies bind/ro-bind arguments and the final `-- <command> ...` tail.
func MandatoryArgs(cfg config.SandboxConfig) []string {
	sizeMB := cfg.TmpfsSizeMB
	if sizeMB <= 0 {
		sizeMB = 512
	}
	args := []string{
		"--unshare-all",
		"--unshare-user",
		"--die-with-parent",
		"--new-session",
		"--cap-drop", "ALL",
		"--disable-userns",
		"--assert-userns-disabled",
		"--clearenv",
		"--size", fmt.Sprintf("%d", sizeMB*1024*1024),
		"--tmpfs", "/",
		"--proc", "/proc",
		"--dev", "/dev",
		// Bind only standard OS runtime/toolchain trees, explicitly excluding /usr/local
		// so host control-plane binaries (/usr/local/bin/hc, dispatch-agent, dispatch-report,
		// gh, cloudflared, fleet-notify) never enter the sandbox namespace.
		"--ro-bind", "/usr/bin", "/usr/bin",
		"--ro-bind", "/usr/lib", "/usr/lib",
		"--ro-bind-try", "/usr/lib64", "/usr/lib64",
		"--ro-bind-try", "/usr/include", "/usr/include",
		"--ro-bind-try", "/usr/share", "/usr/share",
		// Read-only font configuration only (no credentials); lets rsvg-convert resolve
		// Noto Sans CJK inside the sandbox.
		"--ro-bind-try", "/etc/fonts", "/etc/fonts",
		"--ro-bind-try", "/usr/libexec", "/usr/libexec",
		"--ro-bind-try", "/usr/sbin", "/usr/sbin",
		"--symlink", "usr/lib", "/lib",
		"--symlink", "usr/lib64", "/lib64",
		"--symlink", "usr/bin", "/bin",
		"--symlink", "usr/bin", "/sbin",
	}
	return args
}

// ForbiddenHostBindings lists host paths that must never be bind-mounted into the sandbox.
var ForbiddenHostBindings = []string{
	"/root",
	"/etc/nightwatch",
	"/etc/fleet-ops",
	"/opt/komari",
	"/usr/local",
}

// ValidateBindSource rejects forbidden host bind sources (prefix-aware and symlink-resolved).
func ValidateBindSource(hostPath string) error {
	clean := filepath.Clean(strings.TrimSpace(hostPath))
	candidates := []string{clean}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" && resolved != clean {
		candidates = append(candidates, filepath.Clean(resolved))
	}
	for _, cand := range candidates {
		for _, forbidden := range ForbiddenHostBindings {
			if cand == forbidden || strings.HasPrefix(cand, forbidden+"/") || strings.HasPrefix(cand, forbidden+"-") {
				return fmt.Errorf("forbidden host bind source %q", hostPath)
			}
		}
	}
	return nil
}

// CleanEnv returns the minimal sandbox environment.
func CleanEnv(herdrAppStaged bool) []string {
	env := []string{
		"PATH=/opt/bin:/usr/lib/go/bin:/usr/bin:/bin",
		"HOME=/tmp/home",
		"TMPDIR=/tmp",
		"XDG_RUNTIME_DIR=/tmp/xdg",
		"STATICCHECK=/opt/bin/staticcheck",
		"GOMODCACHE=/tmp/gomodcache",
		"GOPROXY=off",
		"GOCACHE=/tmp/gocache",
		"GOFLAGS=-mod=readonly",
		"CGO_ENABLED=1",
	}
	if herdrAppStaged {
		env = append(env, "LOUPE_REQUIRE_HERDR_APP=1")
	}
	return env
}
