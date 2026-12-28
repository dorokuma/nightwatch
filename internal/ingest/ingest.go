package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

type DropReason string

const (
	DropNone                 DropReason = ""
	DropInternalArtifactPath DropReason = "INTERNAL_ARTIFACT_PATH"
	DropBotActor             DropReason = "SELF_OR_BOT_ACTOR"
	DropProvenanceWatermark  DropReason = "PROVENANCE_WATERMARK"
	DropMaxAutonomousHop     DropReason = "MAX_AUTONOMOUS_HOP_EXCEEDED"
	DropCooldownOrSuppressed DropReason = "COOLDOWN_OR_SUPPRESSED"
)

type TriggerEvent struct {
	EventID              string   `json:"event_id"`
	SourceKind           string   `json:"source_kind"`
	RepoID               string   `json:"repo_id"`
	RepoRoot             string   `json:"repo_root"`
	Branch               string   `json:"branch"`
	CommitSHA            string   `json:"commit_sha"`
	PRNumber             int      `json:"pr_number,omitempty"`
	Actor                string   `json:"actor"`
	CommitMessage        string   `json:"commit_message"`
	Title                string   `json:"title"`
	ExceptionType        string   `json:"exception_type"`
	RawLog               string   `json:"raw_log"`
	ChangedPaths         []string `json:"changed_paths,omitempty"`
	CustomFingerprintKey string   `json:"custom_fingerprint_key,omitempty"`
	CorrelationID        string   `json:"correlation_id,omitempty"`
	CausationID          string   `json:"causation_id,omitempty"`
	ExplicitHop          int      `json:"explicit_hop,omitempty"`
	ReceivedAtMs         int64    `json:"received_at_ms"`
}

type CausalityLookup interface {
	LookupAutonomousArtifact(repoID, artifactKey string) (found bool, correlationID string, hopCount int)
	IsSuppressedOrCoolingDown(repoID, branch, fingerprint string, nowMs int64) (suppressed bool, reason string)
}

type Policy struct {
	MaxAutonomousHops int
	ExtraBotActors    []string
}

type Verdict struct {
	Allowed          bool       `json:"allowed"`
	DropReason       DropReason `json:"drop_reason,omitempty"`
	DropDetail       string     `json:"drop_detail,omitempty"`
	FaultFingerprint string     `json:"fault_fingerprint"`
	ConcurrencyKey   string     `json:"concurrency_key"`
	CorrelationID    string     `json:"correlation_id"`
	CausationID      string     `json:"causation_id"`
	HopCount         int        `json:"hop_count"`
	SanitizedTitle   string     `json:"sanitized_title"`
	SanitizedLog     string     `json:"sanitized_log"`
}

type StackFrame struct {
	Filepath    string
	Function    string
	ContextLine string
}

var (
	reANSI    = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	reISOTS   = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	reUUID    = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	reHexAddr = regexp.MustCompile(`\b0x[0-9a-fA-F]{4,16}\b`)
	reIPv4    = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d{2,5})?\b`)
	reTmpPath = regexp.MustCompile(`/(?:tmp|var/folders|private/tmp)/[^\s:)]+`)
	reLineCol = regexp.MustCompile(`:\d+(?::\d+)?\b`)
	reNumID   = regexp.MustCompile(`\b\d{2,}\b`)

	// Stack frame parsers across Python, Node/TS, Go, and Rust
	rePyFrame     = regexp.MustCompile(`^\s*File "([^"]+)", line \d+, in ([^\s]+)`)
	reJSNamed     = regexp.MustCompile(`^\s*at ([^\s(]+) \(([^:()]+):\d+:\d+\)`)
	reJSAnon      = regexp.MustCompile(`^\s*at ([^:()\s]+):\d+:\d+`)
	reGoFileLine  = regexp.MustCompile(`^\t([^\s:]+\.go):\d+(?:\s+\+0x[0-9a-fA-F]+)?$`)
	reGoTestLine  = regexp.MustCompile(`^\s*([^\s:]+\.go):\d+:\s*(.+)$`)
	reRustAtFrame = regexp.MustCompile(`^\s*at ([^\s:]+\.rs):\d+(?::\d+)?$`)

	defaultBotActors = []string{
		"nightwatch",
		"nightwatch[bot]",
		"nightwatch-bot",
		"nightwatch-bot@users.noreply.localhost",
		"dependabot[bot]",
		"renovate[bot]",
		"fluxcdbot",
	}

	watermarkMarkers = []string{
		"x-nightwatch-run-id:",
		"generated-by: nightwatch",
		"<!-- nightwatch:meta",
		"[skip nightwatch]",
		"nightwatch-skip: true",
	}

	thirdPartyMarkers = []string{
		"node_modules/",
		"site-packages/",
		"dist-packages/",
		"/pkg/mod/",
		"/usr/local/go/src/",
		"/cargo/registry/",
		"/rustc/",
		"/usr/lib/",
		"<frozen ",
	}
)

