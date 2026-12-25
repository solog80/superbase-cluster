package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func pitchPlatformLabel(p string) string {
	switch p {
	case "tv":
		return "TV"
	case "live_tv":
		return "Live TV"
	case "radio":
		return "Radio"
	case "live_radio":
		return "Live Radio"
	case "website":
		return "Website"
	case "social":
		return "Social"
	default:
		return p
	}
}

// queuePitchCreatedEmail notifies every admin/editor that a new pitch was
// submitted or assigned. It runs in the background and never blocks creation.
func (s *server) queuePitchCreatedEmail(actorID, reporterID, pitchID, title, summary, brief, priority, dueDate, status string, platforms []string) {
	if isInternalTestTitle(title) {
		log.Printf("[pitch-email] skipped trial/demo pitch=%s title=%q", pitchID, title)
		return
	}
	go func() {
		if s.mail == nil {
			log.Printf("[pitch-email] SMTP not configured; skipped pitch=%s", pitchID)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		creatorName, creatorEmail := s.userLabel(ctx, actorID)
		creator := creatorName
		if creator == "" {
			creator = creatorEmail
		}
		if creator == "" {
			creator = actorID
		}
		reporterName := ""
		if reporterID != "" {
			if rep, err := s.fetchReporter(ctx, reporterID); err == nil {
				reporterName = strings.TrimSpace(toStr(rep["full_name"]))
			}
		}

		recipientsBody, _, err := s.doRest(ctx, "users", url.Values{
			"select":     {"id,name,email,role"},
			"role":       {"in.(admin,editor)"},
			"is_blocked": {"eq.false"},
		})
		if err != nil {
			log.Printf("[pitch-email] recipients failed pitch=%s: %v", pitchID, err)
			return
		}
		var users []map[string]any
		_ = json.Unmarshal(recipientsBody, &users)
		if len(users) == 0 {
			log.Printf("[pitch-email] no admin/editor recipients pitch=%s", pitchID)
			return
		}

		platformsLabel := make([]string, 0, len(platforms))
		for _, p := range platforms {
			platformsLabel = append(platformsLabel, pitchPlatformLabel(p))
		}
		platText := strings.Join(platformsLabel, ", ")
		if platText == "" {
			platText = "—"
		}
		statusLabel := statusLabelForPitch(status)
		priorityLabel := strings.ToUpper(priority[:1]) + priority[1:]
		appURL := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/")
		link := appURL + "/pitches"
		subject := fmt.Sprintf("New pitch: %s", truncateEmailText(title, 90))
		if priority == "high" {
			subject = "[High] " + subject
		}

		var text strings.Builder
		fmt.Fprintf(&text, "A new story pitch has been submitted.\n\n")
		fmt.Fprintf(&text, "Title: %s\n", title)
		fmt.Fprintf(&text, "By: %s\n", creator)
		if reporterName != "" {
			fmt.Fprintf(&text, "For reporter: %s\n", reporterName)
		}
		fmt.Fprintf(&text, "Platforms: %s\n", platText)
		fmt.Fprintf(&text, "Priority: %s\n", priorityLabel)
		fmt.Fprintf(&text, "Status: %s\n", statusLabel)
		if dueDate != "" {
			fmt.Fprintf(&text, "Due: %s\n", dueDate)
		}
		if strings.TrimSpace(summary) != "" {
			fmt.Fprintf(&text, "\nSummary:\n%s\n", summary)
		}
		if strings.TrimSpace(brief) != "" {
			fmt.Fprintf(&text, "\nBrief:\n%s\n", brief)
		}
		fmt.Fprintf(&text, "\nOpen Story Desk: %s\n", link)

		var content strings.Builder
		fmt.Fprintf(&content, `<p>A new story pitch has been submitted.</p>`)
		fmt.Fprintf(&content, `<p><strong>%s</strong></p>`, html.EscapeString(title))
		fmt.Fprintf(&content, `<p><strong>By:</strong> %s<br/><strong>Platforms:</strong> %s<br/><strong>Priority:</strong> %s<br/><strong>Status:</strong> %s</p>`,
			html.EscapeString(creator), html.EscapeString(platText), html.EscapeString(priorityLabel), html.EscapeString(statusLabel))
		if reporterName != "" {
			fmt.Fprintf(&content, `<p><strong>For reporter:</strong> %s</p>`, html.EscapeString(reporterName))
		}
		if dueDate != "" {
			fmt.Fprintf(&content, `<p><strong>Due:</strong> %s</p>`, html.EscapeString(dueDate))
		}
		if strings.TrimSpace(summary) != "" {
			fmt.Fprintf(&content, `<p><strong>Summary:</strong><br/>%s</p>`, strings.ReplaceAll(html.EscapeString(summary), "\n", "<br/>"))
		}
		if strings.TrimSpace(brief) != "" {
			fmt.Fprintf(&content, `<p><strong>Brief:</strong><br/>%s</p>`, strings.ReplaceAll(html.EscapeString(brief), "\n", "<br/>"))
		}
		fmt.Fprintf(&content, `<p><a href="%s" style="display:inline-block;background:#3f51b5;color:#fff;padding:10px 16px;border-radius:6px;text-decoration:none;">Open Story Desk</a></p>`, html.EscapeString(link))
		htmlBody := renderEmailHTML(subject, subject, content.String())

		type recipient struct {
			uid   string
			email string
		}
		seen := map[string]bool{}
		targets := make([]recipient, 0, len(users))
		for _, user := range users {
			uid := strings.TrimSpace(toStr(user["id"]))
			to := strings.TrimSpace(strings.ToLower(toStr(user["email"])))
			if to == "" || !validEmail(to) || (actorID != "" && uid == actorID) || seen[to] {
				continue
			}
			seen[to] = true
			targets = append(targets, recipient{uid: uid, email: to})
		}
		if len(targets) == 0 {
			log.Printf("[pitch-email] no valid admin/editor recipients pitch=%s", pitchID)
			return
		}

		var sent int32
		var wg sync.WaitGroup
		sem := make(chan struct{}, 4)
		for _, target := range targets {
			wg.Add(1)
			go func(target recipient) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				if err := s.mail.send(target.email, subject, text.String(), htmlBody); err != nil {
					log.Printf("[pitch-email] send failed to=%s pitch=%s: %v", target.email, pitchID, err)
					return
				}
				atomic.AddInt32(&sent, 1)
			}(target)
		}
		wg.Wait()
		log.Printf("[pitch-email] notified %d admin/editor recipient(s) pitch=%s", atomic.LoadInt32(&sent), pitchID)
	}()
}

