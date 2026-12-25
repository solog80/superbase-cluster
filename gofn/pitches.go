package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Editor pitches and assignments. Editors/admins create and assign a pitch to a
// reporter; the reporter accepts/declines and can start a story from it.

type pitchInput struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	Summary       string   `json:"summary"`
	Brief         string   `json:"brief"`
	Platforms     []string `json:"platforms"`
	ReporterID    string   `json:"reporterId"`
	DueDate       string   `json:"dueDate"`
	Priority      string   `json:"priority"`
	DeclineReason string   `json:"declineReason"`
}

func validPriority(p string) bool {
	return p == "low" || p == "normal" || p == "high" || p == "urgent"
}

func (s *server) pitchByID(ctx context.Context, id string) (map[string]any, error) {
	body, _, err := s.doRest(ctx, "pitches", url.Values{
		"select": {"*,reporters(full_name,email),stories(id,title,status)"},
		"id":     {"eq." + id},
	})
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("pitch not found")
	}
	return rows[0], nil
}

func (s *server) handleListPitches(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}
	qv := r.URL.Query()
	vals := url.Values{
		"select": {"*,reporters(full_name,email),stories(id,title,status)"},
		"order":  {"created_at.desc"},
		"limit":  {"300"},
	}
	if date := strings.TrimSpace(qv.Get("date")); date != "" {
		start, err := time.ParseInLocation("2006-01-02", date, eastAfrica)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "date must be YYYY-MM-DD"})
			return
		}
		end := start.Add(24 * time.Hour)
		vals.Set("and", fmt.Sprintf("(created_at.gte.%s,created_at.lte.%s)", start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339)))
	}
	if role == "reporter" {
		vals.Set("reporter_id", "eq."+actorID)
	} else {
		if id := strings.TrimSpace(qv.Get("reporterId")); id != "" {
			vals.Set("reporter_id", "eq."+id)
		}
		if status := strings.TrimSpace(qv.Get("status")); status != "" {
			vals.Set("status", "eq."+status)
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "pitches", vals)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if rows == nil {
		rows = []map[string]any{}
	}
	s.attachPitchReviewers(ctx, rows)
	s.attachReporterAvatars(ctx, rows)
	writeJSON(w, http.StatusOK, map[string]any{"pitches": rows})
}

func (s *server) handleGetPitch(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	pitch, err := s.pitchByID(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if role == "reporter" && toStr(pitch["reporter_id"]) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your pitch"})
		return
	}
	s.attachPitchReviewers(ctx, []map[string]any{pitch})
	s.attachReporterAvatars(ctx, []map[string]any{pitch})
	writeJSON(w, http.StatusOK, map[string]any{"pitch": pitch})
}

