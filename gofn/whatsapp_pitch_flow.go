package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func whatsAppPitchSessionMinutes() int {
	n := int(getenvInt64("WHATSAPP_PITCH_SESSION_MINUTES", 30))
	if n < 5 || n > 180 {
		return 30
	}
	return n
}

func (s *server) claimWhatsAppInbound(ctx context.Context, messageID, reporterID string) bool {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return true
	}
	err := s.restPostRow(ctx, "whatsapp_inbound_events", map[string]any{
		"message_id":  messageID,
		"reporter_id": reporterID,
		"created_at":  time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate") || strings.Contains(err.Error(), "23505") {
			return false
		}
		log.Printf("[whatsapp-pitch] inbound dedupe failed message=%s: %v", messageID, err)
	}
	return true
}

func (s *server) getWhatsAppPitchSession(ctx context.Context, reporterID string) map[string]any {
	body, _, err := s.doRest(ctx, "whatsapp_pitch_sessions", url.Values{
		"select":      {"*"},
		"reporter_id": {"eq." + reporterID},
		"limit":       {"1"},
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
			_ = s.restDelete(ctx, "whatsapp_pitch_sessions", "reporter_id=eq."+url.QueryEscape(reporterID))
			return nil
		}
	}
	return session
}

func (s *server) upsertWhatsAppPitchSession(ctx context.Context, reporterID, phone, chatID, step, title string, platforms []string) error {
	if platforms == nil {
		platforms = []string{}
	}
	expires := time.Now().UTC().Add(time.Duration(whatsAppPitchSessionMinutes()) * time.Minute).Format(time.RFC3339)
	row := map[string]any{
		"reporter_id": reporterID,
		"phone":       phone,
		"chat_id":     chatID,
		"step":        step,
		"title":       title,
		"platforms":   platforms,
		"expires_at":  expires,
	}
	existing, _, err := s.doRest(ctx, "whatsapp_pitch_sessions", url.Values{
		"select":      {"reporter_id"},
		"reporter_id": {"eq." + reporterID},
		"limit":       {"1"},
	})
	if err == nil {
		var rows []map[string]any
		if json.Unmarshal(existing, &rows) == nil && len(rows) > 0 {
			delete(row, "reporter_id")
			return s.restPatch(ctx, "whatsapp_pitch_sessions", "reporter_id=eq."+url.QueryEscape(reporterID), row)
		}
	}
	return s.restPostRow(ctx, "whatsapp_pitch_sessions", row)
}

func (s *server) patchWhatsAppPitchSession(ctx context.Context, reporterID string, fields map[string]any) error {
	fields["expires_at"] = time.Now().UTC().Add(time.Duration(whatsAppPitchSessionMinutes()) * time.Minute).Format(time.RFC3339)
	return s.restPatch(ctx, "whatsapp_pitch_sessions", "reporter_id=eq."+url.QueryEscape(reporterID), fields)
}

func (s *server) searchWhatsAppReporters(ctx context.Context, query string) ([]map[string]any, error) {
	body, _, err := s.doRest(ctx, "reporters", url.Values{
		"select":      {"id,full_name,email,employee_code,phone"},
		"active":      {"eq.true"},
		"is_reporter": {"eq.true"},
		"limit":       {"500"},
	})
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, err
	}
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return rows, nil
	}
	var out []map[string]any
	for _, row := range rows {
		haystack := strings.ToLower(strings.Join([]string{
			toStr(row["full_name"]), toStr(row["email"]), toStr(row["employee_code"]),
		}, " "))
		if strings.Contains(haystack, q) {
			out = append(out, row)
		}
	}
	return out, nil
}

func whatsAppAssigneeOption(row map[string]any) map[string]any {
	return map[string]any{
		"id":            toStr(row["id"]),
		"full_name":     toStr(row["full_name"]),
		"email":         toStr(row["email"]),
		"employee_code": toStr(row["employee_code"]),
	}
}

func whatsAppAssigneeOptions(value any) []map[string]any {
	raw, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func (s *server) sendPitchFlowPrompt(ctx context.Context, reporterID, phone, sourceID, step, title string) {
	var body string
	switch step {
	case "platforms":
		body = "2/3 Which platforms?\nReply with TV, Radio, Website, Social, Live TV or Live Radio.\n\nReply CANCEL to stop."
	case "brief":
		body = "3/3 Send the brief: What's your story idea?\n\nReply CANCEL to stop."
	case "assignee":
		body = "Who is this pitch for?\n\nReply with the reporter's name, email or employee code.\nReply SELF to assign it to yourself.\n\nReply CANCEL to stop."
	default:
		body = "Salt Media News Desk\n\nLet's create a pitch.\n\n1/3 What is the story title?\n\nReply CANCEL to stop."
	}
	if title != "" && step != "title" {
		body = "Title: " + truncateWhatsAppText(title, 120) + "\n\n" + body
	}
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "pitch_flow", body,
		"pitch-flow:"+sourceID+":"+step, map[string]any{"step": step, "source": "whatsapp"})
}

