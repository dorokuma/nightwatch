package netutil

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func proxyServer(t *testing.T, body string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func closedLoopbackPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func getBody(t *testing.T, client *http.Client, url string) (string, error) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), nil
}

func TestFallbackTransport_PrimaryRefusedFallsBackToSecondary(t *testing.T) {
	secondary := proxyServer(t, "via-secondary", nil)
	cfg := ProxyConfig{
		ProxyFallbackChain: []string{
			"http://" + closedLoopbackPort(t),
			secondary.URL,
			DirectProxyAlias,
		},
		DialTimeoutSec: 1,
		ProbeCacheSec:  60,
	}
	client := NewHTTPClient(cfg, 5*time.Second)
	body, err := getBody(t, client, "http://nightwatch-target.invalid/check")
	if err != nil {
		t.Fatalf("expected fallback to secondary proxy, got error: %v", err)
	}
	if body != "via-secondary" {
		t.Fatalf("expected response via secondary proxy, got %q", body)
	}
}

func TestFallbackTransport_AllProxiesDownFallsBackToDirect(t *testing.T) {
	// Find a non-loopback local address so the direct fallback path is exercised for real.
	var targetIP string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP.IsLoopback() || ipNet.IP.To4() == nil {
			continue
		}
		targetIP = ipNet.IP.String()
		break
	}
	if targetIP == "" {
		t.Skip("no non-loopback IPv4 interface available for direct fallback test")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(targetIP, "0"))
	if err != nil {
		t.Skipf("cannot listen on non-loopback %s: %v", targetIP, err)
	}
	target := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "direct-ok")
	})}}
	target.Start()
	t.Cleanup(target.Close)

	cfg := ProxyConfig{
		ProxyFallbackChain: []string{
			"http://" + closedLoopbackPort(t),
			"http://" + closedLoopbackPort(t),
			DirectProxyAlias,
		},
		DialTimeoutSec: 1,
		ProbeCacheSec:  60,
	}
	client := NewHTTPClient(cfg, 5*time.Second)
	body, err := getBody(t, client, target.URL+"/health")
	if err != nil {
		t.Fatalf("expected direct fallback when all proxies are down, got error: %v", err)
	}
	if body != "direct-ok" {
		t.Fatalf("expected direct response, got %q", body)
	}
}

func TestFallbackTransport_LoopbackTargetAlwaysBypassesProxy(t *testing.T) {
	var proxyHits atomic.Int32
	proxySrv := proxyServer(t, "proxy-was-used", &proxyHits)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "target-direct")
	}))
	t.Cleanup(target.Close)

	cfg := ProxyConfig{
		ProxyFallbackChain: []string{proxySrv.URL, DirectProxyAlias},
		DialTimeoutSec:     1,
		ProbeCacheSec:      60,
	}
	client := NewHTTPClient(cfg, 5*time.Second)
	body, err := getBody(t, client, target.URL+"/ping")
	if err != nil {
		t.Fatalf("loopback request failed: %v", err)
	}
	if body != "target-direct" {
		t.Fatalf("expected loopback target to be reached directly, got %q", body)
	}
	localhostURL := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
	body, err = getBody(t, client, localhostURL+"/ping")
	if err != nil {
		t.Fatalf("localhost request failed: %v", err)
	}
	if body != "target-direct" {
		t.Fatalf("expected localhost target to be reached directly, got %q", body)
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("proxy must never be contacted for loopback targets, got %d hits", proxyHits.Load())
	}
}

