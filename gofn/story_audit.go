package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Editorial story desk: review filings and close/reopen a reporter's day.

func (s *server) filingWithStory(ctx context.Context, filingID string) (map[string]any, map[string]any, error) {
	body, _, err := s.doRest(ctx, "story_filings", url.Values{
		"select": {"*,stories(id,reporter_id,story_date,status,title)"},
		"id":     {"eq." + filingID},
	})
	if err != nil {
		return nil, nil, err
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, fmt.Errorf("filing not found")
	}
	filing := rows[0]
	story, _ := filing["stories"].(map[string]any)
	if story == nil {
		return nil, nil, fmt.Errorf("story not found for filing")
	}
	return filing, story, nil
}

func (s *server) dailyAuditClosure(ctx context.Context, reporterID, date string) (map[string]any, error) {
	body, _, err := s.doRest(ctx, "daily_audits", url.Values{
		"select":      {"id,audit_date,status,closed_by,closed_at"},
		"reporter_id": {"eq." + reporterID},
		"audit_date":  {"eq." + date},
		"status":      {"eq.closed"},
	})
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

func (s *server) userLabel(ctx context.Context, uid string) (name, email string) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return "", ""
	}
	body, _, err := s.doRest(ctx, "users", url.Values{
		"select": {"name,email"},
		"id":     {"eq." + uid},
	})
	if err != nil {
		return "", ""
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) == 0 {
		return "", ""
	}
	return strings.TrimSpace(toStr(rows[0]["name"])), strings.TrimSpace(toStr(rows[0]["email"]))
}

func formatAuditDate(s string) string {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(s))
	if err != nil {
		return strings.TrimSpace(s)
	}
	return t.Format("2 Jan 2006")
}

func formatEATAuditTime(s string) string {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
	if err != nil {
		return strings.TrimSpace(s)
	}
	return t.In(eastAfrica).Format("2 Jan 2006, 15:04 EAT")
}

// auditClosureMessage names the person, email, day and local time so the
// reporter knows exactly why the submit/review action was blocked.
func (s *server) auditClosureMessage(ctx context.Context, audit map[string]any, action string) string {
	who := strings.TrimSpace(toStr(audit["closed_by"]))
	name, email := s.userLabel(ctx, who)
	if name != "" {
		who = name
		if email != "" {
			who += " (" + email + ")"
		}
	}
	if who == "" {
		who = "an editor"
	}
	msg := "The audit day"
	if date := formatAuditDate(toStr(audit["audit_date"])); date != "" {
		msg += " of " + date
	}
	msg += " was closed by " + who
	if when := formatEATAuditTime(toStr(audit["closed_at"])); when != "" {
		msg += " on " + when
	}
	return msg + ". " + action
}

// recomputeStoryStatus derives the story state from its filings.
//
// Order matters: an open changes_requested lets the author edit; otherwise a
// story with any verified filing is verified/partially_verified; a story with
// only not_aired is not_aired; a story with rejections is rejected.
func (s *server) recomputeStoryStatus(ctx context.Context, storyID string) {
	body, _, err := s.doRest(ctx, "story_filings", url.Values{
		"select":   {"status"},
		"story_id": {"eq." + storyID},
	})
	if err != nil {
		log.Printf("[story-audit] load filings failed story=%s: %v", storyID, err)
		return
	}
	var rows []struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) == 0 {
		return
	}
	total := len(rows)
	verified := 0
	rejected := 0
	notAired := 0
	changes := 0
	for _, row := range rows {
		switch row.Status {
		case "verified":
			verified++
		case "rejected", "disputed":
			rejected++
		case "not_aired":
			notAired++
		case "changes_requested":
			changes++
		}
	}
	next := "submitted"
	switch {
	case changes > 0:
		next = "changes_requested"
	case verified == total:
		next = "verified"
	case verified > 0:
		next = "partially_verified"
	case rejected > 0:
		next = "rejected"
	case notAired == total:
		next = "not_aired"
	}

	story, err := s.storyByID(ctx, storyID)
	if err != nil {
		return
	}
	current := toStr(story["status"])
	if current == "withdrawn" || current == next {
		return
	}
	if err := s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{
		"status": next,
	}); err != nil {
		log.Printf("[story-audit] story status update failed story=%s: %v", storyID, err)
	}
}

