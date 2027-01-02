package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dorokuma/nightwatch/internal/delivery"
	"github.com/dorokuma/nightwatch/internal/store"
	"github.com/dorokuma/nightwatch/internal/visual"
	"github.com/dorokuma/nightwatch/internal/watcher"
)

// --- watcher.PRDiscoveryCallbacks implementation ---

func (s *Supervisor) OnPRDiscovered(ctx context.Context, pr watcher.DiscoveredPR) {
	nowMs := time.Now().UnixMilli()
	// "auto" stays empty here so UpsertPRWorkflow defaults to C until Phase 2B auto-tiering.
	gateTier := ""
	if repo, ok := s.cfg.RepoByID(pr.RepoID); ok {
		switch repo.Audit.GateTier {
		case "A", "B", "C":
			gateTier = repo.Audit.GateTier
		}
	}
	wf, drifted, err := s.store.UpsertPRWorkflow(store.PRWorkflow{
		RepoID:        pr.RepoID,
		PRNumber:      pr.PRNumber,
		RemoteRepo:    pr.RemoteRepo,
		PRTitle:       pr.PRTitle,
		PRAuthor:      pr.PRAuthor,
		PRAuthorAssoc: pr.PRAuthorAssoc,
		IsExternal:    pr.IsExternal,
		BaseBranch:    pr.BaseBranch,
		BaseSHA:       pr.BaseSHA,
		HeadBranch:    pr.HeadBranch,
		PRHeadSHA:     pr.HeadSHA,
		State:         store.PRStateDiscovered,
		GateTier:      gateTier,
	}, nowMs)
	if err != nil {
		return
	}
	if drifted {
		s.onPRHeadDrifted(ctx, wf)
		return
	}
	if wf.State == store.PRStateDiscovered && wf.TGThreadID == 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		s.ensurePRForumTopic(ctx, wf)
	}
}

func (s *Supervisor) OnPRClosedUpstream(_ context.Context, repoID string, prNumber int) {
	nowMs := time.Now().UnixMilli()
	wf, err := s.store.GetPRWorkflowByRepoPR(repoID, prNumber)
	if err != nil {
		return
	}
	// Only pre-ship open workflows may transition to CLOSED_UPSTREAM. Once a PR has entered
	// MERGING/RELEASING/DEPLOYING/DEPLOYED or post-ship BLOCKED, an upstream GitHub close
	// MUST NEVER overwrite it into terminal CLOSED_UPSTREAM, invalidate in-flight ship fencing,
	// or strip the operator's `pd` emergency rollback entry.
	canCloseUpstream := func(cur store.PRWorkflow) error {
		switch cur.State {
		case store.PRStateDiscovered,
			store.PRStatePreparingWorktree,
			store.PRStatePreGateCheck,
			store.PRStateAuditing,
			store.PRStateAwaitingTGAnswer,
			store.PRStateAwaitingTGDecision,
			store.PRStateRefining,
			store.PRStateApprovedQueued,
			store.PRStateBlockedProtected:
			return nil
		default:
			return fmt.Errorf("ignoring upstream PR close for state %s", cur.State)
		}
	}
	if _, err := s.store.ApplyPRDecisionCASWithGuard(wf.WorkflowID, wf.Rev, wf.PRHeadSHA,
		store.PRStateClosedUpstream, "", "", "", nowMs, canCloseUpstream); err != nil {
		return
	}
	s.schedulePRTopicClose(wf.WorkflowID, nowMs)
	if tc := s.telegramChannel(); tc != nil && wf.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		_ = tc.CloseForumTopic(context.Background(), tc.ChatID, wf.TGThreadID)
	}
}

func (s *Supervisor) onPRHeadDrifted(ctx context.Context, wf store.PRWorkflow) {
	_ = ctx
	if tc := s.telegramChannel(); tc != nil && wf.TGThreadID > 0 && s.cfg.Delivery.Telegram.ForumTopicsEnabled {
		_ = tc.ReopenForumTopic(ctx, tc.ChatID, wf.TGThreadID)
		_, _ = tc.SendHTMLInThread(ctx, tc.ChatID, wf.TGThreadID,
			fmt.Sprintf("🔁 <b>代码有更新，已重新开局</b> —— PR #%d 已推进到新提交 <code>%s</code>。之前的批准和待确认提醒均已作废（第 %d 版）。",
				wf.PRNumber, html.EscapeString(shortPRSHA(wf.PRHeadSHA)), wf.Rev), nil, true)
		s.sendCurrentPRCard(ctx, wf.WorkflowID, wf.TGThreadID)
	}
}

// schedulePRTopicClose sets the auto-close deadline ONLY after a PR enters a final/deployed state.
func (s *Supervisor) schedulePRTopicClose(wfID string, nowMs int64) {
	closeHours := s.cfg.Delivery.Telegram.CloseTopicAfterHours
	if closeHours <= 0 {
		closeHours = 24
	}
	dueMs := nowMs + int64(closeHours)*int64(time.Hour/time.Millisecond)
	_ = s.store.UpdatePRWorkflowTG(wfID, store.PRWorkflowTGUpdate{
		TopicCloseDueMs: &dueMs,
	}, nowMs)
}

func (s *Supervisor) ensurePRForumTopic(ctx context.Context, wf store.PRWorkflow) {
	tc := s.telegramChannel()
	if tc == nil || strings.TrimSpace(tc.ChatID) == "" {
		return
	}
	repoName := strings.TrimSpace(wf.RepoID)
	if repo, ok := s.cfg.RepoByID(wf.RepoID); ok && strings.TrimSpace(repo.Name) != "" {
		repoName = strings.TrimSpace(repo.Name)
	}
	var name string
	if repoName == "" || repoName == fmt.Sprintf("PR #%d", wf.PRNumber) {
		name = fmt.Sprintf("PR #%d", wf.PRNumber)
	} else {
		name = fmt.Sprintf("%s PR #%d", repoName, wf.PRNumber)
	}
	threadID, err := tc.CreateForumTopic(ctx, tc.ChatID, name)
	if err != nil {
		return
	}
	// DISCOVERED topics MUST NOT be scheduled for 24h auto-close.
	_ = s.store.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
		TGChatID:   ptrInt64(parseChatID(tc.ChatID)),
		TGThreadID: &threadID,
	}, time.Now().UnixMilli())
	s.sendCurrentPRCard(ctx, wf.WorkflowID, threadID)
}