func (s *server) handleCreatePitch(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) || actorID == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}
	var in pitchInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "title is required"})
		return
	}
	platforms, err := normalizePlatforms(in.Platforms)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	priority := strings.TrimSpace(in.Priority)
	if priority == "" {
		priority = "normal"
	}
	if !validPriority(priority) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid priority"})
		return
	}
	reporterID := strings.TrimSpace(in.ReporterID)
	status := "pending"
	reviewedBy := ""
	if isEditorRole(role) {
		// Leaving the reporter picker on "Choose a reporter" assigns the pitch
		// to the editor creating it; another editor must still approve it.
		if reporterID == "" {
			reporterID = actorID
		}
		// An editor cannot pre-approve a pitch assigned to themselves; another
		// editor must review it.
		if reporterID != actorID {
			status = "approved"
			reviewedBy = actorID
		}
	} else {
		reporterID = actorID
	}
	now := time.Now().UTC().Format(time.RFC3339)
	row := map[string]any{
		"id":           newUUID(),
		"title":        in.Title,
		"summary":      strings.TrimSpace(in.Summary),
		"brief":        strings.TrimSpace(in.Brief),
		"platforms":    platforms,
		"reporter_id":  reporterID,
		"created_by":   actorID,
		"status":       status,
		"priority":     priority,
		"submitted_at": now,
	}
	if reviewedBy != "" {
		row["reviewed_by"] = reviewedBy
		row["reviewed_at"] = now
	}
	if d := strings.TrimSpace(in.DueDate); d != "" {
		if _, err := time.Parse("2006-01-02", d); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "dueDate must be YYYY-MM-DD"})
			return
		}
		row["due_date"] = d
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.restPostRow(ctx, "pitches", row); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	s.recordStoryAudit(ctx, "pitch", toStr(row["id"]), "created", actorID, "", status, "", map[string]any{
		"reporter_id": reporterID,
		"platforms":   platforms,
	})
	s.emitEditorialEvent("pitch", toStr(row["id"]), "created")
	s.queuePitchCreatedEmail(
		actorID,
		reporterID,
		toStr(row["id"]),
		in.Title,
		strings.TrimSpace(in.Summary),
		strings.TrimSpace(in.Brief),
		priority,
		toStr(row["due_date"]),
		status,
		platforms,
	)
	s.queuePitchCreatedWhatsApp(
		actorID,
		reporterID,
		toStr(row["id"]),
		in.Title,
		strings.TrimSpace(in.Summary),
		priority,
		toStr(row["due_date"]),
		status,
		platforms,
		"created",
	)
	if status == "approved" && reporterID != "" && reporterID != actorID {
		s.queuePitchStatusEmail(row, "approved", "", actorID)
		s.queuePitchStatusWhatsApp(row, "approved", "", actorID)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"pitch": row})
}

