package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var whatsAppStoryCommand = regexp.MustCompile(`(?i)^\s*(?:@\s*|#)?story\b[:\-]?\s*`)
var whatsAppFilePitchCommand = regexp.MustCompile(`(?i)^\s*(?:@\s*|#)?(?:file|start)\s*$`)
var whatsAppURLPattern = regexp.MustCompile(`https?://[^\s<>"]+`)

func extractWhatsAppMediaURLs(text string) []string {
	matches := whatsAppURLPattern.FindAllString(text, 5)
	if len(matches) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(matches))
	for _, raw := range matches {
		cleaned := strings.TrimRight(raw, ".,);]!?\"'")
		if cleaned == "" || seen[cleaned] {
			continue
		}
		seen[cleaned] = true
		out = append(out, cleaned)
	}
	return out
}

func storyProviderLabel(provider string) string {
	switch provider {
	case "google_drive":
		return "Google Drive"
	case "dropbox":
		return "Dropbox"
	case "wetransfer":
		return "WeTransfer"
	case "transfernow":
		return "TransferNow"
	case "fromsmash":
		return "Smash"
	default:
		return "direct link"
	}
}

func isWhatsAppStoryCommand(body string) bool {
	return whatsAppStoryCommand.MatchString(strings.TrimSpace(body))
}

func isWhatsAppFilePitchCommand(body string) bool {
	return whatsAppFilePitchCommand.MatchString(strings.TrimSpace(body))
}

func isConvertiblePitchStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "approved", "assigned", "accepted":
		return true
	default:
		return false
	}
}

type whatsAppPitchOption struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Platforms []string `json:"platforms"`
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