func (s *Supervisor) currentPRCardInput(wf store.PRWorkflow) delivery.PRCardInput {
	card := delivery.PRCardInput{
		WorkflowID:     wf.WorkflowID,
		Rev:            wf.Rev,
		PRNumber:       wf.PRNumber,
		PRTitle:        wf.PRTitle,
		PRAuthor:       wf.PRAuthor,
		IsExternal:     wf.IsExternal,
		HeadSHA:        wf.PRHeadSHA,
		GateTier:       wf.GateTier,
		State:          wf.State,
		ProposedSemver: wf.ProposedSemver,
		CostUSDMicros:  wf.CostUSDMicros,
	}
	repoName := wf.RepoID
	if repo, ok := s.cfg.RepoByID(wf.RepoID); ok {
		repoName = repo.Name
	}
	card.RepoName = repoName
	applyPRGateEvidence(&card, wf)
	if wf.State == store.PRStateBlocked {
		card.CanEmergencyRollback = s.hasLatestRestorableDeploySnapshot(wf)
	}
	return card
}

// prVisualArtifactJSON mirrors visual.Artifact for parsing persisted AuditReportJSON.
type prVisualArtifactJSON struct {
	Kind     string `json:"kind"`
	Filename string `json:"filename"`
	Caption  string `json:"caption"`
	Source   string `json:"source"`
	SHA256   string `json:"sha256"`
	Bytes    int64  `json:"bytes"`
}

func buildPRVisualSummary(arts []prVisualArtifactJSON) string {
	valid := make([]prVisualArtifactJSON, 0, len(arts))
	for _, art := range arts {
		if visual.ValidateArtifactFilename(art.Filename) {
			valid = append(valid, art)
		}
	}
	if len(valid) == 0 {
		return ""
	}
	realPhotos, storyboard, storyboardHasAnim, svgDiff := 0, 0, false, 0
	for _, art := range valid {
		switch strings.TrimSpace(art.Source) {
		case "preview_cmd", "author":
			realPhotos++
		case "storyboard":
			storyboard++
			if strings.EqualFold(strings.TrimSpace(art.Kind), "animation") {
				storyboardHasAnim = true
			}
		case "svg_diff":
			svgDiff++
		}
	}
	var parts []string
	if realPhotos > 0 {
		parts = append(parts, fmt.Sprintf("已附 %d 份实拍效果图", realPhotos))
	}
	if storyboard > 0 {
		if storyboardHasAnim {
			parts = append(parts, fmt.Sprintf("已附 %d 份交互示意图与演示动图", storyboard))
		} else {
			parts = append(parts, fmt.Sprintf("已附 %d 份交互示意图", storyboard))
		}
	}
	if svgDiff > 0 {
		parts = append(parts, fmt.Sprintf("已附 %d 份真实图标对比图", svgDiff))
	}
	if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("已附 %d 份可视化预览", len(valid)))
	}
	return strings.Join(parts, "、") + "，详见下方"
}

// applyPRGateEvidence parses AuditReportJSON and GoGateEvidenceJSON (the deterministic Go gate
// evidence source of truth) into a PRCardInput. Any non-empty but malformed JSON or field type
// mismatch is treated as FAIL-CLOSED, never as a clean card.
func applyPRGateEvidence(card *delivery.PRCardInput, wf store.PRWorkflow) {
	appendUnique := func(dst []string, items ...string) []string {
		for _, item := range items {
			if item == "" {
				continue
			}
			found := false
			for _, existing := range dst {
				if existing == item {
					found = true
					break
				}
			}
			if !found {
				dst = append(dst, item)
			}
		}
		return dst
	}
	if strings.TrimSpace(wf.AuditReportJSON) != "" {
		var report struct {
			Summary           string                 `json:"summary"`
			GoEvidenceSummary string                 `json:"go_evidence_summary"`
			ReviewerVerdict   string                 `json:"reviewer_verdict"`
			OracleVerdict     string                 `json:"oracle_verdict"`
			MustFix           []string               `json:"must_fix"`
			NonBugfix         []string               `json:"non_bugfix"`
			ShouldFix         []string               `json:"should_fix"`
			ConsiderInbox     []string               `json:"consider_inbox"`
			ProtectedPathsHit []string               `json:"protected_paths_hit"`
			VisualArtifacts   []prVisualArtifactJSON `json:"visual_artifacts"`
		}
		if err := json.Unmarshal([]byte(wf.AuditReportJSON), &report); err != nil {
			card.ParseError = true
			card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, "审计报告无法解析（已按最保守方式拦截）")
		} else {
			card.ExecutiveSummary = strings.TrimSpace(report.Summary)
			card.MustFix = appendUnique(card.MustFix, report.MustFix...)
			card.NonBugfix = appendUnique(card.NonBugfix, report.NonBugfix...)
			card.ShouldFix = appendUnique(card.ShouldFix, report.ShouldFix...)
			card.ConsiderInbox = appendUnique(card.ConsiderInbox, report.ConsiderInbox...)
			card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, report.ProtectedPathsHit...)
			card.GoEvidenceSummary = report.GoEvidenceSummary
			card.ReviewerVerdict = report.ReviewerVerdict
			card.OracleVerdict = report.OracleVerdict
			card.VisualSummary = buildPRVisualSummary(report.VisualArtifacts)
		}
	}
	if strings.TrimSpace(wf.GoGateEvidenceJSON) != "" {
		var evidence struct {
			ProtectedPathsHit []string `json:"protected_paths_hit"`
			VerifyPassed      *bool    `json:"verify_passed"`
			Summary           string   `json:"summary"`
		}
		if err := json.Unmarshal([]byte(wf.GoGateEvidenceJSON), &evidence); err != nil {
			card.ParseError = true
			card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, "自动化体检结果无法解析（已按最保守方式拦截）")
		} else {
			card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, evidence.ProtectedPathsHit...)
			if evidence.VerifyPassed != nil && !*evidence.VerifyPassed {
				card.MustFix = appendUnique(card.MustFix, "自动化体检未通过（已自动拦截，不能直接合入）")
			}
			if summary := strings.TrimSpace(evidence.Summary); summary != "" {
				if card.GoEvidenceSummary == "" {
					card.GoEvidenceSummary = summary
				} else if !strings.Contains(card.GoEvidenceSummary, summary) {
					card.GoEvidenceSummary += " · " + summary
				}
			}
		}
	}
	if wf.State == store.PRStateBlockedProtected && len(card.ProtectedPathsHit) == 0 {
		card.ProtectedPathsHit = appendUnique(card.ProtectedPathsHit, "触碰受保护的控制文件（已自动拦截）")
	}
}

