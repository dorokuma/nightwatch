package sandbox_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/audit"
	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/sandbox"
)

func requireRealSandboxSmoke(t *testing.T) {
	t.Helper()
	if os.Getenv("NIGHTWATCH_REAL_SANDBOX_SMOKE") != "1" {
		t.Skip("set NIGHTWATCH_REAL_SANDBOX_SMOKE=1 to run real host bwrap + pilot repos + pig RPC smoke tests")
	}
}

func TestRealHostSandbox_IsolationInvariants(t *testing.T) {
	requireRealSandboxSmoke(t)
	runner := sandbox.NewRunner(config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true, TmpfsSizeMB: 512})
	st, cleanup, err := runner.PrepareToolStage([]string{}, sandbox.StageOptions{})
	if err != nil {
		t.Fatalf("PrepareToolStage: %v", err)
	}
	defer cleanup()

	probe := `set -e
echo "ID=$(id -u):$(id -g)"
grep -E '^(CapEff|NoNewPrivs):' /proc/self/status
if [ -e /root ]; then echo "ROOT_LEAKED"; exit 9; else echo "NO_ROOT_OK"; fi
if [ -e /usr/local/bin/hc ] || [ -e /usr/local/bin/dispatch-agent ] || [ -e /usr/local/bin/dispatch-report ]; then echo "USRLOCAL_LEAKED"; exit 11; else echo "NO_USRLOCAL_OK"; fi
if [ -e /opt/bin/staticcheck ]; then
  if ln /opt/bin/staticcheck /work/hl 2>/dev/null; then echo "HARDLINK_LEAKED"; exit 12; else echo "HARDLINK_BLOCKED_OK"; fi
else
  echo "HARDLINK_BLOCKED_OK"
fi
if unshare --user /usr/bin/true 2>/dev/null; then echo "USERNS_LEAKED"; exit 10; else echo "USERNS_DISABLED_OK"; fi
python3 -c 'import socket; s=socket.socket(); rc=s.connect_ex(("127.0.0.1", 3425)); s.close(); print("NET_RC=" + str(rc)); assert rc != 0'
`
	res, err := runner.Exec(context.Background(), st, "/work", []string{"/bin/bash", "-c", probe}, nil, 30*time.Second)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("isolation probe failed: exit=%d err=%v\n%s", res.ExitCode, err, res.Stdout)
	}
	wantID := fmt.Sprintf("ID=%d:%d", st.UID, st.GID)
	for _, want := range []string{wantID, "CapEff:\t0000000000000000", "NoNewPrivs:\t1", "NO_ROOT_OK", "NO_USRLOCAL_OK", "HARDLINK_BLOCKED_OK", "USERNS_DISABLED_OK"} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("missing isolation invariant %q in output:\n%s", want, res.Stdout)
		}
	}
	if os.Geteuid() == 0 {
		if st.UID == 0 || st.UID == 65534 {
			t.Fatalf("expected unique ephemeral non-nobody UID, got %d", st.UID)
		}
		// Prove even host UID 65534 (nobody) receives EACCES on st.Root!
		cmd := exec.Command("/usr/sbin/setpriv", "--reuid=65534", "--regid=65534", "--clear-groups", "--", "/bin/ls", st.Root)
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("shared UID 65534 (nobody) MUST NOT be able to list %s, got:\n%s", st.Root, string(out))
		}
	}
}

func TestRealHostSandbox_ThreePilotReposMakeCheck(t *testing.T) {
	requireRealSandboxSmoke(t)
	runner := sandbox.NewRunner(config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true, TmpfsSizeMB: 1024})
	pilots := []struct {
		name  string
		path  string
		tools []string
	}{
		{"herdr-magpie", "/root/workspace/herdr-magpie", []string{"node", "herdr-app"}},
		{"loupe", "/root/workspace/loupe", []string{"node", "herdr-app"}},
		{"engram", "/root/workspace/engram", []string{"staticcheck"}},
	}
	for _, p := range pilots {
		t.Run(p.name, func(t *testing.T) {
			if _, err := os.Stat(p.path); err != nil {
				t.Skipf("pilot repo %s absent: %v", p.path, err)
			}
			st, cleanup, err := runner.PrepareWorktreeStage(p.path, p.tools, sandbox.StageOptions{})
			if err != nil {
				t.Fatalf("PrepareWorktreeStage(%s): %v", p.name, err)
			}
			defer cleanup()
			res, err := runner.Exec(context.Background(), st, "/work", []string{"make", "check"}, nil, 180*time.Second)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("%s make check inside non-root bwrap failed: exit=%d err=%v\n%s", p.name, res.ExitCode, err, res.Stdout)
			}
		})
	}
}