// recordFilingReview appends an immutable review-history row.
func (s *server) recordFilingReview(ctx context.Context, filing, story map[string]any, action, status, reason, note, actorID string) {
	if err := s.restPostRow(ctx, "filing_reviews", map[string]any{
		"filing_id":   toStr(filing["id"]),
		"story_id":    toStr(story["id"]),
		"platform":    toStr(filing["platform"]),
		"action":      action,
		"status":      status,
		"reason_code": reason,
		"note":        note,
		"actor_id":    actorID,
	}); err != nil {
		log.Printf("[story-audit] filing review history failed filing=%s: %v", toStr(filing["id"]), err)
	}
}

type reviewFilingInput struct {
	FilingID   string   `json:"filingId"`
	Action     string   `json:"action"`
	ReasonCode string   `json:"reasonCode"`
	Note       string   `json:"note"`
	Weight     *float64 `json:"weight"`
}

func validReviewReason(code string) bool {
	switch code {
	case "quality", "factual", "technical", "duplication", "not_newsworthy",
		"legal_rights", "platform_format", "scheduling_no_slot", "not_used",
		"not_resubmitted", "other":
		return true
	}
	return false
}

func (s *server) handleReviewFiling(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor or admin role required"})
		return
	}
	var in reviewFilingInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.FilingID = strings.TrimSpace(in.FilingID)
	in.Action = strings.TrimSpace(in.Action)
	in.ReasonCode = strings.TrimSpace(in.ReasonCode)
	in.Note = strings.TrimSpace(in.Note)
	if in.FilingID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "filingId is required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	filing, story, err := s.filingWithStory(ctx, in.FilingID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if toStr(filing["daily_audit_id"]) != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "this filing is locked by a closed daily audit"})
		return
	}
	if strings.TrimSpace(toStr(filing["submitted_at"])) == "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "this platform has not been submitted for review"})
		return
	}
	if toStr(story["status"]) == "withdrawn" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "story was withdrawn"})
		return
	}
	if toStr(filing["status"]) == "disputed" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "this filing is under appeal"})
		return
	}
	if toStr(filing["rejection_state"]) == "confirmed" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "this rejection is confirmed; the reporter must appeal to the editor-in-chief"})
		return
	}
	reporterID := toStr(story["reporter_id"])
	if reporterID == actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "you cannot review your own story; another editor must review it"})
		return
	}
	storyDate := toStr(story["story_date"])
	closedAudit, err := s.dailyAuditClosure(ctx, reporterID, storyDate)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	if closedAudit != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": s.auditClosureMessage(ctx, closedAudit, "Reopen it before changing filings."),
		})
		return
	}

	storyID := toStr(story["id"])
	oldStatus := toStr(filing["status"])
	now := time.Now().UTC().Format(time.RFC3339)
	patch := map[string]any{
		"reviewed_at": now,
		"review_note": in.Note,
	}
	if in.Weight != nil {
		if *in.Weight < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "weight cannot be negative"})
			return
		}
		patch["weight"] = *in.Weight
	}

	action := in.Action
	switch action {
	case "verify", "verified":
		patch["status"] = "verified"
		patch["rejection_state"] = "none"
		patch["review_reason_code"] = nil
		patch["second_reviewer_id"] = nil
		patch["second_reviewed_at"] = nil
		patch["reviewed_by"] = actorID
		patch["reviewed_at"] = now
	case "reject", "rejected":
		if in.ReasonCode == "" || !validReviewReason(in.ReasonCode) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "a valid reasonCode is required for a rejection"})
			return
		}
		patch["status"] = "rejected"
		patch["rejection_state"] = "provisional"
		patch["review_reason_code"] = in.ReasonCode
		patch["reviewed_by"] = actorID
		patch["reviewed_at"] = now
		patch["second_reviewer_id"] = nil
		patch["second_reviewed_at"] = nil
	case "changes_requested", "request_changes":
		if in.ReasonCode == "" || !validReviewReason(in.ReasonCode) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "a valid reasonCode is required"})
			return
		}
		patch["status"] = "changes_requested"
		patch["rejection_state"] = "none"
		patch["review_reason_code"] = in.ReasonCode
		patch["reviewed_by"] = actorID
		patch["reviewed_at"] = now
	case "not_aired", "not_used":
		if in.ReasonCode == "" {
			in.ReasonCode = "scheduling_no_slot"
		}
		if !validReviewReason(in.ReasonCode) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid reasonCode"})
			return
		}
		patch["status"] = "not_aired"
		patch["rejection_state"] = "none"
		patch["review_reason_code"] = in.ReasonCode
		patch["reviewed_by"] = actorID
		patch["reviewed_at"] = now
	case "confirm_reject", "overturn_reject":
		if oldStatus != "rejected" || toStr(filing["rejection_state"]) != "provisional" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "filing is not awaiting a second review"})
			return
		}
		firstReviewer := toStr(filing["reviewed_by"])
		if firstReviewer != "" && firstReviewer == actorID {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "a different editor must confirm or overturn this rejection"})
			return
		}
		patch["second_reviewer_id"] = actorID
		patch["second_reviewed_at"] = now
		if action == "confirm_reject" {
			patch["status"] = "rejected"
			patch["rejection_state"] = "confirmed"
		} else {
			patch["status"] = "verified"
			patch["rejection_state"] = "overturned"
		}
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
		return
	}

	if err := s.restPatch(ctx, "story_filings", "id=eq."+url.QueryEscape(in.FilingID), patch); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	s.recordFilingReview(ctx, filing, story, action, toStr(patch["status"]), in.ReasonCode, in.Note, actorID)
	s.recordStoryAudit(ctx, "filing", in.FilingID, action, actorID, oldStatus, toStr(patch["status"]), in.Note, map[string]any{
		"story_id":        storyID,
		"reporter_id":     reporterID,
		"platform":        toStr(filing["platform"]),
		"reason_code":     in.ReasonCode,
		"rejection_state": toStr(patch["rejection_state"]),
		"weight":          patch["weight"],
	})
	s.recomputeStoryStatus(ctx, storyID)
	s.markPayoutStatementsStale(ctx, reporterID, storyDate)
	joomlaArticleID := ""
	joomlaError := ""
	if toStr(patch["status"]) == "verified" && toStr(filing["platform"]) == "website" {
		if id, jerr := s.createStoryJoomlaDraft(ctx, storyID, actorID); jerr != nil {
			joomlaError = jerr.Error()
			log.Printf("[story-joomla] auto-create failed story=%s: %v", storyID, jerr)
		} else {
			joomlaArticleID = id
		}
	}
	{
		s.queueStoryReviewEmail(
			storyID,
			reporterID,
			actorID,
			toStr(filing["platform"]),
			in.Note,
			in.ReasonCode,
			toStr(patch["status"]),
			toStr(patch["rejection_state"]),
			toStr(story["title"]),
			toStr(story["story_date"]),
		)
		s.queueStoryReviewWhatsApp(
			storyID,
			reporterID,
			actorID,
			toStr(filing["platform"]),
			in.Note,
			in.ReasonCode,
			toStr(patch["status"]),
			toStr(patch["rejection_state"]),
			toStr(story["title"]),
			toStr(story["story_date"]),
		)
		s.syncStoryReviewWhatsAppAlerts(storyID, actorID, toStr(filing["platform"]), toStr(patch["status"]), in.Note)
		s.emitEditorialEvent("story", storyID, toStr(patch["status"]))
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":           true,
		"status":            toStr(patch["status"]),
		"rejection_state":   toStr(patch["rejection_state"]),
		"joomla_article_id": joomlaArticleID,
		"joomla_error":      joomlaError,
	})
}

