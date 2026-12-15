package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var whatsAppStoryCommand = regexp.MustCompile(`(?i)^\s*(?:@\s*|#)?story\b[:\-]?\s*`)

func isWhatsAppStoryCommand(body string) bool {
	return whatsAppStoryCommand.MatchString(strings.TrimSpace(body))
}

func whatsAppStorySessionMinutes() int {
	n := int(getenvInt64("WHATSAPP_STORY_SESSION_MINUTES", 60))
	if n < 10 || n > 360 {
		return 60
	}
	return n
}

func (s *server) getWhatsAppStorySession(ctx context.Context, reporterID string) map[string]any {
	body, _, err := s.doRest(ctx, "whatsapp_story_sessions", url.Values{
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
			_ = s.restDelete(ctx, "whatsapp_story_sessions", "reporter_id=eq."+url.QueryEscape(reporterID))
			return nil
		}
	}
	return session
}

func (s *server) upsertWhatsAppStorySession(ctx context.Context, reporterID, phone, chatID, step, title, storyDate string, platforms []string) error {
	if platforms == nil {
		platforms = []string{}
	}
	if storyDate == "" {
		storyDate = todayEAT()
	}
	expires := time.Now().UTC().Add(time.Duration(whatsAppStorySessionMinutes()) * time.Minute).Format(time.RFC3339)
	row := map[string]any{
		"reporter_id": reporterID,
		"phone":       phone,
		"chat_id":     chatID,
		"step":        step,
		"title":       title,
		"platforms":   platforms,
		"story_date":  storyDate,
		"expires_at":  expires,
	}
	existing, _, err := s.doRest(ctx, "whatsapp_story_sessions", url.Values{
		"select":      {"reporter_id"},
		"reporter_id": {"eq." + reporterID},
		"limit":       {"1"},
	})
	if err == nil {
		var rows []map[string]any
		if json.Unmarshal(existing, &rows) == nil && len(rows) > 0 {
			delete(row, "reporter_id")
			return s.restPatch(ctx, "whatsapp_story_sessions", "reporter_id=eq."+url.QueryEscape(reporterID), row)
		}
	}
	return s.restPostRow(ctx, "whatsapp_story_sessions", row)
}

func (s *server) patchWhatsAppStorySession(ctx context.Context, reporterID string, fields map[string]any) error {
	fields["expires_at"] = time.Now().UTC().Add(time.Duration(whatsAppStorySessionMinutes()) * time.Minute).Format(time.RFC3339)
	return s.restPatch(ctx, "whatsapp_story_sessions", "reporter_id=eq."+url.QueryEscape(reporterID), fields)
}

func (s *server) sendWhatsAppStoryPrompt(ctx context.Context, reporterID, phone, sourceID, step, title string) {
	var body string
	switch step {
	case "platforms":
		body = "Which platforms?\nReply with TV, Radio, Website, Social, Live TV or Live Radio.\n\nReply CANCEL to stop."
	case "script":
		body = "Send the script for TV/Radio/Social.\n\nReply CANCEL to stop."
	case "article":
		body = "Send the Website article.\n\nReply CANCEL to stop."
	case "media":
		body = "Send images, videos or audio files.\nYou can send several. Reply DONE when finished, or SAVE to keep the draft.\n\nReply CANCEL to stop."
	case "confirm":
		body = "Story ready.\n\nReply SEND to submit for review or SAVE to keep it as a draft."
	default:
		body = "Salt Media News Desk\n\nLet's file a story.\n\nWhat is the story title?\n\nReply CANCEL to stop."
	}
	if title != "" && step != "title" {
		body = "Title: " + truncateWhatsAppText(title, 160) + "\n\n" + body
	}
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow", body,
		"story-flow:"+sourceID+":"+step, map[string]any{"step": step, "source": "whatsapp"})
}