func statusLabelForPitch(status string) string {
	switch status {
	case "pending":
		return "Pending review"
	case "approved":
		return "Approved assignment"
	case "rejected":
		return "Rejected"
	case "accepted":
		return "Accepted"
	default:
		return status
	}
}

// queuePitchStatusEmail notifies the pitch's reporter when an editor approves
// or rejects it.
func (s *server) queuePitchStatusEmail(pitch map[string]any, status, reason, actorID string) {
	go func() {
		if s.mail == nil {
			return
		}
		reporterID := toStr(pitch["reporter_id"])
		if reporterID == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		reporter, err := s.fetchReporter(ctx, reporterID)
		if err != nil {
			return
		}
		to := strings.TrimSpace(toStr(reporter["email"]))
		if to == "" {
			return
		}
		reviewerName, reviewerEmail := s.userLabel(ctx, actorID)
		reviewer := reviewerName
		if reviewer == "" {
			reviewer = reviewerEmail
		}
		title := strings.TrimSpace(toStr(pitch["title"]))
		link := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/") + "/pitches"
		statusLabel := statusLabelForPitch(status)
		subject := fmt.Sprintf("Pitch %s: %s", status, truncateEmailText(title, 90))
		if status == "approved" {
			subject = fmt.Sprintf("Pitch approved: %s", truncateEmailText(title, 90))
		} else if status == "rejected" {
			subject = fmt.Sprintf("Pitch rejected: %s", truncateEmailText(title, 90))
		}

		var text strings.Builder
		fmt.Fprintf(&text, "Hi %s,\n\n", toStr(reporter["full_name"]))
		fmt.Fprintf(&text, "Your pitch %q is now %s.\n", title, strings.ToLower(statusLabel))
		if reviewer != "" {
			fmt.Fprintf(&text, "Reviewed by: %s\n", reviewer)
		}
		if status == "approved" {
			fmt.Fprintf(&text, "You can open Pitches and start the story when ready.\n")
		}
		if strings.TrimSpace(reason) != "" {
			fmt.Fprintf(&text, "\nReason:\n%s\n", reason)
		}
		fmt.Fprintf(&text, "\nOpen Pitches: %s\n", link)

		var content strings.Builder
		fmt.Fprintf(&content, "<p>Hi %s,</p>", html.EscapeString(toStr(reporter["full_name"])))
		fmt.Fprintf(&content, "<p>Your pitch <strong>%s</strong> is now <strong>%s</strong>.</p>", html.EscapeString(title), html.EscapeString(statusLabel))
		if reviewer != "" {
			fmt.Fprintf(&content, "<p><strong>Reviewed by:</strong> %s</p>", html.EscapeString(reviewer))
		}
		if status == "approved" {
			content.WriteString("<p>You can open Pitches and start the story when ready.</p>")
		}
		if strings.TrimSpace(reason) != "" {
			fmt.Fprintf(&content, `<blockquote style="margin:16px 0;padding:12px 16px;border-left:3px solid #3f51b5;background:#f4f6ff;color:#111827;">%s</blockquote>`, strings.ReplaceAll(html.EscapeString(reason), "\n", "<br/>"))
		}
		fmt.Fprintf(&content, `<p><a href="%s" style="display:inline-block;background:#3f51b5;color:#fff;padding:10px 16px;border-radius:6px;text-decoration:none;">Open Pitches</a></p>`, html.EscapeString(link))
		if err := s.mail.send(to, subject, text.String(), renderEmailHTML(subject, subject, content.String())); err != nil {
			log.Printf("[pitch-email] status send failed to=%s pitch=%s status=%s: %v", to, toStr(pitch["id"]), status, err)
		} else {
			log.Printf("[pitch-email] status sent to=%s pitch=%s status=%s", to, toStr(pitch["id"]), status)
		}
	}()
}