func (s *server) handleListAuditQueue(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor or admin role required"})
		return
	}

	qv := r.URL.Query()
	date := strings.TrimSpace(qv.Get("date"))
	if date == "" {
		date = todayEAT()
	}
	statusParam := strings.TrimSpace(qv.Get("status"))
	if statusParam == "" {
		statusParam = "submitted,changes_requested,partially_verified,verified,rejected,not_aired"
	}
	// Only allow the known statuses.
	allowed := map[string]bool{
		"draft": true, "submitted": true, "changes_requested": true,
		"partially_verified": true, "verified": true, "rejected": true,
		"not_aired": true, "withdrawn": true,
	}
	parts := strings.Split(statusParam, ",")
	clean := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if allowed[p] {
			clean = append(clean, p)
		}
	}
	if len(clean) == 0 {
		clean = []string{"submitted", "changes_requested", "partially_verified", "verified", "rejected", "not_aired"}
	}

	vals := url.Values{
		"select": {"id,reporter_id,title,story_date,program,status,submitted_at," +
			"reporters(full_name,email)," +
			"story_filings(id,platform,weight,status,submitted_at,review_note,reviewed_by,reviewed_at,review_reason_code,rejection_state,second_reviewer_id,second_reviewed_at,review_escalated_at)," +
			"story_media(id,kind,status,mime_type)"},
		"status": {"in.(" + strings.Join(clean, ",") + ")"},
		"limit":  {"200"},
	}
	if strings.EqualFold(date, "all") {
		date = "all"
		vals.Set("order", "story_date.desc,submitted_at.desc.nullslast,created_at.desc")
	} else {
		vals.Set("story_date", "eq."+date)
		vals.Set("order", "reporter_id.asc,created_at.asc")
	}
	if id := strings.TrimSpace(qv.Get("reporterId")); id != "" {
		vals.Set("reporter_id", "eq."+id)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "stories", vals)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	rows = keepSubmittedFilings(rows)
	if rows == nil {
		rows = []map[string]any{}
	}
	s.attachReporterAvatars(ctx, rows)
	s.attachFilingReviewers(ctx, rows)
	writeJSON(w, http.StatusOK, map[string]any{"date": date, "stories": rows})
}