func (s *server) startWhatsAppPitchFlow(ctx context.Context, reporter map[string]any, phone, chatID, sourceID string, draft whatsAppPitchDraft) bool {
	reporterID := toStr(reporter["id"])
	if existing := s.getWhatsAppPitchSession(ctx, reporterID); existing != nil {
		body := "You already have a pitch in progress.\n\nReply CANCEL to start over."
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, toStr(reporter["phone"]), "pitch_flow", body,
			"pitch-flow-busy:"+sourceID, map[string]any{"step": "busy", "source": "whatsapp"})
		return true
	}
	step := "title"
	if strings.TrimSpace(draft.Title) != "" {
		step = "platforms"
		if len(draft.Platforms) > 0 {
			step = "brief"
		}
	}
	if err := s.upsertWhatsAppPitchSession(ctx, reporterID, toStr(reporter["phone"]), chatID, step, draft.Title, draft.Platforms); err != nil {
		log.Printf("[whatsapp-pitch] session start failed reporter=%s: %v", reporterID, err)
		return true
	}
	s.sendPitchFlowPrompt(ctx, reporterID, toStr(reporter["phone"]), sourceID, step, draft.Title)
	return true
}

func (s *server) advanceWhatsAppPitchFlow(ctx context.Context, reporter map[string]any, session map[string]any, chatID, sourceID, text string) bool {
	reporterID := toStr(reporter["id"])
	phone := toStr(reporter["phone"])
	step := toStr(session["step"])
	if strings.EqualFold(strings.TrimSpace(text), "cancel") {
		_ = s.restDelete(ctx, "whatsapp_pitch_sessions", "reporter_id=eq."+url.QueryEscape(reporterID))
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "pitch_flow",
			"Pitch cancelled. Send @pitch to start again.",
			"pitch-flow-cancel:"+sourceID, map[string]any{"step": "cancelled"})
		return true
	}
	title := toStr(session["title"])
	platforms := parseWhatsAppPlatforms(strings.Join(toStringSlice(session["platforms"]), ","))
	switch step {
	case "title":
		title = truncateWhatsAppText(strings.TrimSpace(text), 300)
		if title == "" {
			s.sendPitchFlowPrompt(ctx, reporterID, phone, sourceID, "title", "")
			return true
		}
		if err := s.upsertWhatsAppPitchSession(ctx, reporterID, phone, chatID, "platforms", title, nil); err != nil {
			log.Printf("[whatsapp-pitch] session title update failed reporter=%s: %v", reporterID, err)
			return true
		}
		s.sendPitchFlowPrompt(ctx, reporterID, phone, sourceID, "platforms", title)
	case "platforms":
		platforms = parseWhatsAppPlatforms(text)
		if len(platforms) == 0 {
			s.sendPitchFlowPrompt(ctx, reporterID, phone, sourceID, "platforms", title)
			return true
		}
		if err := s.upsertWhatsAppPitchSession(ctx, reporterID, phone, chatID, "brief", title, platforms); err != nil {
			log.Printf("[whatsapp-pitch] session platform update failed reporter=%s: %v", reporterID, err)
			return true
		}
		s.sendPitchFlowPrompt(ctx, reporterID, phone, sourceID, "brief", title)
	case "brief":
		brief := strings.TrimSpace(text)
		if brief == "" {
			s.sendPitchFlowPrompt(ctx, reporterID, phone, sourceID, "brief", title)
			return true
		}
		if len(platforms) == 0 {
			_ = s.restDelete(ctx, "whatsapp_pitch_sessions", "reporter_id=eq."+url.QueryEscape(reporterID))
			s.replyWhatsAppPitchHelp(ctx, reporterID, phone, sourceID, "The platforms were missing. Please start again.")
			return true
		}
		if isEditorRole(s.whatsAppUserRole(ctx, reporterID)) {
			if err := s.patchWhatsAppPitchSession(ctx, reporterID, map[string]any{
				"step":  "assignee",
				"brief": brief,
			}); err != nil {
				log.Printf("[whatsapp-pitch] session brief update failed reporter=%s: %v", reporterID, err)
				return true
			}
			s.sendPitchFlowPrompt(ctx, reporterID, phone, sourceID, "assignee", title)
			return true
		}
		s.createSessionPitch(ctx, reporter, title, platforms, brief, nil, sourceID)
	case "assignee":
		s.handleWhatsAppAssigneeSearch(ctx, reporter, title, platforms, toStr(session["brief"]), sourceID, text)
	case "assignee_pick":
		s.handleWhatsAppAssigneePick(ctx, reporter, session, sourceID, text)
	}
	return true
}