func (s *server) startWhatsAppStoryFlow(ctx context.Context, reporter map[string]any, phone, chatID, sourceID, seedTitle string) bool {
	reporterID := toStr(reporter["id"])
	if existing := s.getWhatsAppStorySession(ctx, reporterID); existing != nil {
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			"You already have a story in progress.\n\nReply CANCEL to start over.",
			"story-flow-busy:"+sourceID, map[string]any{"step": "busy"})
		return true
	}
	step := "title"
	title := strings.TrimSpace(seedTitle)
	if title != "" {
		step = "platforms"
	}
	if err := s.upsertWhatsAppStorySession(ctx, reporterID, phone, chatID, step, title, todayEAT(), nil); err != nil {
		log.Printf("[whatsapp-story] session start failed reporter=%s: %v", reporterID, err)
		return true
	}
	s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, step, title)
	return true
}

func storyNeedsScript(platforms []string) bool {
	for _, p := range platforms {
		switch p {
		case "tv", "live_tv", "radio", "live_radio", "social":
			return true
		}
	}
	return false
}

func storyNeedsArticle(platforms []string) bool {
	for _, p := range platforms {
		if p == "website" {
			return true
		}
	}
	return false
}

func firstStoryContentStep(platforms []string) string {
	if storyNeedsScript(platforms) {
		return "script"
	}
	if storyNeedsArticle(platforms) {
		return "article"
	}
	return "media"
}

func afterStoryScript(platforms []string) string {
	if storyNeedsArticle(platforms) {
		return "article"
	}
	return "media"
}

func whatsAppStoryHTML(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	paras := strings.Split(text, "\n\n")
	var b strings.Builder
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		fmt.Fprintf(&b, "<p>%s</p>", strings.ReplaceAll(html.EscapeString(p), "\n", "<br>"))
	}
	return b.String()
}

func (s *server) handleWhatsAppStory(ctx context.Context, data map[string]any, idempotencyKey string) bool {
	body := strings.TrimSpace(toStr(data["body"]))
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
	reporter, err := s.reporterByWhatsAppPhone(ctx, phone)
	if err != nil {
		return false
	}
	reporterID := toStr(reporter["id"])
	replyPhone := toStr(reporter["phone"])
	chatID := toStr(data["chatId"])
	sourceID := strings.TrimSpace(toStr(data["id"]))
	if sourceID == "" {
		sourceID = strings.TrimSpace(idempotencyKey)
	}
	command := isWhatsAppStoryCommand(body)
	if command {
		if !s.claimWhatsAppInbound(ctx, sourceID, reporterID) {
			return true
		}
		seed := strings.TrimSpace(whatsAppStoryCommand.ReplaceAllString(body, ""))
		return s.startWhatsAppStoryFlow(ctx, reporter, replyPhone, chatID, sourceID, seed)
	}
	session := s.getWhatsAppStorySession(ctx, reporterID)
	if session == nil {
		return false
	}
	if !s.claimWhatsAppInbound(ctx, sourceID, reporterID) {
		return true
	}
	if strings.EqualFold(body, "cancel") {
		s.cancelWhatsAppStory(ctx, reporter, session, replyPhone, sourceID)
		return true
	}
	if strings.HasPrefix(strings.ToLower(body), "date ") {
		raw := strings.TrimSpace(body[5:])
		if _, err := time.Parse("2006-01-02", raw); err != nil {
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, replyPhone, "story_flow",
				"Use DATE YYYY-MM-DD.", "story-flow-date-invalid:"+sourceID, map[string]any{"step": "date"})
			return true
		}
		fields := map[string]any{"story_date": raw}
		_ = s.patchWhatsAppStorySession(ctx, reporterID, fields)
		if storyID := toStr(session["story_id"]); storyID != "" {
			_ = s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{"story_date": raw})
		}
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, replyPhone, "story_flow",
			"Story date set to "+raw+".", "story-flow-date:"+sourceID, map[string]any{"step": "date"})
		return true
	}
	return s.advanceWhatsAppStory(ctx, reporter, session, chatID, sourceID, body)
}

