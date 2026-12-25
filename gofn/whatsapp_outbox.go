package main

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"
)

func (s *server) startWhatsAppOutbox(ctx context.Context) {
	if s.wa == nil {
		return
	}
	s.resetStaleWhatsAppOutbox(ctx)
	interval := time.Duration(getenvInt64("WHATSAPP_OUTBOX_INTERVAL_SECONDS", 5)) * time.Second
	if interval < time.Second {
		interval = 5 * time.Second
	}
	go func() {
		time.Sleep(2 * time.Second)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				sendCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
				s.processWhatsAppOutbox(sendCtx)
				cancel()
			}
		}
	}()
	log.Printf("[whatsapp] outbox worker started interval=%s", interval)
}

func (s *server) resetStaleWhatsAppOutbox(ctx context.Context) {
	cutoff := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
	_ = s.restPatch(ctx, "whatsapp_outbox",
		"status=eq.sending,updated_at=lt."+url.QueryEscape(cutoff),
		map[string]any{"status": "pending", "updated_at": time.Now().UTC().Format(time.RFC3339)})
}

func (s *server) processWhatsAppOutbox(ctx context.Context) {
	if s.wa == nil {
		return
	}
	if !s.whatsappMu.TryLock() {
		return
	}
	defer s.whatsappMu.Unlock()

	now := time.Now().UTC().Format(time.RFC3339)
	body, _, err := s.doRest(ctx, "whatsapp_outbox", url.Values{
		"select":          {"*"},
		"status":          {"eq.pending"},
		"next_attempt_at": {"lte." + now},
		"order":           {"next_attempt_at.asc"},
		"limit":           {fmt.Sprintf("%d", whatsAppBatchSize())},
	})
	if err != nil {
		log.Printf("[whatsapp] outbox query failed: %v", err)
		return
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		log.Printf("[whatsapp] outbox decode failed: %v", err)
		return
	}
	for _, row := range rows {
		if whatsAppQuietNow() && !isInteractiveWhatsAppTemplate(toStr(row["template_key"])) {
			continue
		}
		s.processWhatsAppRow(ctx, row)
	}
}