const maxSanitizedLogBytes = 64 * 1024

func SanitizeTaintedText(s string) string {
	if s == "" {
		return ""
	}
	s = reANSI.ReplaceAllString(s, "")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == 0 || isInvisibleBidiOrZeroWidth(r) {
			continue
		}
		if r != '\n' && r != '\t' && r != '\r' && unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= maxSanitizedLogBytes {
			b.WriteString("\n...[TRUNCATED_BY_INGEST_SANITIZER]")
			break
		}
	}
	return strings.ReplaceAll(b.String(), "\r\n", "\n")
}

func isInvisibleBidiOrZeroWidth(r rune) bool {
	switch {
	case r >= 0x200B && r <= 0x200F:
		return true
	case r >= 0x202A && r <= 0x202E:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0xFEFF:
		return true
	default:
		return false
	}
}

func EvaluateInbound(ev TriggerEvent, policy Policy, lookup CausalityLookup) Verdict {
	maxHops := policy.MaxAutonomousHops
	if maxHops <= 0 {
		maxHops = 1
	}
	branch := strings.TrimSpace(ev.Branch)
	if branch == "" {
		branch = "main"
	}
	sourceKind := strings.TrimSpace(ev.SourceKind)
	if sourceKind == "" {
		sourceKind = "generic"
	}

	sanitizedTitle := SanitizeTaintedText(ev.Title)
	sanitizedLog := SanitizeTaintedText(ev.RawLog)
	sanitizedCommitMsg := SanitizeTaintedText(ev.CommitMessage)

	corrID := strings.TrimSpace(ev.CorrelationID)
	if corrID == "" {
		corrID = strings.TrimSpace(ev.EventID)
	}
	causID := strings.TrimSpace(ev.EventID)
	if causID == "" {
		causID = corrID
	}

	concKey := fmt.Sprintf("repo:%s:branch:%s:kind:%s", ev.RepoID, branch, sourceKind)
	fp := ComputeFaultFingerprint(sourceKind, ev.ExceptionType, sanitizedLog+"\n"+sanitizedTitle, ev.RepoRoot, ev.CustomFingerprintKey)

	base := Verdict{
		FaultFingerprint: fp,
		ConcurrencyKey:   concKey,
		CorrelationID:    corrID,
		CausationID:      causID,
		SanitizedTitle:   sanitizedTitle,
		SanitizedLog:     sanitizedLog,
	}

	// L1: Physical & Watcher Artifact Path Filter
	if len(ev.ChangedPaths) > 0 && allInternalArtifactPaths(ev.ChangedPaths) {
		base.DropReason = DropInternalArtifactPath
		base.DropDetail = "all changed paths belong to internal VCS, worktree, SQLite WAL, or log artifacts"
		return base
	}

	// L2: Bot / Self Actor Identity Filter
	if matchedBot := matchBotActor(ev.Actor, policy.ExtraBotActors); matchedBot != "" {
		base.DropReason = DropBotActor
		base.DropDetail = fmt.Sprintf("actor %q matched autonomous bot filter (%s)", ev.Actor, matchedBot)
		return base
	}

	// L3: Commit Trailers, Skip Directives, and Provenance Watermarks
	if marker := detectWatermark(sanitizedCommitMsg, sanitizedTitle); marker != "" {
		base.DropReason = DropProvenanceWatermark
		base.DropDetail = fmt.Sprintf("detected provenance or skip watermark %q", marker)
		return base
	}

	// L4: Causality Chain Ledger & max_autonomous_hops Guard
	incomingHop := ev.ExplicitHop
	if lookup != nil {
		keysToCheck := make([]string, 0, 3)
		if sha := strings.TrimSpace(ev.CommitSHA); sha != "" {
			keysToCheck = append(keysToCheck, "commit:"+sha)
		}
		if branch != "" {
			keysToCheck = append(keysToCheck, "branch:"+branch)
		}
		if ev.PRNumber > 0 {
			keysToCheck = append(keysToCheck, fmt.Sprintf("pr:%d", ev.PRNumber))
		}
		for _, k := range keysToCheck {
			if found, parentCorr, parentHop := lookup.LookupAutonomousArtifact(ev.RepoID, k); found {
				if parentCorr != "" {
					base.CorrelationID = parentCorr
				}
				if parentHop > incomingHop {
					incomingHop = parentHop
				}
			}
		}
	}
	if incomingHop >= maxHops {
		base.HopCount = incomingHop
		base.DropReason = DropMaxAutonomousHop
		base.DropDetail = fmt.Sprintf("incoming autonomous hop %d >= max_autonomous_hops (%d)", incomingHop, maxHops)
		return base
	}
	base.HopCount = incomingHop + 1

	// L5: Per-Target Cooldown & User Mute Suppressions
	if lookup != nil {
		if suppressed, reason := lookup.IsSuppressedOrCoolingDown(ev.RepoID, branch, fp, ev.ReceivedAtMs); suppressed {
			base.DropReason = DropCooldownOrSuppressed
			base.DropDetail = reason
			return base
		}
	}

	base.Allowed = true
	return base
}

