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

const whatsAppReviewStatusMarker = "\n\n---\nReview status:"

// emitEditorialEvent inserts a lightweight non-sensitive row into
// editorial_events so subscribed admin/editor web clients invalidate their
// caches in real time without opening RLS on private story/pitch tables.
func (s *server) emitEditorialEvent(kind, entityID, action string) {
	kind = strings.TrimSpace(kind)
	entityID = strings.TrimSpace(entityID)
	action = strings.TrimSpace(action)
	if (kind != "pitch" && kind != "story") || entityID == "" || action == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.restPostRow(ctx, "editorial_events", map[string]any{
			"kind":      kind,
			"entity_id": entityID,
			"action":    action,
		}); err != nil {
			log.Printf("[editorial-events] insert %s/%s failed: %v", kind, action, err)
		}
	}()
}

// staffReviewerLabel formats a reviewer's display name + role, e.g. "Solomon (Admin)".
func (s *server) staffReviewerLabel(ctx context.Context, uid string) string {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return "An editor"
	}
	body, _, err := s.doRest(ctx, "users", url.Values{
		"select": {"name,email,role"},
		"id":     {"eq." + uid},
		"limit":  {"1"},
	})
	if err != nil {
		return "An editor"
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
		return "An editor"
	}
	name := strings.TrimSpace(toStr(rows[0]["name"]))
	if name == "" {
		name = strings.TrimSpace(toStr(rows[0]["email"]))
	}
	if name == "" {
		name = "An editor"
	}
	role := strings.TrimSpace(toStr(rows[0]["role"]))
	if role != "" {
		role = strings.ToUpper(role[:1]) + strings.ToLower(role[1:])
		return fmt.Sprintf("%s (%s)", name, role)
	}
	return name
}

func formatEATClock(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ts))
	if err != nil {
		return time.Now().In(eastAfrica).Format("15:04 EAT")
	}
	return t.In(eastAfrica).Format("15:04 EAT")
}

func formatReviewedPitchAlertBody(origBody, status, reviewer, reason, whenEAT string) string {
	base := origBody
	if i := strings.Index(base, whatsAppReviewStatusMarker); i >= 0 {
		base = base[:i]
	}
	base = strings.Replace(base, "\nReply APPROVED or DENIED to review.", "", 1)
	base = strings.Replace(base, "\n\nQuote-reply APPROVED or DENIED <reason> to review.", "", 1)
	base = strings.Replace(base, "\nQuote-reply APPROVED or DENIED <reason> to review.", "", 1)
	base = strings.Replace(base, "Status: Pending", "Status: "+statusLabelForPitch(status), 1)
	base = strings.Replace(base, "Status: Changes requested", "Status: "+statusLabelForPitch(status), 1)
	base = strings.TrimSpace(base)

	var statusLine string
	if status == "approved" {
		statusLine = fmt.Sprintf("✅ Approved by %s · %s", reviewer, whenEAT)
	} else {
		statusLine = fmt.Sprintf("❌ Denied by %s · %s", reviewer, whenEAT)
		if r := strings.TrimSpace(reason); r != "" {
			statusLine += "\nReason: " + truncateWhatsAppText(r, 240)
		}
	}
	return base + whatsAppReviewStatusMarker + "\n" + statusLine
}

func formatPitchQuotedReply(status, reviewer, reason, whenEAT string) string {
	if status == "approved" {
		return fmt.Sprintf("✅ Approved by %s · %s", reviewer, whenEAT)
	}
	msg := fmt.Sprintf("❌ Denied by %s · %s", reviewer, whenEAT)
	if r := strings.TrimSpace(reason); r != "" {
		msg += "\nReason: " + truncateWhatsAppText(r, 240)
	}
	return msg
}

func (s *server) alertCanBeEdited(row map[string]any) bool {
	ts := strings.TrimSpace(toStr(row["sent_at"]))
	if ts == "" {
		ts = strings.TrimSpace(toStr(row["created_at"]))
	}
	if ts == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return false
	}
	return time.Since(t) < whatsAppEditWindowLimit
}

