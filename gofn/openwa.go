package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// openWAClient is a small OpenWA REST client. OpenWA is an unofficial
// WhatsApp gateway: sends are best-effort and must always keep an email/FCM
// fallback. The client only sends plain text for Story Desk alerts.
type openWAClient struct {
	baseURL   string
	apiKey    string
	sessionID string
	client    *http.Client
	dryRun    bool
}

type openWAError struct {
	Status     int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *openWAError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("openwa %d: %s", e.Status, e.Message)
	}
	return fmt.Sprintf("openwa status %d", e.Status)
}

func (e *openWAError) permanent() bool {
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests && e.Status != http.StatusConflict
}

func newOpenWAClient() *openWAClient {
	if !getenvBool("WHATSAPP_ENABLED", false) {
		log.Printf("[whatsapp] disabled; set WHATSAPP_ENABLED=true to enable")
		return nil
	}
	base := strings.TrimSuffix(strings.TrimSpace(getenv("OPENWA_BASE_URL", "")), "/")
	key := strings.TrimSpace(os.Getenv("OPENWA_API_KEY"))
	sessionID := strings.TrimSpace(os.Getenv("OPENWA_SESSION_ID"))
	if base == "" || key == "" || sessionID == "" {
		log.Printf("[whatsapp] disabled: OPENWA_BASE_URL, OPENWA_API_KEY and OPENWA_SESSION_ID are required")
		return nil
	}
	return &openWAClient{
		baseURL:   base,
		apiKey:    key,
		sessionID: sessionID,
		client:    &http.Client{Timeout: 35 * time.Second},
		dryRun:    getenvBool("WHATSAPP_DRY_RUN", false),
	}
}

func (c *openWAClient) sendText(ctx context.Context, phone, text, idempotencyKey string) (string, error) {
	target, chatID, _, ok := normalizeWhatsAppTarget(phone)
	if !ok {
		return "", &openWAError{Status: http.StatusBadRequest, Message: "invalid phone number or group id"}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", &openWAError{Status: http.StatusBadRequest, Message: "empty message"}
	}
	if r := []rune(text); len(r) > 4096 {
		text = string(r[:4096])
	}
	if c.dryRun {
		log.Printf("[whatsapp] dry-run to=%s text=%q", maskPhone(target), truncateWhatsAppText(text, 160))
		return "dry-run", nil
	}
	payload, _ := json.Marshal(map[string]any{
		"chatId": chatID,
		"text":   text,
	})
	u := c.baseURL + "/sessions/" + url.PathEscape(c.sessionID) + "/messages/send-text"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		out := map[string]any{}
		_ = json.Unmarshal(body, &out)
		msg := toStr(out["message"])
		if msg == "" {
			msg = toStr(out["error"])
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		code := toStr(out["code"])
		retry := time.Duration(0)
		if sec := toFloat(out["retryAfterSeconds"]); sec > 0 {
			retry = time.Duration(sec) * time.Second
		}
		return "", &openWAError{Status: resp.StatusCode, Code: code, Message: truncateWhatsAppText(msg, 500), RetryAfter: retry}
	}
	var out struct {
		MessageID string `json:"messageId"`
	}
	_ = json.Unmarshal(body, &out)
	return strings.TrimSpace(out.MessageID), nil
}

func (c *openWAClient) editText(ctx context.Context, phone, messageID, text string) error {
	target, chatID, _, ok := normalizeWhatsAppTarget(phone)
	if !ok {
		return &openWAError{Status: http.StatusBadRequest, Message: "invalid phone number or group id"}
	}
	messageID = strings.TrimSpace(messageID)
	text = strings.TrimSpace(text)
	if messageID == "" || text == "" {
		return &openWAError{Status: http.StatusBadRequest, Message: "messageId and text are required"}
	}
	if r := []rune(text); len(r) > 4096 {
		text = string(r[:4096])
	}
	if c.dryRun {
		log.Printf("[whatsapp] dry-run edit to=%s id=%s text=%q", maskPhone(target), messageID, truncateWhatsAppText(text, 160))
		return nil
	}
	payload, _ := json.Marshal(map[string]any{
		"chatId":    chatID,
		"messageId": messageID,
		"body":      text,
	})
	u := c.baseURL + "/sessions/" + url.PathEscape(c.sessionID) + "/messages/edit"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		out := map[string]any{}
		_ = json.Unmarshal(body, &out)
		msg := toStr(out["message"])
		if msg == "" {
			msg = toStr(out["error"])
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		code := toStr(out["code"])
		retry := time.Duration(0)
		if sec := toFloat(out["retryAfterSeconds"]); sec > 0 {
			retry = time.Duration(sec) * time.Second
		}
		return &openWAError{Status: resp.StatusCode, Code: code, Message: truncateWhatsAppText(msg, 500), RetryAfter: retry}
	}
	return nil
}

