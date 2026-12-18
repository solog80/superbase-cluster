package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"time"
)

func (s *server) quotedWhatsAppAlertTarget(ctx context.Context, data map[string]any) (kind, id string, ok bool) {
	quoted, hasQuote := data["quotedMessage"].(map[string]any)
	if !hasQuote {
		return "", "", false
	}
	qid := strings.TrimSpace(toStr(quoted["id"]))
	if qid == "" {
		qid = strings.TrimSpace(toStr(quoted["messageId"]))
	}
	if qid == "" {
		return "", "", false
	}
	body, _, qerr := s.doRest(ctx, "whatsapp_outbox", url.Values{
		"select":              {"template_key,payload"},
		"provider_message_id": {"eq." + qid},
		"limit":               {"1"},
	})
	if qerr != nil {
		return "", "", false
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
		return "", "", false
	}
	template := toStr(rows[0]["template_key"])
	payload, _ := rows[0]["payload"].(map[string]any)
	if template == "story_submitted" {
		if sid := strings.TrimSpace(toStr(payload["story_id"])); sid != "" {
			return "story", sid, true
		}
	}
	if template == "pitch_created" {
		if pid := strings.TrimSpace(toStr(payload["pitch_id"])); pid != "" {
			return "pitch", pid, true
		}
	}
	return "", "", false
}