// prApprovalGuardError returns the fail-closed gate error for approval decisions (pa/pw/pm),
// or nil when every gate is satisfied. Used both for rendering and inside the CAS transaction.
func prApprovalGuardError(card delivery.PRCardInput, action string) error {
	if card.ParseError || card.State == store.PRStateBlockedProtected || len(card.ProtectedPathsHit) > 0 {
		return store.ErrPRWorkflowProtectedPathLocked
	}
	if len(card.MustFix) > 0 {
		return errors.New("存在必须先修的问题，暂不能批准；请使用「提修改意见」或「拒绝」")
	}
	if action == "pa" && (len(card.NonBugfix) > 0 || len(card.ShouldFix) > 0 || len(card.ConsiderInbox) > 0) {
		return errors.New("有待确认的豁免清单，请点「接受上述改动并上线」(pw)，不能直接点 pa")
	}
	return nil
}

// prApprovalStateGuard is executed inside ApplyPRDecisionCASWithGuard's single writer transaction,
// re-deriving all gate findings from the freshly-read workflow state to close the TOCTOU window.
func (s *Supervisor) prApprovalStateGuard(action string) func(cur store.PRWorkflow) error {
	return func(cur store.PRWorkflow) error {
		if cur.State != store.PRStateAwaitingTGDecision {
			return fmt.Errorf("当前状态为 %s，批准操作仅适用于待你拍板状态", zhPRStateHint(cur.State))
		}
		card := s.currentPRCardInput(cur)
		return prApprovalGuardError(card, action)
	}
}

// prSemverChangeGuard blocks modifying proposed_semver when gate findings are unresolved.
func prSemverChangeGuard(cur store.PRWorkflow) error {
	if cur.State != store.PRStateAwaitingTGDecision {
		return fmt.Errorf("切换拟发版本仅适用于待你拍板状态（当前状态：%s）", zhPRStateHint(cur.State))
	}
	card := delivery.PRCardInput{}
	applyPRGateEvidence(&card, cur)
	if card.ParseError || len(card.ProtectedPathsHit) > 0 || len(card.MustFix) > 0 {
		return errors.New("存在必须先修的问题、受保护文件拦截或报告无法解析，不能修改发版档位；请使用「提修改意见」或「拒绝」")
	}
	return nil
}

// renderPRReportMarkdown turns an audit report JSON into a readable .md attachment.
// A dedicated markdown_report field always takes precedence over the structured JSON.
func renderPRReportMarkdown(report string) string {
	var payload map[string]any
	if err := json.Unmarshal([]byte(report), &payload); err != nil {
		return report
	}
	if md, ok := payload["markdown_report"].(string); ok && strings.TrimSpace(md) != "" {
		return md
	}
	var b strings.Builder
	for k, v := range payload {
		if k == "markdown_report" {
			continue
		}
		fmt.Fprintf(&b, "## %s\n", k)
		switch typed := v.(type) {
		case string:
			b.WriteString(strings.TrimSpace(typed) + "\n\n")
		case []any:
			for _, item := range typed {
				fmt.Fprintf(&b, "- %v\n", item)
			}
			b.WriteByte('\n')
		default:
			encoded, _ := json.MarshalIndent(v, "", "  ")
			b.WriteString(string(encoded) + "\n\n")
		}
	}
	return b.String()
}

