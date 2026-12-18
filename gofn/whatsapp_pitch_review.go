package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
)

func isWhatsAppPitchReviewCommand(body string) bool {
	fields := strings.Fields(strings.TrimSpace(body))
	if len(fields) == 0 {
		return false
	}
	first := strings.TrimRight(strings.ToLower(fields[0]), ":")
	switch first {
	case "approve", "approved", "yes", "deny", "denied", "reject", "rejected":
		return true
	default:
		return false
	}
}

func parseWhatsAppPitchReview(body string) (action, reason string) {
	trimmed := strings.TrimSpace(body)
	first := strings.ToLower(trimmed)
	if i := strings.IndexAny(trimmed, " \t\n"); i >= 0 {
		first = strings.ToLower(trimmed[:i])
		reason = strings.TrimSpace(trimmed[i+1:])
	}
	first = strings.TrimRight(first, ":")
	switch first {
	case "approve", "approved", "yes":
		return "approve", ""
	case "deny", "denied", "reject", "rejected":
		reason = strings.TrimSpace(strings.TrimPrefix(reason, ":"))
		return "reject", reason
	}
	return "", ""
}

func (s *server) whatsAppStaffByPhone(ctx context.Context, phone string) (map[string]any, error) {
	normalized, ok := normalizeWhatsAppPhone(phone)
	if !ok {
		return nil, fmt.Errorf("invalid phone")
	}
	for _, variant := range phoneVariants(normalized) {
		body, _, err := s.doRest(ctx, "users", url.Values{
			"select":     {"*"},
			"phone":      {"eq." + variant},
			"role":       {"in.(admin,editor)"},
			"is_blocked": {"eq.false"},
			"limit":      {"1"},
		})
		if err != nil {
			continue
		}
		var rows []map[string]any
		if json.Unmarshal(body, &rows) == nil && len(rows) > 0 {
			return rows[0], nil
		}
	}
	return nil, fmt.Errorf("no editor/admin for this phone")
}

func (s *server) quotedPitchForWhatsAppReview(ctx context.Context, data map[string]any) (map[string]any, bool) {
	quoted, ok := data["quotedMessage"].(map[string]any)
	if !ok {
		return nil, false
	}
	id := strings.TrimSpace(toStr(quoted["id"]))
	if id == "" {
		id = strings.TrimSpace(toStr(quoted["messageId"]))
	}
	if id == "" {
		return nil, false
	}
	body, _, err := s.doRest(ctx, "whatsapp_outbox", url.Values{
		"select":              {"payload"},
		"provider_message_id": {"eq." + id},
		"template_key":        {"eq.pitch_created"},
		"limit":               {"1"},
	})
	if err != nil {
		return nil, false
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
		return nil, false
	}
	payload, _ := rows[0]["payload"].(map[string]any)
	pitchID := strings.TrimSpace(toStr(payload["pitch_id"]))
	if pitchID == "" {
		return nil, false
	}
	pitch, err := s.pitchByID(ctx, pitchID)
	if err != nil {
		return nil, false
	}
	return pitch, true
}

func (s *server) pitchForWhatsAppReview(ctx context.Context, staffID, phone string, data map[string]any) (map[string]any, error) {
	if pitch, ok := s.quotedPitchForWhatsAppReview(ctx, data); ok {
		return pitch, nil
	}

	// If there is no quoted alert, check the staff member's own pending pitch
	// first so they receive the self-review explanation instead of "Which pitch?".
	for _, field := range []string{"created_by", "reporter_id"} {
		body, _, err := s.doRest(ctx, "pitches", url.Values{
			"select": {"*"},
			"status": {"in.(pending,changes_requested)"},
			field:    {"eq." + staffID},
			"order":  {"created_at.desc"},
			"limit":  {"1"},
		})
		if err != nil {
			continue
		}
		var own []map[string]any
		if json.Unmarshal(body, &own) == nil && len(own) > 0 {
			return own[0], nil
		}
	}

	normalized, ok := normalizeWhatsAppPhone(phone)
	if !ok {
		return nil, fmt.Errorf("invalid phone")
	}
	body, _, err := s.doRest(ctx, "whatsapp_outbox", url.Values{
		"select":       {"payload"},
		"template_key": {"eq.pitch_created"},
		"to_phone":     {"eq." + normalized},
		"status":       {"in.(sent,delivered,read)"},
		"order":        {"created_at.desc"},
		"limit":        {"10"},
	})
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil {
		return nil, fmt.Errorf("could not read pitch alerts")
	}
	for _, row := range rows {
		payload, _ := row["payload"].(map[string]any)
		pitchID := strings.TrimSpace(toStr(payload["pitch_id"]))
		if pitchID == "" {
			continue
		}
		pitch, err := s.pitchByID(ctx, pitchID)
		if err != nil {
			continue
		}
		status := toStr(pitch["status"])
		if status == "pending" || status == "changes_requested" {
			return pitch, nil
		}
	}
	return nil, fmt.Errorf("no pending pitch alert found")
}