func (c *openWAClient) reactMessage(ctx context.Context, phone, messageID, emoji string) error {
	target, chatID, _, ok := normalizeWhatsAppTarget(phone)
	if !ok {
		return &openWAError{Status: http.StatusBadRequest, Message: "invalid phone number or group id"}
	}
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return &openWAError{Status: http.StatusBadRequest, Message: "messageId is required"}
	}
	if c.dryRun {
		log.Printf("[whatsapp] dry-run react to=%s id=%s emoji=%q", maskPhone(target), messageID, emoji)
		return nil
	}
	payload, _ := json.Marshal(map[string]any{
		"chatId":    chatID,
		"messageId": messageID,
		"emoji":     emoji,
	})
	u := c.baseURL + "/sessions/" + url.PathEscape(c.sessionID) + "/messages/react"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		out := map[string]any{}
		_ = json.Unmarshal(body, &out)
		msg := toStr(out["message"])
		if msg == "" {
			msg = toStr(out["error"])
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		code := toStr(out["code"])
		retry := time.Duration(0)
		if sec := toFloat(out["retryAfterSeconds"]); sec > 0 {
			retry = time.Duration(sec) * time.Second
		}
		return &openWAError{Status: resp.StatusCode, Code: code, Message: truncateWhatsAppText(msg, 500), RetryAfter: retry}
	}
	return nil
}

func (c *openWAClient) replyText(ctx context.Context, phone, quotedMessageID, text string) (string, error) {
	target, chatID, _, ok := normalizeWhatsAppTarget(phone)
	if !ok {
		return "", &openWAError{Status: http.StatusBadRequest, Message: "invalid phone number or group id"}
	}
	quotedMessageID = strings.TrimSpace(quotedMessageID)
	text = strings.TrimSpace(text)
	if quotedMessageID == "" || text == "" {
		return "", &openWAError{Status: http.StatusBadRequest, Message: "quotedMessageId and text are required"}
	}
	if r := []rune(text); len(r) > 4096 {
		text = string(r[:4096])
	}
	if c.dryRun {
		log.Printf("[whatsapp] dry-run reply to=%s quote=%s text=%q", maskPhone(target), quotedMessageID, truncateWhatsAppText(text, 160))
		return "dry-run", nil
	}
	payload, _ := json.Marshal(map[string]any{
		"chatId":          chatID,
		"quotedMessageId": quotedMessageID,
		"text":            text,
	})
	u := c.baseURL + "/sessions/" + url.PathEscape(c.sessionID) + "/messages/reply"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		out := map[string]any{}
		_ = json.Unmarshal(body, &out)
		msg := toStr(out["message"])
		if msg == "" {
			msg = toStr(out["error"])
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		code := toStr(out["code"])
		retry := time.Duration(0)
		if sec := toFloat(out["retryAfterSeconds"]); sec > 0 {
			retry = time.Duration(sec) * time.Second
		}
		return "", &openWAError{Status: resp.StatusCode, Code: code, Message: truncateWhatsAppText(msg, 500), RetryAfter: retry}
	}
	var out struct {
		MessageID string `json:"messageId"`
	}
	_ = json.Unmarshal(body, &out)
	return strings.TrimSpace(out.MessageID), nil
}

func (c *openWAClient) sendContact(ctx context.Context, phone, contactName, contactNumber, idempotencyKey string) (string, error) {
	phone, ok := normalizeWhatsAppPhone(phone)
	if !ok {
		return "", &openWAError{Status: http.StatusBadRequest, Message: "invalid recipient phone number"}
	}
	contactNumber, ok = normalizeWhatsAppPhone(contactNumber)
	if !ok {
		return "", &openWAError{Status: http.StatusBadRequest, Message: "invalid contact number"}
	}
	contactName = strings.TrimSpace(contactName)
	if contactName == "" {
		return "", &openWAError{Status: http.StatusBadRequest, Message: "contact name is required"}
	}
	if c.dryRun {
		log.Printf("[whatsapp] dry-run contact card to=%s name=%q number=%s", maskPhone(phone), contactName, maskPhone(contactNumber))
		return "dry-run", nil
	}
	payload, _ := json.Marshal(map[string]any{
		"chatId":        phone + "@c.us",
		"contactName":   contactName,
		"contactNumber": contactNumber,
	})
	u := c.baseURL + "/sessions/" + url.PathEscape(c.sessionID) + "/messages/send-contact"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-API-Key", c.apiKey)
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		out := map[string]any{}
		_ = json.Unmarshal(body, &out)
		msg := toStr(out["message"])
		if msg == "" {
			msg = toStr(out["error"])
		}
		if msg == "" {
			msg = strings.TrimSpace(string(body))
		}
		code := toStr(out["code"])
		retry := time.Duration(0)
		if sec := toFloat(out["retryAfterSeconds"]); sec > 0 {
			retry = time.Duration(sec) * time.Second
		}
		return "", &openWAError{Status: resp.StatusCode, Code: code, Message: truncateWhatsAppText(msg, 500), RetryAfter: retry}
	}
	var out struct {
		MessageID string `json:"messageId"`
	}
	_ = json.Unmarshal(body, &out)
	return strings.TrimSpace(out.MessageID), nil
}