func (s *server) processWhatsAppRow(ctx context.Context, row map[string]any) {
	id := strings.TrimSpace(toStr(row["id"]))
	phone := strings.TrimSpace(toStr(row["to_phone"]))
	message := strings.TrimSpace(toStr(row["body"]))
	if id == "" || message == "" {
		return
	}
	attempts := int(toFloat(row["attempts"])) + 1
	if _, _, _, ok := normalizeWhatsAppTarget(phone); !ok {
		s.finishWhatsAppOutbox(ctx, id, "failed", attempts, "invalid recipient phone or group", "")
		return
	}
	if err := s.restPatch(ctx, "whatsapp_outbox", "id=eq."+url.QueryEscape(id), map[string]any{
		"status":     "sending",
		"attempts":   attempts,
		"updated_at": time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		log.Printf("[whatsapp] claim %s failed: %v", id, err)
		return
	}

	templateKey := strings.TrimSpace(toStr(row["template_key"]))
	payload, _ := row["payload"].(map[string]any)
	var messageID string
	var sendErr error
	if templateKey == "contact_card" {
		contactName := strings.TrimSpace(toStr(payload["contact_name"]))
		if contactName == "" {
			contactName = getenv("WHATSAPP_CONTACT_NAME", "Salt Media News Desk")
		}
		contactNumber := strings.TrimSpace(toStr(payload["contact_number"]))
		messageID, sendErr = s.wa.sendContact(ctx, phone, contactName, contactNumber, id)
	} else {
		messageID, sendErr = s.wa.sendText(ctx, phone, message, id)
	}
	if sendErr == nil {
		s.finishWhatsAppOutbox(ctx, id, "sent", attempts, "", messageID)
		log.Printf("[whatsapp] sent outbox=%s phone=%s", id, maskPhone(phone))
		return
	}

	maxAttempts := int(getenvInt64("WHATSAPP_MAX_ATTEMPTS", 5))
	if maxAttempts < 1 {
		maxAttempts = 5
	}
	if e, ok := sendErr.(*openWAError); ok && e.permanent() {
		s.finishWhatsAppOutbox(ctx, id, "failed", attempts, sendErr.Error(), "")
		log.Printf("[whatsapp] permanent failure outbox=%s phone=%s: %v", id, maskPhone(phone), sendErr)
		return
	}
	if attempts >= maxAttempts {
		s.finishWhatsAppOutbox(ctx, id, "failed", attempts, sendErr.Error(), "")
		log.Printf("[whatsapp] exhausted outbox=%s attempts=%d: %v", id, attempts, sendErr)
		return
	}
	delay := whatsAppRetryDelay(attempts, sendErr)
	next := time.Now().UTC().Add(delay).Format(time.RFC3339)
	if err := s.restPatch(ctx, "whatsapp_outbox", "id=eq."+url.QueryEscape(id), map[string]any{
		"status":          "pending",
		"next_attempt_at": next,
		"last_error":      truncateWhatsAppText(sendErr.Error(), 500),
		"updated_at":      time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		log.Printf("[whatsapp] retry schedule %s failed: %v", id, err)
	}
	log.Printf("[whatsapp] retry outbox=%s in=%s: %v", id, delay, sendErr)
}

func (s *server) finishWhatsAppOutbox(ctx context.Context, id, status string, attempts int, errMsg, messageID string) {
	patch := map[string]any{
		"status":     status,
		"attempts":   attempts,
		"updated_at": time.Now().UTC().Format(time.RFC3339),
	}
	if status == "sent" {
		patch["sent_at"] = time.Now().UTC().Format(time.RFC3339)
	}
	if messageID != "" {
		patch["provider_message_id"] = messageID
	}
	if errMsg != "" {
		patch["last_error"] = truncateWhatsAppText(errMsg, 500)
	}
	if err := s.restPatch(ctx, "whatsapp_outbox", "id=eq."+url.QueryEscape(id), patch); err != nil {
		log.Printf("[whatsapp] finish %s failed: %v", id, err)
	}
}

func whatsAppRetryDelay(attempt int, err error) time.Duration {
	if e, ok := err.(*openWAError); ok && e.RetryAfter > 0 {
		return e.RetryAfter
	}
	delay := time.Minute
	for i := 1; i < attempt && delay < 30*time.Minute; i++ {
		delay *= 2
	}
	if delay > 30*time.Minute {
		delay = 30 * time.Minute
	}
	return delay
}

func whatsAppBatchSize() int {
	n := int(getenvInt64("WHATSAPP_BATCH_SIZE", 20))
	if n < 1 || n > 100 {
		return 20
	}
	return n
}

func whatsAppQuietNow() bool {
	raw := strings.TrimSpace(getenv("WHATSAPP_QUIET_HOURS", "21:00-07:00"))
	parts := strings.SplitN(raw, "-", 2)
	if len(parts) != 2 {
		return false
	}
	start, ok1 := whatsAppClockMinutes(parts[0])
	end, ok2 := whatsAppClockMinutes(parts[1])
	if !ok1 || !ok2 {
		return false
	}
	now := time.Now().In(eastAfrica)
	cur := now.Hour()*60 + now.Minute()
	if start == end {
		return false
	}
	if start < end {
		return cur >= start && cur < end
	}
	return cur >= start || cur < end
}

func whatsAppClockMinutes(raw string) (int, bool) {
	t, err := time.Parse("15:04", strings.TrimSpace(raw))
	if err != nil {
		return 0, false
	}
	return t.Hour()*60 + t.Minute(), true
}

func (s *server) insertWhatsAppOutbox(ctx context.Context, kind, recipientID, phone, templateKey, body, dedupe string, payload map[string]any) {
	if s.wa == nil {
		return
	}
	normalized, _, _, ok := normalizeWhatsAppTarget(phone)
	if !ok {
		log.Printf("[whatsapp] skipped invalid target kind=%s recipient=%s", kind, recipientID)
		return
	}
	if payload == nil {
		payload = map[string]any{}
	}
	row := map[string]any{
		"recipient_kind":  kind,
		"recipient_id":    recipientID,
		"to_phone":        normalized,
		"template_key":    templateKey,
		"payload":         payload,
		"body":            body,
		"status":          "pending",
		"next_attempt_at": time.Now().UTC().Format(time.RFC3339),
		"dedupe_key":      dedupe,
		"created_at":      time.Now().UTC().Format(time.RFC3339),
		"updated_at":      time.Now().UTC().Format(time.RFC3339),
	}
	if err := s.restPostRow(ctx, "whatsapp_outbox", row); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate") || strings.Contains(err.Error(), "23505") {
			return
		}
		log.Printf("[whatsapp] enqueue %s recipient=%s failed: %v", templateKey, recipientID, err)
	}
}