func (s *server) getWhatsAppPitchReviewSession(ctx context.Context, staffID string) map[string]any {
	body, _, err := s.doRest(ctx, "whatsapp_pitch_review_sessions", url.Values{
		"select":   {"*"},
		"staff_id": {"eq." + staffID},
		"limit":    {"1"},
	})
	if err != nil {
		return nil
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
		return nil
	}
	session := rows[0]
	if exp := strings.TrimSpace(toStr(session["expires_at"])); exp != "" {
		if t, err := time.Parse(time.RFC3339, exp); err == nil && time.Now().After(t) {
			_ = s.restDelete(ctx, "whatsapp_pitch_review_sessions", "staff_id=eq."+url.QueryEscape(staffID))
			return nil
		}
	}
	return session
}

func (s *server) setWhatsAppPitchReviewSession(ctx context.Context, staffID, phone, pitchID string) error {
	row := map[string]any{
		"staff_id":   staffID,
		"phone":      phone,
		"pitch_id":   pitchID,
		"expires_at": time.Now().UTC().Add(15 * time.Minute).Format(time.RFC3339),
	}
	existing, _, err := s.doRest(ctx, "whatsapp_pitch_review_sessions", url.Values{
		"select":   {"staff_id"},
		"staff_id": {"eq." + staffID},
		"limit":    {"1"},
	})
	if err == nil {
		var rows []map[string]any
		if json.Unmarshal(existing, &rows) == nil && len(rows) > 0 {
			delete(row, "staff_id")
			return s.restPatch(ctx, "whatsapp_pitch_review_sessions", "staff_id=eq."+url.QueryEscape(staffID), row)
		}
	}
	return s.restPostRow(ctx, "whatsapp_pitch_review_sessions", row)
}

func (s *server) clearWhatsAppPitchReviewSession(ctx context.Context, staffID string) {
	_ = s.restDelete(ctx, "whatsapp_pitch_review_sessions", "staff_id=eq."+url.QueryEscape(staffID))
}

func (s *server) handleWhatsAppPitchReview(ctx context.Context, data map[string]any, idempotencyKey string) bool {
	body := strings.TrimSpace(toStr(data["body"]))
	if !isWhatsAppPitchReviewCommand(body) {
		return false
	}
	if b, _ := data["fromMe"].(bool); b {
		return false
	}
	isGroup, _ := data["isGroup"].(bool)
	var groupRoute *whatsAppGroupRoute
	if isGroup {
		groupRoute = s.whatsAppReviewGroupRoute(ctx, toStr(data["chatId"]))
		if groupRoute == nil {
			return false
		}
	}
	var phone string
	if isGroup {
		phone = whatsAppGroupSenderPhone(data)
	} else {
		phone = whatsAppSenderPhone(data)
	}
	if phone == "" {
		return false
	}
	staff, err := s.whatsAppStaffByPhone(ctx, phone)
	if err != nil {
		return false
	}
	staffID := toStr(staff["id"])
	replyPhone := toStr(staff["phone"])
	sourceID := strings.TrimSpace(toStr(data["id"]))
	if sourceID == "" {
		sourceID = strings.TrimSpace(idempotencyKey)
	}
	action, reason := parseWhatsAppPitchReview(body)

	var pitch map[string]any
	if isGroup {
		// In groups, strictly require quote-replying to a bot pitch alert so
		// casual "yes" / "approved" chat messages are never misread.
		var ok bool
		pitch, ok = s.quotedPitchForWhatsAppReview(ctx, data)
		if !ok {
			return false
		}
	}
	if !s.claimWhatsAppInbound(ctx, sourceID, staffID) {
		return true
	}
	sendReply := func(template, msg string) {
		if isGroup && groupRoute != nil {
			s.sendGroupReviewReply(ctx, groupRoute.GroupJID, sourceID, template, msg)
			return
		}
		s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, template, msg)
	}
	if !isGroup {
		pitch, err = s.pitchForWhatsAppReview(ctx, staffID, replyPhone, data)
		if err != nil {
			sendReply("pitch_review_help",
				"Which pitch?\n\nReply to/quote the pitch alert, or send APPROVED or DENIED after opening the latest alert.")
			return true
		}
	}
	if toStr(pitch["created_by"]) == staffID || toStr(pitch["reporter_id"]) == staffID {
		sendReply("pitch_review_help",
			"You can't approve or deny your own pitch. Another admin or editor must review it.")
		return true
	}
	if action == "reject" && reason == "" {
		if isGroup {
			sendReply("pitch_review_help",
				"Add a reason in the same message — quote-reply to the pitch alert with: DENIED <reason>")
			return true
		}
		if err := s.setWhatsAppPitchReviewSession(ctx, staffID, replyPhone, toStr(pitch["id"])); err != nil {
			log.Printf("[whatsapp-pitch-review] reason session failed staff=%s: %v", staffID, err)
		}
		sendReply("pitch_review_help",
			"Add a reason for denying this pitch.\n\nJust reply with the reason.")
		return true
	}
	next, err := s.reviewPitchFromWhatsApp(ctx, staffID, pitch, action, reason)
	if err != nil {
		sendReply("pitch_review_help", err.Error())
		return true
	}
	if !isGroup {
		title := toStr(pitch["title"])
		var msg string
		if next == "approved" {
			msg = fmt.Sprintf("Approved: %s\n\nThe reporter has been notified.", title)
		} else {
			msg = fmt.Sprintf("Denied: %s\nReason: %s\n\nThe reporter has been notified.", title, reason)
		}
		sendReply("pitch_review_ack", msg)
	}
	return true
}