func keepSubmittedFilings(stories []map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(stories))
	for _, story := range stories {
		rawFilings, _ := story["story_filings"].([]any)
		kept := make([]any, 0, len(rawFilings))
		for _, raw := range rawFilings {
			if f, ok := raw.(map[string]any); ok && strings.TrimSpace(toStr(f["submitted_at"])) != "" {
				kept = append(kept, f)
			}
		}
		if len(kept) == 0 {
			continue
		}
		story["story_filings"] = kept
		out = append(out, story)
	}
	return out
}

func auditTotals(stories []map[string]any) map[string]any {
	verifiedCount := 0
	verifiedWeight := 0.0
	pending := 0
	changes := 0
	rejected := 0
	for _, story := range stories {
		filings, _ := story["story_filings"].([]any)
		for _, fr := range filings {
			f, _ := fr.(map[string]any)
			switch toStr(f["status"]) {
			case "verified":
				verifiedCount++
				verifiedWeight += toFloat(f["weight"])
			case "pending":
				pending++
			case "changes_requested":
				changes++
			case "rejected":
				rejected++
			}
		}
	}
	return map[string]any{
		"verified_count":    verifiedCount,
		"verified_weight":   verifiedWeight,
		"pending":           pending,
		"changes_requested": changes,
		"rejected":          rejected,
	}
}

func (s *server) handleGetDailyAudit(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor or admin role required"})
		return
	}
	reporterID := strings.TrimSpace(r.URL.Query().Get("reporterId"))
	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if reporterID == "" || date == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "reporterId and date are required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	var audit map[string]any
	body, _, err := s.doRest(ctx, "daily_audits", url.Values{
		"select":      {"*"},
		"reporter_id": {"eq." + reporterID},
		"audit_date":  {"eq." + date},
	})
	if err == nil {
		var rows []map[string]any
		_ = json.Unmarshal(body, &rows)
		if len(rows) > 0 {
			audit = rows[0]
			if uid := strings.TrimSpace(toStr(audit["closed_by"])); uid != "" {
				name, email := s.userLabel(ctx, uid)
				audit["closed_by_name"] = name
				audit["closed_by_email"] = email
			}
		}
	}

	storiesBody, _, err := s.doRest(ctx, "stories", url.Values{
		"select": {"id,reporter_id,title,story_date,program,status,submitted_at," +
			"reporters(full_name,email)," +
			"story_filings(id,platform,weight,status,submitted_at,review_note,reviewed_at,review_reason_code,rejection_state,second_reviewed_at,review_escalated_at)," +
			"story_media(id,kind,status,mime_type)"},
		"reporter_id": {"eq." + reporterID},
		"story_date":  {"eq." + date},
		"status":      {"not.in.(draft,withdrawn)"},
		"order":       {"created_at.asc"},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var stories []map[string]any
	_ = json.Unmarshal(storiesBody, &stories)
	stories = keepSubmittedFilings(stories)
	if stories == nil {
		stories = []map[string]any{}
	}
	s.attachReporterAvatars(ctx, stories)

	writeJSON(w, http.StatusOK, map[string]any{
		"reporterId": reporterID,
		"date":       date,
		"audit":      audit,
		"stories":    stories,
		"totals":     auditTotals(stories),
	})
}

type auditRPCInput struct {
	ReporterID string `json:"reporterId"`
	Date       string `json:"date"`
	Notes      string `json:"notes"`
	Reason     string `json:"reason"`
}

func (s *server) decodeAuditInput(w http.ResponseWriter, r *http.Request) (*auditRPCInput, string, string, bool) {
	actorID, role := s.storyActor(r)
	if !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor or admin role required"})
		return nil, actorID, role, false
	}
	var in auditRPCInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return nil, actorID, role, false
	}
	in.ReporterID = strings.TrimSpace(in.ReporterID)
	in.Date = strings.TrimSpace(in.Date)
	if in.ReporterID == "" || in.Date == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "reporterId and date are required"})
		return nil, actorID, role, false
	}
	return &in, actorID, role, true
}