func (s *server) queueStoryReviewWhatsApp(storyID, reporterID, actorID, platform, note, reason, status, rejectionState, title, storyDate string) {
	go func() {
		if s.wa == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		reporter, err := s.fetchReporter(ctx, reporterID)
		if err != nil || !whatsAppRecipientReady(reporter) {
			return
		}
		reviewerName, reviewerEmail := s.userLabel(ctx, actorID)
		reviewer := reviewerName
		if reviewer == "" {
			reviewer = reviewerEmail
		}
		if reviewer == "" {
			reviewer = "An editor"
		}
		statusLabel := reviewStatusEmailLabel(status, rejectionState)
		platformLabel := reviewPlatformEmailLabel(platform)
		reasonLabel := reviewReasonEmailLabel(reason)
		link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/stories/" + storyID
		var text strings.Builder
		fmt.Fprintf(&text, "Salt Media News Desk\n\n%s: %s\n", statusLabel, truncateWhatsAppText(title, 140))
		fmt.Fprintf(&text, "%s filing · %s\n", platformLabel, storyDate)
		if n := strings.TrimSpace(note); n != "" {
			fmt.Fprintf(&text, "\nNote from %s:\n%s\n", reviewer, truncateWhatsAppText(n, 500))
		}
		if reasonLabel != "" {
			fmt.Fprintf(&text, "Reason: %s\n", reasonLabel)
		}
		fmt.Fprintf(&text, "\nOpen: %s\n\nReply STOP to stop WhatsApp alerts.", link)
		sum := sha1.Sum([]byte(note + "|" + reason))
		dedupe := fmt.Sprintf("story-review:%s:%s:%s:%s:%x", storyID, platform, status, actorID, sum)
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, toStr(reporter["phone"]), "story_review", text.String(), dedupe, map[string]any{
			"story_id": storyID, "platform": platform, "status": status, "actor_id": actorID,
		})
	}()
}

func (s *server) queuePitchCreatedWhatsApp(actorID, reporterID, pitchID, title, summary, priority, dueDate, status string, platforms []string, event string) {
	if isInternalTestTitle(title) {
		log.Printf("[whatsapp-pitch] skipped trial/demo alert pitch=%s title=%q", pitchID, title)
		return
	}
	go func() {
		if s.wa == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		creatorName, creatorEmail := s.userLabel(ctx, actorID)
		creator := creatorName
		if creator == "" {
			creator = creatorEmail
		}
		if creator == "" {
			creator = "A staff member"
		}
		reporterName := ""
		if reporterID != "" {
			if rep, err := s.fetchReporter(ctx, reporterID); err == nil {
				reporterName = strings.TrimSpace(toStr(rep["full_name"]))
			}
		}
		labels := make([]string, 0, len(platforms))
		for _, p := range platforms {
			labels = append(labels, pitchPlatformLabel(p))
		}
		if len(labels) == 0 {
			labels = []string{"—"}
		}
		link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/pitches"
		priorityLabel := priority
		if priorityLabel != "" {
			priorityLabel = strings.ToUpper(priorityLabel[:1]) + priorityLabel[1:]
		}
		buildPitchAlert := func(isGroup, allowGroupReview bool) string {
			var text strings.Builder
			fmt.Fprintf(&text, "Salt Media News Desk\n\nNew pitch: %s\n", truncateWhatsAppText(title, 140))
			fmt.Fprintf(&text, "By %s\n", creator)
			if reporterName != "" {
				fmt.Fprintf(&text, "For %s\n", reporterName)
			}
			fmt.Fprintf(&text, "Platforms: %s\nPriority: %s\nStatus: %s\n", strings.Join(labels, ", "), priorityLabel, statusLabelForPitch(status))
			if dueDate != "" {
				fmt.Fprintf(&text, "Due: %s\n", dueDate)
			}
			if strings.TrimSpace(summary) != "" {
				fmt.Fprintf(&text, "\n%s\n", truncateWhatsAppText(summary, 400))
			}
			if isGroup {
				if allowGroupReview {
					fmt.Fprintf(&text, "\nOpen: %s\n\nQuote-reply APPROVED or DENIED <reason> to review.", link)
				} else {
					fmt.Fprintf(&text, "\nOpen: %s", link)
				}
			} else {
				fmt.Fprintf(&text, "\nOpen: %s\n\nReply APPROVED or DENIED to review.\nReply STOP to stop WhatsApp alerts.", link)
			}
			return text.String()
		}

		groupRoutes, suppressStaffDMs := s.matchingWhatsAppGroupRoutes(ctx, "pitch", platforms)
		for _, route := range groupRoutes {
			s.insertWhatsAppOutbox(ctx, "group", route.GroupJID, route.GroupJID, "pitch_created",
				buildPitchAlert(true, route.AllowGroupReview),
				fmt.Sprintf("pitch-%s:%s:group:%s", event, pitchID, route.GroupJID),
				map[string]any{"pitch_id": pitchID, "event": event, "group_jid": route.GroupJID})
		}
		if suppressStaffDMs {
			return
		}

		body, _, err := s.doRest(ctx, "users", url.Values{
			"select":     {"id,name,phone,whatsapp_alerts,whatsapp_opted_out_at"},
			"role":       {"in.(admin,editor)"},
			"is_blocked": {"eq.false"},
		})
		if err != nil {
			return
		}
		var users []map[string]any
		_ = json.Unmarshal(body, &users)
		seen := map[string]bool{}
		dmText := buildPitchAlert(false, false)
		for _, user := range users {
			uid := strings.TrimSpace(toStr(user["id"]))
			if uid == "" || uid == actorID || !whatsAppRecipientReady(user) {
				continue
			}
			phone, _ := normalizeWhatsAppPhone(toStr(user["phone"]))
			if seen[phone] {
				continue
			}
			seen[phone] = true
			s.insertWhatsAppOutbox(ctx, "staff", uid, phone, "pitch_created", dmText, fmt.Sprintf("pitch-%s:%s:%s", event, pitchID, uid), map[string]any{
				"pitch_id": pitchID, "event": event,
			})
		}
	}()
}

