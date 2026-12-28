package ingest_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dorokuma/nightwatch/internal/ingest"
)

func hmacHex(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestGitHubWebhook_VerifyAndParseWorkflowJobAndSuccessResolve(t *testing.T) {
	key := "gh_fixture_123"
	secret := key
	body := []byte(`{
		"action": "completed",
		"repository": {"full_name": "acme/api", "default_branch": "main"},
		"sender": {"login": "alice", "type": "User"},
		"workflow_job": {
			"id": 991,
			"name": "unit-tests",
			"head_branch": "feat/auth",
			"head_sha": "abcdef1234567",
			"conclusion": "failure",
			"html_url": "https://github.com/acme/api/actions/runs/991",
			"steps": [
				{"name": "Checkout", "number": 1, "conclusion": "success"},
				{"name": "Run make check", "number": 2, "conclusion": "failure"}
			]
		}
	}`)

	hdr := http.Header{}
	hdr.Set("X-GitHub-Event", "workflow_job")
	hdr.Set("X-GitHub-Delivery", "deliv-uuid-1")
	hdr.Set("X-Hub-Signature-256", "sha256="+hmacHex(secret, body))

	if err := ingest.VerifyGitHubSignature(secret, hdr, body); err != nil {
		t.Fatalf("expected valid github signature, got %v", err)
	}
	if err := ingest.VerifyGitHubSignature(secret, hdr, []byte(`{"tampered":true}`)); err == nil {
		t.Fatalf("expected tampered github body rejected")
	}

	parsed, err := ingest.ParseGitHubWebhook(hdr, body, "repo-1", "/repo")
	if err != nil || parsed.Action != ingest.WebhookActionTrigger {
		t.Fatalf("unexpected parse result: %+v err=%v", parsed, err)
	}
	if parsed.Event.Branch != "feat/auth" || !strings.Contains(parsed.Event.RawLog, `step #2 "Run make check"`) {
		t.Fatalf("expected failing step extracted, got %+v", parsed.Event)
	}

	// Verify conclusion=success produces auto-resolve stale signal
	okBody := []byte(`{"action":"completed","workflow_run":{"head_branch":"feat/auth","conclusion":"success"}}`)
	hdrOK := http.Header{}
	hdrOK.Set("X-GitHub-Event", "workflow_run")
	parsedOK, err := ingest.ParseGitHubWebhook(hdrOK, okBody, "repo-1", "/repo")
	if err != nil || parsedOK.Action != ingest.WebhookActionResolveStale || parsedOK.ResolveBranch != "feat/auth" {
		t.Fatalf("expected resolve_stale on workflow_run success, got %+v err=%v", parsedOK, err)
	}
}

func TestSentryWebhook_VerifyRawHexNoPrefix_AndParseTupleTagsFrames(t *testing.T) {
	key := "sentry_client_fixture"
	secret := key
	body := []byte(`{
		"action": "triggered",
		"data": {
			"triggered_rule": "Prod Panic Alert",
			"event": {
				"event_id": "e4874d664c3540c1",
				"title": "TypeError: empty refresh token",
				"release": "api@deadbeef1234",
				"web_url": "https://sentry.io/issues/42/",
				"tags": [["environment", "production"], ["branch", "main"]],
				"exception": {
					"values": [{
						"type": "TypeError",
						"value": "empty refresh token",
						"stacktrace": {
							"frames": [
								{"filename": "src/auth/token.py", "function": "parse_token", "lineno": 84, "context_line": "return json.loads(raw)", "in_app": true}
							]
						}
					}]
				}
			}
		}
	}`)

	now := time.Unix(1_700_000_500, 0)
	hdr := http.Header{}
	hdr.Set("Sentry-Hook-Resource", "event_alert")
	hdr.Set("Sentry-Hook-Timestamp", strconv.FormatInt(now.Unix()-10, 10))
	hdr.Set("Sentry-Hook-Signature", hmacHex(secret, body)) // Raw lowercase hex, NO sha256= prefix!

	if err := ingest.VerifySentrySignature(secret, hdr, body, now); err != nil {
		t.Fatalf("expected valid sentry signature, got %v", err)
	}

	parsed, err := ingest.ParseSentryWebhook(hdr, body, "repo-1", "/repo", "main")
	if err != nil || parsed.Action != ingest.WebhookActionTrigger {
		t.Fatalf("unexpected sentry parse: %+v err=%v", parsed, err)
	}
	if parsed.Event.CommitSHA != "deadbeef1234" || parsed.Event.ExceptionType != "TypeError" || !strings.Contains(parsed.Event.RawLog, "src/auth/token.py") {
		t.Fatalf("expected commit SHA, TypeError, and in_app frame extracted, got %+v", parsed.Event)
	}
}

func TestGitLabWebhook_FiltersAllowFailureAndInfraFlakes(t *testing.T) {
	hdr := http.Header{}
	hdr.Set("X-Gitlab-Token", "gl_tok_abc")
	if err := ingest.VerifyGitLabToken("gl_tok_abc", hdr); err != nil {
		t.Fatalf("expected valid gitlab token: %v", err)
	}

	// allow_failure=true -> MUST be ignored!
	allowFail := []byte(`{"object_kind":"build","build_status":"failed","build_allow_failure":true,"ref":"main"}`)
	res1, err := ingest.ParseGitLabWebhook(hdr, allowFail, "r1", "/r")
	if err != nil || res1.Action != ingest.WebhookActionIgnore {
		t.Fatalf("expected allow_failure=true ignored, got %+v err=%v", res1, err)
	}

	// runner_system_failure -> infra flake ignored!
	infraFlake := []byte(`{"object_kind":"build","build_status":"failed","build_allow_failure":false,"build_failure_reason":"runner_system_failure","ref":"main"}`)
	res2, err := ingest.ParseGitLabWebhook(hdr, infraFlake, "r1", "/r")
	if err != nil || res2.Action != ingest.WebhookActionIgnore {
		t.Fatalf("expected runner_system_failure ignored, got %+v err=%v", res2, err)
	}

	// Genuine script_failure -> triggered!
	realFail := []byte(`{"object_kind":"build","build_id":77,"build_name":"test","build_stage":"verify","build_status":"failed","build_allow_failure":false,"build_failure_reason":"script_failure","ref":"main","sha":"1234567890"}`)
	res3, err := ingest.ParseGitLabWebhook(hdr, realFail, "r1", "/r")
	if err != nil || res3.Action != ingest.WebhookActionTrigger || res3.Event.CommitSHA != "1234567890" {
		t.Fatalf("expected genuine gitlab script_failure triggered, got %+v err=%v", res3, err)
	}
}