func (s *server) advanceWhatsAppStory(ctx context.Context, reporter map[string]any, session map[string]any, chatID, sourceID, text string) bool {
	reporterID := toStr(reporter["id"])
	phone := toStr(reporter["phone"])
	step := toStr(session["step"])
	title := toStr(session["title"])
	platforms := parseWhatsAppPlatforms(strings.Join(toStringSlice(session["platforms"]), ","))
	storyID := toStr(session["story_id"])
	storyDate := toStr(session["story_date"])
	if storyDate == "" {
		storyDate = todayEAT()
	}
	switch step {
	case "title":
		title = truncateWhatsAppText(strings.TrimSpace(text), 300)
		if title == "" {
			s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "title", "")
			return true
		}
		_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "platforms", "title": title})
		s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "platforms", title)
	case "platforms":
		platforms = parseWhatsAppPlatforms(text)
		if len(platforms) == 0 {
			s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "platforms", title)
			return true
		}
		id, err := s.createWhatsAppStoryDraft(ctx, reporterID, title, storyDate, platforms)
		if err != nil {
			log.Printf("[whatsapp-story] draft failed reporter=%s: %v", reporterID, err)
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				"Could not create the story draft. Please try again.", "story-flow-draft-error:"+sourceID, map[string]any{"step": "platforms"})
			return true
		}
		next := firstStoryContentStep(platforms)
		_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{
			"step": next, "title": title, "platforms": platforms, "story_id": id, "story_date": storyDate,
		})
		s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, next, title)
	case "script":
		script := strings.TrimSpace(text)
		if script == "" {
			s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "script", title)
			return true
		}
		_ = s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{"script_html": whatsAppStoryHTML(script)})
		next := afterStoryScript(platforms)
		_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": next})
		s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, next, title)
	case "article":
		article := strings.TrimSpace(text)
		if article == "" {
			s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "article", title)
			return true
		}
		_ = s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{"web_article_html": whatsAppStoryHTML(article)})
		_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "media"})
		s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "media", title)
	case "media":
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "done":
			ready, processing, failed, err := s.whatsAppStoryMediaStatus(ctx, storyID)
			if err != nil {
				log.Printf("[whatsapp-story] media status failed story=%s: %v", storyID, err)
			}
			if processing > 0 {
				s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
					"Media is still processing. Please wait a moment, then reply DONE again.", "story-flow-media-wait:"+sourceID, map[string]any{"step": "media"})
				return true
			}
			if failed > 0 {
				s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
					fmt.Sprintf("%d media file(s) failed. Remove them in the app or send replacements, then reply DONE.", failed), "story-flow-media-fail:"+sourceID, map[string]any{"step": "media"})
				return true
			}
			_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "confirm"})
			s.sendStorySubmitPrompt(ctx, reporterID, phone, sourceID, title, platforms, storyDate, storyID, ready)
		case "save":
			s.saveWhatsAppStory(ctx, reporter, session, phone, sourceID)
		default:
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				"Send an image, video or audio file, then reply DONE. Or reply SAVE to keep the draft.", "story-flow-media-prompt:"+sourceID, map[string]any{"step": "media"})
		}
	case "confirm":
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "send":
			if err := s.submitWhatsAppStory(ctx, reporterID, storyID); err != nil {
				s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow", err.Error(), "story-flow-submit-error:"+sourceID, map[string]any{"step": "confirm"})
				return true
			}
			_ = s.restDelete(ctx, "whatsapp_story_sessions", "reporter_id=eq."+url.QueryEscape(reporterID))
			link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/stories/" + storyID
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				"Story submitted for review.\n\nOpen: "+link, "story-flow-submitted:"+storyID, map[string]any{"step": "submitted"})
		case "save":
			s.saveWhatsAppStory(ctx, reporter, session, phone, sourceID)
		default:
			s.sendStorySubmitPrompt(ctx, reporterID, phone, sourceID, title, platforms, storyDate, storyID, 0)
		}
	}
	return true
}

