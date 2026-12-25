package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var whatsAppPitchCommand = regexp.MustCompile(`(?i)^\s*(?:@\s*|#)?pitch\b[:\-]?\s*`)
var whatsAppPitchPlatformPrefix = regexp.MustCompile(`(?i)^\s*([A-Za-z ,/&]+?)\s*[:\-.]\s*(.+)$`)

type whatsAppPitchDraft struct {
	Title              string
	Summary            string
	Brief              string
	Priority           string
	DueDate            string
	Platforms          []string
	AssigneeID         string
	AssigneeName       string
	ApprovedAssignment bool
}

func isWhatsAppPitchCommand(body string) bool {
	return whatsAppPitchCommand.MatchString(strings.TrimSpace(body))
}

// parseWhatsAppPitch accepts either:
//
//	@pitch TV, Website: Title
//	Summary/brief lines...
//
// or:
//
//	@pitch
//	Title: ...
//	Platforms: TV, Website
//	Priority: high
//	Due: 2026-12-20
//	Summary: ...
//	Brief: ...
func parseWhatsAppPitch(body string) (whatsAppPitchDraft, error) {
	var out whatsAppPitchDraft
	body = strings.TrimSpace(whatsAppPitchCommand.ReplaceAllString(strings.TrimSpace(body), ""))
	if body == "" {
		return out, fmt.Errorf("the pitch is empty")
	}
	lines := strings.Split(body, "\n")
	// A compact first line: "TV, Website: Title".
	if len(lines) > 0 {
		if m := whatsAppPitchPlatformPrefix.FindStringSubmatch(lines[0]); len(m) == 3 {
			if platforms := parseWhatsAppPlatforms(m[1]); len(platforms) > 0 {
				out.Platforms = platforms
				out.Title = strings.TrimSpace(m[2])
				lines = lines[1:]
			}
		}
	}

	var bodyLines []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			bodyLines = append(bodyLines, "")
			continue
		}
		lower := strings.ToLower(trimmed)
		switch {
		case strings.HasPrefix(lower, "title:"):
			if out.Title == "" {
				out.Title = strings.TrimSpace(trimmed[len("title:"):])
			}
		case strings.HasPrefix(lower, "platforms:"):
			if len(out.Platforms) == 0 {
				out.Platforms = parseWhatsAppPlatforms(trimmed[len("platforms:"):])
			}
		case strings.HasPrefix(lower, "priority:"):
			out.Priority = strings.TrimSpace(trimmed[len("priority:"):])
		case strings.HasPrefix(lower, "due:") || strings.HasPrefix(lower, "due date:"):
			out.DueDate = strings.TrimSpace(strings.SplitN(trimmed, ":", 2)[1])
		case strings.HasPrefix(lower, "summary:"):
			out.Summary = strings.TrimSpace(trimmed[len("summary:"):])
		case strings.HasPrefix(lower, "brief:"):
			out.Brief = strings.TrimSpace(trimmed[len("brief:"):])
		default:
			bodyLines = append(bodyLines, line)
		}
	}
	if out.Title == "" {
		for i, line := range bodyLines {
			if strings.TrimSpace(line) != "" {
				out.Title = strings.TrimSpace(line)
				bodyLines = append(bodyLines[:i], bodyLines[i+1:]...)
				break
			}
		}
	}
	if out.Title == "" {
		return out, fmt.Errorf("add a title after @pitch")
	}
	out.Title = truncateWhatsAppText(out.Title, 300)
	bodyText := strings.TrimSpace(strings.Join(bodyLines, "\n"))
	if out.Brief == "" {
		out.Brief = truncateWhatsAppText(bodyText, 5000)
	}
	if out.Summary == "" {
		out.Summary = truncateWhatsAppText(bodyText, 500)
	}
	if out.Priority == "" {
		out.Priority = "normal"
	}
	out.Priority = strings.ToLower(strings.TrimSpace(out.Priority))
	if !validPriority(out.Priority) {
		return out, fmt.Errorf("priority must be low, normal, high or urgent")
	}
	if out.DueDate != "" {
		if _, err := time.Parse("2006-01-02", out.DueDate); err != nil {
			return out, fmt.Errorf("due date must be YYYY-MM-DD")
		}
	}
	if len(out.Platforms) == 0 {
		return out, fmt.Errorf("add at least one platform, for example: @pitch TV, Website: Your title")
	}
	if strings.TrimSpace(out.Brief) == "" {
		return out, fmt.Errorf("add a brief after the title")
	}
	return out, nil
}