// lockPRCard returns the unlock function for a per-workflow mutex, serializing
// sendCurrentPRCard calls for the same PR workflow so concurrent card renders
// (e.g. promptPRRefine vs pr_audit_worker) can never interleave stale generations.
func (s *Supervisor) lockPRCard(wfID string) func() {
	s.prCardLockMu.Lock()
	if s.prCardLocks == nil {
		s.prCardLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := s.prCardLocks[wfID]
	if !ok {
		mu = &sync.Mutex{}
		s.prCardLocks[wfID] = mu
	}
	s.prCardLockMu.Unlock()
	mu.Lock()
	return mu.Unlock
}

func (s *Supervisor) sendCurrentPRCard(ctx context.Context, wfID string, threadID int64) {
	unlock := s.lockPRCard(wfID)
	defer unlock()
	wf, err := s.store.GetPRWorkflowByID(wfID)
	if err != nil {
		return
	}
	tc := s.telegramChannel()
	if tc == nil || strings.TrimSpace(tc.ChatID) == "" {
		return
	}
	s.renderPRCardGeneration(ctx, tc, wf, threadID)
	// Oracle S-R3-1 bounded drift compensation: if the DB generation advanced while the card
	// render was in flight, re-render exactly once from the latest generation so the visible
	// Telegram card converges to the newest state instead of lingering on a stale card.
	if latest, lErr := s.store.GetPRWorkflowByID(wfID); lErr == nil &&
		(latest.Rev != wf.Rev || latest.FencingToken != wf.FencingToken || latest.State != wf.State) {
		s.renderPRCardGeneration(ctx, tc, latest, threadID)
	}
}

// renderPRCardGeneration renders one card generation: edit the existing decision message when
// present, otherwise send a fresh one, then upload the audit .md attachment when the state
// guard allows.
func (s *Supervisor) renderPRCardGeneration(ctx context.Context, tc *delivery.TelegramChannel, wf store.PRWorkflow, threadID int64) {
	cardHTML, markup := delivery.FormatPRDecisionCardHTML(s.currentPRCardInput(wf))
	nowMs := time.Now().UnixMilli()
	var msgID int64
	if wf.TGDecisionMsgID > 0 {
		if err := tc.EditHTML(ctx, tc.ChatID, wf.TGDecisionMsgID, cardHTML, markup); err == nil {
			msgID = wf.TGDecisionMsgID
		}
	}
	if msgID == 0 {
		msgID, err := tc.SendHTMLInThread(ctx, tc.ChatID, threadID, cardHTML, markup, false)
		if err == nil && msgID > 0 {
			_ = s.store.UpdatePRWorkflowTG(wf.WorkflowID, store.PRWorkflowTGUpdate{
				TGDecisionMsgID:      &msgID,
				ExpectedFencingToken: &wf.FencingToken,
				ExpectedRev:          &wf.Rev,
			}, nowMs)
		}
	}
	if wf.TGReportDocMsgID == 0 &&
		(wf.State == store.PRStateAwaitingTGDecision || wf.State == store.PRStateBlockedProtected) &&
		len(strings.TrimSpace(wf.AuditReportJSON)) > 200 {
		s.sendPRVisualArtifacts(ctx, tc, wf, threadID)
		filename := fmt.Sprintf("pr-%d-%s-audit.md", wf.PRNumber, shortPRSHA(wf.PRHeadSHA))
		docID, err := tc.SendDocumentInThread(ctx, tc.ChatID, threadID, filename,
			[]byte(renderPRReportMarkdown(wf.AuditReportJSON)),
			fmt.Sprintf("📄 PR #%d 完整中文审计报告", wf.PRNumber), true)
		if err == nil && docID > 0 {
			_ = s.store.SetPRWorkflowReportDocMsgIDIfCurrent(wf.WorkflowID, wf.FencingToken, wf.AuditReportJSON, docID, nowMs)
		}
	}
}

// sendPRVisualArtifacts pushes validated visual artifacts for one fencing-scoped audit generation
// into the PR Forum Topic. Every filename/path/type/size/SHA-256 is re-validated from disk (no
// symlinks), per-artifact .sent-<sha256> markers prevent duplicate sends if sendDocument retries,
// and any single failure is skipped without blocking the .md report upload.
func (s *Supervisor) sendPRVisualArtifacts(ctx context.Context, tc *delivery.TelegramChannel, wf store.PRWorkflow, threadID int64) {
	var report struct {
		VisualArtifacts []prVisualArtifactJSON `json:"visual_artifacts"`
	}
	if err := json.Unmarshal([]byte(wf.AuditReportJSON), &report); err != nil || len(report.VisualArtifacts) == 0 {
		return
	}
	dir := s.cfg.PRVisualsGenDirFor(wf.WorkflowID, wf.FencingToken)
	if dir == "" {
		return
	}
	sent := 0
	for _, art := range report.VisualArtifacts {
		if sent >= 4 {
			break
		}
		if !visual.ValidateArtifactFilename(art.Filename) || art.Bytes < 0 {
			continue
		}
		path := filepath.Join(dir, art.Filename)
		info, err := os.Lstat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		limit := int64(visual.MaxPhotoBytes)
		if lower := strings.ToLower(art.Filename); strings.HasSuffix(lower, ".gif") || strings.HasSuffix(lower, ".mp4") {
			limit = visual.MaxGIFBytes
		}
		if info.Size() <= 0 || info.Size() > limit {
			continue
		}
		if art.Bytes > 0 && info.Size() != art.Bytes {
			continue
		}
		data, rerr := readVisualFileNoFollow(path, limit)
		if rerr != nil || !visualMediaMagicOK(data, art.Filename) {
			continue
		}
		if art.Bytes > 0 && int64(len(data)) != art.Bytes {
			continue
		}
		sum := sha256.Sum256(data)
		actualSHA := hex.EncodeToString(sum[:])
		if wantSHA := strings.TrimSpace(art.SHA256); wantSHA != "" && !strings.EqualFold(wantSHA, actualSHA) {
			continue
		}
		markerPath := filepath.Join(dir, ".sent-"+actualSHA)
		if _, mErr := os.Lstat(markerPath); mErr == nil {
			sent++
			continue
		}
		caption := strings.TrimSpace(art.Caption)
		if caption == "" {
			caption = fmt.Sprintf("PR #%d 可视化预览", wf.PRNumber)
		}
		switch strings.ToLower(strings.TrimSpace(art.Kind)) {
		case "animation":
			if _, err := tc.SendAnimationInThread(ctx, tc.ChatID, threadID, art.Filename, data, caption, true); err == nil {
				writeVisualSentMarker(markerPath)
				sent++
			}
		case "photo":
			if _, err := tc.SendPhotoInThread(ctx, tc.ChatID, threadID, art.Filename, data, caption, true); err == nil {
				writeVisualSentMarker(markerPath)
				sent++
			}
		}
	}
}

func writeVisualSentMarker(markerPath string) {
	fd, err := syscall.Open(markerPath, syscall.O_CREAT|syscall.O_WRONLY|syscall.O_TRUNC|syscall.O_NOFOLLOW, 0o600)
	if err == nil {
		_ = syscall.Close(fd)
	}
}

func readVisualFileNoFollow(path string, limit int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return nil, errors.New("invalid visual file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("visual file exceeds size limit")
	}
	return data, nil
}

func visualMediaMagicOK(data []byte, filename string) bool {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".png":
		return len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n"
	case ".gif":
		return len(data) >= 6 && (string(data[:6]) == "GIF87a" || string(data[:6]) == "GIF89a")
	case ".jpg":
		return len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF
	case ".mp4":
		return visual.IsValidMP4Header(data)
	default:
		return false
	}
}

// --- delivery.TelegramPRBotCallbacks implementation ---

func nextPRSemver(current string) string {
	switch strings.TrimSpace(current) {
	case "":
		// Empty proposed semver is treated as patch, so the next bump is minor.
		return "minor"
	case "patch":
		return "minor"
	case "minor":
		return "major"
	case "major":
		return "skip_release"
	default:
		return "patch"
	}
}