func TestFallbackTransport_ProbeCacheHitAndExpirySwitchesProxy(t *testing.T) {
	var primaryHits, secondaryHits atomic.Int32
	primary := proxyServer(t, "via-primary", &primaryHits)
	secondary := proxyServer(t, "via-secondary", &secondaryHits)

	cfg := ProxyConfig{
		ProxyFallbackChain: []string{primary.URL, secondary.URL, DirectProxyAlias},
		DialTimeoutSec:     1,
		ProbeCacheSec:      60,
	}
	current := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	tr := newFallbackTransportWithClock(cfg, func() time.Time { return current })
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	body, err := getBody(t, client, "http://nightwatch-target.invalid/check")
	if err != nil || body != "via-primary" {
		t.Fatalf("expected first request via healthy primary, got body=%q err=%v", body, err)
	}

	// Primary goes down; within the 60s probe cache window the cached healthy verdict is reused
	// (so the request fails instead of silently probing again), and secondary is NOT contacted.
	primary.Close()
	current = current.Add(30 * time.Second)
	if body, err := getBody(t, client, "http://nightwatch-target.invalid/check"); err == nil {
		t.Fatalf("expected cached primary selection to fail while primary is down, got body=%q", body)
	}
	if secondaryHits.Load() != 0 {
		t.Fatalf("expected probe cache hit to avoid contacting secondary within TTL, got %d hits", secondaryHits.Load())
	}

	// Once the cache entry expires, the selector re-probes and switches to the secondary proxy.
	current = current.Add(31 * time.Second)
	body, err = getBody(t, client, "http://nightwatch-target.invalid/check")
	if err != nil || body != "via-secondary" {
		t.Fatalf("expected switch to secondary after probe cache expiry, got body=%q err=%v", body, err)
	}
	if secondaryHits.Load() == 0 {
		t.Fatalf("expected secondary proxy to be contacted after cache expiry")
	}
}

// TestProxySelector_ProbeOutsideMutexNoHeadOfLineBlocking verifies that a blocking probe for
// proxy-a neither head-of-line blocks p.mu for proxy-b nor duplicates concurrent probes of proxy-a.
// If isHealthy were changed back to probing while holding p.mu, the proxy-b call below would
// deadlock until test timeout; if singleflight were removed, probeACalls would become 2.
func TestProxySelector_ProbeOutsideMutexNoHeadOfLineBlocking(t *testing.T) {
	const (
		proxyA = "http://proxy-a:8080"
		proxyB = "http://proxy-b:8080"
	)
	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	var probeACalls, probeBCalls atomic.Int32
	sel := newProxySelector(ProxyConfig{
		ProxyFallbackChain: []string{proxyA, proxyB, DirectProxyAlias},
		DialTimeoutSec:     3,
		ProbeCacheSec:      60,
	}, time.Now)
	sel.probeFn = func(target string) bool {
		switch target {
		case proxyA:
			probeACalls.Add(1)
			close(startedA)
			<-releaseA
			return true
		case proxyB:
			probeBCalls.Add(1)
			return true
		default:
			return false
		}
	}

	doneA1 := make(chan bool, 1)
	go func() { doneA1 <- sel.isHealthy(proxyA) }()

	// Ensure goroutine 1 is truly inside the blocking probe before issuing the other calls.
	select {
	case <-startedA:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for proxy-a probe to start")
	}

	doneA2 := make(chan bool, 1)
	go func() { doneA2 <- sel.isHealthy(proxyA) }()

	// proxy-b MUST complete before releaseA is closed: proves p.mu is not held during probing.
	doneB := make(chan bool, 1)
	go func() { doneB <- sel.isHealthy(proxyB) }()
	select {
	case ok := <-doneB:
		if !ok {
			t.Fatal("expected proxy-b probe to succeed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("proxy-b probe blocked while proxy-a probe was in progress (p.mu head-of-line blocking)")
	}
	if probeBCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 proxy-b probe, got %d", probeBCalls.Load())
	}

	close(releaseA)
	select {
	case ok := <-doneA1:
		if !ok {
			t.Fatal("expected proxy-a probe 1 to succeed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for proxy-a probe 1")
	}
	select {
	case ok := <-doneA2:
		if !ok {
			t.Fatal("expected proxy-a singleflight probe 2 to observe cached success")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for proxy-a probe 2")
	}
	if got := probeACalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to invoke proxy-a probe once, got %d", got)
	}
}

func TestValidateProxyFallbackChain_RejectsMalformedEntries(t *testing.T) {
	if err := ValidateProxyFallbackChain([]string{"http://127.0.0.1:7890", "https://proxy.example:443", "direct"}); err != nil {
		t.Fatalf("expected valid chain accepted, got %v", err)
	}
	for _, bad := range [][]string{
		{""},
		{"ftp://127.0.0.1:21"},
		{"socks5://127.0.0.1:1080"},
		{"http://"},
		{"http://127.0.0.1:7890", "not a url"},
	} {
		if err := ValidateProxyFallbackChain(bad); err == nil {
			t.Fatalf("expected malformed chain %v to be rejected", bad)
		}
	}
}