func (s *server) whatsAppAlertTarget(ctx context.Context, phone string, data map[string]any) (kind, id string, err error) {
	if kind, id, ok := s.quotedWhatsAppAlertTarget(ctx, data); ok {
		return kind, id, nil
	}
	normalized, ok := normalizeWhatsAppPhone(phone)
	if !ok {
		return "", "", fmt.Errorf("invalid phone")
	}
	body, _, err := s.doRest(ctx, "whatsapp_outbox", url.Values{
		"select":       {"template_key,payload"},
		"template_key": {"in.(pitch_created,story_submitted)"},
		"to_phone":     {"eq." + normalized},
		"status":       {"in.(sent,delivered,read)"},
		"order":        {"created_at.desc"},
		"limit":        {"10"},
	})
	if err != nil {
		return "", "", err
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil {
		return "", "", fmt.Errorf("could not read alerts")
	}
	for _, row := range rows {
		template := toStr(row["template_key"])
		payload, _ := row["payload"].(map[string]any)
		switch template {
		case "story_submitted":
			sid := strings.TrimSpace(toStr(payload["story_id"]))
			if sid == "" {
				continue
			}
			story, serr := s.storyByID(ctx, sid)
			if serr != nil {
				continue
			}
			status := toStr(story["status"])
			if status == "submitted" || status == "partially_verified" || status == "changes_requested" {
				return "story", sid, nil
			}
		case "pitch_created":
			pid := strings.TrimSpace(toStr(payload["pitch_id"]))
			if pid == "" {
				continue
			}
			pitch, perr := s.pitchByID(ctx, pid)
			if perr != nil {
				continue
			}
			status := toStr(pitch["status"])
			if status == "pending" || status == "changes_requested" {
				return "pitch", pid, nil
			}
		}
	}
	return "", "", fmt.Errorf("no pending alert found")
}

func (s *server) getWhatsAppStoryReviewSession(ctx context.Context, staffID string) map[string]any {
	body, _, err := s.doRest(ctx, "whatsapp_story_review_sessions", url.Values{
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
			_ = s.restDelete(ctx, "whatsapp_story_review_sessions", "staff_id=eq."+url.QueryEscape(staffID))
			return nil
		}
	}
	return session
}

func (s *server) setWhatsAppStoryReviewSession(ctx context.Context, staffID, phone, storyID, action, step string, filingIDs []string, reason string) error {
	if filingIDs == nil {
		filingIDs = []string{}
	}
	row := map[string]any{
		"staff_id":   staffID,
		"phone":      phone,
		"story_id":   storyID,
		"action":     action,
		"step":       step,
		"filing_ids": filingIDs,
		"reason":     reason,
		"expires_at": time.Now().UTC().Add(15 * time.Minute).Format(time.RFC3339),
	}
	existing, _, err := s.doRest(ctx, "whatsapp_story_review_sessions", url.Values{
		"select":   {"staff_id"},
		"staff_id": {"eq." + staffID},
		"limit":    {"1"},
	})
	if err == nil {
		var rows []map[string]any
		if json.Unmarshal(existing, &rows) == nil && len(rows) > 0 {
			delete(row, "staff_id")
			return s.restPatch(ctx, "whatsapp_story_review_sessions", "staff_id=eq."+url.QueryEscape(staffID), row)
		}
	}
	return s.restPostRow(ctx, "whatsapp_story_review_sessions", row)
}

func (s *server) clearWhatsAppStoryReviewSession(ctx context.Context, staffID string) {
	_ = s.restDelete(ctx, "whatsapp_story_review_sessions", "staff_id=eq."+url.QueryEscape(staffID))
}

func (s *server) handleWhatsAppStoryReview(ctx context.Context, data map[string]any, idempotencyKey string) bool {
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
	var kind, targetID string
	if isGroup {
		var ok bool
		kind, targetID, ok = s.quotedWhatsAppAlertTarget(ctx, data)
		if !ok || kind != "story" {
			return false
		}
	} else {
		kind, targetID, err = s.whatsAppAlertTarget(ctx, replyPhone, data)
		if err != nil || kind != "story" {
			return false
		}
	}
	sourceID := strings.TrimSpace(toStr(data["id"]))
	if sourceID == "" {
		sourceID = strings.TrimSpace(idempotencyKey)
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
	action, reason := parseWhatsAppPitchReview(body)
	story, err := s.storyByID(ctx, targetID)
	if err != nil {
		sendReply("story_review_help", "Story not found.")
		return true
	}
	if toStr(story["reporter_id"]) == staffID {
		sendReply("story_review_help",
			"You can't approve or deny your own story. Another admin or editor must review it.")
		return true
	}
	pending := pendingStoryFilings(story)
	// When reviewing inside a platform-scoped group (e.g. Live Radio), restrict
	// review strictly to pending filings belonging to that group's platforms.
	if isGroup && groupRoute != nil {
		scoped := make([]map[string]any, 0, len(pending))
		for _, f := range pending {
			if groupRoute.matchesPlatform(toStr(f["platform"])) {
				scoped = append(scoped, f)
			}
		}
		pending = scoped
	}
	if len(pending) == 0 {
		_, err := s.reviewStoryFromWhatsApp(ctx, staffID, targetID, action, reason, nil)
		if err != nil {
			sendReply("story_review_help", err.Error())
		}
		return true
	}
	if len(pending) > 1 {
		if isGroup {
			sendReply("story_review_help",
				"This story has multiple pending platforms. Open the Story Desk link or reply in your 1-on-1 News Desk chat to pick platforms.")
			return true
		}
		if err := s.setWhatsAppStoryReviewSession(ctx, staffID, replyPhone, targetID, action, "choose", nil, reason); err != nil {
			log.Printf("[whatsapp-story-review] choice session failed staff=%s: %v", staffID, err)
		}
		sendReply("story_review_help",
			storyFilingChoicePrompt(toStr(story["title"]), pending, action))
		return true
	}
	filingID := toStr(pending[0]["id"])
	platformLabel := pitchPlatformLabel(toStr(pending[0]["platform"]))
	if action == "reject" && reason == "" {
		if isGroup {
			sendReply("story_review_help",
				"Add a reason in the same message — quote-reply to the story alert with: DENIED <reason>")
			return true
		}
		if err := s.setWhatsAppStoryReviewSession(ctx, staffID, replyPhone, targetID, "reject", "reason", []string{filingID}, ""); err != nil {
			log.Printf("[whatsapp-story-review] reason session failed staff=%s: %v", staffID, err)
		}
		sendReply("story_review_help",
			"Add a reason for denying this story.\n\nJust reply with the reason.")
		return true
	}
	title, err := s.reviewStoryFromWhatsApp(ctx, staffID, targetID, action, reason, []string{filingID})
	if err != nil {
		sendReply("story_review_help", err.Error())
		return true
	}
	var msg string
	if action == "approve" {
		if isGroup {
			msg = fmt.Sprintf("Approved (%s): %s\n\nThe reporter has been notified.", platformLabel, title)
		} else {
			msg = fmt.Sprintf("Approved: %s\n\nThe reporter has been notified.", title)
		}
	} else {
		if isGroup {
			msg = fmt.Sprintf("Denied (%s): %s\nReason: %s\n\nThe reporter has been notified.", platformLabel, title, reason)
		} else {
			msg = fmt.Sprintf("Denied: %s\nReason: %s\n\nThe reporter has been notified.", title, reason)
		}
	}
	sendReply("story_review_ack", msg)
	return true
}

func pendingStoryFilings(story map[string]any) []map[string]any {
	var pending []map[string]any
	if raw, ok := story["story_filings"].([]any); ok {
		for _, item := range raw {
			if f, ok := item.(map[string]any); ok {
				st := toStr(f["status"])
				if st == "pending" || st == "changes_requested" {
					pending = append(pending, f)
				}
			}
		}
	}
	sort.SliceStable(pending, func(i, j int) bool {
		return storyPlatformSortRank(toStr(pending[i]["platform"])) < storyPlatformSortRank(toStr(pending[j]["platform"]))
	})
	return pending
}

func storyPlatformSortRank(p string) int {
	switch p {
	case "tv":
		return 0
	case "live_tv":
		return 1
	case "radio":
		return 2
	case "live_radio":
		return 3
	case "website":
		return 4
	case "social":
		return 5
	default:
		return 9
	}
}

func storyFilingChoicePrompt(title string, pending []map[string]any, action string) string {
	verb := "approve"
	if action == "reject" {
		verb = "deny"
	}
	var b strings.Builder
	if strings.TrimSpace(title) != "" {
		fmt.Fprintf(&b, "Title: %s\n\n", truncateWhatsAppText(title, 160))
	}
	fmt.Fprintf(&b, "Which filing(s) do you want to %s?\n\n", verb)
	for _, f := range pending {
		fmt.Fprintf(&b, "• %s\n", reviewPlatformEmailLabel(toStr(f["platform"])))
	}
	b.WriteString("\nReply with the platform name(s), e.g. TV, Social — or ALL.")
	return b.String()
}

func parseStoryFilingSelection(body string, pending []map[string]any) ([]string, bool) {
	text := strings.ToLower(strings.TrimSpace(body))
	if text == "all" {
		out := make([]string, 0, len(pending))
		for _, f := range pending {
			out = append(out, toStr(f["id"]))
		}
		return out, true
	}
	// Normalise multi-word platform names and common aliases before splitting.
	replacer := strings.NewReplacer(
		"social media", "social",
		"socials", "social",
		"live tv", "live_tv",
		"live-tv", "live_tv",
		"livetv", "live_tv",
		"live radio", "live_radio",
		"live-radio", "live_radio",
		"liveradio", "live_radio",
	)
	text = replacer.Replace(text)
	parts := strings.FieldsFunc(text, func(r rune) bool {
		return r == ',' || r == '/' || r == '&' || r == '+' || r == ' ' || r == '\t' || r == '\n'
	})
	wantedPlatforms := map[string]bool{}
	for _, part := range parts {
		p := strings.TrimSpace(part)
		switch p {
		case "tv", "television":
			wantedPlatforms["tv"] = true
		case "live_tv":
			wantedPlatforms["live_tv"] = true
		case "radio":
			wantedPlatforms["radio"] = true
		case "live_radio":
			wantedPlatforms["live_radio"] = true
		case "website", "web", "article", "articles":
			wantedPlatforms["website"] = true
		case "social":
			wantedPlatforms["social"] = true
		}
	}
	if len(wantedPlatforms) == 0 {
		return nil, false
	}
	var out []string
	for _, f := range pending {
		if wantedPlatforms[toStr(f["platform"])] {
			out = append(out, toStr(f["id"]))
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func (s *server) handleWhatsAppStoryReviewReason(ctx context.Context, data map[string]any, idempotencyKey string) bool {
	body := strings.TrimSpace(toStr(data["body"]))
	if body == "" || isWhatsAppPitchReviewCommand(body) || isWhatsAppStoryCommand(body) || isWhatsAppPitchCommand(body) {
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
	session := s.getWhatsAppStoryReviewSession(ctx, staffID)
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
		s.clearWhatsAppStoryReviewSession(ctx, staffID)
		s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "story_flow", "Review cancelled.")
		return true
	}
	storyID := toStr(session["story_id"])
	action := toStr(session["action"])
	if action == "" {
		action = "reject"
	}
	step := toStr(session["step"])
	if step == "" {
		step = "reason"
	}
	if step == "choose" {
		story, err := s.storyByID(ctx, storyID)
		if err != nil {
			s.clearWhatsAppStoryReviewSession(ctx, staffID)
			s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "story_review_help", "Story not found.")
			return true
		}
		pending := pendingStoryFilings(story)
		selected, ok := parseStoryFilingSelection(body, pending)
		if !ok {
			s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "story_review_help",
				storyFilingChoicePrompt(toStr(story["title"]), pending, action))
			return true
		}
		if action == "reject" {
			if stored := strings.TrimSpace(toStr(session["reason"])); stored == "" {
				_ = s.setWhatsAppStoryReviewSession(ctx, staffID, replyPhone, storyID, "reject", "reason", selected, "")
				s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "story_review_help",
					"Add a reason for denying the selected filing(s).\n\nJust reply with the reason.")
				return true
			}
		}
		title, err := s.reviewStoryFromWhatsApp(ctx, staffID, storyID, action, toStr(session["reason"]), selected)
		if err != nil {
			s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "story_review_help", err.Error())
			return true
		}
		msg := fmt.Sprintf("Approved: %s\n\nThe reporter has been notified.", title)
		if action == "reject" {
			msg = fmt.Sprintf("Denied: %s\nReason: %s\n\nThe reporter has been notified.", title, toStr(session["reason"]))
		}
		s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "story_review_ack", msg)
		return true
	}
	selected := toStringSlice(session["filing_ids"])
	title, err := s.reviewStoryFromWhatsApp(ctx, staffID, storyID, "reject", body, selected)
	if err != nil {
		s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "story_review_help", err.Error())
		return true
	}
	s.sendPitchReviewReply(ctx, staffID, replyPhone, sourceID, "story_review_ack",
		fmt.Sprintf("Denied: %s\nReason: %s\n\nThe reporter has been notified.", title, body))
	return true
}

