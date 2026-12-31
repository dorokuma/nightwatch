package audit

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/dorokuma/nightwatch/internal/sandbox"
)

// RoleRunner is the narrow seam for multi-role sandboxed audits; tests inject deterministic mocks.
type RoleRunner interface {
	RunRole(ctx context.Context, req RoleRequest) (RoleResponse, error)
}

// RoleRequest describes one sandboxed pig --mode rpc role execution.
type RoleRequest struct {
	Role         string // "reviewer" | "oracle"
	Model        string
	RolePrompt   string
	Message      string
	Stage        *sandbox.Stage
	Sandbox      *sandbox.Runner
	Timeout      time.Duration
	RelayListen  string // e.g. "127.0.0.1:18425"
	UDSGuestPath string // e.g. "/run/nw-llm.sock"
}

// RoleResponse carries the final assistant text and protocol diagnostics.
type RoleResponse struct {
	Role       string
	Text       string
	Settled    bool
	ExitCode   int
	StderrTail string
	DurationMs int64
}

// SandboxPigRoleRunner executes /opt/bin/pig --mode rpc inside the hardened non-root bwrap sandbox.
type SandboxPigRoleRunner struct{}

// RoleConfig holds the host-side models.json provider settings for the sandbox-private LLM proxy.
type RoleConfig struct {
	Provider string
	Model    string
	RelayURL string
	APIKey   string
}

// DefaultRoleConfig returns the sandbox-private proxy configuration.
func DefaultRoleConfig(model string) RoleConfig {
	if strings.TrimSpace(model) == "" {
		model = "proxy-model"
	}
	return RoleConfig{
		Provider: "proxy",
		Model:    model,
		RelayURL: "http://127.0.0.1:18425/v1",
		APIKey:   "sandbox-local-proxy",
	}
}

// WriteSandboxModelsJSON writes a clean models.json into the sandbox-writable temporary agent dir.
func WriteSandboxModelsJSON(dir string, cfg RoleConfig) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return err
	}
	provider := strings.TrimSpace(cfg.Provider)
	if provider == "" {
		provider = "proxy"
	}
	payload := map[string]any{
		"providers": map[string]any{
			provider: map[string]any{
				"api":     "openai-completions",
				"baseUrl": cfg.RelayURL,
				"apiKey":  cfg.APIKey,
				"models": []map[string]any{
					{"id": cfg.Model, "name": cfg.Model, "api": "openai-completions",
						"contextWindow": 128000, "maxTokens": 8192},
				},
			},
		},
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	target := dir + "/models.json"
	// Remove any existing 0444 file from an earlier role (e.g. Tier C reviewer -> oracle)
	// so non-root hosts can atomically rewrite without EACCES.
	_ = os.Remove(target)
	if err := os.WriteFile(target, data, 0o444); err != nil {
		return err
	}
	return os.Chmod(target, 0o444)
}

// ParseRPCFrame parses one JSONL frame emitted by pig --mode rpc.
func ParseRPCFrame(line string) (map[string]any, error) {
	var frame map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &frame); err != nil {
		return nil, err
	}
	return frame, nil
}

