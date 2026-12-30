package release

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// SemVer is a strict three-part semantic version (X.Y.Z, no leading v or pre-release suffix).
type SemVer struct {
	Major int
	Minor int
	Patch int
}

// String formats SemVer as "X.Y.Z".
func (v SemVer) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
}

// ParseSemVer strictly parses "X.Y.Z" (rejecting empty, leading v, pre-release, or leading zeros).
func ParseSemVer(raw string) (SemVer, error) {
	s := strings.TrimSpace(raw)
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return SemVer{}, fmt.Errorf("invalid semver %q: expected X.Y.Z", raw)
	}
	parsePart := func(p string) (int, error) {
		if p == "" || (len(p) > 1 && p[0] == '0') {
			return 0, fmt.Errorf("invalid semver component %q in %q", p, raw)
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return 0, fmt.Errorf("non-digit in semver component %q in %q", p, raw)
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("semver component out of range %q in %q", p, raw)
		}
		return n, nil
	}
	maj, err := parsePart(parts[0])
	if err != nil {
		return SemVer{}, err
	}
	min, err := parsePart(parts[1])
	if err != nil {
		return SemVer{}, err
	}
	pat, err := parsePart(parts[2])
	if err != nil {
		return SemVer{}, err
	}
	return SemVer{Major: maj, Minor: min, Patch: pat}, nil
}

// BumpSemVer increments cur according to bump ("patch" | "minor" | "major").
func BumpSemVer(cur SemVer, bump string) (SemVer, error) {
	switch strings.ToLower(strings.TrimSpace(bump)) {
	case "", "patch":
		return SemVer{Major: cur.Major, Minor: cur.Minor, Patch: cur.Patch + 1}, nil
	case "minor":
		return SemVer{Major: cur.Major, Minor: cur.Minor + 1, Patch: 0}, nil
	case "major":
		return SemVer{Major: cur.Major + 1, Minor: 0, Patch: 0}, nil
	default:
		return SemVer{}, fmt.Errorf("unsupported semver bump %q (expected patch, minor, or major)", bump)
	}
}

// FormatASCIICommitSubject builds a pure printable ASCII Conventional Commit subject <= 72 chars
// so automated squash merges always satisfy strict ASCII commit-msg hooks.
func FormatASCIICommitSubject(prTitle string, prNumber int) string {
	validTypes := map[string]bool{
		"feat": true, "fix": true, "docs": true, "style": true, "refactor": true,
		"perf": true, "test": true, "build": true, "ci": true, "chore": true, "revert": true,
	}
	cleaned := sanitizeASCII(prTitle)
	commitType := "fix"
	scope := ""
	desc := cleaned

	if colon := strings.IndexByte(cleaned, ':'); colon > 0 && colon < 32 {
		head := strings.TrimSpace(cleaned[:colon])
		rest := strings.TrimSpace(cleaned[colon+1:])
		if lpar := strings.IndexByte(head, '('); lpar > 0 && strings.HasSuffix(head, ")") {
			t := strings.ToLower(strings.TrimSpace(head[:lpar]))
			sc := sanitizeScopeASCII(head[lpar+1 : len(head)-1])
			if validTypes[t] {
				commitType = t
				scope = sc
				desc = rest
			}
		} else {
			t := strings.ToLower(head)
			if validTypes[t] {
				commitType = t
				desc = rest
			}
		}
	}
	if desc == "" {
		desc = fmt.Sprintf("integrate pull request %d", prNumber)
	}
	prefix := commitType
	if scope != "" {
		prefix += "(" + scope + ")"
	}
	prefix += ": "
	suffix := ""
	if prNumber > 0 {
		suffix = fmt.Sprintf(" (#%d)", prNumber)
	}
	maxDesc := 72 - len(prefix) - len(suffix)
	if maxDesc < 8 {
		prefix = commitType + ": "
		maxDesc = 72 - len(prefix) - len(suffix)
	}
	if len(desc) > maxDesc && maxDesc > 0 {
		desc = strings.TrimSpace(desc[:maxDesc])
	}
	if desc == "" {
		desc = "update"
	}
	subject := prefix + desc + suffix
	if len(subject) > 72 {
		subject = subject[:72]
	}
	return subject
}