func normalizeWhatsAppPhone(raw string) (string, bool) {
	digits := strings.Map(func(r rune) rune {
		if unicode.IsDigit(r) {
			return r
		}
		return -1
	}, strings.TrimSpace(raw))
	if digits == "" {
		return "", false
	}
	switch {
	case strings.HasPrefix(digits, "256") && len(digits) == 12:
		return digits, true
	case strings.HasPrefix(digits, "0") && len(digits) == 10:
		return "256" + digits[1:], true
	case len(digits) == 9 && digits[0] == '7':
		return "256" + digits, true
	case len(digits) >= 10 && len(digits) <= 15:
		return digits, true
	default:
		return "", false
	}
}

func truncateWhatsAppText(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		return string(r[:max])
	}
	return string(r[:max-3]) + "..."
}

// handleOpenWAWebhook receives delivery/session events and STOP opt-outs.
// The OpenWA HMAC covers the raw body, so the body must be read before JSON.
func (s *server) handleOpenWAWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST only"})
		return
	}
	secret := strings.TrimSpace(os.Getenv("OPENWA_WEBHOOK_SECRET"))
	if secret == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "webhook secret not configured"})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "could not read body"})
		return
	}
	if !verifyOpenWASignature(raw, r.Header.Get("X-OpenWA-Signature"), secret) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid signature"})
		return
	}
	var event struct {
		Event          string         `json:"event"`
		SessionID      string         `json:"sessionId"`
		IdempotencyKey string         `json:"idempotencyKey"`
		Data           map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	switch event.Event {
	case "message.ack", "message.failed":
		messageID := toStr(event.Data["messageId"])
		if messageID == "" {
			messageID = toStr(event.Data["id"])
		}
		status := toStr(event.Data["status"])
		if event.Event == "message.failed" {
			status = "failed"
		}
		s.applyWhatsAppAck(ctx, messageID, status)
	case "message.received":
		body := strings.TrimSpace(toStr(event.Data["body"]))
		isGroup, _ := event.Data["isGroup"].(bool)
		if !isGroup && (strings.EqualFold(body, "STOP") || strings.EqualFold(body, "UNSUBSCRIBE")) {
			s.stopWhatsAppAlerts(ctx, toStr(event.Data["from"]))
			break
		}
		if !s.handleWhatsAppStoryReviewReason(ctx, event.Data, event.IdempotencyKey) &&
			!s.handleWhatsAppPitchReviewReason(ctx, event.Data, event.IdempotencyKey) &&
			!s.handleWhatsAppStoryReview(ctx, event.Data, event.IdempotencyKey) &&
			!s.handleWhatsAppPitchReview(ctx, event.Data, event.IdempotencyKey) &&
			!s.handleWhatsAppStoryMedia(ctx, event.Data, event.IdempotencyKey) &&
			!s.handleWhatsAppStory(ctx, event.Data, event.IdempotencyKey) {
			s.handleWhatsAppPitch(ctx, event.Data, event.IdempotencyKey)
		}
	case "session.status":
		status := toStr(event.Data["status"])
		if status != "" && status != "ready" {
			log.Printf("[whatsapp] session %s status=%s", event.SessionID, status)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func verifyOpenWASignature(raw []byte, signature, secret string) bool {
	signature = strings.TrimSpace(signature)
	if !strings.HasPrefix(signature, "sha256=") {
		return false
	}
	got, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(raw)
	return hmac.Equal(got, mac.Sum(nil))
}

func (s *server) applyWhatsAppAck(ctx context.Context, messageID, status string) {
	if messageID == "" {
		return
	}
	patch := map[string]any{"updated_at": time.Now().UTC().Format(time.RFC3339)}
	now := time.Now().UTC().Format(time.RFC3339)
	switch status {
	case "sent":
		patch["status"] = "sent"
		patch["sent_at"] = now
	case "delivered":
		patch["status"] = "delivered"
		patch["delivered_at"] = now
	case "read":
		patch["status"] = "read"
		patch["read_at"] = now
	case "failed":
		patch["status"] = "failed"
		patch["last_error"] = "delivery failed"
	default:
		return
	}
	if err := s.restPatch(ctx, "whatsapp_outbox", "provider_message_id=eq."+url.QueryEscape(messageID), patch); err != nil {
		log.Printf("[whatsapp] ack update failed message=%s status=%s: %v", messageID, status, err)
	}
}

func (s *server) stopWhatsAppAlerts(ctx context.Context, from string) {
	phone := strings.TrimSpace(from)
	if i := strings.Index(phone, "@"); i > 0 {
		phone = phone[:i]
	}
	normalized, ok := normalizeWhatsAppPhone(phone)
	if !ok {
		return
	}
	variants := phoneVariants(normalized)
	now := time.Now().UTC().Format(time.RFC3339)
	for _, variant := range variants {
		for _, table := range []string{"reporters", "users"} {
			filter := "phone=eq." + url.QueryEscape(variant)
			if err := s.restPatch(ctx, table, filter, map[string]any{
				"whatsapp_alerts":       false,
				"whatsapp_opted_out_at": now,
			}); err != nil {
				log.Printf("[whatsapp] opt-out patch %s phone=%s failed: %v", table, variant, err)
			}
		}
	}
	log.Printf("[whatsapp] opt-out received from %s", normalized)
}

func (s *server) handleSendWhatsAppTest(w http.ResponseWriter, r *http.Request) {
	if s.wa == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "whatsapp is not configured"})
		return
	}
	var in struct {
		To   string `json:"to"`
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	phone, ok := normalizeWhatsAppPhone(in.To)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid phone number"})
		return
	}
	if strings.TrimSpace(in.Text) == "" {
		in.Text = "Salt Media News Desk test message."
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	messageID, err := s.wa.sendText(ctx, phone, in.Text, "test-"+newUUID())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "messageId": messageID, "dryRun": s.wa.dryRun})
}