func TestRealHostSandbox_PigRPCThroughUDSRelay(t *testing.T) {
	requireRealSandboxSmoke(t)
	// Build the real static nightwatch binary from this worktree so _internal-uds-relay is tested verbatim.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	relayBin := filepath.Join(t.TempDir(), "nightwatch-relay")
	build := exec.Command("go", "build", "-trimpath", "-o", relayBin, "./cmd/nightwatch")
	build.Dir = repoRoot
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build nightwatch relay binary: %v\n%s", err, string(out))
	}

	var seenAuth, seenModel string
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		var body struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenModel = body.Model
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`data: {"id":"chatcmpl-smoke","object":"chat.completion.chunk","created":1700000000,"model":"group/reviewer","choices":[{"index":0,"delta":{"role":"assistant","content":"{\"verdict\":\"OK\",\"must_fix\":[]}"},"finish_reason":null}]}` + "\n\n",
				`data: {"id":"chatcmpl-smoke","object":"chat.completion.chunk","created":1700000000,"model":"group/reviewer","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":8}}` + "\n\n",
				"data: [DONE]\n\n",
			}
			for _, c := range chunks {
				_, _ = w.Write([]byte(c))
				if flusher != nil {
					flusher.Flush()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-smoke",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "group/reviewer",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": `{"verdict":"OK","must_fix":[]}`},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 12, "completion_tokens": 8},
		})
	}))
	defer mockUpstream.Close()

	runner := sandbox.NewRunner(config.SandboxConfig{Driver: "bwrap", BwrapPath: "bwrap", FailClosed: true, TmpfsSizeMB: 512})
	runner.RelayBinary = relayBin
	st, cleanup, err := runner.PrepareToolStage([]string{"pig", "nw-relay"}, sandbox.StageOptions{})
	if err != nil {
		t.Fatalf("PrepareToolStage: %v", err)
	}
	defer cleanup()

	sockPath := filepath.Join(st.Run, "nw-llm.sock")
	proxy, err := sandbox.StartHostLLMProxy(sandbox.HostLLMProxyConfig{
		SocketPath:      sockPath,
		UpstreamBaseURL: mockUpstream.URL + "/v1",
		AllowedModels:   []string{"group/reviewer"},
		MaxRequests:     10,
		UpstreamKey:     "host-secret-never-in-sandbox",
		SocketUID:       st.UID,
		SocketGID:       st.GID,
	})
	if err != nil {
		t.Fatalf("StartHostLLMProxy: %v", err)
	}
	defer proxy.Close()

	resp, err := (audit.SandboxPigRoleRunner{}).RunRole(context.Background(), audit.RoleRequest{
		Role:       "reviewer",
		Model:      "group/reviewer",
		RolePrompt: "You are a strict read-only reviewer. Reply with JSON.",
		Message:    "Reply with OK.",
		Stage:      st,
		Sandbox:    runner,
		Timeout:    45 * time.Second,
	})
	if err != nil {
		t.Fatalf("sandboxed pig --mode rpc through UDS relay failed: %v (exit=%d stderr=%s)", err, resp.ExitCode, resp.StderrTail)
	}
	if !resp.Settled || !strings.Contains(resp.Text, `"verdict":"OK"`) {
		t.Fatalf("expected settled JSON verdict from sandboxed pig, got settled=%v text=%q stderr=%s", resp.Settled, resp.Text, resp.StderrTail)
	}
	if seenAuth != "Bearer host-secret-never-in-sandbox" || seenModel != "group/reviewer" {
		t.Fatalf("host proxy auth/model mismatch: auth=%q model=%q", seenAuth, seenModel)
	}
	stats := proxy.Stats()
	if stats.Allowed < 1 {
		t.Fatalf("expected >=1 allowed request on HostLLMProxy, got %+v", stats)
	}
}