func (s *server) createSessionPitch(ctx context.Context, reporter map[string]any, title string, platforms []string, brief string, assignee map[string]any, sourceID string) bool {
	draft := whatsAppPitchDraft{
		Title:     title,
		Summary:   truncateWhatsAppText(brief, 500),
		Brief:     truncateWhatsAppText(brief, 5000),
		Priority:  "normal",
		Platforms: platforms,
	}
	if assignee != nil {
		draft.AssigneeID = toStr(assignee["id"])
		draft.AssigneeName = toStr(assignee["full_name"])
		draft.ApprovedAssignment = draft.AssigneeID != "" && draft.AssigneeID != toStr(reporter["id"])
	}
	ok := s.createWhatsAppPitch(ctx, reporter, draft, sourceID)
	if ok {
		_ = s.restDelete(ctx, "whatsapp_pitch_sessions", "reporter_id=eq."+url.QueryEscape(toStr(reporter["id"])))
	}
	return ok
}

func (s *server) handleWhatsAppAssigneeSearch(ctx context.Context, reporter map[string]any, title string, platforms []string, brief, sourceID, text string) {
	reporterID := toStr(reporter["id"])
	phone := toStr(reporter["phone"])
	if strings.EqualFold(strings.TrimSpace(text), "self") {
		s.createSessionPitch(ctx, reporter, title, platforms, brief, map[string]any{
			"id":        reporterID,
			"full_name": reporter["full_name"],
		}, sourceID)
		return
	}
	matches, err := s.searchWhatsAppReporters(ctx, text)
	if err != nil {
		log.Printf("[whatsapp-pitch] assignee search failed: %v", err)
		s.sendPitchFlowPrompt(ctx, reporterID, phone, sourceID, "assignee", title)
		return
	}
	switch len(matches) {
	case 0:
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "pitch_flow",
			"No reporter matched.\n\nTry another name, email or employee code, or reply SELF.",
			"pitch-flow-assignee-none:"+sourceID, map[string]any{"step": "assignee"})
	case 1:
		s.createSessionPitch(ctx, reporter, title, platforms, brief, whatsAppAssigneeOption(matches[0]), sourceID)
	default:
		limit := len(matches)
		if limit > 10 {
			limit = 10
		}
		options := make([]map[string]any, 0, limit)
		var body strings.Builder
		body.WriteString("I found several reporters:\n\n")
		for i := 0; i < limit; i++ {
			opt := whatsAppAssigneeOption(matches[i])
			options = append(options, opt)
			name := toStr(opt["full_name"])
			if name == "" {
				name = toStr(opt["email"])
			}
			fmt.Fprintf(&body, "%d. %s", i+1, name)
			if email := toStr(opt["email"]); email != "" {
				fmt.Fprintf(&body, " — %s", email)
			}
			body.WriteString("\n")
		}
		body.WriteString("\nReply with the number.")
		if err := s.patchWhatsAppPitchSession(ctx, reporterID, map[string]any{
			"step":             "assignee_pick",
			"assignee_options": options,
		}); err != nil {
			log.Printf("[whatsapp-pitch] assignee options failed: %v", err)
			return
		}
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "pitch_flow", body.String(),
			"pitch-flow-assignee-pick:"+sourceID, map[string]any{"step": "assignee_pick"})
	}
}

func (s *server) handleWhatsAppAssigneePick(ctx context.Context, reporter map[string]any, session map[string]any, sourceID, text string) {
	reporterID := toStr(reporter["id"])
	phone := toStr(reporter["phone"])
	options := whatsAppAssigneeOptions(session["assignee_options"])
	var selected map[string]any
	if n, err := strconv.Atoi(strings.TrimSpace(text)); err == nil && n >= 1 && n <= len(options) {
		selected = options[n-1]
	}
	if selected == nil {
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "pitch_flow",
			"Reply with a number from the list.",
			"pitch-flow-assignee-invalid:"+sourceID, map[string]any{"step": "assignee_pick"})
		return
	}
	s.createSessionPitch(ctx, reporter, toStr(session["title"]), parseWhatsAppPlatforms(strings.Join(toStringSlice(session["platforms"]), ",")), toStr(session["brief"]), selected, sourceID)
}

func toStringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		if ss, ok := v.([]string); ok {
			return ss
		}
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s := strings.TrimSpace(toStr(item)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (s *server) createWhatsAppPitch(ctx context.Context, reporter map[string]any, draft whatsAppPitchDraft, sourceID string) bool {
	actorID := toStr(reporter["id"])
	phone := toStr(reporter["phone"])
	assigneeID := strings.TrimSpace(draft.AssigneeID)
	if assigneeID == "" {
		assigneeID = actorID
	}
	assigneeName := strings.TrimSpace(draft.AssigneeName)
	status := "pending"
	reviewedBy := ""
	if draft.ApprovedAssignment && assigneeID != actorID {
		status = "approved"
		reviewedBy = actorID
	}
	now := time.Now().UTC().Format(time.RFC3339)
	row := map[string]any{
		"id":           newUUID(),
		"title":        draft.Title,
		"summary":      draft.Summary,
		"brief":        draft.Brief,
		"platforms":    draft.Platforms,
		"reporter_id":  assigneeID,
		"created_by":   actorID,
		"status":       status,
		"priority":     draft.Priority,
		"submitted_at": now,
		"source":       "whatsapp",
	}
	if sourceID != "" {
		row["source_message_id"] = sourceID
	}
	if draft.DueDate != "" {
		row["due_date"] = draft.DueDate
	}
	if reviewedBy != "" {
		row["reviewed_by"] = reviewedBy
		row["reviewed_at"] = now
	}
	if err := s.restPostRow(ctx, "pitches", row); err != nil {
		log.Printf("[whatsapp-pitch] create failed actor=%s assignee=%s: %v", actorID, assigneeID, err)
		s.replyWhatsAppPitchHelp(ctx, actorID, phone, sourceID, "I couldn't save that pitch. Please try again.")
		return false
	}
	s.recordStoryAudit(ctx, "pitch", toStr(row["id"]), "created", actorID, "", status, "", map[string]any{
		"reporter_id": assigneeID,
		"platforms":   draft.Platforms,
		"source":      "whatsapp",
		"assigned_by": actorID,
	})
	s.queuePitchCreatedEmail(
		actorID,
		assigneeID,
		toStr(row["id"]),
		draft.Title,
		draft.Summary,
		draft.Brief,
		draft.Priority,
		draft.DueDate,
		status,
		draft.Platforms,
	)
	s.queuePitchCreatedWhatsApp(
		actorID,
		assigneeID,
		toStr(row["id"]),
		draft.Title,
		draft.Summary,
		draft.Priority,
		draft.DueDate,
		status,
		draft.Platforms,
		"whatsapp",
	)
	if status == "approved" {
		s.queuePitchStatusEmail(row, "approved", "", actorID)
		s.queuePitchStatusWhatsApp(row, "approved", "", actorID)
	}
	log.Printf("[whatsapp-pitch] created pitch=%s actor=%s assignee=%s title=%q status=%s", toStr(row["id"]), actorID, assigneeID, draft.Title, status)

	if strings.TrimSpace(toStr(reporter["whatsapp_opted_out_at"])) == "" {
		link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/pitches"
		platforms := make([]string, 0, len(draft.Platforms))
		for _, p := range draft.Platforms {
			platforms = append(platforms, pitchPlatformLabel(p))
		}
		var text strings.Builder
		if assigneeID != actorID {
			fmt.Fprintf(&text, "Pitch assigned: %s\n", truncateWhatsAppText(draft.Title, 160))
			if assigneeName != "" {
				fmt.Fprintf(&text, "To: %s\n", assigneeName)
			}
		} else {
			fmt.Fprintf(&text, "Pitch received: %s\n", truncateWhatsAppText(draft.Title, 160))
		}
		fmt.Fprintf(&text, "Platforms: %s\nStatus: %s\n", strings.Join(platforms, ", "), statusLabelForPitch(status))
		fmt.Fprintf(&text, "\nOpen: %s\n\nReply STOP to stop WhatsApp alerts.", link)
		s.insertWhatsAppOutbox(ctx, "reporter", actorID, phone, "pitch_received", text.String(),
			"pitch-wa-confirm:"+toStr(row["id"]), map[string]any{"pitch_id": toStr(row["id"]), "source": "whatsapp"})
	}
	return true
}
