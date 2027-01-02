package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// CreateForumTopic creates a Telegram Forum Topic and returns its message_thread_id.
// Topic names are rune-safe truncated to Telegram's 128-character ceiling.
func (t *TelegramChannel) CreateForumTopic(ctx context.Context, chatID, name string) (int64, error) {
	name = sanitizeForumTopicName(name)
	if name == "" {
		return 0, fmt.Errorf("forum topic name must not be empty")
	}
	respBody, err := t.postJSON(ctx, "createForumTopic", map[string]any{
		"chat_id": chatID,
		"name":    name,
	})
	if err != nil {
		return 0, err
	}
	var parsed struct {
		OK     bool `json:"ok"`
		Result struct {
			MessageThreadID int64 `json:"message_thread_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return 0, err
	}
	if parsed.Result.MessageThreadID <= 0 {
		return 0, fmt.Errorf("createForumTopic returned invalid message_thread_id: %s", strings.TrimSpace(string(respBody)))
	}
	return parsed.Result.MessageThreadID, nil
}

// EditForumTopic renames an existing Forum Topic.
func (t *TelegramChannel) EditForumTopic(ctx context.Context, chatID string, threadID int64, name string) error {
	name = sanitizeForumTopicName(name)
	if name == "" || threadID <= 0 {
		return fmt.Errorf("editForumTopic requires a non-empty name and positive thread_id")
	}
	_, err := t.postJSON(ctx, "editForumTopic", map[string]any{
		"chat_id":           chatID,
		"message_thread_id": threadID,
		"name":              name,
	})
	return err
}

// CloseForumTopic closes an existing Forum Topic.
func (t *TelegramChannel) CloseForumTopic(ctx context.Context, chatID string, threadID int64) error {
	if threadID <= 0 {
		return fmt.Errorf("closeForumTopic requires a positive thread_id")
	}
	_, err := t.postJSON(ctx, "closeForumTopic", map[string]any{
		"chat_id":           chatID,
		"message_thread_id": threadID,
	})
	return err
}

// ReopenForumTopic reopens a closed Forum Topic.
func (t *TelegramChannel) ReopenForumTopic(ctx context.Context, chatID string, threadID int64) error {
	if threadID <= 0 {
		return fmt.Errorf("reopenForumTopic requires a positive thread_id")
	}
	_, err := t.postJSON(ctx, "reopenForumTopic", map[string]any{
		"chat_id":           chatID,
		"message_thread_id": threadID,
	})
	return err
}

// SendDocumentInThread uploads a Markdown (or other) report file into a Forum Topic using
// pure Go mime/multipart. It shares the same rate limit and 429 retry_after backoff as postJSON.
func (t *TelegramChannel) SendDocumentInThread(ctx context.Context, chatID string, threadID int64, filename string, data []byte, caption string, silent bool) (int64, error) {
	return t.sendMultipartInThread(ctx, "sendDocument", "document", chatID, threadID, filename, data, caption, silent)
}

// SendPhotoInThread uploads a photo into a Forum Topic via sendPhoto.
func (t *TelegramChannel) SendPhotoInThread(ctx context.Context, chatID string, threadID int64, filename string, data []byte, caption string, silent bool) (int64, error) {
	return t.sendMultipartInThread(ctx, "sendPhoto", "photo", chatID, threadID, filename, data, caption, silent)
}

// SendAnimationInThread uploads a silent MP4 or GIF animation into a Forum Topic via sendAnimation.
func (t *TelegramChannel) SendAnimationInThread(ctx context.Context, chatID string, threadID int64, filename string, data []byte, caption string, silent bool) (int64, error) {
	return t.sendMultipartInThread(ctx, "sendAnimation", "animation", chatID, threadID, filename, data, caption, silent)
}

func hasASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if b := s[i]; b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func attachmentMIMEContentType(filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".mp4":
		return "video/mp4"
	case ".gif":
		return "image/gif"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".md":
		return "text/markdown; charset=utf-8"
	default:
		return "application/octet-stream"
	}
}

// sendMultipartInThread uploads one multipart file field to the given Telegram Bot API method.
func (t *TelegramChannel) sendMultipartInThread(ctx context.Context, method, fieldName, chatID string, threadID int64, filename string, data []byte, caption string, silent bool) (int64, error) {
	if chatID == "" {
		chatID = t.ChatID
	}
	if hasASCIIControl(filename) {
		return 0, fmt.Errorf("invalid attachment filename %q (ASCII control character rejected)", filename)
	}
	rawName := strings.TrimSpace(filename)
	cleanName := filepath.Base(rawName)
	if rawName == "" || rawName == "." || rawName == ".." || cleanName == "." ||
		cleanName == string(filepath.Separator) || strings.Contains(rawName, "..") ||
		strings.ContainsAny(rawName, `/\`) {
		return 0, fmt.Errorf("invalid attachment filename %q (path traversal rejected)", filename)
	}
	if err := t.waitForSendSlot(ctx); err != nil {
		return 0, err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("chat_id", chatID)
	if threadID > 0 {
		_ = mw.WriteField("message_thread_id", fmt.Sprintf("%d", threadID))
	}
	if caption != "" {
		_ = mw.WriteField("caption", clampTelegramCaption(caption))
	}
	if silent {
		_ = mw.WriteField("disable_notification", "true")
	}
	partHeader := make(textproto.MIMEHeader)
	partHeader.Set("Content-Disposition", multipart.FileContentDisposition(fieldName, cleanName))
	partHeader.Set("Content-Type", attachmentMIMEContentType(cleanName))
	part, err := mw.CreatePart(partHeader)
	if err != nil {
		return 0, err
	}
	if _, err := part.Write(data); err != nil {
		return 0, err
	}
	if err := mw.Close(); err != nil {
		return 0, err
	}
	payload := buf.Bytes()
	contentType := mw.FormDataContentType()
	endpoint := fmt.Sprintf("%s/bot%s/%s", t.apiBase(), t.BotToken, method)
	maxRetries := t.Max429Retries
	if maxRetries == 0 {
		maxRetries = 3
	}
	maxWait := 30 * time.Second
	if t.MaxRetryAfterSec > 0 {
		maxWait = time.Duration(t.MaxRetryAfterSec) * time.Second
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", contentType)
		resp, err := t.httpClient().Do(req)
		if err != nil {
			return 0, err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests && attempt < maxRetries {
			wait, ok := retryAfterFromBody(body)
			if !ok {
				wait = time.Second
			}
			if wait > maxWait {
				wait = maxWait
			}
			if err := t.sleep(ctx, wait); err != nil {
				return 0, err
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return 0, fmt.Errorf("telegram %s HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var parsed struct {
			OK     bool `json:"ok"`
			Result struct {
				MessageID int64 `json:"message_id"`
			} `json:"result"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return 0, err
		}
		return parsed.Result.MessageID, nil
	}
}

func clampTelegramCaption(s string) string {
	const limit = 1000
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit-1]) + "…"
}

func sanitizeForumTopicName(name string) string {
	runes := []rune(strings.TrimSpace(strings.ReplaceAll(name, "\n", " ")))
	if len(runes) > 128 {
		runes = runes[:128]
	}
	return string(runes)
}

// parseRetryAfterHeader honors RFC 7231 / Telegram HTTP Retry-After seconds on getUpdates 429.
func parseRetryAfterHeader(v string) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second)), true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d, true
		}
	}
	return 0, false
}

func encodeTelegramURL(base, token, method string, values url.Values) string {
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = "https://api.telegram.org"
	}
	return fmt.Sprintf("%s/bot%s/%s?%s", base, token, method, values.Encode())
}