// buildPRWaiverDecisionJSON builds the accepted waiver decision record stored in waiver_decision_json.
func buildPRWaiverDecisionJSON(card delivery.PRCardInput, actor, action string, nowMs int64) string {
	softwareNow := nowMs
	if softwareNow <= 0 {
		softwareNow = time.Now().UnixMilli()
	}
	rec := map[string]any{
		"actor":          actor,
		"action":         action,
		"rev":            card.Rev,
		"head_sha":       card.HeadSHA,
		"non_bugfix":     card.NonBugfix,
		"should_fix":     card.ShouldFix,
		"consider_inbox": card.ConsiderInbox,
		"accepted_at_ms": softwareNow,
	}
	encoded, _ := json.Marshal(rec)
	return string(encoded)
}

func (s *Supervisor) PRDecisionFromTelegram(ctx context.Context, action, wfSuffix string, rev int, actor string) (string, error) {
	wf, err := s.store.GetPRWorkflowBySuffix(wfSuffix)
	if err != nil {
		return "", err
	}
	nowMs := time.Now().UnixMilli()
	switch action {
	case "pa", "pw", "pm":
		// Pre-check for clear error messages; the authoritative gate re-runs inside the
		// single writer transaction via ApplyPRDecisionCASWithGuard to close TOCTOU.
		card := s.currentPRCardInput(wf)
		if err := prApprovalGuardError(card, action); err != nil {
			return "", err
		}
		waiverJSON := ""
		proposedSemver := ""
		if action == "pw" || (action == "pm" && (len(card.NonBugfix) > 0 || len(card.ShouldFix) > 0 || len(card.ConsiderInbox) > 0)) {
			waiverJSON = buildPRWaiverDecisionJSON(card, actor, action, nowMs)
		}
		if action == "pm" {
			proposedSemver = "skip_release"
		}
		updated, err := s.store.ApplyPRDecisionCASWithGuard(wf.WorkflowID, rev, wf.PRHeadSHA,
			store.PRStateApprovedQueued, wf.PRHeadSHA, waiverJSON, proposedSemver, nowMs,
			s.prApprovalStateGuard(action))
		if err != nil {
			return "", err
		}
		// APPROVED_QUEUED is NOT a terminal/deployed state: never schedule 24h topic close here.
		if err := s.store.UpdatePRWorkflowTG(updated.WorkflowID, store.PRWorkflowTGUpdate{
			TopicCloseDueMs: ptrInt64(0),
		}, nowMs); err != nil {
			return "", err
		}
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		if action == "pa" || action == "pw" {
			return fmt.Sprintf("✅ 已批准 PR #%d（第 %d 版），由 %s 确认合入、发版并部署", updated.PRNumber, updated.Rev, actor), nil
		}
		return fmt.Sprintf("🔀 已批准 PR #%d（第 %d 版）仅合并代码，由 %s 确认", updated.PRNumber, updated.Rev, actor), nil

	case "pb":
		if err := prSemverChangeGuard(wf); err != nil {
			return "", err
		}
		wantSemver := nextPRSemver(wf.ProposedSemver)
		updated, err := s.store.ApplyPRDecisionCASWithGuard(wf.WorkflowID, rev, wf.PRHeadSHA,
			wf.State, wf.ApprovedHeadSHA, "", wantSemver, nowMs, prSemverChangeGuard)
		if err != nil {
			return "", err
		}
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		return fmt.Sprintf("🏷️ PR #%d（第 %d 版）拟发版本已切换为 %s", updated.PRNumber, updated.Rev, zhSemverHint(wantSemver)), nil

	case "px":
		updated, err := s.store.ApplyPRDecisionCAS(wf.WorkflowID, rev, wf.PRHeadSHA, store.PRStateRejected, "", "", "", nowMs)
		if err != nil {
			return "", err
		}
		_, _ = s.store.SupersedePromptsForTarget("pr_workflow", updated.WorkflowID, nowMs)
		s.schedulePRTopicClose(updated.WorkflowID, nowMs)
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		return fmt.Sprintf("❌ 已拒绝 PR #%d（第 %d 版），操作人 %s", updated.PRNumber, updated.Rev, actor), nil

	case "pk":
		switch wf.State {
		case store.PRStatePreparingWorktree, store.PRStatePreGateCheck, store.PRStateAuditing, store.PRStateRefining:
		default:
			return "", fmt.Errorf("只能中止正在进行审计或复审的 PR（当前状态：%s）", zhPRStateHint(wf.State))
		}
		updated, err := s.store.ApplyPRDecisionCAS(wf.WorkflowID, rev, wf.PRHeadSHA, store.PRStateBlocked, "", "", "", nowMs)
		if err != nil {
			return "", err
		}
		_, _ = s.store.SupersedePromptsForTarget("pr_workflow", updated.WorkflowID, nowMs)
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		return fmt.Sprintf("🛑 已中止 PR #%d（第 %d 版）的本次审计，操作人 %s", updated.PRNumber, updated.Rev, actor), nil

	case "pd":
		switch wf.State {
		case store.PRStateDeployed, store.PRStateBlocked:
		default:
			return "", fmt.Errorf("紧急回滚仅适用于已上线部署或已中止/阻塞（可回滚）的 PR（当前状态：%s）", zhPRStateHint(wf.State))
		}
		if rev != wf.Rev {
			return "", store.ErrRevMismatch
		}
		_, _ = s.store.SupersedePromptsForTarget("pr_workflow", wf.WorkflowID, nowMs)
		return s.EmergencyRollbackPR(ctx, wf, actor)

	case "pr":
		if wf.State != store.PRStateAwaitingTGDecision {
			return "", fmt.Errorf("「提修改意见」需要在待你拍板状态下操作（当前状态：%s）", zhPRStateHint(wf.State))
		}
		if rev != wf.Rev {
			return "", store.ErrRevMismatch
		}
		return s.promptPRRefine(ctx, wf, rev, actor, "")
	default:
		return "", fmt.Errorf("unsupported PR action %q", action)
	}
}