func (s *server) upsertWhatsAppStorySession(ctx context.Context, reporterID, phone, chatID, step, title, storyDate string, platforms []string, extra map[string]any) error {
	if platforms == nil {
		platforms = []string{}
	}
	if storyDate == "" {
		storyDate = todayEAT()
	}
	expires := time.Now().UTC().Add(time.Duration(whatsAppStorySessionMinutes()) * time.Minute).Format(time.RFC3339)
	row := map[string]any{
		"reporter_id":   reporterID,
		"phone":         phone,
		"chat_id":       chatID,
		"step":          step,
		"title":         title,
		"platforms":     platforms,
		"story_date":    storyDate,
		"story_id":      nil,
		"pitch_id":      nil,
		"pitch_options": []whatsAppPitchOption{},
		"expires_at":    expires,
	}
	for k, v := range extra {
		row[k] = v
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
	case "program":
		body = "Which show / program was the Live TV or Live Radio story done for?\n\nReply CANCEL to stop."
	case "script":
		body = "Send the script for TV/Radio/Social.\n\nReply CANCEL to stop."
	case "article":
		body = "Send the Website article.\n\nReply CANCEL to stop."
	case "media":
		body = "Send images, videos, audio files, or a public media link (Smash, Google Drive, Dropbox, WeTransfer, TransferNow, or direct MP4/MP3).\nYou can send several. Reply DONE when finished, or SAVE to keep the draft.\n\nReply CANCEL to stop."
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

func (s *server) quotedPitchFromWhatsApp(ctx context.Context, data map[string]any) (map[string]any, error) {
	quoted, ok := data["quotedMessage"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("no quoted message")
	}
	id := strings.TrimSpace(toStr(quoted["id"]))
	if id == "" {
		id = strings.TrimSpace(toStr(quoted["messageId"]))
	}
	if id == "" {
		return nil, fmt.Errorf("no quoted message id")
	}
	body, _, err := s.doRest(ctx, "whatsapp_outbox", url.Values{
		"select":              {"payload"},
		"provider_message_id": {"eq." + id},
		"template_key":        {"in.(pitch_status,pitch_created,pitch_assigned)"},
		"limit":               {"1"},
	})
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
		return nil, fmt.Errorf("quoted message is not a pitch alert")
	}
	payload, _ := rows[0]["payload"].(map[string]any)
	pitchID := strings.TrimSpace(toStr(payload["pitch_id"]))
	if pitchID == "" {
		return nil, fmt.Errorf("quoted pitch id missing")
	}
	return s.pitchByID(ctx, pitchID)
}

func (s *server) listConvertiblePitchesForReporter(ctx context.Context, reporterID string) []map[string]any {
	body, _, err := s.doRest(ctx, "pitches", url.Values{
		"select":      {"id,title,summary,platforms,status,reporter_id,created_at"},
		"reporter_id": {"eq." + reporterID},
		"status":      {"in.(approved,assigned,accepted)"},
		"order":       {"created_at.desc"},
		"limit":       {"5"},
	})
	if err != nil {
		return nil
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil {
		return nil
	}
	return rows
}

func formatWhatsAppPitchPicker(options []whatsAppPitchOption, includeHeader bool) string {
	var b strings.Builder
	if includeHeader {
		b.WriteString("Salt Media News Desk\n\n")
	}
	b.WriteString("Which story are you filing?\n\n")
	for i, opt := range options {
		labels := make([]string, 0, len(opt.Platforms))
		for _, p := range opt.Platforms {
			labels = append(labels, pitchPlatformLabel(p))
		}
		if len(labels) > 0 {
			fmt.Fprintf(&b, "%d. %s (%s)\n", i+1, truncateWhatsAppText(opt.Title, 110), strings.Join(labels, ", "))
		} else {
			fmt.Fprintf(&b, "%d. %s\n", i+1, truncateWhatsAppText(opt.Title, 110))
		}
	}
	b.WriteString("0. New story (not from a pitch)\n\nReply with a number, or CANCEL to stop.")
	return b.String()
}

func (s *server) startWhatsAppStoryPitchPicker(ctx context.Context, reporter map[string]any, phone, chatID, sourceID string, pitches []map[string]any) bool {
	reporterID := toStr(reporter["id"])
	options := make([]whatsAppPitchOption, 0, len(pitches))
	for _, p := range pitches {
		id := strings.TrimSpace(toStr(p["id"]))
		if id == "" {
			continue
		}
		options = append(options, whatsAppPitchOption{
			ID:        id,
			Title:     strings.TrimSpace(toStr(p["title"])),
			Platforms: parseWhatsAppPlatforms(strings.Join(toStringSlice(p["platforms"]), ",")),
		})
	}
	if len(options) == 0 {
		return s.startWhatsAppStoryFlow(ctx, reporter, phone, chatID, sourceID, "")
	}
	if err := s.upsertWhatsAppStorySession(ctx, reporterID, phone, chatID, "pitch", "", todayEAT(), nil, map[string]any{
		"pitch_options": options,
	}); err != nil {
		log.Printf("[whatsapp-story] pitch picker start failed reporter=%s: %v", reporterID, err)
		return true
	}
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
		formatWhatsAppPitchPicker(options, true),
		"story-flow:"+sourceID+":pitch", map[string]any{"step": "pitch", "source": "whatsapp"})
	return true
}

func (s *server) startWhatsAppStoryFromPitch(ctx context.Context, reporter map[string]any, phone, chatID, sourceID string, pitch map[string]any, allowExistingPicker bool) bool {
	reporterID := toStr(reporter["id"])
	if !allowExistingPicker {
		if existing := s.getWhatsAppStorySession(ctx, reporterID); existing != nil {
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				"You already have a story in progress.\n\nReply CANCEL to start over.",
				"story-flow-busy:"+sourceID, map[string]any{"step": "busy"})
			return true
		}
	}
	if toStr(pitch["reporter_id"]) != reporterID {
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			"That pitch is assigned to another reporter.",
			"story-flow-pitch-owner:"+sourceID, map[string]any{"step": "pitch"})
		return true
	}
	st := strings.ToLower(strings.TrimSpace(toStr(pitch["status"])))
	if !isConvertiblePitchStatus(st) {
		msg := "That pitch has not been approved for a story yet."
		if st == "converted" {
			msg = "That pitch has already been converted to a story."
		}
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			msg, "story-flow-pitch-status:"+sourceID, map[string]any{"step": "pitch"})
		return true
	}

	pitchID := strings.TrimSpace(toStr(pitch["id"]))
	title := truncateWhatsAppText(strings.TrimSpace(toStr(pitch["title"])), 300)
	summary := strings.TrimSpace(toStr(pitch["summary"]))
	brief := strings.TrimSpace(toStr(pitch["brief"]))
	platforms := parseWhatsAppPlatforms(strings.Join(toStringSlice(pitch["platforms"]), ","))
	storyDate := todayEAT()

	if len(platforms) == 0 {
		if err := s.upsertWhatsAppStorySession(ctx, reporterID, phone, chatID, "platforms", title, storyDate, nil, map[string]any{
			"pitch_id": pitchID,
		}); err != nil {
			log.Printf("[whatsapp-story] pitch session start failed reporter=%s: %v", reporterID, err)
			return true
		}
		var b strings.Builder
		if !allowExistingPicker {
			b.WriteString("Salt Media News Desk\n\n")
		}
		fmt.Fprintf(&b, "Starting story from pitch: %s\n\nWhich platforms?\nReply with TV, Radio, Website, Social, Live TV or Live Radio.\n\nReply CANCEL to stop.", truncateWhatsAppText(title, 160))
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			b.String(), "story-flow:"+sourceID+":platforms", map[string]any{"step": "platforms", "pitch_id": pitchID, "source": "whatsapp"})
		return true
	}

	id, err := s.createWhatsAppStoryDraft(ctx, reporterID, title, summary, brief, storyDate, platforms)
	if err != nil {
		log.Printf("[whatsapp-story] pitch draft failed reporter=%s pitch=%s: %v", reporterID, pitchID, err)
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			"Could not create the story draft. Please try again.",
			"story-flow-draft-error:"+sourceID, map[string]any{"step": "pitch"})
		return true
	}
	next := firstStoryContentStep(platforms)
	if err := s.upsertWhatsAppStorySession(ctx, reporterID, phone, chatID, next, title, storyDate, platforms, map[string]any{
		"story_id": id,
		"pitch_id": pitchID,
	}); err != nil {
		log.Printf("[whatsapp-story] pitch session save failed reporter=%s: %v", reporterID, err)
		return true
	}
	labels := make([]string, 0, len(platforms))
	for _, p := range platforms {
		labels = append(labels, pitchPlatformLabel(p))
	}
	var stepPrompt string
	switch next {
	case "program":
		stepPrompt = "Which show / program was the Live TV or Live Radio story done for?"
	case "script":
		stepPrompt = "Send the script for TV/Radio/Social."
	case "article":
		stepPrompt = "Send the Website article."
	default:
		stepPrompt = "Send images, videos, audio files, or a public media link (Google Drive, Dropbox, WeTransfer, TransferNow, or direct MP4/MP3).\nYou can send several. Reply DONE when finished, or SAVE to keep the draft."
	}
	var b strings.Builder
	if !allowExistingPicker {
		b.WriteString("Salt Media News Desk\n\n")
	}
	fmt.Fprintf(&b, "Starting story from pitch: %s\nPlatforms: %s\n\n%s\n\nReply CANCEL to stop.",
		truncateWhatsAppText(title, 160), strings.Join(labels, ", "), stepPrompt)
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
		b.String(), "story-flow:"+sourceID+":"+next, map[string]any{"step": next, "pitch_id": pitchID, "story_id": id, "source": "whatsapp"})
	return true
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
	if err := s.upsertWhatsAppStorySession(ctx, reporterID, phone, chatID, step, title, todayEAT(), nil, nil); err != nil {
		log.Printf("[whatsapp-story] session start failed reporter=%s: %v", reporterID, err)
		return true
	}
	s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, step, title)
	return true
}