// attachPitchReviewers resolves reviewed_by to the staff member's name, email
// and role for display on pitch cards.
func (s *server) attachPitchReviewers(ctx context.Context, pitches []map[string]any) {
	ids := map[string]bool{}
	for _, pitch := range pitches {
		if id := strings.TrimSpace(toStr(pitch["reviewed_by"])); id != "" {
			ids[id] = true
		}
		if id := strings.TrimSpace(toStr(pitch["created_by"])); id != "" {
			ids[id] = true
		}
	}
	if len(ids) == 0 {
		return
	}
	list := make([]string, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	body, _, err := s.doRest(ctx, "users", url.Values{
		"select": {"id,name,email,role,profile_image_url"},
		"id":     {"in.(" + strings.Join(list, ",") + ")"},
	})
	if err != nil {
		return
	}
	var users []map[string]any
	if json.Unmarshal(body, &users) != nil {
		return
	}
	type profile struct{ name, email, role, image string }
	profiles := map[string]profile{}
	for _, user := range users {
		profiles[toStr(user["id"])] = profile{toStr(user["name"]), toStr(user["email"]), toStr(user["role"]), toStr(user["profile_image_url"])}
	}
	for _, pitch := range pitches {
		if p, ok := profiles[toStr(pitch["reviewed_by"])]; ok {
			pitch["reviewed_by_name"] = p.name
			pitch["reviewed_by_email"] = p.email
			pitch["reviewed_by_role"] = p.role
			pitch["reviewed_by_image"] = p.image
		}
		if p, ok := profiles[toStr(pitch["created_by"])]; ok {
			pitch["created_by_name"] = p.name
			pitch["created_by_email"] = p.email
			pitch["created_by_role"] = p.role
			pitch["created_by_image"] = p.image
		}
	}
}
