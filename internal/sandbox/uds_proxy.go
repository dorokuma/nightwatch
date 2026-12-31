package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// MaxLLMRequestBody is the hard 4 MiB request body ceiling on the host-side UDS proxy.
	MaxLLMRequestBody int64 = 4 * 1024 * 1024
)

// AllowedLLMPaths are the only upstream endpoints the sandbox may reach via the UDS proxy.
var AllowedLLMPaths = map[string]bool{
	"/v1/responses":        true,
	"/v1/chat/completions": true,
}

// HostLLMProxyConfig configures the host-only read-only LLM UDS proxy.
type HostLLMProxyConfig struct {
	SocketPath      string
	UpstreamBaseURL string
	AllowedModels   []string
	MaxRequests     int64
	UpstreamKey     string
	SocketUID       int
	SocketGID       int
}

// HostLLMProxyStats captures request and token usage counters.
type HostLLMProxyStats struct {
	Requests     int64
	Allowed      int64
	Denied       int64
	PromptTokens int64
	OutputTokens int64
}

// HostLLMProxy listens on a Unix Domain Socket inside the 0700 stage directory and forwards
// only whitelisted POST endpoints/models to the host-side upstream with the real key injected.
type HostLLMProxy struct {
	Cfg      HostLLMProxyConfig
	server   *http.Server
	listener net.Listener
	stats    HostLLMProxyStats
	mu       sync.Mutex
	done     chan struct{}
	internal hostLLMProxyInternal
}

// NewHostLLMProxy validates configuration and creates a host-side UDS proxy.
func NewHostLLMProxy(cfg HostLLMProxyConfig) (*HostLLMProxy, error) {
	cfg.SocketPath = strings.TrimSpace(cfg.SocketPath)
	if cfg.SocketPath == "" {
		return nil, errors.New("UDS socket path is required")
	}
	if strings.TrimSpace(cfg.UpstreamBaseURL) == "" {
		cfg.UpstreamBaseURL = "http://127.0.0.1:3425/v1"
	}
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = 100
	}
	if len(cfg.AllowedModels) == 0 {
		return nil, errors.New("allowed models whitelist must not be empty (fail-closed)")
	}
	models := make(map[string]bool, len(cfg.AllowedModels))
	for _, m := range cfg.AllowedModels {
		m = strings.TrimSpace(m)
		if m != "" {
			models[m] = true
		}
	}
	if len(models) == 0 {
		return nil, errors.New("allowed models whitelist must not be empty (fail-closed)")
	}
	p := &HostLLMProxy{
		Cfg:   cfg,
		stats: HostLLMProxyStats{},
		done:  make(chan struct{}),
	}

	dir := filepath.Dir(cfg.SocketPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create UDS directory: %w", err)
	}
	_ = os.Remove(cfg.SocketPath)
	ln, err := net.Listen("unix", cfg.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("listen UDS %s: %w", cfg.SocketPath, err)
	}
	// Restrict socket to 0600 (owned by the stage's unique ephemeral UID when host is root,
	// or caller UID when non-root) so neither other local UIDs nor shared UID 65534 (nobody)
	// can connect and borrow upstream keys.
	if os.Geteuid() == 0 {
		uid := cfg.SocketUID
		if uid <= 0 {
			uid = 65534
		}
		gid := cfg.SocketGID
		if gid <= 0 {
			gid = uid
		}
		if err := os.Chown(cfg.SocketPath, uid, gid); err != nil {
			_ = ln.Close()
			return nil, fmt.Errorf("chown UDS: %w", err)
		}
	}
	if err := os.Chmod(cfg.SocketPath, 0o600); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("chmod UDS: %w", err)
	}
	p.listener = ln
	transport := &http.Transport{
		DialContext:     (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:    8,
		IdleConnTimeout: 30 * time.Second,
	}
	p.server = &http.Server{
		Handler:           p,
		ReadHeaderTimeout: 5 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   300 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // Never follow 3xx redirects.
		},
	}
	p.internal = hostLLMProxyInternal{allowedModels: models, upstreamClient: client}
	return p, nil
}

type hostLLMProxyInternal struct {
	allowedModels  map[string]bool
	upstreamClient *http.Client
}

