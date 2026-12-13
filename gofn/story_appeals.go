package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Reporter appeals against a confirmed quality rejection. An appeal moves the
// filing to 'disputed' (not counted); an admin can uphold or overturn it.
// Overturning re-attaches the filing to the closed daily audit (if any) and
// marks the month's draft/stale payout statement stale for regeneration.

const appealWindow = 48 * time.Hour

func monthStart(date string) string {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		t = time.Now()
	}
	return t.Format("2006-01-01")
}

func (s *server) handleAppealFiling(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if role != "reporter" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter role required"})
		return
	}
	var in struct {
		FilingID string `json:"filingId"`
		Reason   string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.FilingID = strings.TrimSpace(in.FilingID)
	in.Reason = strings.TrimSpace(in.Reason)
	if in.FilingID == "" || in.Reason == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "filingId and reason are required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	filing, story, err := s.filingWithStory(ctx, in.FilingID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if toStr(story["reporter_id"]) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your filing"})
		return
	}
	if toStr(filing["status"]) != "rejected" || toStr(filing["rejection_state"]) != "confirmed" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "only confirmed quality rejections can be appealed"})
		return
	}
	decided := toStr(filing["second_reviewed_at"])
	if decided == "" {
		decided = toStr(filing["reviewed_at"])
	}
	if decided != "" {
		if t, err := time.Parse(time.RFC3339, decided); err == nil && time.Since(t) > appealWindow {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "the 48-hour appeal window has passed"})
			return
		}
	}

	existing, _, err := s.doRest(ctx, "appeals", url.Values{
		"select":    {"id"},
		"filing_id": {"eq." + in.FilingID},
		"status":    {"eq.open"},
	})
	if err == nil && strings.TrimSpace(string(existing)) != "[]" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "an appeal is already open for this filing"})
		return
	}

	appealID := newUUID()
	appeal := map[string]any{
		"id":          appealID,
		"filing_id":   in.FilingID,
		"story_id":    toStr(story["id"]),
		"reporter_id": actorID,
		"reason":      in.Reason,
		"status":      "open",
	}
	if err := s.restPostRow(ctx, "appeals", appeal); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	if err := s.restPatch(ctx, "story_filings", "id=eq."+url.QueryEscape(in.FilingID), map[string]any{
		"status": "disputed",
	}); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	s.recordFilingReview(ctx, filing, story, "appealed", "disputed", toStr(filing["review_reason_code"]), in.Reason, actorID)
	s.recordStoryAudit(ctx, "filing", in.FilingID, "appealed", actorID, "rejected", "disputed", in.Reason, map[string]any{
		"story_id":  toStr(story["id"]),
		"appeal_id": appealID,
	})
	s.recomputeStoryStatus(ctx, toStr(story["id"]))

	writeJSON(w, http.StatusCreated, map[string]any{"success": true, "appeal": appeal})
}

func (s *server) handleListAppeals(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin role required"})
		return
	}
	qv := r.URL.Query()
	status := strings.TrimSpace(qv.Get("status"))
	if status == "" {
		status = "open"
	}
	vals := url.Values{
		"select": {"*,story_filings(id,platform,status,review_note,review_reason_code,reviewed_by,second_reviewer_id,weight,stories(id,title,story_date,reporter_id,reporters(full_name,email)))"},
		"status": {"eq." + status},
		"order":  {"requested_at.asc"},
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "appeals", vals)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"appeals": rows})
}

func (s *server) handleResolveAppeal(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin role required"})
		return
	}
	var in struct {
		ID      string `json:"id"`
		Outcome string `json:"outcome"`
		Note    string `json:"note"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.ID = strings.TrimSpace(in.ID)
	in.Outcome = strings.TrimSpace(in.Outcome)
	if in.ID == "" || (in.Outcome != "upheld" && in.Outcome != "overturned") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id and outcome (upheld|overturned) are required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	body, _, err := s.doRest(ctx, "appeals", url.Values{
		"select": {"*"},
		"id":     {"eq." + in.ID},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var appeals []map[string]any
	_ = json.Unmarshal(body, &appeals)
	if len(appeals) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "appeal not found"})
		return
	}
	appeal := appeals[0]
	if toStr(appeal["status"]) != "open" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "appeal is not open"})
		return
	}
	filingID := toStr(appeal["filing_id"])
	filing, story, err := s.filingWithStory(ctx, filingID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	storyID := toStr(story["id"])
	reporterID := toStr(story["reporter_id"])
	storyDate := toStr(story["story_date"])
	now := time.Now().UTC().Format(time.RFC3339)
	warning := ""

	if in.Outcome == "overturned" {
		patch := map[string]any{
			"status":             "verified",
			"rejection_state":    "overturned",
			"second_reviewer_id": actorID,
			"second_reviewed_at": now,
		}
		// If the day was already closed, attach the filing to the closed audit so
		// the monthly statement can count it.
		if auditBody, _, aerr := s.doRest(ctx, "daily_audits", url.Values{
			"select":      {"id,status"},
			"reporter_id": {"eq." + reporterID},
			"audit_date":  {"eq." + storyDate},
		}); aerr == nil {
			var audits []map[string]any
			_ = json.Unmarshal(auditBody, &audits)
			if len(audits) > 0 && toStr(audits[0]["status"]) == "closed" {
				patch["daily_audit_id"] = toStr(audits[0]["id"])
			}
		}
		if err := s.restPatch(ctx, "story_filings", "id=eq."+url.QueryEscape(filingID), patch); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		// Mark the month's draft/stale statement stale so it is regenerated.
		periodStart := monthStart(storyDate)
		statBody, _, serr := s.doRest(ctx, "payout_statements", url.Values{
			"select":       {"id,status"},
			"reporter_id":  {"eq." + reporterID},
			"period_start": {"eq." + periodStart},
		})
		if serr == nil {
			var statements []map[string]any
			_ = json.Unmarshal(statBody, &statements)
			for _, st := range statements {
				status := toStr(st["status"])
				if status == "draft" || status == "stale" {
					_ = s.restPatch(ctx, "payout_statements", "id=eq."+url.QueryEscape(toStr(st["id"])), map[string]any{"status": "stale"})
				} else {
					warning = "statement is " + status + "; regenerate/approve it manually after this overturn"
				}
			}
		}
		s.recordFilingReview(ctx, filing, story, "appeal_overturned", "verified", toStr(filing["review_reason_code"]), in.Note, actorID)
	} else {
		if err := s.restPatch(ctx, "story_filings", "id=eq."+url.QueryEscape(filingID), map[string]any{
			"status":          "rejected",
			"rejection_state": "confirmed",
		}); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		s.recordFilingReview(ctx, filing, story, "appeal_upheld", "rejected", toStr(filing["review_reason_code"]), in.Note, actorID)
	}

	if err := s.restPatch(ctx, "appeals", "id=eq."+url.QueryEscape(in.ID), map[string]any{
		"status":          in.Outcome,
		"resolved_by":     actorID,
		"resolved_at":     now,
		"resolution_note": strings.TrimSpace(in.Note),
	}); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	s.recordStoryAudit(ctx, "filing", filingID, "appeal_"+in.Outcome, actorID, "disputed", toStr(filing["status"]), in.Note, map[string]any{
		"story_id":  storyID,
		"appeal_id": in.ID,
	})
	s.recomputeStoryStatus(ctx, storyID)
	s.markPayoutStatementsStale(ctx, reporterID, storyDate)

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "status": in.Outcome, "warning": warning})
}
