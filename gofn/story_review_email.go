package main

import (
	"context"
	"fmt"
	"html"
	"log"
	"strings"
	"time"
)

func reviewStatusEmailLabel(status, rejectionState string) string {
	switch status {
	case "verified":
		return "Approved"
	case "changes_requested":
		return "Changes requested"
	case "rejected":
		if rejectionState == "provisional" {
			return "Rejected (provisional)"
		}
		return "Rejected"
	case "not_aired":
		return "Not aired"
	case "pending":
		return "Pending"
	default:
		if status == "" {
			return "Updated"
		}
		return strings.ReplaceAll(status, "_", " ")
	}
}

func reviewPlatformEmailLabel(platform string) string {
	switch platform {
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
		return platform
	}
}

func reviewReasonEmailLabel(reason string) string {
	switch reason {
	case "quality":
		return "Editorial quality"
	case "factual":
		return "Factual error"
	case "technical":
		return "Technical quality"
	case "duplication":
		return "Duplication"
	case "not_newsworthy":
		return "Not newsworthy"
	case "legal_rights":
		return "Legal / rights"
	case "platform_format":
		return "Platform format"
	case "scheduling_no_slot":
		return "Scheduling / no slot"
	case "not_used":
		return "Not used"
	case "not_resubmitted":
		return "Not resubmitted by cut-off"
	case "other":
		return "Other"
	default:
		return reason
	}
}

func truncateEmailText(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

func storyReviewNoNoteText(statusLabel, platformLabel, title, storyDate string) string {
	switch statusLabel {
	case "Approved":
		return fmt.Sprintf("Your %s filing for %q (%s) has been approved.", platformLabel, title, storyDate)
	case "Changes requested":
		return fmt.Sprintf("Changes were requested on your %s filing for %q (%s).", platformLabel, title, storyDate)
	case "Rejected (provisional)":
		return fmt.Sprintf("Your %s filing for %q (%s) was provisionally rejected.", platformLabel, title, storyDate)
	case "Rejected":
		return fmt.Sprintf("Your %s filing for %q (%s) was rejected.", platformLabel, title, storyDate)
	case "Not aired":
		return fmt.Sprintf("Your %s filing for %q (%s) was marked not aired.", platformLabel, title, storyDate)
	default:
		return fmt.Sprintf("Your %s filing for %q (%s) was updated: %s.", platformLabel, title, storyDate, statusLabel)
	}
}

// queueStoryReviewEmail sends the editor/admin's review note to the reporter.
// It runs after the review response and never blocks or fails the review.
func (s *server) queueStoryReviewEmail(storyID, reporterID, actorID, platform, note, reason, status, rejectionState, title, storyDate string) {
	note = strings.TrimSpace(note)
	go func() {
		if s.mail == nil {
			log.Printf("[review-email] SMTP not configured; skipped story=%s reporter=%s", storyID, reporterID)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		reporter, err := s.fetchReporter(ctx, reporterID)
		if err != nil {
			log.Printf("[review-email] reporter lookup failed reporter=%s: %v", reporterID, err)
			return
		}
		to := strings.TrimSpace(toStr(reporter["email"]))
		if to == "" {
			log.Printf("[review-email] reporter has no email reporter=%s story=%s", reporterID, storyID)
			return
		}
		reporterName := strings.TrimSpace(toStr(reporter["full_name"]))
		if reporterName == "" {
			reporterName = "there"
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
		appURL := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/")
		link := appURL + "/stories/" + storyID
		subject := fmt.Sprintf("%s: %s", statusLabel, truncateEmailText(title, 90))

		var text strings.Builder
		fmt.Fprintf(&text, "Hi %s,\n\n", reporterName)
		if note != "" {
			fmt.Fprintf(&text, "%s left a note on your %s filing for %q (%s).\n\n", reviewer, platformLabel, title, storyDate)
		} else {
			fmt.Fprintf(&text, "%s\n\n", storyReviewNoNoteText(statusLabel, platformLabel, title, storyDate))
		}
		fmt.Fprintf(&text, "Status: %s\n", statusLabel)
		if reasonLabel != "" {
			fmt.Fprintf(&text, "Reason: %s\n", reasonLabel)
		}
		if note != "" {
			fmt.Fprintf(&text, "\nNote:\n%s\n\n", note)
		}
		fmt.Fprintf(&text, "Open the story: %s\n", link)

		noteHTML := strings.ReplaceAll(html.EscapeString(note), "\n", "<br>")
		var content strings.Builder
		fmt.Fprintf(&content, "<p>Hi %s,</p>", html.EscapeString(reporterName))
		if note != "" {
			fmt.Fprintf(&content, "<p><strong>%s</strong> left a note on your <strong>%s</strong> filing for <strong>%s</strong> (%s).</p>",
				html.EscapeString(reviewer), html.EscapeString(platformLabel), html.EscapeString(title), html.EscapeString(storyDate))
		} else {
			fmt.Fprintf(&content, "<p>%s</p>", html.EscapeString(storyReviewNoNoteText(statusLabel, platformLabel, title, storyDate)))
		}
		fmt.Fprintf(&content, `<p><strong>Status:</strong> %s</p>`, html.EscapeString(statusLabel))
		if reasonLabel != "" {
			fmt.Fprintf(&content, `<p><strong>Reason:</strong> %s</p>`, html.EscapeString(reasonLabel))
		}
		if note != "" {
			fmt.Fprintf(&content, `<blockquote style="margin:16px 0;padding:12px 16px;border-left:3px solid #3f51b5;background:#f4f6ff;color:#111827;">%s</blockquote>`, noteHTML)
		}
		fmt.Fprintf(&content, `<p><a href="%s" style="display:inline-block;background:#3f51b5;color:#fff;padding:10px 16px;border-radius:6px;text-decoration:none;">Open the story</a></p>`, html.EscapeString(link))
		fmt.Fprintf(&content, `<p style="color:#6b7280;font-size:12px;">If the button does not work, open %s</p>`, html.EscapeString(link))

		htmlBody := renderEmailHTML(subject, subject, content.String())
		if err := s.mail.send(to, subject, text.String(), htmlBody); err != nil {
			log.Printf("[review-email] send failed story=%s reporter=%s: %v", storyID, reporterID, err)
			return
		}
		log.Printf("[review-email] sent story=%s reporter=%s status=%s", storyID, reporterID, statusLabel)
	}()
}