func (s *server) handleUpdatePitch(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor or admin role required"})
		return
	}
	var in pitchInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.ID = strings.TrimSpace(in.ID)
	if in.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	existing, err := s.pitchByID(ctx, in.ID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if role == "reporter" {
		if toStr(existing["reporter_id"]) != actorID {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your pitch"})
			return
		}
		st := toStr(existing["status"])
		if st != "pending" && st != "rejected" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "only pending or rejected pitches can be edited"})
			return
		}
	} else if !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}
	patch := map[string]any{
		"title":   strings.TrimSpace(in.Title),
		"summary": strings.TrimSpace(in.Summary),
		"brief":   strings.TrimSpace(in.Brief),
	}
	if patch["title"] == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "title is required"})
		return
	}
	if p := strings.TrimSpace(in.Priority); p != "" {
		if !validPriority(p) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid priority"})
			return
		}
		patch["priority"] = p
	}
	if len(in.Platforms) > 0 {
		platforms, err := normalizePlatforms(in.Platforms)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		patch["platforms"] = platforms
	}
	if d := strings.TrimSpace(in.DueDate); d != "" {
		if _, err := time.Parse("2006-01-02", d); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "dueDate must be YYYY-MM-DD"})
			return
		}
		patch["due_date"] = d
	}
	if role == "reporter" && toStr(existing["status"]) == "rejected" {
		patch["status"] = "pending"
		patch["reviewed_by"] = nil
		patch["reviewed_at"] = nil
		patch["review_note"] = nil
	}
	if err := s.restPatch(ctx, "pitches", "id=eq."+url.QueryEscape(in.ID), patch); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	s.recordStoryAudit(ctx, "pitch", in.ID, "updated", actorID, toStr(existing["status"]), toStr(patch["status"]), "", nil)
	s.emitEditorialEvent("pitch", in.ID, "updated")
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *server) handlePitchAction(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	var in struct {
		ID     string `json:"id"`
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.ID = strings.TrimSpace(in.ID)
	in.Action = strings.TrimSpace(in.Action)
	if in.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	pitch, err := s.pitchByID(ctx, in.ID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	owner := toStr(pitch["reporter_id"]) == actorID
	status := toStr(pitch["status"])
	now := time.Now().UTC().Format(time.RFC3339)
	switch in.Action {
	case "approve", "reject":
		if !isEditorRole(role) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor or admin role required"})
			return
		}
		if toStr(pitch["created_by"]) == actorID || toStr(pitch["reporter_id"]) == actorID {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "another editor must review your own pitch"})
			return
		}
		if status != "pending" && status != "changes_requested" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": s.alreadyReviewedPitchMessage(ctx, pitch)})
			return
		}
		reason := strings.TrimSpace(in.Reason)
		if in.Action == "reject" && reason == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "a rejection note is required"})
			return
		}
		next := "approved"
		if in.Action == "reject" {
			next = "rejected"
		}
		if err := s.restPatch(ctx, "pitches", "id=eq."+url.QueryEscape(in.ID), map[string]any{
			"status":      next,
			"reviewed_by": actorID,
			"reviewed_at": now,
			"review_note": reason,
		}); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		s.recordStoryAudit(ctx, "pitch", in.ID, in.Action+"d", actorID, status, next, reason, nil)
		s.queuePitchStatusEmail(pitch, next, reason, actorID)
		s.queuePitchStatusWhatsApp(pitch, next, reason, actorID)
		s.syncPitchReviewWhatsAppAlerts(in.ID, next, reason, actorID)
		s.emitEditorialEvent("pitch", in.ID, next)
	case "resubmit":
		if role != "reporter" || !owner {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your pitch"})
			return
		}
		if status != "rejected" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "only a rejected pitch can be resubmitted"})
			return
		}
		if err := s.restPatch(ctx, "pitches", "id=eq."+url.QueryEscape(in.ID), map[string]any{
			"status":      "pending",
			"reviewed_by": nil,
			"reviewed_at": nil,
			"review_note": nil,
		}); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		s.recordStoryAudit(ctx, "pitch", in.ID, "resubmitted", actorID, status, "pending", "", nil)
		s.emitEditorialEvent("pitch", in.ID, "resubmitted")
		platforms := make([]string, 0)
		if raw, ok := pitch["platforms"].([]any); ok {
			for _, p := range raw {
				if s := toStr(p); s != "" {
					platforms = append(platforms, s)
				}
			}
		}
		s.queuePitchCreatedEmail(
			actorID,
			toStr(pitch["reporter_id"]),
			toStr(pitch["id"]),
			toStr(pitch["title"]),
			toStr(pitch["summary"]),
			toStr(pitch["brief"]),
			toStr(pitch["priority"]),
			toStr(pitch["due_date"]),
			"pending",
			platforms,
		)
		s.queuePitchCreatedWhatsApp(
			actorID,
			toStr(pitch["reporter_id"]),
			toStr(pitch["id"]),
			toStr(pitch["title"]),
			toStr(pitch["summary"]),
			toStr(pitch["priority"]),
			toStr(pitch["due_date"]),
			"pending",
			platforms,
			"resubmitted",
		)
	case "cancel":
		if !owner && !isEditorRole(role) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
			return
		}
		if status == "converted" || status == "cancelled" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "pitch cannot be cancelled"})
			return
		}
		if err := s.restPatch(ctx, "pitches", "id=eq."+url.QueryEscape(in.ID), map[string]any{"status": "cancelled"}); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		s.recordStoryAudit(ctx, "pitch", in.ID, "cancelled", actorID, status, "cancelled", "", nil)
		s.emitEditorialEvent("pitch", in.ID, "cancelled")
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// linkPitchToStory marks a pitch converted and links the created story.
func (s *server) linkPitchToStory(ctx context.Context, pitch map[string]any, storyID, actorID string) {
	if pitch == nil {
		return
	}
	pitchID := toStr(pitch["id"])
	if pitchID == "" {
		return
	}
	if err := s.restPatch(ctx, "pitches", "id=eq."+url.QueryEscape(pitchID), map[string]any{
		"status":   "converted",
		"story_id": storyID,
	}); err != nil {
		fmt.Printf("[pitch] link failed pitch=%s story=%s: %v\n", pitchID, storyID, err)
		return
	}
	s.recordStoryAudit(ctx, "pitch", pitchID, "converted", actorID, toStr(pitch["status"]), "converted", "", map[string]any{
		"story_id": storyID,
	})
	s.emitEditorialEvent("pitch", pitchID, "converted")
}