func (s *server) invokeAuditRPC(ctx context.Context, fn string, in *auditRPCInput, actorID string) (any, error) {
	params := map[string]any{
		"p_reporter": in.ReporterID,
		"p_date":     in.Date,
		"p_actor":    actorID,
	}
	if fn == "close_daily_audit" {
		params["p_notes"] = strings.TrimSpace(in.Notes)
	} else {
		params["p_reason"] = strings.TrimSpace(in.Reason)
	}
	payload, _ := json.Marshal(params)
	out, _, err := s.restRead(ctx, http.MethodPost, "rpc/"+fn, "", payload, "return=representation")
	if err != nil {
		return nil, err
	}
	var audit any
	if err := json.Unmarshal(out, &audit); err != nil {
		audit = json.RawMessage(out)
	}
	return audit, nil
}

func (s *server) handleCloseDailyAudit(w http.ResponseWriter, r *http.Request) {
	in, actorID, _, ok := s.decodeAuditInput(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	audit, err := s.invokeAuditRPC(ctx, "close_daily_audit", in, actorID)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	archiveErr := ""
	if err := s.archiveAuditDay(ctx, in.ReporterID, in.Date); err != nil {
		archiveErr = err.Error()
		log.Printf("[library] archive failed for %s on %s: %v", in.ReporterID, in.Date, err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"audit":         audit,
		"archive_error": archiveErr,
	})
}

func (s *server) handleReopenDailyAudit(w http.ResponseWriter, r *http.Request) {
	in, actorID, role, ok := s.decodeAuditInput(w, r)
	if !ok {
		return
	}
	if role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin role required to reopen an audit"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	audit, err := s.invokeAuditRPC(ctx, "reopen_daily_audit", in, actorID)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "audit": audit})
}

// attachAuditClosures decorates story rows with the closed-state of their
// reporter/date audit day, so the dashboard can show an "audit day closed"
// badge even when the story itself is still a draft.
func (s *server) attachAuditClosures(ctx context.Context, stories []map[string]any) {
	if len(stories) == 0 {
		return
	}
	reporters := map[string]bool{}
	dates := map[string]bool{}
	for _, st := range stories {
		if r := toStr(st["reporter_id"]); r != "" {
			reporters[r] = true
		}
		if d := toStr(st["story_date"]); d != "" {
			dates[d] = true
		}
	}
	if len(reporters) == 0 || len(dates) == 0 {
		return
	}
	rids := make([]string, 0, len(reporters))
	for r := range reporters {
		rids = append(rids, r)
	}
	dlist := make([]string, 0, len(dates))
	for d := range dates {
		dlist = append(dlist, d)
	}
	body, _, err := s.doRest(ctx, "daily_audits", url.Values{
		"select":      {"id,reporter_id,audit_date,closed_by,closed_at"},
		"status":      {"eq.closed"},
		"reporter_id": {"in.(" + strings.Join(rids, ",") + ")"},
		"audit_date":  {"in.(" + strings.Join(dlist, ",") + ")"},
		"limit":       {"500"},
	})
	if err != nil {
		return
	}
	var audits []map[string]any
	if err := json.Unmarshal(body, &audits); err != nil || len(audits) == 0 {
		return
	}
	type closure struct {
		auditID  string
		closedBy string
		closedAt string
	}
	byKey := map[string]closure{}
	closers := map[string]bool{}
	for _, a := range audits {
		key := toStr(a["reporter_id"]) + "|" + toStr(a["audit_date"])
		cb := toStr(a["closed_by"])
		byKey[key] = closure{auditID: toStr(a["id"]), closedBy: cb, closedAt: toStr(a["closed_at"])}
		if cb != "" {
			closers[cb] = true
		}
	}
	labels := map[string]struct{ name, email string }{}
	if len(closers) > 0 {
		ids := make([]string, 0, len(closers))
		for id := range closers {
			ids = append(ids, id)
		}
		if ub, _, err := s.doRest(ctx, "users", url.Values{
			"select": {"id,name,email"},
			"id":     {"in.(" + strings.Join(ids, ",") + ")"},
		}); err == nil {
			var users []map[string]any
			if json.Unmarshal(ub, &users) == nil {
				for _, u := range users {
					labels[toStr(u["id"])] = struct{ name, email string }{toStr(u["name"]), toStr(u["email"])}
				}
			}
		}
	}
	for _, st := range stories {
		key := toStr(st["reporter_id"]) + "|" + toStr(st["story_date"])
		c, ok := byKey[key]
		if !ok {
			continue
		}
		st["audit_closed"] = true
		st["audit_closed_at"] = c.closedAt
		st["audit_closed_by"] = c.closedBy
		included := false
		if filings, ok := st["story_filings"].([]any); ok {
			for _, raw := range filings {
				f, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if c.auditID != "" && toStr(f["daily_audit_id"]) == c.auditID {
					included = true
					break
				}
			}
		}
		st["audit_included"] = included
		if l, ok := labels[c.closedBy]; ok {
			st["audit_closed_by_name"] = l.name
			st["audit_closed_by_email"] = l.email
		}
	}
}

// attachFilingReviewers resolves reviewed_by ids to staff names for story
// cards and details.
func (s *server) attachFilingReviewers(ctx context.Context, stories []map[string]any) {
	ids := map[string]bool{}
	for _, st := range stories {
		filings, _ := st["story_filings"].([]any)
		for _, raw := range filings {
			f, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if id := strings.TrimSpace(toStr(f["reviewed_by"])); id != "" {
				ids[id] = true
			}
			if id := strings.TrimSpace(toStr(f["second_reviewer_id"])); id != "" {
				ids[id] = true
			}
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
		"select": {"id,name,email"},
		"id":     {"in.(" + strings.Join(list, ",") + ")"},
	})
	if err != nil {
		return
	}
	var users []map[string]any
	if json.Unmarshal(body, &users) != nil {
		return
	}
	type label struct{ name, email string }
	labels := map[string]label{}
	for _, u := range users {
		labels[toStr(u["id"])] = label{name: toStr(u["name"]), email: toStr(u["email"])}
	}
	for _, st := range stories {
		filings, _ := st["story_filings"].([]any)
		for _, raw := range filings {
			f, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if l, ok := labels[toStr(f["reviewed_by"])]; ok {
				f["reviewed_by_name"] = l.name
				f["reviewed_by_email"] = l.email
			}
			if l, ok := labels[toStr(f["second_reviewer_id"])]; ok {
				f["second_reviewer_name"] = l.name
			}
		}
	}
}

// attachReporterAvatars adds users.profile_image_url to each story's embedded
// reporter map for the Stories cards and Story Desk review queue.
func (s *server) attachReporterAvatars(ctx context.Context, stories []map[string]any) {
	ids := map[string]bool{}
	for _, story := range stories {
		if id := strings.TrimSpace(toStr(story["reporter_id"])); id != "" {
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
		"select": {"id,name,email,profile_image_url"},
		"id":     {"in.(" + strings.Join(list, ",") + ")"},
	})
	if err != nil {
		return
	}
	var users []map[string]any
	if json.Unmarshal(body, &users) != nil {
		return
	}
	type profile struct {
		name  string
		email string
		image string
	}
	profiles := map[string]profile{}
	for _, user := range users {
		profiles[toStr(user["id"])] = profile{
			name:  toStr(user["name"]),
			email: toStr(user["email"]),
			image: toStr(user["profile_image_url"]),
		}
	}
	for _, story := range stories {
		id := toStr(story["reporter_id"])
		p, ok := profiles[id]
		if !ok {
			continue
		}
		reporter, ok := story["reporters"].(map[string]any)
		if !ok || reporter == nil {
			reporter = map[string]any{}
			story["reporters"] = reporter
		}
		if toStr(reporter["full_name"]) == "" && p.name != "" {
			reporter["full_name"] = p.name
		}
		if toStr(reporter["email"]) == "" && p.email != "" {
			reporter["email"] = p.email
		}
		reporter["profile_image_url"] = p.image
	}
}