func (s *Supervisor) applyPRBump(ctx context.Context, wf store.PRWorkflow, target string, nowMs int64) (string, error) {
	want := strings.ToLower(strings.TrimSpace(target))
	switch want {
	case "patch", "minor", "major", "skip_release":
		if err := prSemverChangeGuard(wf); err != nil {
			return "⚠️ " + err.Error(), nil
		}
		updated, err := s.store.ApplyPRDecisionCASWithGuard(wf.WorkflowID, wf.Rev, wf.PRHeadSHA,
			wf.State, wf.ApprovedHeadSHA, "", want, nowMs, prSemverChangeGuard)
		if err != nil {
			return "", err
		}
		s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		return fmt.Sprintf("🏷️ 拟发版本已切换为 %s（第 %d 版）", zhSemverHint(want), updated.Rev), nil
	default:
		return "用法：<code>/bump patch|minor|major|skip_release</code>", nil
	}
}

func zhSemverHint(semver string) string {
	switch semver {
	case "patch":
		return "补丁版"
	case "minor":
		return "小版本"
	case "major":
		return "大版本"
	case "skip_release":
		return "仅合入不发版"
	default:
		return semver
	}
}

func zhTierHint(tier string) string {
	switch strings.ToUpper(strings.TrimSpace(tier)) {
	case "A":
		return "低风险"
	case "B":
		return "中风险"
	case "C":
		return "高风险"
	default:
		return tier
	}
}

func (s *Supervisor) promptPRRefine(ctx context.Context, wf store.PRWorkflow, rev int, actor, feedback string) (string, error) {
	nowMs := time.Now().UnixMilli()
	if feedback != "" {
		// NEVER overwrite AuditReportJSON (would erase MustFix/ProtectedPathsHit and bypass gates).
		// Append a structured message to MessagesJSON instead, and transition to REFINING.
		var messages []map[string]any
		if strings.TrimSpace(wf.MessagesJSON) != "" {
			_ = json.Unmarshal([]byte(wf.MessagesJSON), &messages)
		}
		messages = append(messages, map[string]any{
			"role":  "user",
			"actor": actor,
			"text":  feedback,
			"ts_ms": nowMs,
		})
		encoded, err := json.Marshal(messages)
		if err != nil {
			return "", err
		}
		patch := store.PRWorkflowAuditPatch{MessagesJSON: ptrString(string(encoded))}
		if err := s.store.UpdatePRWorkflowAuditArtifacts(wf.WorkflowID, wf.FencingToken, patch, nowMs); err != nil {
			return "", err
		}
		finalRev := rev
		if wf.State == store.PRStateAwaitingTGDecision {
			updated, err := s.store.ApplyPRDecisionCAS(wf.WorkflowID, wf.Rev, wf.PRHeadSHA, store.PRStateRefining, "", "", "", nowMs)
			if err != nil {
				return "", err
			}
			finalRev = updated.Rev
			// REFINING is not in sendCurrentPRCard's upload whitelist, and the refreshed audit
			// report landing atomically zeroes tg_report_doc_msg_id in UpdatePRWorkflowAuditArtifacts,
			// so no separate non-atomic doc-marker reset is needed here.
			s.sendCurrentPRCard(ctx, updated.WorkflowID, updated.TGThreadID)
		}
		// Guidance was recorded immediately: do NOT create a stale pending prompt with the old rev.
		return fmt.Sprintf("✏️ 已记录 PR #%d（第 %d 版）的修改意见，正在重新复审", wf.PRNumber, finalRev), nil
	}
	tc := s.telegramChannel()
	chatID := ""
	if tc != nil {
		chatID = tc.ChatID
	}
	var promptMsgID int64
	if tc != nil && wf.TGThreadID > 0 {
		// Send the ForceReply prompt first so the persisted prompt_msg_id matches the real
		// Telegram message_id; Reply-to-message routing then hits this exact prompt.
		id, sendErr := tc.SendHTMLInThread(ctx, tc.ChatID, wf.TGThreadID,
			fmt.Sprintf("✏️ <b>请提出修改意见</b>：PR #%d（第 %d 版）。请直接在本主题里回复你的具体要求。", wf.PRNumber, rev),
			map[string]any{"force_reply": true}, false)
		if sendErr != nil {
			return "", fmt.Errorf("send refine prompt: %w", sendErr)
		}
		if id > 0 {
			promptMsgID = id
		}
	}
	_, err := s.store.CreatePendingPrompt(store.PendingPrompt{
		TGChatID:        parseChatID(chatID),
		TGThreadID:      wf.TGThreadID,
		TGUserID:        parseActorID(actor),
		PromptMsgID:     promptMsgID,
		TargetKind:      "pr_workflow",
		TargetID:        wf.WorkflowID,
		ExpectedRev:     rev,
		ExpectedHeadSHA: wf.PRHeadSHA,
		Status:          store.PRPromptStatusPending,
		ExpiresAtMs:     nowMs + 30*int64(time.Minute/time.Millisecond),
		CreatedAtMs:     nowMs,
	}, nowMs)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("✏️ 已保存 PR #%d（第 %d 版）的修改意见提醒，请直接回复该提醒", wf.PRNumber, rev), nil
}

func (s *Supervisor) PRListFromTelegram(_ context.Context, _ string, _ int64, _ string) (string, error) {
	wfs, err := s.store.ListPRWorkflows("ALL", 20)
	if err != nil {
		return "", err
	}
	if len(wfs) == 0 {
		return "✨ <b>目前还没有 PR 任务。</b>", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "📋 <b>进行中的 PR 任务（%d 个）</b>\n", len(wfs))
	for _, wf := range wfs {
		fmt.Fprintf(&b, "• PR #%d <code>%s</code> · <code>%s</code> · 第 %d 版 · %s\n",
			wf.PRNumber, html.EscapeString(shortCardLabel(wf.WorkflowID)),
			html.EscapeString(truncateRunes(wf.PRTitle, 60)), wf.Rev, html.EscapeString(zhPRStateHint(wf.State)))
	}
	return b.String(), nil
}