func (s *server) queuePitchStatusWhatsApp(pitch map[string]any, status, reason, actorID string) {
	go func() {
		if s.wa == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		reporterID := toStr(pitch["reporter_id"])
		if reporterID == "" {
			return
		}
		reporter, err := s.fetchReporter(ctx, reporterID)
		if err != nil || !whatsAppRecipientReady(reporter) {
			return
		}
		title := toStr(pitch["title"])
		link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/pitches"
		var text strings.Builder
		fmt.Fprintf(&text, "Salt Media News Desk\n\nPitch %s: %s\n", strings.ToLower(statusLabelForPitch(status)), truncateWhatsAppText(title, 140))
		if strings.TrimSpace(reason) != "" {
			fmt.Fprintf(&text, "\nReason:\n%s\n", truncateWhatsAppText(reason, 500))
		}
		if status == "approved" || status == "assigned" || status == "accepted" {
			fmt.Fprintf(&text, "\nReply FILE to start this story on WhatsApp.\nOpen: %s\n\nReply STOP to stop WhatsApp alerts.", link)
		} else {
			fmt.Fprintf(&text, "\nOpen: %s\n\nReply STOP to stop WhatsApp alerts.", link)
		}
		sum := sha1.Sum([]byte(reason))
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, toStr(reporter["phone"]), "pitch_status", text.String(), fmt.Sprintf("pitch-status:%s:%s:%s:%x", toStr(pitch["id"]), status, actorID, sum), map[string]any{
			"pitch_id": toStr(pitch["id"]), "status": status,
		})
	}()
}

func (s *server) queueReporterInviteWhatsApp(inviteID, name, phone, link, expires, role string) {
	go func() {
		if s.wa == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		roleLabel := "reporter"
		roleArticle := "a"
		if strings.EqualFold(role, "editor") {
			roleLabel = "editor"
			roleArticle = "an"
		}
		var text strings.Builder
		fmt.Fprintf(&text, "Salt Media News Desk\n\nHi %s, you have been invited to join Salt Media's Story Desk as %s %s.\n\nOpen this link and sign in with Google to accept:\n%s\n\nThe invite expires on %s.", name, roleArticle, roleLabel, link, expires)
		s.insertWhatsAppOutbox(ctx, "invite", inviteID, phone, "reporter_invite", text.String(), "invite:"+inviteID, map[string]any{"invite_id": inviteID})
	}()
}

func whatsAppRecipientReady(row map[string]any) bool {
	if row == nil {
		return false
	}
	if b, ok := row["whatsapp_alerts"].(bool); !ok || !b {
		return false
	}
	if strings.TrimSpace(toStr(row["whatsapp_opted_out_at"])) != "" {
		return false
	}
	_, ok := normalizeWhatsAppPhone(toStr(row["phone"]))
	return ok
}

func maskPhone(phone string) string {
	phone = strings.TrimSpace(phone)
	if len(phone) <= 4 {
		return "***"
	}
	return strings.Repeat("*", len(phone)-4) + phone[len(phone)-4:]
}

