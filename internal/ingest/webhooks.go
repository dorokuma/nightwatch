package ingest

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type WebhookAction string

const (
	WebhookActionTrigger      WebhookAction = "trigger"
	WebhookActionResolveStale WebhookAction = "resolve_stale"
	WebhookActionIgnore       WebhookAction = "ignore"
)

type WebhookParseResult struct {
	Provider        string
	Action          WebhookAction
	DeliveryID      string
	Event           TriggerEvent
	ResolveBranch   string
	ResolveRepoName string
	IgnoreReason    string
	// RepoFullName carries the payload repository full name (GitHub repository.full_name /
	// GitLab project.path_with_namespace) so multi-repo routing never misattributes a webhook.
	RepoFullName string
}

// VerifyGitHubSignature validates `X-Hub-Signature-256: sha256=<hex>` directly over the raw request body bytes.
func VerifyGitHubSignature(secret string, headers http.Header, rawBody []byte) error {
	if strings.TrimSpace(secret) == "" {
		return errors.New("github webhook secret is not configured (fail-closed)")
	}
	sig := strings.TrimSpace(headers.Get("X-Hub-Signature-256"))
	if !strings.HasPrefix(sig, "sha256=") {
		return errors.New("missing or malformed X-Hub-Signature-256 header")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(rawBody)
	expected := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(expected)) {
		return errors.New("github X-Hub-Signature-256 mismatch")
	}
	return nil
}

