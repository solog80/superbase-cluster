package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func renderStorySubmittedEmail(storyID, reporterName, title, storyDate, summary string, platforms []string) (subject, text, htmlBody string) {
	labels := make([]string, 0, len(platforms))
	for _, p := range platforms {
		labels = append(labels, pitchPlatformLabel(p))
	}
	platText := strings.Join(labels, ", ")
	if platText == "" {
		platText = "—"
	}
	link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/story-audit/" + storyID
	subject = "New story submitted: " + truncateEmailText(title, 90)

	var t strings.Builder
	t.WriteString("A new story has been submitted.\n\n")
	fmt.Fprintf(&t, "Title: %s\n", title)
	fmt.Fprintf(&t, "By: %s\n", reporterName)
	fmt.Fprintf(&t, "Platforms: %s\n", platText)
	fmt.Fprintf(&t, "Story date: %s\n", storyDate)
	if strings.TrimSpace(summary) != "" {
		fmt.Fprintf(&t, "\nSummary:\n%s\n", summary)
	}
	fmt.Fprintf(&t, "\nOpen Story Desk: %s\n", link)

	var c strings.Builder
	c.WriteString(`<p>A new story has been submitted.</p>`)
	fmt.Fprintf(&c, `<p><strong>%s</strong></p>`, html.EscapeString(title))
	fmt.Fprintf(&c, `<p><strong>By:</strong> %s<br/><strong>Platforms:</strong> %s<br/><strong>Story date:</strong> %s</p>`,
		html.EscapeString(reporterName), html.EscapeString(platText), html.EscapeString(storyDate))
	if strings.TrimSpace(summary) != "" {
		fmt.Fprintf(&c, `<p><strong>Summary:</strong><br/>%s</p>`, strings.ReplaceAll(html.EscapeString(summary), "\n", "<br/>"))
	}
	fmt.Fprintf(&c, `<p><a href="%s" style="display:inline-block;background:#3f51b5;color:#fff;padding:10px 16px;border-radius:6px;text-decoration:none;">Open Story Desk</a></p>`, html.EscapeString(link))
	return subject, t.String(), renderEmailHTML(subject, subject, c.String())
}

func (s *server) queueStorySubmittedEmail(storyID, actorID, title, storyDate, summary string, platforms []string) {
	if isInternalTestTitle(title) {
		log.Printf("[story-submitted-email] skipped trial/demo story=%s title=%q", storyID, title)
		return
	}
	go func() {
		if s.mail == nil {
			log.Printf("[story-submitted-email] SMTP not configured; skipped story=%s", storyID)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
		subject, text, htmlBody := renderStorySubmittedEmail(storyID, reporterName, title, storyDate, summary, platforms)
		body, _, err := s.doRest(ctx, "users", url.Values{
			"select":     {"id,name,email"},
			"role":       {"in.(admin,editor)"},
			"is_blocked": {"eq.false"},
		})
		if err != nil {
			log.Printf("[story-submitted-email] recipients failed story=%s: %v", storyID, err)
			return
		}
		var users []map[string]any
		_ = json.Unmarshal(body, &users)
		seen := map[string]bool{}
		sent := 0
		for _, user := range users {
			uid := strings.TrimSpace(toStr(user["id"]))
			to := strings.TrimSpace(strings.ToLower(toStr(user["email"])))
			if uid == "" || uid == actorID || to == "" || !validEmail(to) || seen[to] {
				continue
			}
			seen[to] = true
			if err := s.mail.send(to, subject, text, htmlBody); err != nil {
				log.Printf("[story-submitted-email] send failed to=%s story=%s: %v", to, storyID, err)
				continue
			}
			sent++
		}
		log.Printf("[story-submitted-email] notified %d admin/editor recipient(s) story=%s", sent, storyID)
	}()
}

func (s *server) handleSendStorySubmittedEmailTest(w http.ResponseWriter, r *http.Request) {
	if s.mail == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "SMTP is not configured"})
		return
	}
	var in struct {
		To      string `json:"to"`
		StoryID string `json:"storyId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	if !validEmail(in.To) || strings.TrimSpace(in.StoryID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "to and storyId are required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	story, err := s.storyByID(ctx, in.StoryID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	reporterName := ""
	if rep, err := s.fetchReporter(ctx, toStr(story["reporter_id"])); err == nil {
		reporterName = strings.TrimSpace(toStr(rep["full_name"]))
	}
	if reporterName == "" {
		reporterName = toStr(story["reporter_id"])
	}
	var platforms []string
	if filings, ok := story["story_filings"].([]any); ok {
		for _, raw := range filings {
			if f, ok := raw.(map[string]any); ok {
				if p := toStr(f["platform"]); p != "" {
					platforms = append(platforms, p)
				}
			}
		}
	}
	subject, text, htmlBody := renderStorySubmittedEmail(in.StoryID, reporterName, toStr(story["title"]), toStr(story["story_date"]), toStr(story["summary"]), platforms)
	if err := s.mail.send(in.To, subject, text, htmlBody); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}
