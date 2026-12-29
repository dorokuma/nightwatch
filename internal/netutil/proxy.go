// Package netutil provides an ordered proxy fallback network layer used by Nightwatch
// when talking to external APIs (Telegram, GitHub) on hosts where a local proxy may or may not be up.
package netutil

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DirectProxyAlias is the sentinel chain entry meaning "connect directly without a proxy".
const DirectProxyAlias = "direct"

// DefaultProxyFallbackChain is the ordered fallback chain used when [network] is not configured.
func DefaultProxyFallbackChain() []string {
	return []string{
		"http://127.0.0.1:7890",
		"http://127.0.0.1:13128",
		"http://127.0.0.1:13138",
		DirectProxyAlias,
	}
}

// ProxyConfig configures the ordered proxy fallback transport.
type ProxyConfig struct {
	ProxyFallbackChain []string
	DialTimeoutSec     int
	ProbeCacheSec      int
}

func (c ProxyConfig) dialTimeout() time.Duration {
	if c.DialTimeoutSec <= 0 {
		return 2 * time.Second
	}
	return time.Duration(c.DialTimeoutSec) * time.Second
}

func (c ProxyConfig) probeCacheTTL() time.Duration {
	if c.ProbeCacheSec <= 0 {
		return 0
	}
	return time.Duration(c.ProbeCacheSec) * time.Second
}

// ValidateProxyFallbackChain rejects malformed proxy entries (only http://, https://, or "direct").
func ValidateProxyFallbackChain(chain []string) error {
	for i, raw := range chain {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return fmt.Errorf("network.proxy_fallback_chain[%d] must not be empty", i)
		}
		if entry == DirectProxyAlias {
			continue
		}
		u, err := url.Parse(entry)
		if err != nil {
			return fmt.Errorf("network.proxy_fallback_chain[%d] %q: %w", i, raw, err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("network.proxy_fallback_chain[%d] %q must use http:// or https:// (or \"direct\")", i, raw)
		}
		if strings.TrimSpace(u.Host) == "" {
			return fmt.Errorf("network.proxy_fallback_chain[%d] %q is missing host:port", i, raw)
		}
	}
	return nil
}

// IsLoopbackHost reports whether host (hostname or host:port) is a loopback target.
// Loopback targets MUST bypass proxies unconditionally (httptest servers & local APIs).
func IsLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return false
	}
	if hh, _, err := net.SplitHostPort(h); err == nil {
		h = hh
	}
	h = strings.Trim(h, "[]")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

type probeEntry struct {
	ok        bool
	checkedAt time.Time
}

type proxySelector struct {
	cfg      ProxyConfig
	mu       sync.Mutex
	cache    map[string]probeEntry
	inflight map[string]chan struct{}
	now      func() time.Time
	// probeFn overrides the TCP probe in tests; nil means the real TCP dial probe.
	// It is always invoked outside p.mu to preserve lock-free singleflight semantics.
	probeFn func(string) bool
}

func (p *proxySelector) runProbe(proxyURL string) bool {
	if p.probeFn != nil {
		return p.probeFn(proxyURL)
	}
	return p.probe(proxyURL)
}

func newProxySelector(cfg ProxyConfig, now func() time.Time) *proxySelector {
	if now == nil {
		now = time.Now
	}
	return &proxySelector{
		cfg:      cfg,
		cache:    make(map[string]probeEntry),
		inflight: make(map[string]chan struct{}),
		now:      now,
	}
}

func (p *proxySelector) probe(proxyURL string) bool {
	u, err := url.Parse(proxyURL)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Host
	if _, _, splitErr := net.SplitHostPort(host); splitErr != nil {
		port := "80"
		if u.Scheme == "https" {
			port = "443"
		}
		host = net.JoinHostPort(host, port)
	}
	conn, err := net.DialTimeout("tcp", host, p.cfg.dialTimeout())
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// isHealthy probes a proxy OUTSIDE p.mu so a black-hole proxy never head-of-line blocks
// probes for other proxies or requests to loopback/direct targets. A per-proxyURL singleflight
// channel deduplicates concurrent probes of the same proxy.
func (p *proxySelector) isHealthy(proxyURL string) bool {
	p.mu.Lock()
	now := p.now()
	ttl := p.cfg.probeCacheTTL()
	if entry, ok := p.cache[proxyURL]; ok && ttl > 0 && now.Sub(entry.checkedAt) < ttl {
		p.mu.Unlock()
		return entry.ok
	}
	if wait, ok := p.inflight[proxyURL]; ok {
		p.mu.Unlock()
		<-wait
		p.mu.Lock()
		entry, cached := p.cache[proxyURL]
		p.mu.Unlock()
		if cached {
			return entry.ok
		}
		return p.runProbe(proxyURL)
	}
	done := make(chan struct{})
	p.inflight[proxyURL] = done
	p.mu.Unlock()

	ok := p.runProbe(proxyURL)

	p.mu.Lock()
	p.cache[proxyURL] = probeEntry{ok: ok, checkedAt: p.now()}
	delete(p.inflight, proxyURL)
	close(done)
	p.mu.Unlock()
	return ok
}

func (p *proxySelector) selectProxy(targetHost string) *url.URL {
	// Hard invariant: loopback targets NEVER traverse a proxy.
	if IsLoopbackHost(targetHost) {
		return nil
	}
	var lastProxy string
	hasDirect := false
	for _, raw := range p.cfg.ProxyFallbackChain {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if entry == DirectProxyAlias {
			hasDirect = true
			continue
		}
		lastProxy = entry
		if p.isHealthy(entry) {
			if u, err := url.Parse(entry); err == nil {
				return u
			}
		}
	}
	if hasDirect {
		return nil
	}
	if lastProxy != "" {
		if u, err := url.Parse(lastProxy); err == nil {
			return u
		}
	}
	return nil
}

// NewFallbackTransport builds an *http.Transport that probes the ordered proxy chain over TCP
// (with a thread-safe health cache) and falls back to direct when the chain ends with "direct".
func NewFallbackTransport(cfg ProxyConfig) *http.Transport {
	return newFallbackTransportWithClock(cfg, time.Now)
}

func newFallbackTransportWithClock(cfg ProxyConfig, now func() time.Time) *http.Transport {
	sel := newProxySelector(cfg, now)
	return &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if req == nil || req.URL == nil {
				return nil, nil
			}
			return sel.selectProxy(req.URL.Hostname()), nil
		},
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// NewHTTPClient builds an *http.Client backed by the fallback transport with the given request timeout.
func NewHTTPClient(cfg ProxyConfig, reqTimeout time.Duration) *http.Client {
	return &http.Client{Transport: NewFallbackTransport(cfg), Timeout: reqTimeout}
}