func (s *server) sendStorySubmitPrompt(ctx context.Context, reporterID, phone, sourceID, title string, platforms []string, storyDate, storyID string, mediaCount int) {
	labels := make([]string, 0, len(platforms))
	for _, p := range platforms {
		labels = append(labels, pitchPlatformLabel(p))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Summary:\nTitle: %s\nPlatforms: %s\nDate: %s\n", title, strings.Join(labels, ", "), storyDate)
	if mediaCount > 0 {
		fmt.Fprintf(&b, "Media: %d ready file(s)\n", mediaCount)
	}
	b.WriteString("\nReply SEND to submit or SAVE to keep the draft.")
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow", b.String(),
		"story-flow-confirm:"+storyID, map[string]any{"step": "confirm", "story_id": storyID})
}

func (s *server) saveWhatsAppStory(ctx context.Context, reporter map[string]any, session map[string]any, phone, sourceID string) {
	reporterID := toStr(reporter["id"])
	storyID := toStr(session["story_id"])
	_ = s.restDelete(ctx, "whatsapp_story_sessions", "reporter_id=eq."+url.QueryEscape(reporterID))
	link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/stories/" + storyID
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
		"Story saved as a draft.\n\nOpen: "+link, "story-flow-saved:"+storyID, map[string]any{"step": "saved", "story_id": storyID})
}

func (s *server) cancelWhatsAppStory(ctx context.Context, reporter map[string]any, session map[string]any, phone, sourceID string) {
	reporterID := toStr(reporter["id"])
	storyID := toStr(session["story_id"])
	if storyID != "" {
		rowsBody, _, err := s.doRest(ctx, "story_media", url.Values{
			"select":   {"id,provider,storage_key"},
			"story_id": {"eq." + storyID},
		})
		if err == nil {
			var rows []map[string]any
			if json.Unmarshal(rowsBody, &rows) == nil {
				for _, row := range rows {
					if toStr(row["provider"]) == "qnap_minio" {
						if cfg := s.storyS3Config(); cfg != nil {
							_ = s.s3DeleteObject(ctx, cfg, toStr(row["storage_key"]))
						}
					}
				}
			}
		}
		_ = s.restDelete(ctx, "stories", "id=eq."+url.QueryEscape(storyID))
	}
	_ = s.restDelete(ctx, "whatsapp_story_sessions", "reporter_id=eq."+url.QueryEscape(reporterID))
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
		"Story cancelled.", "story-flow-cancelled:"+sourceID, map[string]any{"step": "cancelled"})
}

func (s *server) createWhatsAppStoryDraft(ctx context.Context, actorID, title, storyDate string, platforms []string) (string, error) {
	reporter, err := s.fetchReporter(ctx, actorID)
	if err != nil {
		if e := s.ensureReporterRow(ctx, actorID, "", "reporter"); e != nil {
			return "", e
		}
		reporter, err = s.fetchReporter(ctx, actorID)
		if err != nil {
			return "", err
		}
	}
	weights := reporterWeights(reporter)
	storyID := newUUID()
	row := map[string]any{
		"id":               storyID,
		"reporter_id":      actorID,
		"title":            title,
		"summary":          "",
		"script_html":      "",
		"web_article_html": "",
		"story_date":       storyDate,
		"program":          "",
		"slug":             slugify(title),
		"status":           "draft",
		"source":           "whatsapp",
	}
	if err := s.restPostRow(ctx, "stories", row); err != nil {
		return "", err
	}
	for _, p := range platforms {
		_ = s.restPostRow(ctx, "story_filings", map[string]any{
			"id": newUUID(), "story_id": storyID, "platform": p,
			"weight": weights[p], "status": "pending",
		})
	}
	s.recordStoryAudit(ctx, "story", storyID, "created", actorID, "", "draft", "", map[string]any{"platforms": platforms, "source": "whatsapp"})
	return storyID, nil
}