func zhPRStateHint(state string) string {
	switch state {
	case store.PRStateDiscovered:
		return "已发现"
	case store.PRStatePreparingWorktree:
		return "准备审计环境"
	case store.PRStatePreGateCheck:
		return "前置安全检查"
	case store.PRStateAuditing:
		return "正在自动审计"
	case store.PRStateAwaitingTGDecision:
		return "待你拍板"
	case store.PRStateRefining:
		return "正在按意见复审"
	case store.PRStateApprovedQueued:
		return "已批准待合入"
	case store.PRStateMerging:
		return "正在合并"
	case store.PRStateReleasing:
		return "正在发版"
	case store.PRStateDeploying:
		return "正在部署"
	case store.PRStateDeployed:
		return "已上线部署"
	case store.PRStateBlocked:
		return "已中止 / 阻塞"
	case store.PRStateBlockedProtected:
		return "已拦截·触碰受保护文件"
	case store.PRStateRejected:
		return "已拒绝"
	case store.PRStateClosedUpstream:
		return "上游已关闭"
	case store.PRStateCompleted:
		return "已完成"
	case store.PRStateFailed:
		return "执行失败"
	default:
		return state
	}
}

func (s *Supervisor) PRTextFromTelegram(ctx context.Context, chatID string, threadID int64, userID int64, actor, text string, replyToMsgID int64) (string, error) {
	nowMs := time.Now().UnixMilli()
	// 1. SQLite-backed pending prompts survive daemon restarts (ForceReply recovery).
	// Slash commands always take precedence and are NEVER consumed as refinement guidance.
	var prompt store.PendingPrompt
	var pErr error
	if !strings.HasPrefix(strings.TrimSpace(text), "/") {
		if replyToMsgID > 0 {
			prompt, pErr = s.store.FindActivePendingPromptByReply(chatID, userID, replyToMsgID, nowMs)
		} else {
			prompt, pErr = s.store.FindActivePendingPromptByThread(chatID, userID, threadID, nowMs)
		}
		if pErr == nil {
			wf, wfErr := s.store.GetPRWorkflowByID(prompt.TargetID)
			if wfErr == nil && wf.Rev == prompt.ExpectedRev && wf.PRHeadSHA == prompt.ExpectedHeadSHA {
				_, _ = s.store.ConsumePendingPrompt(prompt.PromptID, nowMs)
				return s.promptPRRefine(ctx, wf, wf.Rev, actor, strings.TrimSpace(text))
			}
		}
	}

	wf, err := s.store.GetPRWorkflowByThread(parseChatID(chatID), threadID)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return "", nil
	}
	cmd := strings.ToLower(fields[0])
	rest := ""
	if len(fields) > 1 {
		rest = strings.TrimSpace(strings.Join(fields[1:], " "))
	}
	switch cmd {
	case "/approve":
		wantRev, pErr := strconv.Atoi(rest)
		if rest == "" || pErr != nil || wantRev < 0 {
			return "用法：/approve <rev>", nil
		}
		cardForApprove := s.currentPRCardInput(wf)
		if cardForApprove.ParseError || len(cardForApprove.ProtectedPathsHit) > 0 || len(cardForApprove.MustFix) > 0 ||
			len(cardForApprove.NonBugfix) > 0 || len(cardForApprove.ShouldFix) > 0 || len(cardForApprove.ConsiderInbox) > 0 {
			return "⚠️ 当前存在必须先修的问题、受保护文件拦截或待确认清单，请直接点击卡片上的对应按钮。", nil
		}
		return s.PRDecisionFromTelegram(ctx, "pa", wf.WorkflowID, wantRev, actor)
	case "/reject":
		return s.PRDecisionFromTelegram(ctx, "px", wf.WorkflowID, wf.Rev, actor)
	case "/bump":
		return s.applyPRBump(ctx, wf, rest, nowMs)
	case "/prs":
		return s.PRListFromTelegram(ctx, chatID, threadID, actor)
	}

	// 2. Isolated natural-language intent classification (NO PR title/body/diff/author fields).
	card := s.currentPRCardInput(wf)
	intent := delivery.RulePRIntentClassifier{}.Classify(delivery.PRClassifierInput{
		UserText:           text,
		WorkflowRev:        wf.Rev,
		ProposedSemver:     wf.ProposedSemver,
		HasMustFix:         len(card.MustFix) > 0,
		HasListedWaivers:   len(card.NonBugfix) > 0 || len(card.ShouldFix) > 0 || len(card.ConsiderInbox) > 0,
		IsBlockedProtected: len(card.ProtectedPathsHit) > 0 || wf.State == store.PRStateBlockedProtected,
		State:              wf.State,
	})
	wfSuffix := wf.WorkflowID
	hasWaivers := len(card.NonBugfix) > 0 || len(card.ShouldFix) > 0 || len(card.ConsiderInbox) > 0
	switch {
	case intent == delivery.PRIntentApproveRelease || intent == delivery.PRIntentMergeOnly:
		if card.ParseError || len(card.ProtectedPathsHit) > 0 || wf.State == store.PRStateBlockedProtected || len(card.MustFix) > 0 {
			return "⛔ 当前存在受保护文件拦截或必须先修的问题，请点击卡片上的按钮处理。", nil
		}
		// Approval intent NEVER transitions state directly: emit a prefilled 1-tap confirmation button.
		text, markup := delivery.BuildConfirmApproveButton(wfSuffix, wf.Rev, wf.ProposedSemver,
			hasWaivers, intent == delivery.PRIntentMergeOnly)
		if tc := s.telegramChannel(); tc != nil && wf.TGThreadID > 0 {
			_, _ = tc.SendHTMLInThread(ctx, tc.ChatID, wf.TGThreadID, text, markup, false)
		}
		return text, nil
	case strings.HasPrefix(string(intent), "BUMP:"):
		return s.applyPRBump(ctx, wf, strings.TrimPrefix(string(intent), "BUMP:"), nowMs)
	case intent == delivery.PRIntentReject:
		text, markup := delivery.BuildConfirmRejectButton(wfSuffix, wf.Rev)
		if tc := s.telegramChannel(); tc != nil && wf.TGThreadID > 0 {
			_, _ = tc.SendHTMLInThread(ctx, tc.ChatID, wf.TGThreadID, text, markup, false)
		}
		return text, nil
	case intent == delivery.PRIntentAsk:
		// Strictly read-only: NEVER write MessagesJSON, NEVER transition to REFINING,
		// NEVER bump rev or invalidate existing card buttons.
		return fmt.Sprintf("ℹ️ <b>PR #%d</b> · 当前状态 <code>%s</code> · 风险档位 <code>%s</code> · 第 <code>%d</code> 版 · 必须先修 %d 项 · 受保护文件 %d 项 · 待确认改动 %d 项。请使用卡片上的按钮做决定。",
			wf.PRNumber, html.EscapeString(zhPRStateHint(wf.State)), html.EscapeString(zhTierHint(wf.GateTier)), wf.Rev,
			len(card.MustFix), len(card.ProtectedPathsHit), len(card.NonBugfix)+len(card.ShouldFix)+len(card.ConsiderInbox)), nil
	case intent == delivery.PRIntentRefine:
		return s.promptPRRefine(ctx, wf, wf.Rev, actor, text)
	default:
		return "🤔 没看懂你的意思，请使用 /approve、/reject、/bump，或直接回复修改意见提醒。", nil
	}
}