func (s *server) reviewPitchFromWhatsApp(ctx context.Context, actorID string, pitch map[string]any, action, reason string) (string, error) {
	status := toStr(pitch["status"])
	if status != "pending" && status != "changes_requested" {
		return "", fmt.Errorf("%s", s.alreadyReviewedPitchMessage(ctx, pitch))
	}
	if toStr(pitch["created_by"]) == actorID || toStr(pitch["reporter_id"]) == actorID {
		return "", fmt.Errorf("You can't approve or deny your own pitch. Another admin or editor must review it.")
	}
	if action == "reject" && strings.TrimSpace(reason) == "" {
		return "", fmt.Errorf("A denial reason is required.")
	}
	next := "approved"
	if action == "reject" {
		next = "rejected"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.restPatch(ctx, "pitches", "id=eq."+url.QueryEscape(toStr(pitch["id"])), map[string]any{
		"status":      next,
		"reviewed_by": actorID,
		"reviewed_at": now,
		"review_note": strings.TrimSpace(reason),
	}); err != nil {
		return "", fmt.Errorf("I couldn't save that review. Please try again.")
	}
	s.recordStoryAudit(ctx, "pitch", toStr(pitch["id"]), action+"d", actorID, status, next, reason, nil)
	s.queuePitchStatusEmail(pitch, next, reason, actorID)
	s.queuePitchStatusWhatsApp(pitch, next, reason, actorID)
	s.syncPitchReviewWhatsAppAlerts(toStr(pitch["id"]), next, reason, actorID)
	s.emitEditorialEvent("pitch", toStr(pitch["id"]), next)
	s.clearWhatsAppPitchReviewSession(ctx, actorID)
	log.Printf("[whatsapp-pitch-review] %s pitch=%s by=%s", next, toStr(pitch["id"]), actorID)
	return next, nil
}

func (s *server) sendPitchReviewReply(ctx context.Context, staffID, phone, sourceID, template, body string) {
	dedupe := template + ":" + sourceID
	if strings.TrimSpace(sourceID) == "" {
		dedupe = template + ":" + newUUID()
	}
	s.insertWhatsAppOutbox(ctx, "staff", staffID, phone, template, body, dedupe, map[string]any{"source": "whatsapp"})
}

// handleWhatsAppPitchReviewReason accepts the reason after a bare DENIED.
// It returns true when the message was consumed by a pending review.
func (s *server) handleWhatsAppPitchReviewReason(ctx context.Context, data map[string]any, idempotencyKey string) bool {
	body := strings.TrimSpace(toStr(data["body"]))
	if body == "" || isWhatsAppPitchReviewCommand(body) || isWhatsAppPitchCommand(body) {
		return false
	}
	if b, _ := data["fromMe"].(bool); b {
		return false
	}
	if b, _ := data["isGroup"].(bool); b {
		return false
	}
	phone := whatsAppSenderPhone(data)
	if phone == "" {
		return false
	}
	staff, err := s.whatsAppStaffByPhone(ctx, phone)
	if err != nil {
		return false
	}
	staffID := toStr(staff["id"])
	replyPhone := toStr(staff["phone"])
	session := s.getWhatsAppPitchReviewSession(ctx, staffID)
	if session == nil {
		return false
	}
	sourceID := strings.TrimSpace(toStr(data["id"]))
	if sourceID == "" {
		sourceID = strings.TrimSpace(idempotencyKey)
	}
	if !s.claimWhatsAppInbound(ctx, sourceID, staffID) {
		return true
	}
	if strings.EqualFold(body, "cancel") {
		s.clearWhatsAppPitchReviewSession(ctx, staffID)
		s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "pitch_flow", "Review cancelled.")
		return true
	}
	pitch, err := s.pitchByID(ctx, toStr(session["pitch_id"]))
	if err != nil {
		s.clearWhatsAppPitchReviewSession(ctx, staffID)
		s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "pitch_review_help",
			"That pitch could not be found. Open Pitches and review it there.")
		return true
	}
	if _, err := s.reviewPitchFromWhatsApp(ctx, staffID, pitch, "reject", body); err != nil {
		s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "pitch_review_help", err.Error())
		return true
	}
	title := toStr(pitch["title"])
	s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "pitch_review_ack",
		fmt.Sprintf("Denied: %s\nReason: %s\n\nThe reporter has been notified.", title, body))
	return true
}