// syncPitchReviewWhatsAppAlerts updates every admin/editor's original WhatsApp
// pitch alert with a reaction (✅/❌) and either an in-place edit (within 14m)
// or a quoted reply (after 14m, or if editing fails) so other editors see who
// already handled it.
func (s *server) syncPitchReviewWhatsAppAlerts(pitchID, status, reason, actorID string) {
	if s.wa == nil || strings.TrimSpace(pitchID) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		reviewer := s.staffReviewerLabel(ctx, actorID)
		whenEAT := time.Now().In(eastAfrica).Format("15:04 EAT")
		emoji := "✅"
		if status != "approved" {
			emoji = "❌"
		}

		body, _, err := s.doRest(ctx, "whatsapp_outbox", url.Values{
			"select":       {"id,recipient_kind,recipient_id,to_phone,body,status,provider_message_id,sent_at,created_at"},
			"template_key": {"eq.pitch_created"},
			"dedupe_key":   {"like.pitch-*:" + pitchID + ":*"},
			"order":        {"created_at.desc"},
			"limit":        {"50"},
		})
		if err != nil {
			log.Printf("[whatsapp-review-sync] pitch outbox query failed pitch=%s: %v", pitchID, err)
			return
		}
		var rows []map[string]any
		if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
			return
		}

		seenPhone := map[string]bool{}
		for _, row := range rows {
			rowID := toStr(row["id"])
			toPhone := strings.TrimSpace(toStr(row["to_phone"]))
			recipientID := strings.TrimSpace(toStr(row["recipient_id"]))
			if toPhone == "" || seenPhone[toPhone] {
				continue
			}
			seenPhone[toPhone] = true
			origBody := toStr(row["body"])
			updatedBody := formatReviewedPitchAlertBody(origBody, status, reviewer, reason, whenEAT)

			// If the alert hasn't left the outbox yet, update it before sending.
			if toStr(row["status"]) == "pending" && rowID != "" {
				_ = s.restPatch(ctx, "whatsapp_outbox", "id=eq."+url.QueryEscape(rowID), map[string]any{
					"body":       updatedBody,
					"updated_at": time.Now().UTC().Format(time.RFC3339),
				})
				continue
			}

			msgID := strings.TrimSpace(toStr(row["provider_message_id"]))
			if msgID == "" {
				continue
			}

			// Always add the emoji reaction (works even after WhatsApp's 15m edit window).
			reactCtx, reactCancel := context.WithTimeout(ctx, 15*time.Second)
			if rerr := s.wa.reactMessage(reactCtx, toPhone, msgID, emoji); rerr != nil {
				log.Printf("[whatsapp-review-sync] pitch react failed pitch=%s msg=%s: %v", pitchID, msgID, rerr)
			}
			reactCancel()

			edited := false
			if s.alertCanBeEdited(row) {
				editCtx, editCancel := context.WithTimeout(ctx, 15*time.Second)
				if eerr := s.wa.editText(editCtx, toPhone, msgID, updatedBody); eerr == nil {
					edited = true
					if rowID != "" {
						_ = s.restPatch(ctx, "whatsapp_outbox", "id=eq."+url.QueryEscape(rowID), map[string]any{
							"body":       updatedBody,
							"updated_at": time.Now().UTC().Format(time.RFC3339),
						})
					}
				} else {
					log.Printf("[whatsapp-review-sync] pitch edit failed pitch=%s msg=%s: %v", pitchID, msgID, eerr)
				}
				editCancel()
			}

			// Past the 15-minute edit window (or if edit failed), send a short
			// quoted reply to the other admins/editors (and always in groups).
			isGroup := toStr(row["recipient_kind"]) == "group" || isWhatsAppGroupJID(toPhone)
			if !edited && (isGroup || recipientID != actorID) && ctx.Err() == nil {
				replyCtx, replyCancel := context.WithTimeout(ctx, 15*time.Second)
				if _, qerr := s.wa.replyText(replyCtx, toPhone, msgID, formatPitchQuotedReply(status, reviewer, reason, whenEAT)); qerr != nil {
					log.Printf("[whatsapp-review-sync] pitch reply failed pitch=%s msg=%s: %v", pitchID, msgID, qerr)
				}
				replyCancel()
			}
		}
	}()
}