func storyNeedsScript(platforms []string) bool {
	for _, p := range platforms {
		switch p {
		case "tv", "radio", "social":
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

func storyHasLivePlatform(platforms []string) bool {
	for _, p := range platforms {
		if p == "live_tv" || p == "live_radio" {
			return true
		}
	}
	return false
}

func storyLiveOnly(platforms []string) bool {
	if len(platforms) == 0 {
		return false
	}
	for _, p := range platforms {
		if p != "live_tv" && p != "live_radio" {
			return false
		}
	}
	return true
}

func storyNeedsRecordedMedia(platforms []string) bool {
	for _, p := range platforms {
		switch p {
		case "tv", "radio", "social":
			return true
		}
	}
	return false
}

func firstStoryContentStep(platforms []string) string {
	if storyHasLivePlatform(platforms) {
		return "program"
	}
	if storyNeedsScript(platforms) {
		return "script"
	}
	if storyNeedsArticle(platforms) {
		return "article"
	}
	if storyNeedsRecordedMedia(platforms) {
		return "media"
	}
	return "confirm"
}

func afterStoryScript(platforms []string) string {
	if storyNeedsArticle(platforms) {
		return "article"
	}
	if storyNeedsRecordedMedia(platforms) {
		return "media"
	}
	return "confirm"
}

func afterStoryArticle(platforms []string) string {
	if storyNeedsRecordedMedia(platforms) {
		return "media"
	}
	return "confirm"
}

func (s *server) sendWhatsAppStoryNextStep(ctx context.Context, reporterID, phone, sourceID, step, title string, platforms []string, storyDate, storyID string) {
	if step == "confirm" {
		_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "confirm"})
		ready, _, _, _ := s.whatsAppStoryMediaStatus(ctx, storyID)
		s.sendStorySubmitPrompt(ctx, reporterID, phone, sourceID, title, platforms, storyDate, storyID, ready)
		return
	}
	_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": step})
	s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, step, title)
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
		if seed == "" {
			if quotedPitch, qerr := s.quotedPitchFromWhatsApp(ctx, data); qerr == nil && quotedPitch != nil {
				return s.startWhatsAppStoryFromPitch(ctx, reporter, replyPhone, chatID, sourceID, quotedPitch, false)
			}
			if existing := s.getWhatsAppStorySession(ctx, reporterID); existing == nil {
				if openPitches := s.listConvertiblePitchesForReporter(ctx, reporterID); len(openPitches) > 0 {
					return s.startWhatsAppStoryPitchPicker(ctx, reporter, replyPhone, chatID, sourceID, openPitches)
				}
			}
		}
		return s.startWhatsAppStoryFlow(ctx, reporter, replyPhone, chatID, sourceID, seed)
	}
	session := s.getWhatsAppStorySession(ctx, reporterID)
	if session == nil {
		if !isWhatsAppFilePitchCommand(body) {
			return false
		}
		if s.getWhatsAppPitchSession(ctx, reporterID) != nil {
			return false
		}
		if !s.claimWhatsAppInbound(ctx, sourceID, reporterID) {
			return true
		}
		if quotedPitch, qerr := s.quotedPitchFromWhatsApp(ctx, data); qerr == nil && quotedPitch != nil {
			return s.startWhatsAppStoryFromPitch(ctx, reporter, replyPhone, chatID, sourceID, quotedPitch, false)
		}
		openPitches := s.listConvertiblePitchesForReporter(ctx, reporterID)
		if len(openPitches) == 1 {
			return s.startWhatsAppStoryFromPitch(ctx, reporter, replyPhone, chatID, sourceID, openPitches[0], false)
		}
		if len(openPitches) > 1 {
			return s.startWhatsAppStoryPitchPicker(ctx, reporter, replyPhone, chatID, sourceID, openPitches)
		}
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, replyPhone, "story_flow",
			"You have no approved or assigned pitches to convert right now.\n\nSend @story to file a new story.",
			"story-flow-no-pitch:"+sourceID, map[string]any{"step": "pitch"})
		return true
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
	case "pitch":
		rawChoice := strings.TrimSpace(text)
		if rawChoice == "0" || strings.EqualFold(rawChoice, "new") {
			_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{
				"step":          "title",
				"pitch_id":      nil,
				"pitch_options": []whatsAppPitchOption{},
			})
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				"What is the story title?\n\nReply CANCEL to stop.",
				"story-flow:"+sourceID+":title", map[string]any{"step": "title", "source": "whatsapp"})
			return true
		}
		options := parseWhatsAppPitchOptions(session["pitch_options"])
		idx, err := strconv.Atoi(rawChoice)
		if err != nil || idx < 1 || idx > len(options) {
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				formatWhatsAppPitchPicker(options, false),
				"story-flow-pitch-retry:"+sourceID, map[string]any{"step": "pitch"})
			return true
		}
		chosen := options[idx-1]
		pitch, perr := s.pitchByID(ctx, chosen.ID)
		if perr != nil {
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				"That pitch is no longer available. Reply with another number, 0 for a new story, or CANCEL.",
				"story-flow-pitch-missing:"+sourceID, map[string]any{"step": "pitch"})
			return true
		}
		return s.startWhatsAppStoryFromPitch(ctx, reporter, phone, chatID, sourceID, pitch, true)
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
		summary := ""
		brief := ""
		if pitchID := strings.TrimSpace(toStr(session["pitch_id"])); pitchID != "" {
			if p, err := s.pitchByID(ctx, pitchID); err == nil {
				summary = strings.TrimSpace(toStr(p["summary"]))
				brief = strings.TrimSpace(toStr(p["brief"]))
			}
		}
		id, err := s.createWhatsAppStoryDraft(ctx, reporterID, title, summary, brief, storyDate, platforms)
		if err != nil {
			log.Printf("[whatsapp-story] draft failed reporter=%s: %v", reporterID, err)
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				"Could not create the story draft. Please try again.", "story-flow-draft-error:"+sourceID, map[string]any{"step": "platforms"})
			return true
		}
		next := firstStoryContentStep(platforms)
		_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{
			"title": title, "platforms": platforms, "story_id": id, "story_date": storyDate,
		})
		s.sendWhatsAppStoryNextStep(ctx, reporterID, phone, sourceID, next, title, platforms, storyDate, id)
	case "program":
		show := truncateWhatsAppText(strings.TrimSpace(text), 160)
		if show == "" {
			s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "program", title)
			return true
		}
		_ = s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{"program": show})
		next := "confirm"
		if st, err := s.storyByID(ctx, storyID); err == nil {
			scriptText := strings.TrimSpace(stripHTML(toStr(st["script_html"])))
			webText := strings.TrimSpace(stripHTML(toStr(st["web_article_html"])))
			switch {
			case storyNeedsScript(platforms) && scriptText == "":
				next = "script"
			case storyNeedsArticle(platforms) && webText == "":
				next = "article"
			case storyNeedsRecordedMedia(platforms):
				next = "media"
			}
		} else if storyNeedsScript(platforms) {
			next = "script"
		}
		s.sendWhatsAppStoryNextStep(ctx, reporterID, phone, sourceID, next, title, platforms, storyDate, storyID)
	case "script":
		if storyLiveOnly(platforms) {
			_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "confirm"})
			session["step"] = "confirm"
			return s.advanceWhatsAppStory(ctx, reporter, session, chatID, sourceID, text)
		}
		script := strings.TrimSpace(text)
		if script == "" {
			s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "script", title)
			return true
		}
		_ = s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{"script_html": whatsAppStoryHTML(script)})
		next := afterStoryScript(platforms)
		s.sendWhatsAppStoryNextStep(ctx, reporterID, phone, sourceID, next, title, platforms, storyDate, storyID)
	case "article":
		article := strings.TrimSpace(text)
		if article == "" {
			s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "article", title)
			return true
		}
		_ = s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{"web_article_html": whatsAppStoryHTML(article)})
		next := afterStoryArticle(platforms)
		s.sendWhatsAppStoryNextStep(ctx, reporterID, phone, sourceID, next, title, platforms, storyDate, storyID)
	case "media":
		if urls := extractWhatsAppMediaURLs(text); len(urls) > 0 {
			s.handleWhatsAppStoryMediaLinks(ctx, reporterID, phone, storyID, sourceID, urls, false)
			return true
		}
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "done":
			ready, processing, failed, err := s.whatsAppStoryMediaStatus(ctx, storyID)
			if err != nil {
				log.Printf("[whatsapp-story] media status failed story=%s: %v", storyID, err)
			}
			if processing > 0 {
				s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
					"Media is still downloading/processing. Please wait until I confirm it's ready, then reply DONE again.", "story-flow-media-wait:"+sourceID, map[string]any{"step": "media"})
				return true
			}
			if failed > 0 && ready == 0 {
				s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
					fmt.Sprintf("%d media file/link(s) failed. Send a replacement file or public link, then reply DONE.", failed), "story-flow-media-fail:"+sourceID, map[string]any{"step": "media"})
				return true
			}
			_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "confirm"})
			s.sendStorySubmitPrompt(ctx, reporterID, phone, sourceID, title, platforms, storyDate, storyID, ready)
		case "save":
			s.saveWhatsAppStory(ctx, reporter, session, phone, sourceID)
		default:
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
				"Send an image, video, audio file, or a public media link, then reply DONE. Or reply SAVE to keep the draft.", "story-flow-media-prompt:"+sourceID, map[string]any{"step": "media"})
		}
	case "confirm":
		if urls := extractWhatsAppMediaURLs(text); len(urls) > 0 {
			s.handleWhatsAppStoryMediaLinks(ctx, reporterID, phone, storyID, sourceID, urls, true)
			return true
		}
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "send":
			_, processing, _, _ := s.whatsAppStoryMediaStatus(ctx, storyID)
			if processing > 0 {
				s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
					"Media is still downloading/processing. Please wait until I confirm it's ready, then reply SEND.", "story-flow-send-wait:"+sourceID, map[string]any{"step": "confirm"})
				return true
			}
			if err := s.submitWhatsAppStory(ctx, reporterID, storyID); err != nil {
				if strings.Contains(err.Error(), "which show") {
					_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "program"})
					s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "program", title)
					return true
				}
				if strings.Contains(strings.ToLower(err.Error()), "script") {
					_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "script"})
					s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "script", title)
					return true
				}
				if strings.Contains(strings.ToLower(err.Error()), "article") {
					_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "article"})
					s.sendWhatsAppStoryPrompt(ctx, reporterID, phone, sourceID, "article", title)
					return true
				}
				s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
					err.Error()+"\n\nYou can send the missing video/file or paste a public video link right here, or reply SAVE to finish in the app.",
					"story-flow-submit-error:"+sourceID, map[string]any{"step": "confirm"})
				return true
			}
			s.finalizeWhatsAppStoryPitch(ctx, session, storyID, reporterID)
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
	if storyID != "" {
		if st, err := s.storyByID(ctx, storyID); err == nil {
			if show := strings.TrimSpace(toStr(st["program"])); show != "" {
				fmt.Fprintf(&b, "Show / Program: %s\n", show)
			}
		}
	}
	if mediaCount > 0 {
		fmt.Fprintf(&b, "Media: %d ready file(s)\n", mediaCount)
	}
	b.WriteString("\nReply SEND to submit or SAVE to keep the draft.")
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow", b.String(),
		"story-flow-confirm:"+storyID, map[string]any{"step": "confirm", "story_id": storyID})
}