func (s *server) reviewStoryFromWhatsApp(ctx context.Context, actorID, storyID, action, reason string, filingIDs []string) (string, error) {
	story, err := s.storyByID(ctx, storyID)
	if err != nil {
		return "", fmt.Errorf("Story not found.")
	}
	status := toStr(story["status"])
	if status == "verified" || status == "rejected" || status == "not_aired" {
		return "", fmt.Errorf("%s", s.alreadyReviewedStoryMessage(ctx, story))
	}
	if status == "draft" || status == "withdrawn" {
		return "", fmt.Errorf("This story is not awaiting review.")
	}
	if toStr(story["reporter_id"]) == actorID {
		return "", fmt.Errorf("You can't approve or deny your own story. Another admin or editor must review it.")
	}
	if action == "reject" && strings.TrimSpace(reason) == "" {
		return "", fmt.Errorf("A denial reason is required.")
	}
	reporterID := toStr(story["reporter_id"])
	storyDate := toStr(story["story_date"])
	if closed, err := s.dailyAuditClosure(ctx, reporterID, storyDate); err == nil && closed != nil {
		return "", fmt.Errorf("The audit day is closed. Reopen it before changing filings.")
	}
	var filings []map[string]any
	if raw, ok := story["story_filings"].([]any); ok {
		for _, item := range raw {
			if f, ok := item.(map[string]any); ok {
				filings = append(filings, f)
			}
		}
	}
	pending := make([]map[string]any, 0)
	for _, f := range filings {
		st := toStr(f["status"])
		if st == "pending" || st == "changes_requested" {
			pending = append(pending, f)
		}
	}
	if len(pending) == 0 {
		return "", fmt.Errorf("%s", s.alreadyReviewedStoryMessage(ctx, story))
	}
	if len(filingIDs) > 0 {
		wanted := map[string]bool{}
		for _, id := range filingIDs {
			wanted[strings.TrimSpace(id)] = true
		}
		selected := make([]map[string]any, 0, len(filingIDs))
		for _, f := range pending {
			if wanted[toStr(f["id"])] {
				selected = append(selected, f)
			}
		}
		if len(selected) == 0 {
			return "", fmt.Errorf("Those filings are no longer awaiting review.")
		}
		pending = selected
	}
	now := time.Now().UTC().Format(time.RFC3339)
	nextStatus := "verified"
	reviewReason := ""
	rejectionState := "none"
	reasonCode := ""
	if action == "reject" {
		nextStatus = "rejected"
		reviewReason = reason
		rejectionState = "provisional"
		reasonCode = "other"
	}
	approvedWebsite := false
	for _, filing := range pending {
		filingID := toStr(filing["id"])
		oldStatus := toStr(filing["status"])
		patch := map[string]any{
			"status":             nextStatus,
			"rejection_state":    rejectionState,
			"review_reason_code": nil,
			"reviewed_by":        actorID,
			"reviewed_at":        now,
			"review_note":        reviewReason,
			"second_reviewer_id": nil,
			"second_reviewed_at": nil,
		}
		if action == "reject" {
			patch["review_reason_code"] = reasonCode
		}
		if err := s.restPatch(ctx, "story_filings", "id=eq."+url.QueryEscape(filingID), patch); err != nil {
			return "", fmt.Errorf("I couldn't save that review. Please try again.")
		}
		s.recordFilingReview(ctx, filing, story, action, nextStatus, reasonCode, reviewReason, actorID)
		s.recordStoryAudit(ctx, "filing", filingID, action, actorID, oldStatus, nextStatus, reviewReason, map[string]any{
			"story_id": storyID, "reporter_id": reporterID, "platform": toStr(filing["platform"]),
			"reason_code": reasonCode, "rejection_state": rejectionState,
		})
		s.queueStoryReviewEmail(storyID, reporterID, actorID, toStr(filing["platform"]), reviewReason, reasonCode, nextStatus, rejectionState, toStr(story["title"]), storyDate)
		s.queueStoryReviewWhatsApp(storyID, reporterID, actorID, toStr(filing["platform"]), reviewReason, reasonCode, nextStatus, rejectionState, toStr(story["title"]), storyDate)
		if nextStatus == "verified" && toStr(filing["platform"]) == "website" {
			approvedWebsite = true
		}
	}
	if approvedWebsite {
		if id, jerr := s.createStoryJoomlaDraft(ctx, storyID, actorID); jerr != nil {
			log.Printf("[whatsapp-story-review] joomla draft failed story=%s: %v", storyID, jerr)
		} else if id != "" {
			log.Printf("[whatsapp-story-review] joomla draft %s story=%s", id, storyID)
		}
	}
	s.recomputeStoryStatus(ctx, storyID)
	s.markPayoutStatementsStale(ctx, reporterID, storyDate)
	latestPlatform := ""
	if len(pending) == 1 {
		latestPlatform = toStr(pending[0]["platform"])
	}
	s.syncStoryReviewWhatsAppAlerts(storyID, actorID, latestPlatform, nextStatus, reviewReason)
	s.emitEditorialEvent("story", storyID, nextStatus)
	s.clearWhatsAppStoryReviewSession(ctx, actorID)
	log.Printf("[whatsapp-story-review] %s story=%s by=%s", nextStatus, storyID, actorID)
	return toStr(story["title"]), nil
}