func sanitizeASCII(s string) string {
	var b strings.Builder
	prevSpace := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c <= 0x7e {
			if c == ' ' {
				if prevSpace {
					continue
				}
				prevSpace = true
				b.WriteByte(' ')
			} else {
				prevSpace = false
				b.WriteByte(c)
			}
		} else if !prevSpace {
			prevSpace = true
			b.WriteByte(' ')
		}
	}
	return strings.TrimSpace(b.String())
}

func sanitizeScopeASCII(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '/' {
			b.WriteByte(c)
		}
	}
	if b.Len() > 16 {
		return b.String()[:16]
	}
	return b.String()
}

// BumpRepoVersionFiles updates VERSION, matching sibling pilot mod VERSION files, and CHANGELOG.md
// inside worktreeDir. Returns the previous strict SemVer string and list of modified relative paths.
func BumpRepoVersionFiles(worktreeDir, bump, summary string, now time.Time) (prevVer, nextVer string, modified []string, err error) {
	verPath := filepath.Join(worktreeDir, "VERSION")
	raw, err := os.ReadFile(verPath)
	if err != nil {
		return "", "", nil, fmt.Errorf("read VERSION: %w", err)
	}
	cur, err := ParseSemVer(string(raw))
	if err != nil {
		return "", "", nil, fmt.Errorf("parse VERSION: %w", err)
	}
	nxt, err := BumpSemVer(cur, bump)
	if err != nil {
		return "", "", nil, err
	}
	prevVer = cur.String()
	nextVer = nxt.String()

	if err := os.WriteFile(verPath, []byte(nextVer+"\n"), 0o644); err != nil {
		return "", "", nil, fmt.Errorf("write VERSION: %w", err)
	}
	modified = append(modified, "VERSION")

	// Synchronize known sibling mod VERSION files (herdr-magpie, loupe) when present and matching prevVer.
	for _, rel := range []string{"mods/routing/VERSION", "mods/loupe/VERSION"} {
		p := filepath.Join(worktreeDir, rel)
		if b, rErr := os.ReadFile(p); rErr == nil && strings.TrimSpace(string(b)) == prevVer {
			if wErr := os.WriteFile(p, []byte(nextVer+"\n"), 0o644); wErr != nil {
				return "", "", nil, fmt.Errorf("write %s: %w", rel, wErr)
			}
			modified = append(modified, rel)
		}
	}

	changelogPath := filepath.Join(worktreeDir, "CHANGELOG.md")
	if err := prependChangelogSection(changelogPath, nextVer, sanitizeASCII(summary), now); err != nil {
		return "", "", nil, err
	}
	modified = append(modified, "CHANGELOG.md")
	return prevVer, nextVer, modified, nil
}

func prependChangelogSection(path, version, summary string, now time.Time) error {
	if summary == "" {
		summary = "Automated PR release"
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	header := fmt.Sprintf("## [%s] - %s", version, now.UTC().Format("2006-01-02"))
	entry := fmt.Sprintf("%s\n\n- %s\n\n", header, summary)

	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			content := "# Changelog\n\n" + entry
			return os.WriteFile(path, []byte(content), 0o644)
		}
		return fmt.Errorf("read CHANGELOG.md: %w", err)
	}
	existing := string(raw)
	// Match the exact release heading line (`## [1.2.4]` followed by whitespace/EOL), never a
	// prefix substring such as `## [1.2.40]` or `## [1.2.4-rc.1]`.
	exactRe := regexp.MustCompile(`(?m)^## \[` + regexp.QuoteMeta(version) + `\](?:\s|$)`)
	if exactRe.MatchString(existing) {
		return nil
	}
	// Insert right before the first existing "## [" release section if present.
	if idx := strings.Index(existing, "\n## ["); idx >= 0 {
		updated := existing[:idx+1] + entry + existing[idx+1:]
		return os.WriteFile(path, []byte(updated), 0o644)
	}
	if strings.HasPrefix(existing, "## [") {
		return os.WriteFile(path, []byte(entry+existing), 0o644)
	}
	if !strings.HasSuffix(existing, "\n") {
		existing += "\n"
	}
	return os.WriteFile(path, []byte(existing+"\n"+entry), 0o644)
}
