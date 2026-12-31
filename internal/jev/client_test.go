package jev

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClient_SystemOneWireProtocolEnvelopesAndFrozenThresholds(t *testing.T) {
	var seenUA, seenAuth, seenPath string
	var seenReq map[string]any
	mode := "top"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA = r.Header.Get("User-Agent")
		seenAuth = r.Header.Get("Authorization")
		seenPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&seenReq)
		w.Header().Set("Content-Type", "application/json")

		switch mode {
		case "top":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "group/classifier",
				"answers": map[string]any{
					"states_conclusion": map[string]any{"probability": 0.92},
					"kind": map[string]any{
						"choice":        "normal_delivery",
						"probabilities": map[string]any{"normal_delivery": 0.97, "truncated": 0.01},
					},
				},
			})
		case "cf_double":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"state": "Completed",
					"result": map[string]any{
						"answers": map[string]any{
							"g1_evidence_missing_fields": 0.10,
							"g1_criterion_not_executed":  0.05,
							"g2_unresolved_must_fix":     0.88,
							"g3_unresolved_fatal_doubt":  0.12,
							"g4_leftovers_unrecorded":    0.50,
						},
					},
				},
			})
		case "bad_prob":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"has_material_disagreement": 1.42,
					"same_finding_set":          0.20,
				},
			})
		case "redirect":
			http.Redirect(w, r, "http://evil.example/systemone", http.StatusFound)
		case "ratelimit":
			w.WriteHeader(http.StatusTooManyRequests)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL+"/v1", "test-key")

	// 1. ReturnTriage top-level envelope + wire format verification.
	res := c.ReturnTriage(context.Background(), TriageInput{Payload: "All checks passed."})
	if res.Degraded || res.Verdict != VerdictNormal || !res.Advisory {
		t.Fatalf("expected normal_delivery advisory result, got %+v", res)
	}
	if seenPath != "/v1/systemone" || seenUA != DefaultUserAgent || seenAuth != "Bearer test-key" {
		t.Fatalf("unexpected headers/path: path=%q ua=%q auth=%q", seenPath, seenUA, seenAuth)
	}
	if seenReq["state"] == nil || seenReq["questions"] == nil || seenReq["model"] != DefaultModel {
		t.Fatalf("expected wire {model,state,questions}, got %+v", seenReq)
	}
	qs := seenReq["questions"].(map[string]any)
	assertInstructionsOnly := func(label string, questions map[string]any) {
		t.Helper()
		if len(questions) == 0 {
			t.Fatalf("%s: expected non-empty questions", label)
		}
		for key, raw := range questions {
			q, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("%s.%s: expected question object, got %T", label, key, raw)
			}
			if _, ok := q["question"]; ok {
				t.Fatalf("%s.%s: System One requires 'instructions', not 'question': %v", label, key, q)
			}
			if instr, ok := q["instructions"].(string); !ok || strings.TrimSpace(instr) == "" {
				t.Fatalf("%s.%s: missing non-empty 'instructions': %v", label, key, q)
			}
		}
	}
	assertInstructionsOnly("return_triage", qs)
	sc := qs["states_conclusion"].(map[string]any)
	if sc["type"] != "noul" {
		t.Fatalf("expected noul wire type (never bool), got %v", sc["type"])
	}
	kind := qs["kind"].(map[string]any)
	criteria, ok := kind["criteria"].(map[string]any)
	if !ok {
		t.Fatalf("kind.criteria must be a JSON object (map[string]any), got %T: %v", kind["criteria"], kind["criteria"])
	}
	for _, label := range []string{
		"normal_delivery", "evidence_incomplete", "empty_return", "provider_error",
		"exec_timeout", "refusal", "truncated",
	} {
		if desc, ok := criteria[label].(string); !ok || strings.TrimSpace(desc) == "" {
			t.Fatalf("kind.criteria missing description for %q: %v", label, criteria)
		}
	}
	if len(criteria) != 7 {
		t.Fatalf("kind.criteria must contain exactly 7 labels, got %d: %v", len(criteria), criteria)
	}

	// 2. GateScan Cloudflare double envelope: 0.88 flagged (>=0.80), 0.50 uncertain (0.35..0.80).
	mode = "cf_double"
	gs := c.GateScan(context.Background(), GateScanInput{PayloadWithFollowups: "evidence + followups"})
	if gs.Degraded || gs.Verdict != VerdictAnomaly {
		t.Fatalf("expected anomaly on g2=0.88, got %+v", gs)
	}
	if len(gs.Flagged) != 1 || gs.Flagged[0] != "g2_unresolved_must_fix" {
		t.Fatalf("expected g2_unresolved_must_fix flagged, got %v", gs.Flagged)
	}
	if len(gs.Uncertain) != 1 || gs.Uncertain[0] != "g4_leftovers_unrecorded" {
		t.Fatalf("expected g4_leftovers_unrecorded uncertain, got %v", gs.Uncertain)
	}
	assertInstructionsOnly("gate_scan", seenReq["questions"].(map[string]any))

	// 3. Out-of-range probability (>1.0) fails closed into Degraded=true.
	mode = "bad_prob"
	bad := c.Disagreement(context.Background(), DisagreementInput{ReportA: "A", ReportB: "B"})
	if !bad.Degraded || bad.Verdict != VerdictUncertain {
		t.Fatalf("expected degraded on probability >1.0, got %+v", bad)
	}
	assertInstructionsOnly("disagreement", seenReq["questions"].(map[string]any))

	// 3b. ContractLint also sends 'instructions' for every role field.
	mode = "cf_double"
	_ = c.ContractLint(context.Background(), ContractLintInput{Role: "reviewer", Payload: "review report"})
	assertInstructionsOnly("contract_lint", seenReq["questions"].(map[string]any))

	// 4. 3xx redirect rejected (never followed).
	mode = "redirect"
	redir := c.ReturnTriage(context.Background(), TriageInput{Payload: "ok"})
	if !redir.Degraded || !strings.Contains(redir.DegradeReason, "redirect") {
		t.Fatalf("expected redirect rejection degradation, got %+v", redir)
	}

	// 5. 429 rate-limit degrades gracefully without claiming normal_delivery.
	mode = "ratelimit"
	rl := c.ReturnTriage(context.Background(), TriageInput{Payload: "ok"})
	if !rl.Degraded || rl.Verdict == VerdictNormal {
		t.Fatalf("expected graceful degradation on 429, got %+v", rl)
	}

	// 6. Offline endpoint degrades gracefully.
	offline := NewClient("http://127.0.0.1:1/v1", "")
	offRes := offline.ContractLint(context.Background(), ContractLintInput{Role: "reviewer", Payload: "report"})
	if !offRes.Degraded || offRes.Verdict == VerdictNormal {
		t.Fatalf("expected graceful degradation on offline gateway, got %+v", offRes)
	}
}