func ComputeFaultFingerprint(sourceKind, exceptionType, rawText, repoRoot, customKey string) string {
	sourceKind = strings.TrimSpace(strings.ToLower(sourceKind))
	if sourceKind == "" {
		sourceKind = "generic"
	}
	if trimmedCustom := strings.TrimSpace(customKey); trimmedCustom != "" {
		return hash32(fmt.Sprintf("custom|%s|%s", sourceKind, trimmedCustom))
	}

	exc := strings.TrimSpace(exceptionType)
	if exc == "" {
		exc = inferExceptionType(rawText)
	}

	frames := ExtractStackFrames(rawText)
	if len(frames) > 0 {
		inApp := make([]StackFrame, 0, len(frames))
		for _, f := range frames {
			if isInAppFrame(f.Filepath) {
				inApp = append(inApp, f)
			}
		}
		target := inApp
		if len(target) == 0 {
			target = frames
		}
		if len(target) > 5 {
			target = target[len(target)-5:]
		}
		parts := make([]string, 0, len(target))
		for _, f := range target {
			normPath := normalizeFilepath(f.Filepath, repoRoot)
			normFn := normalizeFuncName(f.Function)
			normCtx := normalizeContextLine(f.ContextLine)
			parts = append(parts, fmt.Sprintf("%s::%s::%s", normPath, normFn, normCtx))
		}
		basis := fmt.Sprintf("stack|%s|%s|%s", sourceKind, exc, strings.Join(parts, "|"))
		return hash32(basis)
	}

	tmpl := NormalizeMessageTemplate(rawText)
	basis := fmt.Sprintf("msg|%s|%s|%s", sourceKind, exc, tmpl)
	return hash32(basis)
}

func ExtractStackFrames(text string) []StackFrame {
	lines := strings.Split(text, "\n")
	var frames []StackFrame

	for i := 0; i < len(lines); i++ {
		line := lines[i]

		// 1. Python frame: File "path.py", line 42, in func
		if m := rePyFrame.FindStringSubmatch(line); m != nil {
			ctxLine := ""
			if i+1 < len(lines) {
				next := strings.TrimSpace(lines[i+1])
				if next != "" && !strings.HasPrefix(next, "File \"") && !strings.HasPrefix(next, "^") {
					ctxLine = next
				}
			}
			frames = append(frames, StackFrame{Filepath: m[1], Function: m[2], ContextLine: ctxLine})
			continue
		}

		// 2. JS/TS named frame: at parseToken (src/auth/token.ts:84:12)
		if m := reJSNamed.FindStringSubmatch(line); m != nil {
			frames = append(frames, StackFrame{Filepath: m[2], Function: m[1]})
			continue
		}
		// 3. JS/TS anonymous frame: at src/auth/token.ts:84:12
		if m := reJSAnon.FindStringSubmatch(line); m != nil {
			frames = append(frames, StackFrame{Filepath: m[1], Function: "<anon>"})
			continue
		}

		// 4. Go panic/stack frame: \t/repo/internal/auth/token.go:84 +0x4f
		if m := reGoFileLine.FindStringSubmatch(line); m != nil {
			fn := ""
			if i > 0 {
				prev := strings.TrimSpace(lines[i-1])
				if idx := strings.LastIndex(prev, "("); idx > 0 {
					fn = prev[:idx]
				} else {
					fn = prev
				}
			}
			frames = append(frames, StackFrame{Filepath: m[1], Function: fn})
			continue
		}

		// 5. Go test / compiler failure line: token_test.go:42: expected nil, got error
		if m := reGoTestLine.FindStringSubmatch(line); m != nil {
			frames = append(frames, StackFrame{Filepath: m[1], Function: "go_diag", ContextLine: m[2]})
			continue
		}

		// 6. Rust backtrace frame: at src/billing/repo.rs:142:9
		if m := reRustAtFrame.FindStringSubmatch(line); m != nil {
			fn := ""
			if i > 0 {
				prev := strings.TrimSpace(lines[i-1])
				if colonIdx := strings.Index(prev, ":"); colonIdx >= 0 {
					fn = strings.TrimSpace(prev[colonIdx+1:])
				} else {
					fn = prev
				}
			}
			frames = append(frames, StackFrame{Filepath: m[1], Function: fn})
			continue
		}
	}
	return frames
}