func (s *server) queueWhatsAppContactCard(kind, recipientID, phone string) {
	if s.wa == nil {
		return
	}
	normalized, ok := normalizeWhatsAppPhone(phone)
	if !ok {
		return
	}
	gateway, ok := normalizeWhatsAppPhone(getenv("WHATSAPP_GATEWAY_NUMBER", "256772846163"))
	if !ok {
		log.Printf("[whatsapp] contact card skipped: invalid WHATSAPP_GATEWAY_NUMBER")
		return
	}
	contactName := strings.TrimSpace(getenv("WHATSAPP_CONTACT_NAME", "Salt Media News Desk"))
	if contactName == "" {
		contactName = "Salt Media News Desk"
	}
	dedupe := fmt.Sprintf("contact-card:%s:%s:%s:%s", kind, recipientID, normalized, contactName)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		s.insertWhatsAppOutbox(ctx, kind, recipientID, normalized, "contact_card", "Salt Media News Desk contact card", dedupe, map[string]any{
			"contact_name":   contactName,
			"contact_number": gateway,
		})
	}()
}

func isInteractiveWhatsAppTemplate(key string) bool {
	switch key {
	case "pitch_flow", "pitch_help", "pitch_received", "pitch_review_help", "pitch_review_ack", "story_flow", "story_review_help", "story_review_ack":
		return true
	default:
		return false
	}
}

func (s *server) queueStorySubmittedWhatsApp(storyID, actorID, title, storyDate, summary string, platforms []string) {
	if isInternalTestTitle(title) {
		log.Printf("[whatsapp-story] skipped trial/demo alert story=%s title=%q", storyID, title)
		return
	}
	go func() {
		if s.wa == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		reporterName := ""
		if rep, err := s.fetchReporter(ctx, actorID); err == nil {
			reporterName = strings.TrimSpace(toStr(rep["full_name"]))
		}
		if reporterName == "" {
			reporterName, _ = s.userLabel(ctx, actorID)
		}
		if reporterName == "" {
			reporterName = "A reporter"
		}
		labels := make([]string, 0, len(platforms))
		for _, p := range platforms {
			labels = append(labels, pitchPlatformLabel(p))
		}
		if len(labels) == 0 {
			labels = []string{"—"}
		}
		link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/story-audit/" + storyID
		buildStoryAlert := func(isGroup, allowGroupReview bool) string {
			var text strings.Builder
			fmt.Fprintf(&text, "Salt Media News Desk\n\nNew story submitted: %s\n", truncateWhatsAppText(title, 140))
			fmt.Fprintf(&text, "By %s\nPlatforms: %s\nDate: %s\n", reporterName, strings.Join(labels, ", "), storyDate)
			if strings.TrimSpace(summary) != "" {
				fmt.Fprintf(&text, "\nSummary:\n%s\n", truncateWhatsAppText(summary, 500))
			}
			fmt.Fprintf(&text, "\nOpen the Story Desk to review it: %s", link)
			if isGroup && allowGroupReview {
				fmt.Fprintf(&text, "\n\nQuote-reply APPROVED or DENIED <reason> to review.")
			}
			return text.String()
		}

		version := time.Now().UTC().Format("20060102T150405")
		groupRoutes, suppressStaffDMs := s.matchingWhatsAppGroupRoutes(ctx, "story", platforms)
		for _, route := range groupRoutes {
			s.insertWhatsAppOutbox(ctx, "group", route.GroupJID, route.GroupJID, "story_submitted",
				buildStoryAlert(true, route.AllowGroupReview),
				fmt.Sprintf("story-submitted:%s:group:%s:%s", storyID, route.GroupJID, version),
				map[string]any{"story_id": storyID, "event": "submitted", "group_jid": route.GroupJID})
		}
		if suppressStaffDMs {
			return
		}

		body, _, err := s.doRest(ctx, "users", url.Values{
			"select":     {"id,name,phone,whatsapp_alerts,whatsapp_opted_out_at"},
			"role":       {"in.(admin,editor)"},
			"is_blocked": {"eq.false"},
		})
		if err != nil {
			return
		}
		var users []map[string]any
		_ = json.Unmarshal(body, &users)
		seen := map[string]bool{}
		dmText := buildStoryAlert(false, false)
		for _, user := range users {
			uid := strings.TrimSpace(toStr(user["id"]))
			if uid == "" || uid == actorID || !whatsAppRecipientReady(user) {
				continue
			}
			phone, _ := normalizeWhatsAppPhone(toStr(user["phone"]))
			if seen[phone] {
				continue
			}
			seen[phone] = true
			s.insertWhatsAppOutbox(ctx, "staff", uid, phone, "story_submitted", dmText,
				fmt.Sprintf("story-submitted:%s:%s:%s", storyID, uid, version), map[string]any{
					"story_id": storyID, "event": "submitted",
				})
		}
	}()
}