func parseWhatsAppPlatforms(raw string) []string {
	raw = regexp.MustCompile(`(?i)\band\b`).ReplaceAllString(raw, ",")
	raw = regexp.MustCompile(`[\r\n;/+&]+`).ReplaceAllString(raw, ",")
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		p := strings.ToLower(strings.TrimSpace(part))
		p = strings.Trim(p, " \t-•*0123456789.)(")
		switch p {
		case "tv", "television":
			p = "tv"
		case "live tv", "live-tv", "livetv", "live_tv":
			p = "live_tv"
		case "radio":
			p = "radio"
		case "live radio", "live-radio", "liveradio", "live_radio":
			p = "live_radio"
		case "website", "web", "article", "articles":
			p = "website"
		case "social", "social media":
			p = "social"
		default:
			continue
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func (s *server) reporterByWhatsAppPhone(ctx context.Context, phone string) (map[string]any, error) {
	normalized, ok := normalizeWhatsAppPhone(phone)
	if !ok {
		return nil, fmt.Errorf("invalid phone")
	}
	for _, variant := range phoneVariants(normalized) {
		body, _, err := s.doRest(ctx, "reporters", url.Values{
			"select": {"*"},
			"phone":  {"eq." + variant},
			"active": {"eq.true"},
			"limit":  {"1"},
		})
		if err != nil {
			continue
		}
		var rows []map[string]any
		if json.Unmarshal(body, &rows) == nil && len(rows) > 0 {
			rep := rows[0]
			if activeReporter, _ := rep["is_reporter"].(bool); activeReporter {
				return rep, nil
			}
			if isStoryAuthorRole(s.whatsAppUserRole(ctx, toStr(rep["id"]))) {
				return rep, nil
			}
		}
	}
	// Staff and reporters may not have a reporter profile yet (for example an
	// editor promoted from the Users page). Resolve them from the users table
	// and create/heal the reporter profile so WhatsApp flows still work.
	for _, variant := range phoneVariants(normalized) {
		body, _, err := s.doRest(ctx, "users", url.Values{
			"select":     {"id,email,role,phone"},
			"phone":      {"eq." + variant},
			"role":       {"in.(reporter,editor,admin)"},
			"is_blocked": {"eq.false"},
			"limit":      {"1"},
		})
		if err != nil {
			continue
		}
		var rows []map[string]any
		if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
			continue
		}
		user := rows[0]
		uid := strings.TrimSpace(toStr(user["id"]))
		role := strings.TrimSpace(toStr(user["role"]))
		if uid == "" || !isStoryAuthorRole(role) {
			continue
		}
		if err := s.ensureReporterRow(ctx, uid, toStr(user["email"]), role); err != nil {
			continue
		}
		rep, err := s.fetchReporter(ctx, uid)
		if err != nil {
			continue
		}
		if strings.TrimSpace(toStr(rep["phone"])) == "" {
			rep["phone"] = normalized
		}
		if rep["whatsapp_alerts"] == nil {
			rep["whatsapp_alerts"] = true
		}
		return rep, nil
	}
	return nil, fmt.Errorf("no active reporter for this phone")
}

func (s *server) whatsAppUserRole(ctx context.Context, uid string) string {
	if strings.TrimSpace(uid) == "" {
		return ""
	}
	body, _, err := s.doRest(ctx, "users", url.Values{
		"select": {"role"},
		"id":     {"eq." + uid},
		"limit":  {"1"},
	})
	if err != nil {
		return ""
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
		return ""
	}
	return strings.TrimSpace(toStr(rows[0]["role"]))
}

func whatsAppSenderPhone(data map[string]any) string {
	if phone, ok := normalizeWhatsAppPhone(toStr(data["senderPhone"])); ok {
		return phone
	}
	if contact, ok := data["contact"].(map[string]any); ok {
		if phone, ok := normalizeWhatsAppPhone(toStr(contact["number"])); ok {
			return phone
		}
	}
	from := toStr(data["from"])
	if i := strings.Index(from, "@"); i > 0 {
		from = from[:i]
	}
	phone, _ := normalizeWhatsAppPhone(from)
	return phone
}

// handleWhatsAppPitch returns true when the message was handled by the pitch flow.
func (s *server) handleWhatsAppPitch(ctx context.Context, data map[string]any, idempotencyKey string) bool {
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
		log.Printf("[whatsapp-pitch] ignored sender %s: %v", maskPhone(phone), err)
		return false
	}
	reporterID := toStr(reporter["id"])
	replyPhone := toStr(reporter["phone"])
	chatID := toStr(data["chatId"])
	sourceID := strings.TrimSpace(toStr(data["id"]))
	if sourceID == "" {
		sourceID = strings.TrimSpace(idempotencyKey)
	}
	command := isWhatsAppPitchCommand(body)
	stripped := strings.TrimSpace(whatsAppPitchCommand.ReplaceAllString(body, ""))

	if command {
		if !s.claimWhatsAppInbound(ctx, sourceID, reporterID) {
			return true
		}
		switch strings.ToLower(stripped) {
		case "template", "help":
			s.replyWhatsAppPitchHelp(ctx, reporterID, replyPhone, sourceID, "Here is the pitch template.")
			return true
		case "cancel":
			_ = s.restDelete(ctx, "whatsapp_pitch_sessions", "reporter_id=eq."+url.QueryEscape(reporterID))
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, replyPhone, "pitch_flow",
				"Pitch cancelled. Send @pitch to start again.",
				"pitch-flow-cancel:"+sourceID, map[string]any{"step": "cancelled"})
			return true
		}
		if existing := s.getWhatsAppPitchSession(ctx, reporterID); existing != nil {
			s.insertWhatsAppOutbox(ctx, "reporter", reporterID, replyPhone, "pitch_flow",
				"You already have a pitch in progress.\n\nReply CANCEL to start over.",
				"pitch-flow-busy:"+sourceID, map[string]any{"step": "busy"})
			return true
		}
		draft, err := parseWhatsAppPitch(body)
		if err == nil {
			s.createWhatsAppPitch(ctx, reporter, draft, sourceID)
			return true
		}
		if strings.Contains(err.Error(), "priority") || strings.Contains(err.Error(), "due date") {
			s.replyWhatsAppPitchHelp(ctx, reporterID, replyPhone, sourceID, err.Error())
			return true
		}
		return s.startWhatsAppPitchFlow(ctx, reporter, replyPhone, chatID, sourceID, draft)
	}

	session := s.getWhatsAppPitchSession(ctx, reporterID)
	if session == nil {
		return false
	}
	if !s.claimWhatsAppInbound(ctx, sourceID, reporterID) {
		return true
	}
	return s.advanceWhatsAppPitchFlow(ctx, reporter, session, chatID, sourceID, body)
}

func (s *server) replyWhatsAppPitchHelp(ctx context.Context, reporterID, phone, idempotencyKey, detail string) {
	if strings.TrimSpace(phone) == "" {
		return
	}
	if _, ok := normalizeWhatsAppPhone(phone); !ok {
		return
	}
	body := truncateWhatsAppText(detail, 240) +
		"\n\nCopy this, fill it in, and send it back:\n\n" +
		"@pitch TV, Website: Your story title\n" +
		"Summary: One sentence\n" +
		"Brief: What happened, who, when, where, and why it matters\n" +
		"Priority: normal\n\n" +
		"Optional: add Priority: high or Due: 2026-12-20."
	dedupe := "pitch-wa-help:" + idempotencyKey
	if strings.TrimSpace(idempotencyKey) == "" {
		dedupe = "pitch-wa-help:" + newUUID()
	}
	s.insertWhatsAppOutbox(ctx, "reporter", reporterID, phone, "pitch_help", body, dedupe, map[string]any{"source": "whatsapp"})
}