func formatStoryFilingStatusLines(filings []map[string]any) (lines []string, reaction string, remaining []string) {
	sorted := make([]map[string]any, 0, len(filings))
	for _, f := range filings {
		if strings.TrimSpace(toStr(f["submitted_at"])) == "" {
			continue
		}
		sorted = append(sorted, f)
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		return storyPlatformSortRank(toStr(sorted[i]["platform"])) < storyPlatformSortRank(toStr(sorted[j]["platform"]))
	})

	verifiedCount := 0
	pendingCount := 0
	rejectedCount := 0
	for _, f := range sorted {
		plat := pitchPlatformLabel(toStr(f["platform"]))
		st := toStr(f["status"])
		who := strings.TrimSpace(toStr(f["reviewed_by_name"]))
		if who == "" {
			who = strings.TrimSpace(toStr(f["reviewed_by_email"]))
		}
		by := ""
		if who != "" {
			by = " by " + who
		}
		switch st {
		case "verified":
			verifiedCount++
			lines = append(lines, fmt.Sprintf("• %s: ✅ Approved%s", plat, by))
		case "rejected", "disputed":
			rejectedCount++
			lines = append(lines, fmt.Sprintf("• %s: ❌ Rejected%s", plat, by))
		case "changes_requested":
			pendingCount++
			remaining = append(remaining, plat)
			lines = append(lines, fmt.Sprintf("• %s: ✏️ Changes requested%s", plat, by))
		case "not_aired":
			lines = append(lines, fmt.Sprintf("• %s: ⚪ Not aired%s", plat, by))
		default:
			pendingCount++
			remaining = append(remaining, plat)
			lines = append(lines, fmt.Sprintf("• %s: ⏳ Pending", plat))
		}
	}

	switch {
	case len(sorted) > 0 && verifiedCount == len(sorted):
		reaction = "✅"
	case len(sorted) > 0 && pendingCount == 0 && verifiedCount == 0 && rejectedCount > 0:
		reaction = "❌"
	case len(sorted) > 0 && (verifiedCount > 0 || rejectedCount > 0):
		reaction = "👀"
	}
	return lines, reaction, remaining
}

func formatReviewedStoryAlertBody(origBody string, lines []string) string {
	base := origBody
	if i := strings.Index(base, whatsAppReviewStatusMarker); i >= 0 {
		base = base[:i]
	}
	base = strings.Replace(base, "\n\nQuote-reply APPROVED or DENIED <reason> to review.", "", 1)
	base = strings.Replace(base, "\nQuote-reply APPROVED or DENIED <reason> to review.", "", 1)
	base = strings.TrimSpace(base)
	if len(lines) == 0 {
		return base
	}
	return base + whatsAppReviewStatusMarker + "\n" + strings.Join(lines, "\n")
}