func NormalizeMessageTemplate(raw string) string {
	var selected string
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			selected = trimmed
			break
		}
	}
	if len(selected) > 512 {
		selected = selected[:512]
	}
	s := reISOTS.ReplaceAllString(selected, "<ts>")
	s = reUUID.ReplaceAllString(s, "<uuid>")
	s = reHexAddr.ReplaceAllString(s, "<hex>")
	s = reIPv4.ReplaceAllString(s, "<ip>")
	s = reTmpPath.ReplaceAllString(s, "<tmp>")
	s = reLineCol.ReplaceAllString(s, ":<loc>")
	s = reNumID.ReplaceAllString(s, "<num>")
	return s
}

func allInternalArtifactPaths(paths []string) bool {
	for _, p := range paths {
		norm := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"))
		if norm == "" {
			continue
		}
		if !isInternalArtifactPath(norm) {
			return false
		}
	}
	return true
}

func isInternalArtifactPath(norm string) bool {
	if norm == ".git" || strings.HasPrefix(norm, ".git/") || strings.Contains(norm, "/.git/") {
		return true
	}
	if strings.HasPrefix(norm, ".nightwatch/") || strings.Contains(norm, "/.nightwatch/") || strings.Contains(norm, "/worktrees/") {
		return true
	}
	for _, suffix := range []string{".sqlite", ".sqlite-wal", ".sqlite-shm", ".db", ".db-wal", ".db-shm", ".log", ".swp", "~"} {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

func matchBotActor(actor string, extra []string) string {
	norm := strings.ToLower(strings.TrimSpace(actor))
	if norm == "" {
		return ""
	}
	if strings.HasSuffix(norm, "[bot]") {
		return norm
	}
	for _, b := range defaultBotActors {
		if norm == strings.ToLower(b) {
			return b
		}
	}
	for _, b := range extra {
		if norm == strings.ToLower(strings.TrimSpace(b)) && norm != "" {
			return b
		}
	}
	return ""
}

func detectWatermark(texts ...string) string {
	for _, t := range texts {
		lower := strings.ToLower(t)
		for _, marker := range watermarkMarkers {
			if strings.Contains(lower, marker) {
				return marker
			}
		}
	}
	return ""
}

func isInAppFrame(fp string) bool {
	norm := strings.ReplaceAll(fp, "\\", "/")
	for _, marker := range thirdPartyMarkers {
		if strings.Contains(norm, marker) {
			return false
		}
	}
	return true
}

func normalizeFilepath(fp, repoRoot string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(fp), "\\", "/")
	if repoRoot != "" {
		cleanRoot := strings.TrimRight(strings.ReplaceAll(repoRoot, "\\", "/"), "/")
		if strings.HasPrefix(norm, cleanRoot+"/") {
			norm = strings.TrimPrefix(norm, cleanRoot+"/")
		}
	}
	norm = strings.TrimPrefix(norm, "./")
	norm = reTmpPath.ReplaceAllString(norm, "<tmp>")
	return norm
}

func normalizeFuncName(fn string) string {
	fn = strings.TrimSpace(fn)
	fn = reHexAddr.ReplaceAllString(fn, "<hex>")
	return fn
}

func normalizeContextLine(ctx string) string {
	if ctx == "" {
		return ""
	}
	return NormalizeMessageTemplate(ctx)
}

func inferExceptionType(text string) string {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "panic:") {
			return "go.panic"
		}
		if strings.HasPrefix(trimmed, "--- FAIL:") {
			parts := strings.Fields(trimmed)
			if len(parts) >= 3 {
				return "go.test_fail:" + parts[2]
			}
		}
		for _, token := range strings.Fields(trimmed) {
			clean := strings.TrimRight(token, ":")
			if strings.HasSuffix(clean, "Error") || strings.HasSuffix(clean, "Exception") {
				return clean
			}
		}
	}
	return "unknown_fault"
}

func hash32(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:32]
}