func (s *server) whatsAppStoryMediaStatus(ctx context.Context, storyID string) (ready, processing, failed int, err error) {
	body, _, err := s.doRest(ctx, "story_media", url.Values{
		"select":   {"status"},
		"story_id": {"eq." + storyID},
	})
	if err != nil {
		return 0, 0, 0, err
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil {
		return 0, 0, 0, fmt.Errorf("could not read media")
	}
	for _, row := range rows {
		switch toStr(row["status"]) {
		case "ready":
			ready++
		case "downloading", "uploading", "processing":
			processing++
		case "failed":
			failed++
		}
	}
	return ready, processing, failed, nil
}

func (s *server) submitWhatsAppStory(ctx context.Context, actorID, storyID string) error {
	story, err := s.storyByID(ctx, storyID)
	if err != nil {
		return fmt.Errorf("Story not found.")
	}
	if toStr(story["reporter_id"]) != actorID {
		return fmt.Errorf("This is not your story.")
	}
	status := toStr(story["status"])
	if !isEditableStoryStatus(status) {
		return fmt.Errorf("This story is already submitted.")
	}
	if audit, err := s.dailyAuditClosure(ctx, actorID, toStr(story["story_date"])); err == nil && audit != nil {
		return fmt.Errorf("The audit day is closed. Reopen it or contact an editor.")
	}
	scriptText := strings.TrimSpace(stripHTML(toStr(story["script_html"])))
	webText := strings.TrimSpace(stripHTML(toStr(story["web_article_html"])))
	hasVideo, hasAudio, hasImage := false, false, false
	if rows, ok := story["story_media"].([]any); ok {
		for _, raw := range rows {
			m, _ := raw.(map[string]any)
			if toStr(m["status"]) != "ready" {
				continue
			}
			switch toStr(m["kind"]) {
			case "video":
				hasVideo = true
			case "audio":
				hasAudio = true
			case "image":
				hasImage = true
			}
		}
	}
	needsScript, needsArticle, needsTV, needsRadio, needsSocial := false, false, false, false, false
	if filings, ok := story["story_filings"].([]any); ok {
		for _, raw := range filings {
			f, _ := raw.(map[string]any)
			switch toStr(f["platform"]) {
			case "tv", "live_tv":
				needsTV, needsScript = true, true
			case "radio", "live_radio":
				needsRadio, needsScript = true, true
			case "social":
				needsSocial, needsScript = true, true
			case "website":
				needsArticle = true
			}
		}
	}
	if needsTV && !hasVideo {
		return fmt.Errorf("TV stories need a ready video.")
	}
	if needsSocial && !hasVideo && !hasImage {
		return fmt.Errorf("Social stories need a ready image or video.")
	}
	if needsRadio && !hasAudio && !hasVideo {
		return fmt.Errorf("Radio stories need a ready audio or video.")
	}
	if needsScript && scriptText == "" {
		return fmt.Errorf("Add the script before submitting.")
	}
	if needsArticle && webText == "" {
		return fmt.Errorf("Add the Website article before submitting.")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{
		"status": "submitted", "submitted_at": now,
	}); err != nil {
		return fmt.Errorf("Could not submit the story.")
	}
	_ = s.restPatch(ctx, "story_filings", "story_id=eq."+url.QueryEscape(storyID), map[string]any{
		"status": "pending", "submitted_at": now, "reviewed_by": nil, "reviewed_at": nil,
		"review_note": nil, "review_reason_code": nil, "rejection_state": "none",
		"second_reviewer_id": nil, "second_reviewed_at": nil,
	})
	s.recordStoryAudit(ctx, "story", storyID, "submitted", actorID, status, "submitted", "", map[string]any{"source": "whatsapp"})
	var submitPlatforms []string
	if filings, ok := story["story_filings"].([]any); ok {
		for _, raw := range filings {
			if f, ok := raw.(map[string]any); ok {
				if p := toStr(f["platform"]); p != "" {
					submitPlatforms = append(submitPlatforms, p)
				}
			}
		}
	}
	s.queueStorySubmittedEmail(storyID, actorID, toStr(story["title"]), toStr(story["story_date"]), toStr(story["summary"]), submitPlatforms)
	s.queueStorySubmittedWhatsApp(storyID, actorID, toStr(story["title"]), toStr(story["story_date"]), toStr(story["summary"]), submitPlatforms)
	return nil
}