// syncStoryReviewWhatsAppAlerts updates every admin/editor's original WhatsApp
// story_submitted alert with per-platform status (edited in place within 14m,
// or quoted reply past 14m) plus a reaction emoji (✅/❌/👀).
func (s *server) syncStoryReviewWhatsAppAlerts(storyID, actorID, latestPlatform, latestStatus, latestNote string) {
	if s.wa == nil || strings.TrimSpace(storyID) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		story, err := s.storyByID(ctx, storyID)
		if err != nil {
			return
		}
		s.attachFilingReviewers(ctx, []map[string]any{story})
		var filings []map[string]any
		if raw, ok := story["story_filings"].([]any); ok {
			for _, item := range raw {
				if f, ok := item.(map[string]any); ok {
					filings = append(filings, f)
				}
			}
		}
		lines, reaction, remaining := formatStoryFilingStatusLines(filings)
		if len(lines) == 0 {
			return
		}

		reviewer := s.staffReviewerLabel(ctx, actorID)
		whenEAT := time.Now().In(eastAfrica).Format("15:04 EAT")

		// Build a crisp quoted reply for alerts older than 15 minutes.
		var replyText string
		if latestPlatform != "" {
			plat := pitchPlatformLabel(latestPlatform)
			switch latestStatus {
			case "verified":
				replyText = fmt.Sprintf("✅ %s approved by %s · %s", plat, reviewer, whenEAT)
			case "rejected":
				replyText = fmt.Sprintf("❌ %s rejected by %s · %s", plat, reviewer, whenEAT)
			case "changes_requested":
				replyText = fmt.Sprintf("✏️ %s changes requested by %s · %s", plat, reviewer, whenEAT)
			case "not_aired":
				replyText = fmt.Sprintf("⚪ %s marked not aired by %s · %s", plat, reviewer, whenEAT)
			default:
				replyText = fmt.Sprintf("Updated %s by %s · %s", plat, reviewer, whenEAT)
			}
			if n := strings.TrimSpace(latestNote); n != "" && latestStatus != "verified" {
				replyText += "\nNote: " + truncateWhatsAppText(n, 200)
			}
			if len(remaining) > 0 {
				replyText += "\nStill pending: " + strings.Join(remaining, ", ")
			} else {
				replyText += "\nAll platforms reviewed."
			}
		} else {
			replyText = "Review status:\n" + strings.Join(lines, "\n")
		}

		body, _, err := s.doRest(ctx, "whatsapp_outbox", url.Values{
			"select":       {"id,recipient_kind,recipient_id,to_phone,body,status,provider_message_id,sent_at,created_at"},
			"template_key": {"eq.story_submitted"},
			"dedupe_key":   {"like.story-submitted:" + storyID + ":*"},
			"order":        {"created_at.desc"},
			"limit":        {"50"},
		})
		if err != nil {
			log.Printf("[whatsapp-review-sync] story outbox query failed story=%s: %v", storyID, err)
			return
		}
		var rows []map[string]any
		if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
			return
		}

		// Only update the latest alert per recipient phone (in case a story was resubmitted).
		seenPhone := map[string]bool{}
		for _, row := range rows {
			rowID := toStr(row["id"])
			toPhone := strings.TrimSpace(toStr(row["to_phone"]))
			recipientID := strings.TrimSpace(toStr(row["recipient_id"]))
			if toPhone == "" || seenPhone[toPhone] {
				continue
			}
			seenPhone[toPhone] = true

			updatedBody := formatReviewedStoryAlertBody(toStr(row["body"]), lines)
			if toStr(row["status"]) == "pending" && rowID != "" {
				_ = s.restPatch(ctx, "whatsapp_outbox", "id=eq."+url.QueryEscape(rowID), map[string]any{
					"body":       updatedBody,
					"updated_at": time.Now().UTC().Format(time.RFC3339),
				})
				continue
			}

			msgID := strings.TrimSpace(toStr(row["provider_message_id"]))
			if msgID == "" {
				continue
			}

			if reaction != "" {
				reactCtx, reactCancel := context.WithTimeout(ctx, 15*time.Second)
				if rerr := s.wa.reactMessage(reactCtx, toPhone, msgID, reaction); rerr != nil {
					log.Printf("[whatsapp-review-sync] story react failed story=%s msg=%s: %v", storyID, msgID, rerr)
				}
				reactCancel()
			}

			edited := false
			if s.alertCanBeEdited(row) {
				editCtx, editCancel := context.WithTimeout(ctx, 15*time.Second)
				if eerr := s.wa.editText(editCtx, toPhone, msgID, updatedBody); eerr == nil {
					edited = true
					if rowID != "" {
						_ = s.restPatch(ctx, "whatsapp_outbox", "id=eq."+url.QueryEscape(rowID), map[string]any{
							"body":       updatedBody,
							"updated_at": time.Now().UTC().Format(time.RFC3339),
						})
					}
				} else {
					log.Printf("[whatsapp-review-sync] story edit failed story=%s msg=%s: %v", storyID, msgID, eerr)
				}
				editCancel()
			}

			isGroup := toStr(row["recipient_kind"]) == "group" || isWhatsAppGroupJID(toPhone)
			if !edited && (isGroup || recipientID != actorID) && ctx.Err() == nil {
				replyCtx, replyCancel := context.WithTimeout(ctx, 15*time.Second)
				if _, qerr := s.wa.replyText(replyCtx, toPhone, msgID, replyText); qerr != nil {
					log.Printf("[whatsapp-review-sync] story reply failed story=%s msg=%s: %v", storyID, msgID, qerr)
				}
				replyCancel()
			}
		}
	}()
}

func (s *server) alreadyReviewedPitchMessage(ctx context.Context, pitch map[string]any) string {
	status := strings.ToLower(strings.TrimSpace(toStr(pitch["status"])))
	reviewerID := strings.TrimSpace(toStr(pitch["reviewed_by"]))
	reviewedAt := strings.TrimSpace(toStr(pitch["reviewed_at"]))
	if reviewerID != "" {
		who := s.staffReviewerLabel(ctx, reviewerID)
		if reviewedAt != "" {
			return fmt.Sprintf("This pitch was already %s by %s at %s.", status, who, formatEATClock(reviewedAt))
		}
		return fmt.Sprintf("This pitch was already %s by %s.", status, who)
	}
	return fmt.Sprintf("This pitch is already %s.", status)
}

func (s *server) alreadyReviewedStoryMessage(ctx context.Context, story map[string]any) string {
	s.attachFilingReviewers(ctx, []map[string]any{story})
	var filings []map[string]any
	if raw, ok := story["story_filings"].([]any); ok {
		for _, item := range raw {
			if f, ok := item.(map[string]any); ok {
				filings = append(filings, f)
			}
		}
	}
	lines, _, _ := formatStoryFilingStatusLines(filings)
	if len(lines) > 0 {
		return "This story has already been reviewed:\n" + strings.Join(lines, "\n")
	}
	return fmt.Sprintf("This story is already %s.", toStr(story["status"]))
}
