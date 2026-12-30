package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/dorokuma/nightwatch/internal/config"
	"github.com/dorokuma/nightwatch/internal/gate"
	"github.com/dorokuma/nightwatch/internal/netutil"
)

// HealthReport captures one post-deploy or post-rollback health probe / soak result.
type HealthReport struct {
	Passed         bool   `json:"passed"`
	ProbeKind      string `json:"probe_kind"`
	HTTPStatus     int    `json:"http_status,omitempty"`
	CommandExit    int    `json:"command_exit,omitempty"`
	OutputExcerpt  string `json:"output_excerpt,omitempty"`
	SoakElapsedSec int    `json:"soak_elapsed_sec,omitempty"`
	SoakChecks     int    `json:"soak_checks,omitempty"`
	FailureReason  string `json:"failure_reason,omitempty"`
}

// MarshalHealthReport serializes HealthReport to JSON.
func MarshalHealthReport(r HealthReport) string {
	b, _ := json.Marshal(r)
	return string(b)
}

// RunHealthProbe executes the configured HTTP and/or command health probe once (Fail-Closed).
func RunHealthProbe(ctx context.Context, hc config.HealthcheckConfig, proxyCfg netutil.ProxyConfig, expectedVersion string, secrets []string) HealthReport {
	httpURL := strings.TrimSpace(hc.HTTPURL)
	probeCmd := strings.TrimSpace(hc.ProbeCmd)
	if httpURL == "" && probeCmd == "" {
		return HealthReport{
			Passed:        false,
			ProbeKind:     "none",
			FailureReason: "no healthcheck.http_url or healthcheck.probe_cmd configured (fail-closed)",
		}
	}
	timeout := time.Duration(hc.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	pCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var kinds []string
	var rep HealthReport
	if httpURL != "" {
		kinds = append(kinds, "http")
		expect := hc.ExpectStatus
		if expect <= 0 {
			expect = http.StatusOK
		}
		cli := netutil.NewHTTPClient(proxyCfg, timeout)
		req, err := http.NewRequestWithContext(pCtx, http.MethodGet, httpURL, nil)
		if err != nil {
			rep.ProbeKind = strings.Join(kinds, "+")
			rep.FailureReason = "build health HTTP request: " + err.Error()
			return rep
		}
		resp, err := cli.Do(req)
		if err != nil {
			rep.ProbeKind = strings.Join(kinds, "+")
			rep.FailureReason = "health HTTP probe failed: " + gate.ScrubSecrets(err.Error(), secrets)
			return rep
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		rep.HTTPStatus = resp.StatusCode
		rep.OutputExcerpt = gate.ScrubSecrets(strings.TrimSpace(string(body)), secrets)
		if resp.StatusCode != expect {
			rep.ProbeKind = strings.Join(kinds, "+")
			rep.FailureReason = fmt.Sprintf("health HTTP status %d != expected %d", resp.StatusCode, expect)
			return rep
		}
	}

	if probeCmd != "" {
		kinds = append(kinds, "cmd")
		cmd := exec.CommandContext(pCtx, "/bin/sh", "-c", probeCmd)
		cmd.Env = deployCommandEnv(os.Environ(), expectedVersion, secrets)
		out, err := cmd.CombinedOutput()
		scrubbed := gate.ScrubSecrets(strings.TrimSpace(string(out)), secrets)
		if len(scrubbed) > 1000 {
			scrubbed = scrubbed[len(scrubbed)-1000:]
		}
		if rep.OutputExcerpt != "" && scrubbed != "" {
			rep.OutputExcerpt += "\n" + scrubbed
		} else if scrubbed != "" {
			rep.OutputExcerpt = scrubbed
		}
		if err != nil {
			code := -1
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
			rep.CommandExit = code
			rep.ProbeKind = strings.Join(kinds, "+")
			rep.FailureReason = fmt.Sprintf("health probe_cmd failed (exit=%d): %s", code, scrubbed)
			return rep
		}
	}

	rep.Passed = true
	rep.ProbeKind = strings.Join(kinds, "+")
	return rep
}

// RunSoakCheck runs an immediate health probe followed by periodic stability checks over the soak window.
// Any failure immediately terminates soaking so the deployer can roll back within seconds.
func RunSoakCheck(ctx context.Context, hc config.HealthcheckConfig, deploySoakSec int, proxyCfg netutil.ProxyConfig, expectedVersion string, secrets []string) HealthReport {
	start := time.Now()
	first := RunHealthProbe(ctx, hc, proxyCfg, expectedVersion, secrets)
	first.SoakChecks = 1
	if !first.Passed {
		first.SoakElapsedSec = int(time.Since(start).Seconds())
		return first
	}
	soakSec := hc.SoakSec
	if deploySoakSec > soakSec {
		soakSec = deploySoakSec
	}
	if soakSec <= 0 {
		return first
	}
	interval := time.Duration(hc.IntervalSec) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := start.Add(time.Duration(soakSec) * time.Second)
	checks := 1
	last := first
	for time.Now().Before(deadline) {
		remaining := time.Until(deadline)
		wait := interval
		if remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			last.Passed = false
			last.SoakChecks = checks
			last.SoakElapsedSec = int(time.Since(start).Seconds())
			last.FailureReason = "soak interrupted: " + ctx.Err().Error()
			return last
		case <-timer.C:
		}
		checks++
		rep := RunHealthProbe(ctx, hc, proxyCfg, expectedVersion, secrets)
		rep.SoakChecks = checks
		rep.SoakElapsedSec = int(time.Since(start).Seconds())
		if !rep.Passed {
			return rep
		}
		last = rep
	}
	last.SoakChecks = checks
	last.SoakElapsedSec = int(time.Since(start).Seconds())
	return last
}

// deployCommandEnv strips host credential/token/secret env vars (least privilege) and
// guarantees XDG_RUNTIME_DIR=/run/user/0 (when present), LOUPE_REQUIRE_HERDR_APP=1,
// and NIGHTWATCH_EXPECTED_VERSION for pilot installers and health probes.
func deployCommandEnv(base []string, expectedVersion string, secrets []string) []string {
	redactValues := make(map[string]bool, len(secrets))
	for _, s := range secrets {
		if t := strings.TrimSpace(s); len(t) >= 6 {
			redactValues[t] = true
		}
	}
	hasXDG := false
	hasLoupeReq := false
	out := make([]string, 0, len(base)+4)
	for _, kv := range base {
		idx := strings.IndexByte(kv, '=')
		if idx < 0 {
			continue
		}
		key := kv[:idx]
		upper := strings.ToUpper(key)
		val := strings.TrimSpace(kv[idx+1:])
		if upper == "NIGHTWATCH_EXPECTED_VERSION" ||
			redactValues[val] ||
			strings.HasPrefix(upper, "GH_") || strings.HasPrefix(upper, "GITHUB_") || strings.HasPrefix(upper, "SSH_") ||
			upper == "GIT_ASKPASS" ||
			strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") ||
			strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "API_KEY") ||
			strings.HasSuffix(upper, "_PAT") || upper == "PAT" {
			continue
		}
		if upper == "XDG_RUNTIME_DIR" && val != "" {
			hasXDG = true
		}
		if upper == "LOUPE_REQUIRE_HERDR_APP" {
			hasLoupeReq = true
		}
		out = append(out, kv)
	}
	if !hasXDG {
		if st, err := os.Stat("/run/user/0"); err == nil && st.IsDir() {
			out = append(out, "XDG_RUNTIME_DIR=/run/user/0")
		}
	}
	if !hasLoupeReq {
		out = append(out, "LOUPE_REQUIRE_HERDR_APP=1")
	}
	if strings.TrimSpace(expectedVersion) != "" {
		out = append(out, "NIGHTWATCH_EXPECTED_VERSION="+strings.TrimSpace(expectedVersion))
	}
	return out
}
