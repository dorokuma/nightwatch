package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// isolatedEnvPrefixes are stripped case-insensitively from baseEnv so host Git/GitHub/SSH
// configuration or credential variables cannot leak into isolated PR subprocesses.
var isolatedEnvPrefixes = []string{"GIT_CONFIG_", "GH_", "GITHUB_", "SSH_"}

// isolatedEnvExact are stripped case-insensitively in addition to the prefixes above.
var isolatedEnvExact = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_COMMON_DIR":                   true,
	"GIT_SSH":                          true,
	"GIT_SSH_COMMAND":                  true,
	"GIT_ASKPASS":                      true,
	"GIT_TERMINAL_PROMPT":              true,
	"GIT_CREDENTIAL_HELPER":            true,
	"GIT_CONFIG_PARAMETERS":            true,
}

func shouldStripIsolatedEnvKey(key string) bool {
	upper := strings.ToUpper(key)
	if isolatedEnvExact[upper] {
		return true
	}
	for _, prefix := range isolatedEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// IsolatedGitEnv builds a credential-isolated subprocess environment for Git/GitHub CLI calls.
// It strips ALL host git config / GitHub / SSH credential and repository-redirection variables
// case-insensitively (including GIT_CONFIG_*, GH_*, GITHUB_*, SSH_* and exact GIT_DIR /
// GIT_WORK_TREE / GIT_INDEX_FILE / GIT_OBJECT_DIRECTORY / GIT_ALTERNATE_OBJECT_DIRECTORIES /
// GIT_COMMON_DIR / GIT_SSH / GIT_SSH_COMMAND / GIT_ASKPASS / GIT_TERMINAL_PROMPT /
// GIT_CREDENTIAL_HELPER / GIT_CONFIG_PARAMETERS), then injects only clean forced values:
// GIT_CONFIG_GLOBAL=/dev/null, GIT_CONFIG_SYSTEM=/dev/null, GIT_CONFIG_COUNT=0,
// GIT_TERMINAL_PROMPT=0, GH_CONFIG_DIR=<0700 temp>, GIT_ASKPASS=<0700 script> when token != "",
// and GH_TOKEN=<token> only when includeGHToken && token != "".
// cleanup() removes the temporary directory and MUST always be called by the caller.
func IsolatedGitEnv(baseEnv []string, token string, includeGHToken bool) (env []string, cleanup func(), err error) {
	cleanup = func() {}
	token = strings.TrimSpace(token)
	if runtime.GOOS == "windows" && token != "" {
		return nil, cleanup, fmt.Errorf("isolated GIT_ASKPASS script is unsupported on windows")
	}
	ghDir, err := os.MkdirTemp("", "nightwatch-gh-")
	if err != nil {
		return nil, cleanup, fmt.Errorf("create isolated GH_CONFIG_DIR: %w", err)
	}
	if err := os.Chmod(ghDir, 0o700); err != nil {
		_ = os.RemoveAll(ghDir)
		return nil, cleanup, fmt.Errorf("chmod isolated GH_CONFIG_DIR: %w", err)
	}
	var askpassPath string
	if token != "" {
		askpassPath = filepath.Join(ghDir, "git-askpass.sh")
		// Single-quote escape so no token character can break out of the shell literal.
		quoted := "'" + strings.ReplaceAll(token, "'", `'\''`) + "'"
		script := "#!/bin/sh\n" +
			"case \"$1\" in\n" +
			"  *Username*|*username*) printf '%s\\n' 'x-access-token' ;;\n" +
			"  *) printf '%s\\n' " + quoted + " ;;\n" +
			"esac\n"
		if err := os.WriteFile(askpassPath, []byte(script), 0o700); err != nil {
			_ = os.RemoveAll(ghDir)
			return nil, cleanup, fmt.Errorf("write isolated GIT_ASKPASS script: %w", err)
		}
		if err := os.Chmod(askpassPath, 0o700); err != nil {
			_ = os.RemoveAll(ghDir)
			return nil, cleanup, fmt.Errorf("chmod isolated GIT_ASKPASS script: %w", err)
		}
	}
	cleanup = func() { _ = os.RemoveAll(ghDir) }

	forced := map[string]string{
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_SYSTEM":   "/dev/null",
		"GIT_CONFIG_COUNT":    "0",
		"GIT_TERMINAL_PROMPT": "0",
		"GH_CONFIG_DIR":       ghDir,
	}
	if includeGHToken && token != "" {
		forced["GH_TOKEN"] = token
	}
	if askpassPath != "" {
		forced["GIT_ASKPASS"] = askpassPath
	}
	seen := make(map[string]bool, len(forced))
	var out []string
	for _, kv := range baseEnv {
		idx := strings.IndexByte(kv, '=')
		if idx < 0 {
			continue
		}
		key := kv[:idx]
		upper := strings.ToUpper(key)
		if shouldStripIsolatedEnvKey(key) {
			if seen[upper] {
				continue
			}
			seen[upper] = true
			if val := forced[upper]; val != "" {
				out = append(out, upper+"="+val)
			}
			continue
		}
		out = append(out, kv)
	}
	for key, val := range forced {
		if !seen[key] && val != "" {
			out = append(out, key+"="+val)
		}
	}
	return out, cleanup, nil
}