// HasPRContextInThread reports whether a Forum Topic owns a PR workflow or an active
// refinement prompt for this user. Topics without PR context fall through to v0.1 routing.
func (s *Supervisor) HasPRContextInThread(chatID string, threadID int64, userID int64, replyToMsgID int64) bool {
	if threadID <= 0 {
		return false
	}
	if _, err := s.store.GetPRWorkflowByThread(parseChatID(chatID), threadID); err == nil {
		return true
	}
	nowMs := time.Now().UnixMilli()
	var p store.PendingPrompt
	var err error
	if replyToMsgID > 0 {
		p, err = s.store.FindActivePendingPromptByReply(chatID, userID, replyToMsgID, nowMs)
	} else {
		p, err = s.store.FindActivePendingPromptByThread(chatID, userID, threadID, nowMs)
	}
	return err == nil && p.TargetKind == "pr_workflow"
}

// startPRTopicCloseLoop performs 24h Forum Topic auto-close sweeps every 5 minutes
// until ctx cancellation. Head-Drift is handled event-driven by OnPRDiscovered, not by this loop.
func (s *Supervisor) startPRTopicCloseLoop(ctx context.Context) {
	period := 5 * time.Minute
	go func() {
		t := time.NewTicker(period)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.SweepPRTopicClose(ctx)
			}
		}
	}()
}

// SweepPRTopicClose closes Forum Topics whose 24h deadline has elapsed and reclaims visual
// artifact directories belonging to terminal or expired-deployed workflows.
func (s *Supervisor) SweepPRTopicClose(ctx context.Context) {
	nowMs := time.Now().UnixMilli()
	due, err := s.store.ListPRWorkflowsDueForTopicClose(nowMs, 50)
	if err == nil {
		tc := s.telegramChannel()
		for _, wf := range due {
			if tc != nil && s.cfg.Delivery.Telegram.ForumTopicsEnabled && wf.TGThreadID > 0 {
				_ = tc.CloseForumTopic(ctx, tc.ChatID, wf.TGThreadID)
			}
			_ = s.store.MarkPRWorkflowTopicClosed(wf.WorkflowID, nowMs)
			if dir := s.cfg.PRVisualsDirFor(wf.WorkflowID); dir != "" {
				_ = os.RemoveAll(dir)
			}
		}
	}
	s.cleanupPRVisuals(ctx)
}

// cleanupPRVisuals reclaims <StateDir>/visuals/<wfID> directories for terminal PR workflows
// (REJECTED, CLOSED_UPSTREAM, COMPLETED, FAILED), DEPLOYED workflows past their Topic close
// window, and orphan directories absent from state.db. Active, awaiting-decision, and
// BLOCKED_PROTECTED_PATH workflows are strictly preserved.
func (s *Supervisor) cleanupPRVisuals(ctx context.Context) {
	if strings.TrimSpace(s.cfg.Daemon.StateDir) == "" {
		return
	}
	visualsRoot := filepath.Join(s.cfg.Daemon.StateDir, "visuals")
	entries, err := os.ReadDir(visualsRoot)
	if err != nil || len(entries) == 0 {
		return
	}
	states, err := s.store.ListPRWorkflowVisualStates()
	if err != nil {
		return
	}
	byDirName := make(map[string]store.PRWorkflowVisualState, len(states))
	for _, st := range states {
		if dir := s.cfg.PRVisualsDirFor(st.WorkflowID); dir != "" {
			byDirName[filepath.Base(dir)] = st
		}
	}
	closeHours := s.cfg.Delivery.Telegram.CloseTopicAfterHours
	if closeHours <= 0 {
		closeHours = 24
	}
	closeWindowMs := int64(closeHours) * int64(time.Hour/time.Millisecond)
	nowMs := time.Now().UnixMilli()
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		name := entry.Name()
		if name == "" || name == "." || name == ".." || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\\x00") {
			continue
		}
		st, exists := byDirName[name]
		shouldRemove := false
		if !exists {
			shouldRemove = true
		} else {
			switch st.State {
			case store.PRStateRejected, store.PRStateClosedUpstream, store.PRStateCompleted, store.PRStateFailed:
				shouldRemove = true
			case store.PRStateDeployed:
				if st.TopicCloseDueMs > 0 {
					shouldRemove = st.TopicCloseDueMs <= nowMs
				} else {
					shouldRemove = nowMs-st.UpdatedAtMs >= closeWindowMs
				}
			}
		}
		if shouldRemove {
			_ = os.RemoveAll(filepath.Join(visualsRoot, name))
		}
	}
}

func parseChatID(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func parseActorID(actor string) int64 {
	parts := strings.Split(strings.TrimSpace(actor), ":")
	if len(parts) == 0 {
		return 0
	}
	n, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	return n
}

func ptrInt64(v int64) *int64    { return &v }
func ptrString(v string) *string { return &v }

func shortPRSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func shortCardLabel(id string) string {
	if len(id) > 16 {
		return id[len(id)-16:]
	}
	return id
}

func truncateRunes(s string, max int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max])
}