// Start begins serving the UDS proxy in the background.
func (p *HostLLMProxy) Start() error {
	if p.server == nil || p.listener == nil {
		return errors.New("proxy not initialized")
	}
	go func() {
		_ = p.server.Serve(p.listener)
		close(p.done)
	}()
	return nil
}

// Close stops the proxy and removes the socket file.
func (p *HostLLMProxy) Close() error {
	if p.server != nil {
		_ = p.server.Close()
	}
	if p.listener != nil {
		_ = p.listener.Close()
	}
	select {
	case <-p.done:
	case <-time.After(2 * time.Second):
	}
	_ = os.Remove(p.Cfg.SocketPath)
	return nil
}

// Stats returns a snapshot of request and token counters.
func (p *HostLLMProxy) Stats() HostLLMProxyStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

func (p *HostLLMProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.stats.Requests++
	if p.stats.Requests > p.Cfg.MaxRequests {
		p.stats.Denied++
		p.mu.Unlock()
		http.Error(w, "request quota exceeded", http.StatusForbidden)
		return
	}
	p.mu.Unlock()

	if r.Method != http.MethodPost || !AllowedLLMPaths[r.URL.Path] {
		p.recordDenied()
		http.Error(w, "forbidden endpoint or method", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxLLMRequestBody+1))
	if err != nil {
		p.recordDenied()
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > MaxLLMRequestBody {
		p.recordDenied()
		http.Error(w, "request body exceeds 4 MiB limit", http.StatusRequestEntityTooLarge)
		return
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil || !p.internal.allowedModels[strings.TrimSpace(probe.Model)] {
		p.recordDenied()
		http.Error(w, "model not in allowed whitelist", http.StatusForbidden)
		return
	}

	base := strings.TrimRight(p.Cfg.UpstreamBaseURL, "/")
	relPath := r.URL.Path
	if strings.HasSuffix(base, "/v1") && strings.HasPrefix(relPath, "/v1/") {
		relPath = strings.TrimPrefix(relPath, "/v1")
	}
	upstream := base + relPath
	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, upstream, bytes.NewReader(body))
	if err != nil {
		p.recordDenied()
		http.Error(w, "failed to build upstream request", http.StatusBadGateway)
		return
	}
	// Strip ALL client-supplied auth/credential headers; inject host key only here.
	upReq.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	if upReq.Header.Get("Content-Type") == "" {
		upReq.Header.Set("Content-Type", "application/json")
	}
	if p.Cfg.UpstreamKey != "" {
		upReq.Header.Set("Authorization", "Bearer "+p.Cfg.UpstreamKey)
	}
	resp, err := p.internal.upstreamClient.Do(upReq)
	if err != nil {
		p.recordDenied()
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		p.recordDenied()
		http.Error(w, "redirect rejected", http.StatusForbidden)
		return
	}
	for k, vals := range resp.Header {
		if strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Set-Cookie") || strings.EqualFold(k, "Location") {
			continue
		}
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return
	}
	_, _ = w.Write(respBody)
	p.recordAllowed(respBody)
}

func (p *HostLLMProxy) recordDenied() {
	p.mu.Lock()
	p.stats.Denied++
	p.mu.Unlock()
}

func (p *HostLLMProxy) recordAllowed(respBody []byte) {
	var usage struct {
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			InputTokens      int64 `json:"input_tokens"`
			OutputTokens     int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(respBody, &usage)
	p.mu.Lock()
	p.stats.Allowed++
	p.stats.PromptTokens += usage.Usage.PromptTokens + usage.Usage.InputTokens
	p.stats.OutputTokens += usage.Usage.CompletionTokens + usage.Usage.OutputTokens
	p.mu.Unlock()
}

// DialHostUDS is a helper for internal HTTP clients speaking to a staged UDS socket.
func DialHostUDS(ctx context.Context, socketPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		},
	}
}

// StartHostLLMProxy is a convenience constructor+starter.
func StartHostLLMProxy(cfg HostLLMProxyConfig) (*HostLLMProxy, error) {
	p, err := NewHostLLMProxy(cfg)
	if err != nil {
		return nil, err
	}
	if err := p.Start(); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}