// ParseGitHubWebhook natively translates GitHub Actions (`workflow_run`, `workflow_job`, `check_run`)
// and PR review (`pull_request_review`) payloads without requiring external glue scripts.
func ParseGitHubWebhook(headers http.Header, rawBody []byte, defaultRepoID, repoRoot string) (WebhookParseResult, error) {
	eventName := strings.TrimSpace(headers.Get("X-GitHub-Event"))
	deliveryID := strings.TrimSpace(headers.Get("X-GitHub-Delivery"))
	res := WebhookParseResult{Provider: "github", DeliveryID: deliveryID}

	if eventName == "ping" {
		res.Action = WebhookActionIgnore
		res.IgnoreReason = "github ping event"
		return res, nil
	}

	var payload struct {
		Action     string `json:"action"`
		Repository struct {
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
		Sender struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"sender"`
		WorkflowRun *struct {
			ID           int64  `json:"id"`
			Name         string `json:"name"`
			Path         string `json:"path"`
			HeadBranch   string `json:"head_branch"`
			HeadSHA      string `json:"head_sha"`
			DisplayTitle string `json:"display_title"`
			Conclusion   string `json:"conclusion"`
			HTMLURL      string `json:"html_url"`
			HeadCommit   struct {
				Message string `json:"message"`
			} `json:"head_commit"`
			Actor struct {
				Login string `json:"login"`
			} `json:"actor"`
			TriggeringActor struct {
				Login string `json:"login"`
			} `json:"triggering_actor"`
			PullRequests []struct {
				Number int `json:"number"`
				Head   struct {
					Ref string `json:"ref"`
				} `json:"head"`
			} `json:"pull_requests"`
		} `json:"workflow_run"`
		WorkflowJob *struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			HeadBranch string `json:"head_branch"`
			HeadSHA    string `json:"head_sha"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			Steps      []struct {
				Name       string `json:"name"`
				Number     int    `json:"number"`
				Conclusion string `json:"conclusion"`
			} `json:"steps"`
		} `json:"workflow_job"`
		CheckRun *struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			HeadSHA    string `json:"head_sha"`
			Conclusion string `json:"conclusion"`
			HTMLURL    string `json:"html_url"`
			Output     struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
				Text    string `json:"text"`
			} `json:"output"`
			CheckSuite struct {
				HeadBranch string `json:"head_branch"`
			} `json:"check_suite"`
			PullRequests []struct {
				Number int `json:"number"`
				Head   struct {
					Ref string `json:"ref"`
				} `json:"head"`
			} `json:"pull_requests"`
		} `json:"check_run"`
		Review *struct {
			State string `json:"state"`
			Body  string `json:"body"`
			User  struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"user"`
		} `json:"review"`
		PullRequest *struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
			Head   struct {
				Ref string `json:"ref"`
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
	}

	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return res, fmt.Errorf("parse github webhook JSON: %w", err)
	}
	res.RepoFullName = strings.TrimSpace(payload.Repository.FullName)

	actor := payload.Sender.Login
	if payload.Sender.Type == "Bot" && actor != "" && !strings.HasSuffix(strings.ToLower(actor), "[bot]") {
		actor += "[bot]"
	}

	switch eventName {
	case "workflow_run":
		if payload.WorkflowRun == nil || payload.Action != "completed" {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "workflow_run not completed"
			return res, nil
		}
		wr := payload.WorkflowRun
		branch := wr.HeadBranch
		prNum := 0
		if len(wr.PullRequests) > 0 {
			prNum = wr.PullRequests[0].Number
			if branch == "" {
				branch = wr.PullRequests[0].Head.Ref
			}
		}
		if wr.Conclusion == "success" {
			res.Action = WebhookActionResolveStale
			res.ResolveBranch = branch
			res.ResolveRepoName = payload.Repository.FullName
			return res, nil
		}
		if wr.Conclusion != "failure" && wr.Conclusion != "timed_out" {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "workflow_run conclusion=" + wr.Conclusion
			return res, nil
		}
		if wr.TriggeringActor.Login != "" {
			actor = wr.TriggeringActor.Login
		} else if wr.Actor.Login != "" {
			actor = wr.Actor.Login
		}
		res.Action = WebhookActionTrigger
		res.Event = TriggerEvent{
			EventID:       firstNonEmpty(deliveryID, fmt.Sprintf("gh_wr_%d", wr.ID)),
			SourceKind:    "ci_failure",
			RepoID:        defaultRepoID,
			RepoRoot:      repoRoot,
			Branch:        firstNonEmpty(branch, payload.Repository.DefaultBranch),
			CommitSHA:     wr.HeadSHA,
			PRNumber:      prNum,
			Actor:         actor,
			CommitMessage: wr.HeadCommit.Message,
			Title:         fmt.Sprintf("GitHub Workflow %q failed (%s)", wr.Name, wr.DisplayTitle),
			ExceptionType: "github.workflow_run." + wr.Conclusion,
			RawLog:        fmt.Sprintf("Workflow: %s (%s)\nConclusion: %s\nURL: %s\nTitle: %s", wr.Name, wr.Path, wr.Conclusion, wr.HTMLURL, wr.DisplayTitle),
		}
		return res, nil

	case "workflow_job":
		if payload.WorkflowJob == nil || payload.Action != "completed" {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "workflow_job not completed"
			return res, nil
		}
		wj := payload.WorkflowJob
		if wj.Conclusion == "success" {
			res.Action = WebhookActionResolveStale
			res.ResolveBranch = wj.HeadBranch
			res.ResolveRepoName = payload.Repository.FullName
			return res, nil
		}
		if wj.Conclusion != "failure" && wj.Conclusion != "timed_out" {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "workflow_job conclusion=" + wj.Conclusion
			return res, nil
		}
		var failedSteps []string
		for _, st := range wj.Steps {
			if st.Conclusion == "failure" || st.Conclusion == "timed_out" {
				failedSteps = append(failedSteps, fmt.Sprintf("step #%d %q (%s)", st.Number, st.Name, st.Conclusion))
			}
		}
		res.Action = WebhookActionTrigger
		res.Event = TriggerEvent{
			EventID:       firstNonEmpty(deliveryID, fmt.Sprintf("gh_wj_%d", wj.ID)),
			SourceKind:    "ci_failure",
			RepoID:        defaultRepoID,
			RepoRoot:      repoRoot,
			Branch:        firstNonEmpty(wj.HeadBranch, payload.Repository.DefaultBranch),
			CommitSHA:     wj.HeadSHA,
			Actor:         actor,
			Title:         fmt.Sprintf("GitHub Job %q failed", wj.Name),
			ExceptionType: "github.workflow_job." + wj.Conclusion,
			RawLog:        fmt.Sprintf("Job: %s\nFailed Steps: %s\nURL: %s", wj.Name, strings.Join(failedSteps, ", "), wj.HTMLURL),
		}
		return res, nil

	case "check_run":
		if payload.CheckRun == nil || payload.Action != "completed" {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "check_run not completed"
			return res, nil
		}
		cr := payload.CheckRun
		branch := cr.CheckSuite.HeadBranch
		prNum := 0
		if len(cr.PullRequests) > 0 {
			prNum = cr.PullRequests[0].Number
			if branch == "" {
				branch = cr.PullRequests[0].Head.Ref
			}
		}
		if cr.Conclusion == "success" {
			res.Action = WebhookActionResolveStale
			res.ResolveBranch = branch
			res.ResolveRepoName = payload.Repository.FullName
			return res, nil
		}
		if cr.Conclusion != "failure" && cr.Conclusion != "timed_out" {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "check_run conclusion=" + cr.Conclusion
			return res, nil
		}
		// Note: Do not mistakenly drop check_run purely because sender is github-actions; leave commit/actor checks to L2/L3/L4.
		if strings.EqualFold(payload.Sender.Login, "github-actions[bot]") {
			actor = ""
		}
		rawLog := strings.TrimSpace(strings.Join([]string{cr.Output.Title, cr.Output.Summary, cr.Output.Text, "URL: " + cr.HTMLURL}, "\n"))
		res.Action = WebhookActionTrigger
		res.Event = TriggerEvent{
			EventID:       firstNonEmpty(deliveryID, fmt.Sprintf("gh_cr_%d", cr.ID)),
			SourceKind:    "ci_failure",
			RepoID:        defaultRepoID,
			RepoRoot:      repoRoot,
			Branch:        firstNonEmpty(branch, payload.Repository.DefaultBranch),
			CommitSHA:     cr.HeadSHA,
			PRNumber:      prNum,
			Actor:         actor,
			Title:         fmt.Sprintf("GitHub Check %q failed", cr.Name),
			ExceptionType: "github.check_run." + cr.Conclusion,
			RawLog:        rawLog,
		}
		return res, nil

	case "pull_request_review":
		if payload.Review == nil || payload.PullRequest == nil || payload.Action != "submitted" || !strings.EqualFold(payload.Review.State, "changes_requested") {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "pull_request_review not changes_requested"
			return res, nil
		}
		revActor := payload.Review.User.Login
		if payload.Review.User.Type == "Bot" && revActor != "" && !strings.HasSuffix(strings.ToLower(revActor), "[bot]") {
			revActor += "[bot]"
		}
		res.Action = WebhookActionTrigger
		res.Event = TriggerEvent{
			EventID:       firstNonEmpty(deliveryID, fmt.Sprintf("gh_prrev_%d", payload.PullRequest.Number)),
			SourceKind:    "pr_review",
			RepoID:        defaultRepoID,
			RepoRoot:      repoRoot,
			Branch:        payload.PullRequest.Head.Ref,
			CommitSHA:     payload.PullRequest.Head.SHA,
			PRNumber:      payload.PullRequest.Number,
			Actor:         revActor,
			Title:         fmt.Sprintf("PR #%d changes requested: %s", payload.PullRequest.Number, payload.PullRequest.Title),
			ExceptionType: "github.pr.changes_requested",
			RawLog:        payload.Review.Body,
		}
		return res, nil

	default:
		res.Action = WebhookActionIgnore
		res.IgnoreReason = "unsupported github event " + eventName
		return res, nil
	}
}

// VerifySentrySignature validates `Sentry-Hook-Signature` (raw lowercase hex HMAC-SHA256, NO sha256= prefix)
// and enforces a +/- 300s replay window when `Sentry-Hook-Timestamp` is supplied.
func VerifySentrySignature(clientSecret string, headers http.Header, rawBody []byte, now time.Time) error {
	if strings.TrimSpace(clientSecret) == "" {
		return errors.New("sentry client secret is not configured (fail-closed)")
	}
	sig := strings.TrimSpace(headers.Get("Sentry-Hook-Signature"))
	if sig == "" {
		return errors.New("missing Sentry-Hook-Signature header")
	}
	tsStr := strings.TrimSpace(headers.Get("Sentry-Hook-Timestamp"))
	if tsStr == "" {
		return errors.New("missing Sentry-Hook-Timestamp header")
	}
	tsSec, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return errors.New("invalid Sentry-Hook-Timestamp header")
	}
	skew := now.Unix() - tsSec
	if skew < -300 || skew > 300 {
		return fmt.Errorf("sentry webhook timestamp outside 300s replay window (skew=%ds)", skew)
	}
	mac := hmac.New(sha256.New, []byte(clientSecret))
	mac.Write(rawBody)
	expected := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(expected)) {
		return errors.New("sentry Sentry-Hook-Signature mismatch")
	}
	return nil
}

// ParseSentryWebhook natively parses Sentry `event_alert`, `issue`, and `error` webhooks including
// tuple-array tags (`[["environment","production"]]`) and oldest-to-newest `in_app` stacktrace frames.
func ParseSentryWebhook(headers http.Header, rawBody []byte, defaultRepoID, repoRoot, defaultBranch string) (WebhookParseResult, error) {
	resource := strings.ToLower(strings.TrimSpace(headers.Get("Sentry-Hook-Resource")))
	reqID := strings.TrimSpace(headers.Get("Request-ID"))
	res := WebhookParseResult{Provider: "sentry", DeliveryID: reqID}

	type sentryFrame struct {
		Filename    string `json:"filename"`
		AbsPath     string `json:"abs_path"`
		Function    string `json:"function"`
		LineNo      int    `json:"lineno"`
		ContextLine string `json:"context_line"`
		InApp       bool   `json:"in_app"`
	}
	type sentryEventObj struct {
		EventID   string          `json:"event_id"`
		Title     string          `json:"title"`
		Message   string          `json:"message"`
		Culprit   string          `json:"culprit"`
		Release   string          `json:"release"`
		WebURL    string          `json:"web_url"`
		Tags      json.RawMessage `json:"tags"`
		Exception struct {
			Values []struct {
				Type       string `json:"type"`
				Value      string `json:"value"`
				Stacktrace struct {
					Frames []sentryFrame `json:"frames"`
				} `json:"stacktrace"`
			} `json:"values"`
		} `json:"exception"`
	}

	var payload struct {
		Action string `json:"action"`
		Data   struct {
			TriggeredRule string          `json:"triggered_rule"`
			Event         *sentryEventObj `json:"event"`
			Error         *sentryEventObj `json:"error"`
			Issue         *struct {
				ID        string `json:"id"`
				ShortID   string `json:"shortId"`
				Title     string `json:"title"`
				Culprit   string `json:"culprit"`
				Permalink string `json:"permalink"`
				WebURL    string `json:"web_url"`
				Metadata  struct {
					Type  string `json:"type"`
					Value string `json:"value"`
				} `json:"metadata"`
			} `json:"issue"`
		} `json:"data"`
	}

	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return res, fmt.Errorf("parse sentry webhook JSON: %w", err)
	}

	if resource == "issue" && payload.Action == "resolved" {
		res.Action = WebhookActionResolveStale
		res.ResolveBranch = defaultBranch
		return res, nil
	}

	evObj := payload.Data.Event
	if evObj == nil {
		evObj = payload.Data.Error
	}

	if evObj != nil {
		var excType, excVal string
		var logBuf strings.Builder
		tags := parseSentryTags(evObj.Tags)
		if env := tags["environment"]; env != "" {
			fmt.Fprintf(&logBuf, "Environment: %s\n", env)
		}
		if evObj.WebURL != "" {
			fmt.Fprintf(&logBuf, "Sentry URL: %s\n", evObj.WebURL)
		}
		for _, ex := range evObj.Exception.Values {
			if excType == "" {
				excType = ex.Type
				excVal = ex.Value
			}
			fmt.Fprintf(&logBuf, "%s: %s\n", ex.Type, ex.Value)
			for _, f := range ex.Stacktrace.Frames {
				fp := firstNonEmpty(f.Filename, f.AbsPath)
				if fp == "" {
					continue
				}
				// Format in standard stack-frame shape so Nightwatch's multi-language Fingerprinter parses in_app frames cleanly
				fmt.Fprintf(&logBuf, "  File %q, line %d, in %s\n", fp, f.LineNo, firstNonEmpty(f.Function, "<anon>"))
				if strings.TrimSpace(f.ContextLine) != "" {
					fmt.Fprintf(&logBuf, "    %s\n", strings.TrimSpace(f.ContextLine))
				}
			}
		}
		if logBuf.Len() == 0 {
			logBuf.WriteString(firstNonEmpty(evObj.Message, evObj.Title, evObj.Culprit))
		}
		commitSHA := extractSHAFromRelease(firstNonEmpty(evObj.Release, tags["release"]))
		res.Action = WebhookActionTrigger
		res.Event = TriggerEvent{
			EventID:       firstNonEmpty(evObj.EventID, reqID),
			SourceKind:    "runtime_log",
			RepoID:        defaultRepoID,
			RepoRoot:      repoRoot,
			Branch:        firstNonEmpty(tags["branch"], defaultBranch),
			CommitSHA:     commitSHA,
			Title:         firstNonEmpty(evObj.Title, payload.Data.TriggeredRule, fmt.Sprintf("%s: %s", excType, excVal)),
			ExceptionType: firstNonEmpty(excType, "sentry.error"),
			RawLog:        logBuf.String(),
		}
		return res, nil
	}

	if payload.Data.Issue != nil && (payload.Action == "created" || payload.Action == "unresolved") {
		iss := payload.Data.Issue
		res.Action = WebhookActionTrigger
		res.Event = TriggerEvent{
			EventID:       firstNonEmpty(reqID, "sentry_issue_"+iss.ID),
			SourceKind:    "runtime_log",
			RepoID:        defaultRepoID,
			RepoRoot:      repoRoot,
			Branch:        defaultBranch,
			Title:         firstNonEmpty(iss.Title, iss.ShortID),
			ExceptionType: firstNonEmpty(iss.Metadata.Type, "sentry.issue"),
			RawLog:        fmt.Sprintf("%s: %s\nCulprit: %s\nURL: %s", iss.Metadata.Type, iss.Metadata.Value, iss.Culprit, firstNonEmpty(iss.Permalink, iss.WebURL)),
		}
		return res, nil
	}

	res.Action = WebhookActionIgnore
	res.IgnoreReason = fmt.Sprintf("sentry resource=%q action=%q ignored", resource, payload.Action)
	return res, nil
}

// VerifyGitLabToken compares `X-Gitlab-Token` against the configured token in constant time.
func VerifyGitLabToken(expectedToken string, headers http.Header) error {
	if strings.TrimSpace(expectedToken) == "" {
		return errors.New("gitlab webhook token is not configured (fail-closed)")
	}
	got := strings.TrimSpace(headers.Get("X-Gitlab-Token"))
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(expectedToken)) != 1 {
		return errors.New("gitlab X-Gitlab-Token mismatch")
	}
	return nil
}

// ParseGitLabWebhook natively parses GitLab CI `Job Hook` (`object_kind=build`) and `Pipeline Hook`.
func ParseGitLabWebhook(headers http.Header, rawBody []byte, defaultRepoID, repoRoot string) (WebhookParseResult, error) {
	deliveryID := firstNonEmpty(headers.Get("X-Gitlab-Event-UUID"), headers.Get("X-Gitlab-Webhook-UUID"))
	res := WebhookParseResult{Provider: "gitlab", DeliveryID: deliveryID}

	var payload struct {
		ObjectKind         string `json:"object_kind"`
		Ref                string `json:"ref"`
		Tag                bool   `json:"tag"`
		SHA                string `json:"sha"`
		BuildID            int64  `json:"build_id"`
		BuildName          string `json:"build_name"`
		BuildStage         string `json:"build_stage"`
		BuildStatus        string `json:"build_status"`
		BuildAllowFailure  bool   `json:"build_allow_failure"`
		BuildFailureReason string `json:"build_failure_reason"`
		User               struct {
			Username string `json:"username"`
		} `json:"user"`
		Commit struct {
			ID      string `json:"id"`
			Message string `json:"message"`
			URL     string `json:"url"`
		} `json:"commit"`
		ObjectAttributes struct {
			ID     int64  `json:"id"`
			Ref    string `json:"ref"`
			Tag    bool   `json:"tag"`
			SHA    string `json:"sha"`
			Status string `json:"status"`
		} `json:"object_attributes"`
		Project struct {
			PathWithNamespace string `json:"path_with_namespace"`
		} `json:"project"`
		Builds []struct {
			Name         string `json:"name"`
			Stage        string `json:"stage"`
			Status       string `json:"status"`
			AllowFailure bool   `json:"allow_failure"`
		} `json:"builds"`
	}

	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return res, fmt.Errorf("parse gitlab webhook JSON: %w", err)
	}
	res.RepoFullName = strings.TrimSpace(payload.Project.PathWithNamespace)

	switch payload.ObjectKind {
	case "build":
		if payload.BuildStatus == "success" {
			res.Action = WebhookActionResolveStale
			res.ResolveBranch = payload.Ref
			return res, nil
		}
		if payload.BuildStatus != "failed" || payload.BuildAllowFailure {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = fmt.Sprintf("gitlab job status=%s allow_failure=%v", payload.BuildStatus, payload.BuildAllowFailure)
			return res, nil
		}
		if payload.BuildFailureReason == "runner_system_failure" || payload.BuildFailureReason == "stuck_or_timeout_failure" {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "gitlab infra-only flake: " + payload.BuildFailureReason
			return res, nil
		}
		res.Action = WebhookActionTrigger
		res.Event = TriggerEvent{
			EventID:       firstNonEmpty(deliveryID, fmt.Sprintf("gl_job_%d", payload.BuildID)),
			SourceKind:    "ci_failure",
			RepoID:        defaultRepoID,
			RepoRoot:      repoRoot,
			Branch:        payload.Ref,
			CommitSHA:     firstNonEmpty(payload.SHA, payload.Commit.ID),
			Actor:         payload.User.Username,
			CommitMessage: payload.Commit.Message,
			Title:         fmt.Sprintf("GitLab Job %q (%s) failed", payload.BuildName, payload.BuildStage),
			ExceptionType: "gitlab.job." + firstNonEmpty(payload.BuildFailureReason, "failed"),
			RawLog:        fmt.Sprintf("GitLab Job: %s (stage=%s, reason=%s)\nCommit URL: %s", payload.BuildName, payload.BuildStage, payload.BuildFailureReason, payload.Commit.URL),
		}
		return res, nil

	case "pipeline":
		if payload.ObjectAttributes.Status == "success" {
			res.Action = WebhookActionResolveStale
			res.ResolveBranch = payload.ObjectAttributes.Ref
			return res, nil
		}
		if payload.ObjectAttributes.Status != "failed" {
			res.Action = WebhookActionIgnore
			res.IgnoreReason = "gitlab pipeline status=" + payload.ObjectAttributes.Status
			return res, nil
		}
		var failedJobs []string
		for _, b := range payload.Builds {
			if b.Status == "failed" && !b.AllowFailure {
				failedJobs = append(failedJobs, fmt.Sprintf("%s/%s", b.Stage, b.Name))
			}
		}
		res.Action = WebhookActionTrigger
		res.Event = TriggerEvent{
			EventID:       firstNonEmpty(deliveryID, fmt.Sprintf("gl_pipe_%d", payload.ObjectAttributes.ID)),
			SourceKind:    "ci_failure",
			RepoID:        defaultRepoID,
			RepoRoot:      repoRoot,
			Branch:        payload.ObjectAttributes.Ref,
			CommitSHA:     firstNonEmpty(payload.ObjectAttributes.SHA, payload.Commit.ID),
			Actor:         payload.User.Username,
			CommitMessage: payload.Commit.Message,
			Title:         fmt.Sprintf("GitLab Pipeline #%d failed", payload.ObjectAttributes.ID),
			ExceptionType: "gitlab.pipeline.failed",
			RawLog:        fmt.Sprintf("Pipeline #%d failed jobs: %s\nCommit: %s", payload.ObjectAttributes.ID, strings.Join(failedJobs, ", "), payload.Commit.URL),
		}
		return res, nil

	default:
		res.Action = WebhookActionIgnore
		res.IgnoreReason = "unsupported gitlab object_kind " + payload.ObjectKind
		return res, nil
	}
}

func parseSentryTags(raw json.RawMessage) map[string]string {
	out := make(map[string]string)
	if len(raw) == 0 {
		return out
	}
	var pairs [][]string
	if json.Unmarshal(raw, &pairs) == nil {
		for _, p := range pairs {
			if len(p) >= 2 {
				out[strings.ToLower(p[0])] = p[1]
			}
		}
		return out
	}
	var obj map[string]string
	if json.Unmarshal(raw, &obj) == nil {
		for k, v := range obj {
			out[strings.ToLower(k)] = v
		}
	}
	return out
}

func extractSHAFromRelease(rel string) string {
	rel = strings.TrimSpace(rel)
	if rel == "" {
		return ""
	}
	if at := strings.LastIndexByte(rel, '@'); at >= 0 {
		rel = rel[at+1:]
	}
	if len(rel) >= 7 && len(rel) <= 40 {
		for _, r := range rel {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return ""
			}
		}
		return strings.ToLower(rel)
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
