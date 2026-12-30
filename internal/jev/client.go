package jev

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultBaseURL   = "http://127.0.0.1:3425/v1"
	DefaultModel     = "group/classifier"
	DefaultAuthKey   = "magpie"
	DefaultUserAgent = "jev/1.0"
	MaxResponseBytes = 4 * 1024 * 1024
	MaxPayloadRunes  = 24000
	// Frozen jev-gate three-state thresholds (2026-10-06 constructive calibration).
	FieldMissingMax  = 0.35
	FieldPresentMin  = 0.80
	GateClearMax     = 0.35
	GateFlagMin      = 0.80
	TriageNormalMin  = 0.95
	TriageAnomalyMin = 0.80
	DefaultTimeout   = 20 * time.Second
)

// Client is the host-only direct jev_check client reproducing the frozen jev-gate wire protocol:
// POST {BaseURL}/systemone with {model, state, questions} (noul/choice types), no 3xx redirects,
// 4 MiB response cap, strict [0,1] probability validation, and graceful degradation on error.
// It is NEVER passed into the sandbox and never exposes 127.0.0.1:3425 to untrusted code.
type Client struct {
	BaseURL    string
	Model      string
	AuthKey    string
	HTTPClient *http.Client
}

// NewClient constructs a host-side jev_check client with no-redirect enforcement.
func NewClient(baseURL, authKey string) *Client {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultBaseURL
	}
	if strings.TrimSpace(authKey) == "" {
		authKey = DefaultAuthKey
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Model:   DefaultModel,
		AuthKey: authKey,
		HTTPClient: &http.Client{
			Timeout: DefaultTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Verdict is the frozen three-state classifier outcome.
type Verdict string

const (
	VerdictNormal    Verdict = "normal_delivery"
	VerdictAnomaly   Verdict = "anomaly"
	VerdictUncertain Verdict = "UNCERTAIN"
)

// Result is one advisory classifier check outcome. Degraded=true means transport/schema
// failure; it never blocks the pipeline and never claims a clean scan.
type Result struct {
	Task          string             `json:"task"`
	Probability   float64            `json:"probability"`
	Verdict       Verdict            `json:"verdict"`
	Flagged       []string           `json:"flagged,omitempty"`
	Uncertain     []string           `json:"uncertain,omitempty"`
	Degraded      bool               `json:"degraded"`
	DegradeReason string             `json:"degrade_reason,omitempty"`
	Advisory      bool               `json:"advisory"`
	Labels        map[string]float64 `json:"labels,omitempty"`
}

type TriageInput struct {
	Payload string
}

type ContractLintInput struct {
	Role    string
	Payload string
}

type DisagreementInput struct {
	ReportA string
	ReportB string
}

type GateScanInput struct {
	PayloadWithFollowups string
}

func (c *Client) ReturnTriage(ctx context.Context, in TriageInput) Result {
	questions := map[string]any{
		"states_conclusion": map[string]any{
			"type":     "noul",
			"question": "Does the report state a clear conclusion?",
		},
		"kind": map[string]any{
			"type":     "choice",
			"question": "Classify the delivery outcome of this subagent return.",
			"criteria": []map[string]string{
				{"label": "normal_delivery", "description": "Complete normal delivery"},
				{"label": "evidence_incomplete", "description": "Missing required evidence"},
				{"label": "empty_return", "description": "Empty or missing return"},
				{"label": "provider_error", "description": "Upstream model or provider error"},
				{"label": "exec_timeout", "description": "Execution timeout"},
				{"label": "refusal", "description": "Refusal to perform task"},
				{"label": "truncated", "description": "Truncated output"},
			},
		},
	}
	answers, res := c.callSystemOne(ctx, "return_triage", in.Payload, questions)
	if res.Degraded {
		return res
	}
	res.Labels = make(map[string]float64)
	if p, ok := extractProb(answers["states_conclusion"]); ok {
		res.Labels["states_conclusion"] = p
	}
	choiceLabel, choiceP, choiceProbs, ok := extractChoice(answers["kind"])
	if !ok {
		return degraded("return_triage", "invalid or missing choice answer for kind")
	}
	for k, v := range choiceProbs {
		res.Labels["kind:"+k] = v
	}
	res.Probability = choiceP
	switch {
	case choiceLabel == "normal_delivery" && choiceP >= TriageNormalMin:
		res.Verdict = VerdictNormal
	case choiceLabel != "normal_delivery" && choiceP >= TriageAnomalyMin:
		res.Verdict = VerdictAnomaly
		res.Flagged = []string{choiceLabel}
	default:
		res.Verdict = VerdictUncertain
		res.Uncertain = []string{choiceLabel}
	}
	return res
}

func (c *Client) ContractLint(ctx context.Context, in ContractLintInput) Result {
	role := strings.ToLower(strings.TrimSpace(in.Role))
	fields := contractFieldsForRole(role)
	if len(fields) == 0 {
		return degraded("contract_lint", "contract_lint requires role in worker|reviewer|oracle|verifier|researcher")
	}
	questions := make(map[string]any, len(fields))
	for _, f := range fields {
		questions[f] = map[string]any{
			"type":     "noul",
			"question": "Does the report satisfy contract field " + f + "?",
		}
	}
	answers, res := c.callSystemOne(ctx, "contract_lint", in.Payload, questions)
	if res.Degraded {
		return res
	}
	res.Labels = make(map[string]float64, len(fields))
	minP := 1.0
	for _, f := range fields {
		p, ok := extractProb(answers[f])
		if !ok {
			return degraded("contract_lint", "missing or invalid probability for "+f)
		}
		res.Labels[f] = p
		if p < minP {
			minP = p
		}
		switch {
		case p < FieldMissingMax:
			res.Flagged = append(res.Flagged, f)
		case p < FieldPresentMin:
			res.Uncertain = append(res.Uncertain, f)
		}
	}
	res.Probability = minP
	switch {
	case len(res.Flagged) > 0:
		res.Verdict = VerdictAnomaly
	case len(res.Uncertain) > 0:
		res.Verdict = VerdictUncertain
	default:
		res.Verdict = VerdictNormal
	}
	return res
}

func (c *Client) Disagreement(ctx context.Context, in DisagreementInput) Result {
	questions := map[string]any{
		"has_material_disagreement": map[string]any{
			"type":     "noul",
			"question": "Do the two review reports have a material disagreement?",
		},
		"same_finding_set": map[string]any{
			"type":     "noul",
			"question": "Do both reports identify substantially the same finding set?",
		},
	}
	payload := truncateRunes(in.ReportA) + "\n---\n" + truncateRunes(in.ReportB)
	answers, res := c.callSystemOne(ctx, "disagreement", payload, questions)
	if res.Degraded {
		return res
	}
	pMat, ok := extractProb(answers["has_material_disagreement"])
	if !ok {
		return degraded("disagreement", "invalid probability for has_material_disagreement")
	}
	res.Labels = map[string]float64{"has_material_disagreement": pMat}
	if pSame, ok := extractProb(answers["same_finding_set"]); ok {
		res.Labels["same_finding_set"] = pSame
	}
	res.Probability = pMat
	switch {
	case pMat >= GateFlagMin:
		res.Verdict = VerdictAnomaly
		res.Flagged = []string{"has_material_disagreement"}
	case pMat >= GateClearMax:
		res.Verdict = VerdictUncertain
		res.Uncertain = []string{"has_material_disagreement"}
	default:
		res.Verdict = VerdictNormal
	}
	return res
}

func (c *Client) GateScan(ctx context.Context, in GateScanInput) Result {
	payload := strings.TrimSpace(in.PayloadWithFollowups)
	if payload == "" {
		return degraded("gate_scan", "gate_scan requires payload with follow-up list")
	}
	gateIDs := []string{
		"g1_evidence_missing_fields",
		"g1_criterion_not_executed",
		"g2_unresolved_must_fix",
		"g3_unresolved_fatal_doubt",
		"g4_leftovers_unrecorded",
	}
	questions := make(map[string]any, len(gateIDs))
	for _, id := range gateIDs {
		questions[id] = map[string]any{
			"type":     "noul",
			"question": "Is gate failure condition " + id + " present?",
		}
	}
	answers, res := c.callSystemOne(ctx, "gate_scan", payload, questions)
	if res.Degraded {
		return res
	}
	res.Labels = make(map[string]float64, len(gateIDs))
	maxP := 0.0
	for _, id := range gateIDs {
		p, ok := extractProb(answers[id])
		if !ok {
			return degraded("gate_scan", "missing or invalid probability for "+id)
		}
		res.Labels[id] = p
		if p > maxP {
			maxP = p
		}
		switch {
		case p >= GateFlagMin:
			res.Flagged = append(res.Flagged, id)
		case p >= GateClearMax:
			res.Uncertain = append(res.Uncertain, id)
		}
	}
	res.Probability = maxP
	switch {
	case len(res.Flagged) > 0:
		res.Verdict = VerdictAnomaly
	case len(res.Uncertain) > 0:
		res.Verdict = VerdictUncertain
	default:
		res.Verdict = VerdictNormal
	}
	return res
}

func contractFieldsForRole(role string) []string {
	switch role {
	case "reviewer":
		return []string{"has_verdict", "has_findings_with_location", "has_severity_levels", "has_concrete_advice"}
	case "oracle":
		return []string{"has_conclusion_first", "has_tiered_findings", "has_counter_questions"}
	case "verifier":
		return []string{"has_environment", "has_commands", "has_evidence_quadruple", "no_conclusion"}
	case "worker":
		return []string{"has_completed_list", "has_files_changed", "has_baseline_statement", "shows_verification_commands"}
	case "researcher":
		return []string{"has_sources", "has_summary"}
	default:
		return nil
	}
}

func degraded(task, reason string) Result {
	return Result{Task: task, Verdict: VerdictUncertain, Degraded: true, DegradeReason: reason, Advisory: true}
}

func truncateRunes(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= MaxPayloadRunes {
		return s
	}
	r := []rune(s)
	return string(r[:MaxPayloadRunes])
}

func (c *Client) callSystemOne(ctx context.Context, task, payload string, questions map[string]any) (map[string]any, Result) {
	if strings.TrimSpace(payload) == "" {
		return nil, degraded(task, "payload is empty; nothing to judge")
	}
	client := c.HTTPClient
	if client == nil {
		client = NewClient(c.BaseURL, c.AuthKey).HTTPClient
	}
	// Ensure no-redirect policy even if caller injected a custom *http.Client without CheckRedirect.
	if client.CheckRedirect == nil {
		clone := *client
		clone.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &clone
	}
	reqBody := map[string]any{
		"model":     c.modelOrDefault(),
		"state":     truncateRunes(payload),
		"questions": questions,
	}
	encoded, err := json.Marshal(reqBody)
	if err != nil {
		return nil, degraded(task, "encode request: "+err.Error())
	}
	endpoint := strings.TrimRight(c.BaseURL, "/") + "/systemone"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, degraded(task, "build request: "+err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", DefaultUserAgent)
	req.Header.Set("Authorization", "Bearer "+c.authKeyOrDefault())
	resp, err := client.Do(req)
	if err != nil {
		return nil, degraded(task, "upstream unavailable: "+err.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, degraded(task, fmt.Sprintf("redirect rejected (HTTP %d)", resp.StatusCode))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, degraded(task, fmt.Sprintf("upstream status %d", resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, degraded(task, "read response: "+err.Error())
	}
	if len(body) > MaxResponseBytes {
		return nil, degraded(task, "response exceeds 4 MiB limit")
	}
	answers, err := unwrapAnswers(body)
	if err != nil {
		return nil, degraded(task, "invalid response: "+err.Error())
	}
	return answers, Result{Task: task, Advisory: true}
}

func (c *Client) modelOrDefault() string {
	if strings.TrimSpace(c.Model) == "" {
		return DefaultModel
	}
	return c.Model
}

func (c *Client) authKeyOrDefault() string {
	if strings.TrimSpace(c.AuthKey) == "" {
		return DefaultAuthKey
	}
	return c.AuthKey
}

// unwrapAnswers supports top-level {answers}, single {result:{answers}}, and Cloudflare
// double envelope {result:{state:"Completed", result:{answers}}}.
func unwrapAnswers(body []byte) (map[string]any, error) {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, errors.New("non-JSON body")
	}
	cur := root
	for depth := 0; depth < 3; depth++ {
		if ans, ok := cur["answers"].(map[string]any); ok {
			return ans, nil
		}
		if next, ok := cur["result"].(map[string]any); ok {
			cur = next
			continue
		}
		break
	}
	return nil, errors.New("missing answers map")
}

func isValidProb(p float64) bool {
	return !math.IsNaN(p) && !math.IsInf(p, 0) && p >= 0 && p <= 1
}

func extractProb(raw any) (float64, bool) {
	switch typed := raw.(type) {
	case float64:
		return typed, isValidProb(typed)
	case map[string]any:
		for _, k := range []string{"probability", "noul"} {
			if f, ok := typed[k].(float64); ok {
				return f, isValidProb(f)
			}
		}
	}
	return 0, false
}

func extractChoice(raw any) (string, float64, map[string]float64, bool) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return "", 0, nil, false
	}
	label, ok := obj["choice"].(string)
	if !ok || strings.TrimSpace(label) == "" {
		return "", 0, nil, false
	}
	rawProbs, ok := obj["probabilities"].(map[string]any)
	if !ok {
		return "", 0, nil, false
	}
	probs := make(map[string]float64, len(rawProbs))
	for k, v := range rawProbs {
		f, ok := v.(float64)
		if !ok || !isValidProb(f) {
			return "", 0, nil, false
		}
		probs[k] = f
	}
	p, ok := probs[label]
	if !ok {
		return "", 0, nil, false
	}
	return label, p, probs, true
}