func parseWhatsAppPitchOptions(raw any) []whatsAppPitchOption {
	if raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []whatsAppPitchOption
	if json.Unmarshal(b, &out) != nil {
		return nil
	}
	return out
}

func (s *server) finalizeWhatsAppStoryPitch(ctx context.Context, session map[string]any, storyID, actorID string) {
	pitchID := strings.TrimSpace(toStr(session["pitch_id"]))
	if pitchID == "" || storyID == "" {
		return
	}
	pitch, err := s.pitchByID(ctx, pitchID)
	if err != nil {
		return
	}
	if toStr(pitch["reporter_id"]) != actorID || !isConvertiblePitchStatus(toStr(pitch["status"])) {
		return
	}
	s.linkPitchToStory(ctx, pitch, storyID, actorID)
}

func (s *server) saveWhatsAppStory(ctx context.Context, reporter map[string]any, session map[string]any, phone, sourceID string) {
	reporterID := toStr(reporter["id"])
	storyID := toStr(session["story_id"])
	s.finalizeWhatsAppStoryPitch(ctx, session, storyID, reporterID)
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

func (s *server) createWhatsAppStoryDraft(ctx context.Context, actorID, title, summary, brief, storyDate string, platforms []string) (string, error) {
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
		"summary":          summary,
		"brief":            brief,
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

func (s *server) handleWhatsAppStoryMediaLinks(ctx context.Context, reporterID, phone, storyID, sourceID string, urls []string, fromConfirm bool) {
	if storyID == "" {
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			"No active story draft found. Send @story to start over.", "story-flow-link-nostory:"+sourceID, map[string]any{"step": "media"})
		return
	}
	if fromConfirm {
		_ = s.patchWhatsAppStorySession(ctx, reporterID, map[string]any{"step": "media"})
	}
	queued := 0
	fallbackProviders := []string{}
	var lastErr error
	for _, u := range urls {
		job, _, _, err := s.queueStoryDownloadLink(ctx, reporterID, storyID, u)
		if err != nil {
			lastErr = err
			continue
		}
		queued++
		jobID := toStr(job["id"])
		label := storyProviderLabel(toStr(job["provider"]))
		if label == "" {
			label = "media"
		}
		if jobID != "" && s.startWhatsAppProgress(ctx, "dl:"+jobID, reporterID, storyID, phone,
			fmt.Sprintf("⏳ %s link queued — starting download...", label),
			"story-flow-link-queued:"+jobID) != nil {
			continue
		}
		fallbackProviders = append(fallbackProviders, label)
	}
	if queued == 0 {
		msg := "Could not queue that link."
		if lastErr != nil {
			msg = fmt.Sprintf("Could not queue that link: %s.", lastErr.Error())
		}
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			msg+"\n\nSend a public link (Google Drive, Dropbox, Smash, WeTransfer, TransferNow, or direct MP4/MP3), or send the file directly.",
			"story-flow-link-err:"+sourceID, map[string]any{"step": "media"})
		return
	}
	if len(fallbackProviders) > 0 {
		via := strings.Join(fallbackProviders, ", ")
		s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "story_flow",
			fmt.Sprintf("Media link queued (%s). Downloading now — I'll message you once it's attached, then reply DONE.", via),
			"story-flow-link-queued:"+sourceID, map[string]any{"step": "media", "story_id": storyID})
	}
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
	if jobsBody, _, jerr := s.doRest(ctx, "story_download_jobs", url.Values{
		"select":   {"status"},
		"story_id": {"eq." + storyID},
	}); jerr == nil {
		var jobs []map[string]any
		if json.Unmarshal(jobsBody, &jobs) == nil {
			for _, j := range jobs {
				switch toStr(j["status"]) {
				case "queued", "downloading":
					processing++
				case "failed":
					failed++
				}
			}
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
	needsScript, needsArticle, needsTV, needsRadio, needsSocial, needsLiveProgram := false, false, false, false, false, false
	if filings, ok := story["story_filings"].([]any); ok {
		for _, raw := range filings {
			f, _ := raw.(map[string]any)
			switch toStr(f["platform"]) {
			case "tv":
				needsTV, needsScript = true, true
			case "live_tv":
				needsLiveProgram = true
			case "radio":
				needsRadio, needsScript = true, true
			case "live_radio":
				needsLiveProgram = true
			case "social":
				needsSocial, needsScript = true, true
			case "website":
				needsArticle = true
			}
		}
	}
	if needsLiveProgram && strings.TrimSpace(toStr(story["program"])) == "" {
		return fmt.Errorf("Tell us which show the Live TV or Live Radio story was done for before submitting.")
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
	s.emitEditorialEvent("story", storyID, "submitted")
	return nil
}