// ExtractAssistantText is a helper that collects text content blocks from an assistant
// message frame. ConsumeRPCStream only accepts text from a final message_end frame,
// never from turn_end/message_start/message_update or tool-result turns.
func ExtractAssistantText(frame map[string]any) string {
	msg, ok := frame["message"].(map[string]any)
	if !ok || msg["role"] != "assistant" {
		return ""
	}
	content, ok := msg["content"].([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, item := range content {
		if block, ok := item.(map[string]any); ok {
			if block["type"] == "text" {
				if t, ok := block["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
	}
	return b.String()
}

// ExtractAssistantError detects failed/aborted assistant frames emitted by pig --mode rpc
// (for example upstream connection errors where pig still exits 0 and emits agent_settled).
func ExtractAssistantError(frame map[string]any) string {
	typ, _ := frame["type"].(string)
	if typ == "error" {
		if msg, _ := frame["error"].(string); strings.TrimSpace(msg) != "" {
			return strings.TrimSpace(msg)
		}
		if msg, _ := frame["message"].(string); strings.TrimSpace(msg) != "" {
			return strings.TrimSpace(msg)
		}
		return "pig rpc error frame"
	}
	if typ == "agent_settled" {
		if aborted, _ := frame["aborted"].(bool); aborted {
			if reason, _ := frame["error"].(string); strings.TrimSpace(reason) != "" {
				return "aborted: " + strings.TrimSpace(reason)
			}
			return "agent_settled with aborted=true"
		}
	}
	msg, ok := frame["message"].(map[string]any)
	if !ok || msg["role"] != "assistant" {
		return ""
	}
	errMsg, _ := msg["errorMessage"].(string)
	stopReason, _ := msg["stopReason"].(string)
	if strings.TrimSpace(errMsg) != "" {
		return strings.TrimSpace(errMsg)
	}
	if strings.EqualFold(stopReason, "length") {
		return "模型输出超出长度上限被截断（已按失败处理）"
	}
	if strings.EqualFold(stopReason, "error") || strings.EqualFold(stopReason, "aborted") {
		return "模型调用异常中断"
	}
	return ""
}

// ConsumeRPCStream parses a pig --mode rpc stdout stream and resolves the prompt by id.
// It disables auto-retry, handles success:false, disposition=="handled", assistant error frames,
// agent_settled, and fails closed on empty assistant output so upstream outages never look green.
func ConsumeRPCStream(ctx context.Context, stdin io.WriteCloser, stdout io.Reader, stderr <-chan string, reqID, prompt string) (string, bool, error) {
	if _, err := io.WriteString(stdin, `{"id":"set-auto-retry","type":"set_auto_retry","enabled":false}`+"\n"); err != nil {
		return "", false, fmt.Errorf("send RPC set_auto_retry: %w", err)
	}
	if _, err := io.WriteString(stdin, `{"id":"`+reqID+`","type":"prompt","message":`+mustJSONString(prompt)+"}\n"); err != nil {
		return "", false, fmt.Errorf("send RPC prompt: %w", err)
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var (
		ackSeen  bool
		settled  bool
		lastText string
		lastErr  string
	)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return "", settled, ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		frame, err := ParseRPCFrame(line)
		if err != nil {
			continue // operational diagnostics are on stderr; ignore malformed stdout noise
		}
		typ, _ := frame["type"].(string)
		if typ == "response" && frame["id"] == reqID {
			if okVal, exists := frame["success"].(bool); exists && !okVal {
				errMsg, _ := frame["error"].(string)
				if errMsg == "" {
					errMsg = "pig rpc prompt failed"
				}
				return "", false, errors.New(errMsg)
			}
			ackSeen = true
			if data, ok := frame["data"].(map[string]any); ok && data["disposition"] == "handled" {
				return "", true, nil
			}
		}
		if errText := ExtractAssistantError(frame); errText != "" {
			lastErr = errText
		}
		// Tool execution results start a new model turn; clear the previous turn's
		// intermediate probing text so it can never leak as the final report when
		// the final turn produces no assistant text.
		if typ == "tool_execution_end" {
			lastText = ""
		}
		if msg, ok := frame["message"].(map[string]any); ok && msg["role"] == "toolResult" {
			lastText = ""
		}
		// Only a final message_end assistant frame determines the answer. turn_end and
		// message_start/update are intermediate turns and must never overwrite lastText.
		// A toolUse final turn clears lastText so probing text cannot impersonate the report.
		if typ == "message_end" {
			if msg, ok := frame["message"].(map[string]any); ok && msg["role"] == "assistant" {
				stopReason, _ := msg["stopReason"].(string)
				if strings.EqualFold(stopReason, "toolUse") {
					lastText = ""
				} else {
					lastText = ExtractAssistantText(frame)
				}
			}
		}
		if typ == "agent_settled" {
			settled = true
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return lastText, settled, err
	}
	if ctx.Err() != nil {
		return lastText, settled, ctx.Err()
	}
	if lastErr != "" {
		return lastText, settled, fmt.Errorf("模型调用失败：%s", lastErr)
	}
	if !ackSeen && !settled {
		tail := ""
		select {
		case tail = <-stderr:
		default:
		}
		return lastText, false, fmt.Errorf("模型请求未被接受（stderr=%s）", truncateAudit(tail, 500))
	}
	if !settled {
		return lastText, false, errors.New("模型回复中途断开未完整结束（已按失败处理）")
	}
	if strings.TrimSpace(lastText) == "" {
		return "", settled, errors.New("模型未返回任何内容（已按失败处理）")
	}
	return lastText, settled, nil
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// RunRole implements SandboxPigRoleRunner on top of sandbox.Runner.
func (SandboxPigRoleRunner) RunRole(ctx context.Context, req RoleRequest) (RoleResponse, error) {
	if req.Stage == nil || req.Sandbox == nil {
		return RoleResponse{}, errors.New("stage and sandbox runner are required")
	}
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	relayListen := req.RelayListen
	if relayListen == "" {
		relayListen = "127.0.0.1:18425"
	}
	udsGuest := req.UDSGuestPath
	if udsGuest == "" {
		udsGuest = "/run/nw-llm.sock"
	}
	agentDir := "/tmp/pig-agent"
	sessionPath := "/tmp/session/audit.jsonl"
	start := time.Now()

	// Write the clean models.json and bash bootstrap script on the host into the stage
	// run directory (bind-mounted at /run). No host credentials or /root paths are included.
	roleCfg := DefaultRoleConfig(req.Model)
	roleCfg.RelayURL = "http://" + relayListen + "/v1"
	if err := WriteSandboxModelsJSON(req.Stage.Run+"/pig-agent", roleCfg); err != nil {
		return RoleResponse{}, fmt.Errorf("stage sandbox models.json: %w", err)
	}
	bootstrap := strings.Join([]string{
		"#!/bin/bash",
		"set -e",
		"mkdir -p /tmp/pig-agent /tmp/session",
		"cp /run/pig-agent/models.json /tmp/pig-agent/models.json",
		"/opt/bin/nw-relay _internal-uds-relay --uds " + shellQuote(udsGuest) + " --listen " + shellQuote(relayListen) + " --ready-file /tmp/relay.ready >&2 &",
		"RELAY_PID=$!",
		"for i in $(seq 1 50); do [ -f /tmp/relay.ready ] && break; sleep 0.1; done",
		"test -f /tmp/relay.ready",
		"exec /opt/bin/pig --mode rpc --session " + sessionPath +
			" --agent-dir " + agentDir +
			" --no-extensions --no-mcp --no-skills --no-prompt-templates --no-themes --no-context-files" +
			" --offline --provider proxy --model " + shellQuote(roleCfg.Model) +
			" --tools read,grep,find,ls --system-prompt " + shellQuote(req.RolePrompt),
	}, "\n")
	bootstrapPath := req.Stage.Run + "/pig-bootstrap.sh"
	_ = os.Remove(bootstrapPath)
	if err := os.WriteFile(bootstrapPath, []byte(bootstrap), 0o555); err != nil {
		return RoleResponse{}, fmt.Errorf("stage pig bootstrap script: %w", err)
	}
	if err := os.Chmod(bootstrapPath, 0o555); err != nil {
		return RoleResponse{}, fmt.Errorf("chmod pig bootstrap script: %w", err)
	}

	roleBin := req.Stage.RoleBin
	if roleBin == "" {
		roleBin = req.Stage.Bin
	} else if _, err := os.Stat(roleBin + "/pig"); err != nil {
		roleBin = req.Stage.Bin
	}
	argv := append(sandbox.MandatoryArgs(req.Sandbox.Cfg),
		"--ro-bind", req.Stage.Work, "/work",
		"--ro-bind", roleBin, "/opt/bin",
		"--ro-bind", req.Stage.Gomodcache, "/tmp/gomodcache",
		"--tmpfs", "/tmp/gocache",
		"--tmpfs", "/tmp/home",
		"--tmpfs", "/tmp/xdg",
		"--tmpfs", "/tmp/pig-agent",
		"--tmpfs", "/tmp/session",
		"--chdir", "/work",
	)
	// Mount the host UDS socket directory read-only; connect(2) on a Unix socket works over
	// --ro-bind while preventing any write or hardlink into the host stage filesystem.
	argv = append(argv, "--ro-bind", req.Stage.Run, "/run")
	argv = append(argv, "--")
	env := append(sandbox.CleanEnv(req.Stage.Tools["herdr-app"]), "PIG_CODING_AGENT_DIR="+agentDir)
	argv = append(argv, "env")
	argv = append(argv, env...)
	argv = append(argv, "/bin/bash", "/run/pig-bootstrap.sh")

	cmdArgv, err := sandbox.ResolveCommandForUID(req.Sandbox.Cfg, argv, req.Stage.UID, req.Stage.GID)
	if err != nil {
		return RoleResponse{}, err
	}
	cmd := exec.CommandContext(ctx, cmdArgv[0], cmdArgv[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return RoleResponse{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return RoleResponse{}, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return RoleResponse{}, err
	}
	var stderrMu sync.Mutex
	stderrLines := make(chan string, 64)
	var stderrBuf strings.Builder
	go func() {
		sc := bufio.NewScanner(stderrPipe)
		sc.Buffer(make([]byte, 4096), 256*1024)
		var lines []string
		for sc.Scan() {
			l := sc.Text()
			stderrMu.Lock()
			stderrBuf.WriteString(l)
			stderrBuf.WriteByte('\n')
			stderrMu.Unlock()
			if len(lines) < 40 {
				lines = append(lines, l)
			}
		}
		select {
		case stderrLines <- strings.Join(lines, "\n"):
		default:
		}
	}()

	if err := cmd.Start(); err != nil {
		return RoleResponse{}, fmt.Errorf("start pig rpc sandbox: %w", err)
	}
	reqID := "role-" + req.Role
	text, settled, rpcErr := ConsumeRPCStream(ctx, stdin, stdout, stderrLines, reqID, req.Message)
	_ = stdin.Close()
	waitErr := cmd.Wait()
	stderrTail := stderrSnapshot(&stderrMu, &stderrBuf)
	exitCode := 0
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			exitCode = ee.ExitCode()
		} else {
			exitCode = -1
		}
	}
	if rpcErr != nil {
		return RoleResponse{Role: req.Role, Text: text, Settled: settled, ExitCode: exitCode,
			StderrTail: stderrTail, DurationMs: time.Since(start).Milliseconds()}, rpcErr
	}
	return RoleResponse{Role: req.Role, Text: text, Settled: settled, ExitCode: exitCode,
		StderrTail: stderrTail, DurationMs: time.Since(start).Milliseconds()}, nil
}

func stderrSnapshot(mu *sync.Mutex, b *strings.Builder) string {
	mu.Lock()
	defer mu.Unlock()
	return truncateAudit(b.String(), 2000)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func readHostFile(p string) ([]byte, error) {
	return os.ReadFile(p)
}