func whatsAppStoryMediaMaxBytes() int64 {
	n := getenvInt64("WHATSAPP_STORY_MAX_MEDIA_BYTES", 50<<20)
	if n < 1<<20 {
		return 50 << 20
	}
	return n
}

func whatsAppStoryMediaRoot() string {
	root := getenv("WHATSAPP_STORY_MEDIA_DIR", "/var/lib/salt-gofn/whatsapp-story")
	if err := os.MkdirAll(root, 0750); err == nil {
		return root
	}
	root = filepath.Join(os.TempDir(), "salt-whatsapp-story")
	_ = os.MkdirAll(root, 0750)
	return root
}

// downloadMedia streams a message's stored media to a temp file.
func (c *openWAClient) downloadMedia(ctx context.Context, chatID, messageID string) (string, string, int64, error) {
	return c.downloadMediaWithProgress(ctx, chatID, messageID, nil)
}

func (c *openWAClient) downloadMediaWithProgress(ctx context.Context, chatID, messageID string, onProgress func(int64, int64)) (string, string, int64, error) {
	u := c.baseURL + "/sessions/" + url.PathEscape(c.sessionID) +
		"/messages/" + url.PathEscape(chatID) + "/" + url.PathEscape(messageID) + "/media"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("X-API-Key", c.apiKey)
	resp, err := c.client.Do(req)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", "", 0, fmt.Errorf("openwa media read %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	f, err := os.CreateTemp(whatsAppStoryMediaRoot(), "wa-*.media")
	if err != nil {
		return "", "", 0, err
	}
	path := f.Name()
	limit := whatsAppStoryMediaMaxBytes()
	total := resp.ContentLength
	if total < 0 {
		total = 0
	}
	var dst io.Writer = f
	if onProgress != nil {
		dst = &storyProgressWriter{w: f, total: total, cb: onProgress}
	}
	n, copyErr := io.Copy(dst, io.LimitReader(resp.Body, limit+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(path)
		return "", "", 0, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(path)
		return "", "", 0, closeErr
	}
	if n > limit {
		_ = os.Remove(path)
		return "", "", 0, fmt.Errorf("WhatsApp media is over the %d MB limit", limit>>20)
	}
	if n == 0 {
		_ = os.Remove(path)
		return "", "", 0, fmt.Errorf("WhatsApp media is empty")
	}
	if onProgress != nil {
		onProgress(n, total)
	}
	mimeType := resp.Header.Get("Content-Type")
	if i := strings.Index(mimeType, ";"); i >= 0 {
		mimeType = strings.TrimSpace(mimeType[:i])
	}
	return path, mimeType, n, nil
}
