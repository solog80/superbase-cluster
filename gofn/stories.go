package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Reporter story submissions. All endpoints are service-key only (the dashboard
// proxies them after verifying the Firebase session) and identify the caller
// via X-Actor-Id + X-Actor-Role headers added by the dashboard.

const (
	actorIDHeader    = "X-Actor-Id"
	actorRoleHeader  = "X-Actor-Role"
	actorEmailHeader = "X-Actor-Email"
)

var eastAfrica = time.FixedZone("EAT", 3*3600)

func (s *server) storyActor(r *http.Request) (id, role string) {
	return strings.TrimSpace(r.Header.Get(actorIDHeader)), strings.TrimSpace(r.Header.Get(actorRoleHeader))
}

func (s *server) storyActorEmail(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get(actorEmailHeader))
}

// isStoryAuthorRole lists the staff roles allowed to file their own stories.
func isStoryAuthorRole(role string) bool {
	return role == "reporter" || role == "editor" || role == "admin"
}

func isEditorRole(role string) bool { return role == "editor" || role == "admin" }

func isEditableStoryStatus(status string) bool {
	return status == "draft" || status == "changes_requested" || status == "withdrawn"
}

func isDeletableStoryStatus(status string) bool {
	return status == "draft" || status == "changes_requested" || status == "withdrawn"
}

func storyHasUnsubmittedFilings(story map[string]any) bool {
	filings, _ := story["story_filings"].([]any)
	for _, raw := range filings {
		if f, ok := raw.(map[string]any); ok && strings.TrimSpace(toStr(f["submitted_at"])) == "" {
			return true
		}
	}
	return false
}

func storyFilingMaps(story map[string]any) []map[string]any {
	filings, _ := story["story_filings"].([]any)
	out := make([]map[string]any, 0, len(filings))
	for _, raw := range filings {
		if f, ok := raw.(map[string]any); ok {
			out = append(out, f)
		}
	}
	return out
}

func validPlatform(p string) bool {
	return p == "tv" || p == "radio" || p == "website" || p == "social" || p == "live_tv" || p == "live_radio"
}

func toFloat(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case float32:
		return float64(t)
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case json.Number:
		f, _ := t.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(t, 64)
		return f
	}
	return 0
}

func toStr(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func todayEAT() string { return time.Now().In(eastAfrica).Format("2006-01-02") }

// ─────────────────────────── Reporters ────────────────────────────

func (s *server) handleGetReporter(w http.ResponseWriter, r *http.Request) {
	actorID, _ := s.storyActor(r)
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		id = actorID
	}
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	reporter, err := s.fetchReporter(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reporter": reporter})
}

func (s *server) handleListReporters(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	vals := url.Values{
		"select": {"*,compensation_plans(name,plan_type,tv_rate,radio_rate,monthly_base_stories,base_amount,currency,quota_basis,threshold_fallback)"},
		"order":  {"full_name.asc"},
	}
	if r.URL.Query().Get("includeInactive") != "1" {
		vals.Set("is_reporter", "eq.true")
	}
	body, _, err := s.doRest(ctx, "reporters", vals)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"reporters": rows})
}

type reporterInput struct {
	ID                     string   `json:"id"`
	FullName               string   `json:"fullName"`
	Email                  string   `json:"email"`
	Phone                  string   `json:"phone"`
	EmployeeCode           string   `json:"employeeCode"`
	PlanID                 string   `json:"planId"`
	DefaultTVWeight        *float64 `json:"defaultTvWeight"`
	DefaultRadioWeight     *float64 `json:"defaultRadioWeight"`
	DefaultWebsiteWeight   *float64 `json:"defaultWebsiteWeight"`
	DefaultSocialWeight    *float64 `json:"defaultSocialWeight"`
	DefaultLiveTVWeight    *float64 `json:"defaultLiveTvWeight"`
	DefaultLiveRadioWeight *float64 `json:"defaultLiveRadioWeight"`
	Active                 *bool    `json:"active"`
	IsReporter             *bool    `json:"isReporter"`
	JoomlaAuthorID         string   `json:"joomlaAuthorId"`
	JoomlaAuthorName       string   `json:"joomlaAuthorName"`
	WhatsAppAlerts         *bool    `json:"whatsappAlerts"`
}

func (in *reporterInput) row() map[string]any {
	weight := func(v *float64) float64 {
		if v == nil || *v < 0 {
			return 1.0
		}
		return *v
	}
	tv := weight(in.DefaultTVWeight)
	radio := weight(in.DefaultRadioWeight)
	website := weight(in.DefaultWebsiteWeight)
	social := weight(in.DefaultSocialWeight)
	liveTV := weight(in.DefaultLiveTVWeight)
	liveRadio := weight(in.DefaultLiveRadioWeight)
	active := true
	if in.Active != nil {
		active = *in.Active
	}
	row := map[string]any{
		"id":                        in.ID,
		"full_name":                 strings.TrimSpace(in.FullName),
		"email":                     strings.TrimSpace(in.Email),
		"phone":                     strings.TrimSpace(in.Phone),
		"employee_code":             strings.TrimSpace(in.EmployeeCode),
		"default_tv_weight":         tv,
		"default_radio_weight":      radio,
		"default_website_weight":    website,
		"default_social_weight":     social,
		"default_live_tv_weight":    liveTV,
		"default_live_radio_weight": liveRadio,
		"active":                    active,
	}
	if pid := strings.TrimSpace(in.PlanID); pid != "" {
		row["plan_id"] = pid
	}
	if in.IsReporter != nil {
		row["is_reporter"] = *in.IsReporter
	}
	if in.WhatsAppAlerts != nil {
		row["whatsapp_alerts"] = *in.WhatsAppAlerts
		if *in.WhatsAppAlerts {
			row["whatsapp_opted_out_at"] = nil
		}
	}
	if jid := strings.TrimSpace(in.JoomlaAuthorID); jid != "" {
		row["joomla_author_id"] = jid
		row["joomla_author_name"] = strings.TrimSpace(in.JoomlaAuthorName)
	} else {
		row["joomla_author_id"] = nil
		row["joomla_author_name"] = nil
	}
	if row["employee_code"] == "" {
		row["employee_code"] = nil
	}
	return row
}

func (s *server) handleCreateReporter(w http.ResponseWriter, r *http.Request) {
	var in reporterInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	if strings.TrimSpace(in.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id (Firebase uid) is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	row := in.row()
	body, _, qerr := s.doRest(ctx, "reporters", url.Values{
		"select": {"id"},
		"id":     {"eq." + in.ID},
	})
	exists := qerr == nil && strings.TrimSpace(string(body)) != "[]"
	if exists {
		if err := s.restPatch(ctx, "reporters", "id=eq."+url.QueryEscape(in.ID), row); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
	} else if err := s.restPostRow(ctx, "reporters", row); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	if in.WhatsAppAlerts != nil && *in.WhatsAppAlerts {
		s.queueWhatsAppContactCard("reporter", in.ID, toStr(row["phone"]))
	}
	s.syncReporterSettingsToUser(ctx, in.ID, in)

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "reporter": row})
}

func (s *server) handleUpdateReporter(w http.ResponseWriter, r *http.Request) {
	var in reporterInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	if strings.TrimSpace(in.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	row := in.row()
	delete(row, "id")
	if err := s.restPatch(ctx, "reporters", "id=eq."+url.QueryEscape(in.ID), row); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	if in.WhatsAppAlerts != nil && *in.WhatsAppAlerts {
		s.queueWhatsAppContactCard("reporter", in.ID, toStr(row["phone"]))
	}
	s.syncReporterSettingsToUser(ctx, in.ID, in)
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *server) syncReporterSettingsToUser(ctx context.Context, id string, in reporterInput) {
	patch := map[string]any{}
	phone := strings.TrimSpace(in.Phone)
	if normalized, ok := normalizeWhatsAppPhone(phone); ok {
		patch["phone"] = normalized
	} else if phone == "" {
		patch["phone"] = nil
	}
	if in.WhatsAppAlerts != nil {
		patch["whatsapp_alerts"] = *in.WhatsAppAlerts
		if *in.WhatsAppAlerts {
			patch["whatsapp_opted_out_at"] = nil
		}
	}
	if len(patch) == 0 {
		return
	}
	if err := s.restPatch(ctx, "users", "id=eq."+url.QueryEscape(id), patch); err != nil {
		log.Printf("[reporter] user sync failed id=%s: %v", id, err)
	}
}

// ensureReporterRow creates or heals a reporter profile after a Firebase user is
// given the reporter role. Safe to call when the profile already exists.
func (s *server) ensureReporterRow(ctx context.Context, id, email, role string) error {
	if id == "" {
		return nil
	}
	name := ""
	userRole := role
	// Resolve name/email/role from the users row. The database role is the
	// source of truth for the active-reporter flag; a stale Firebase role claim
	// must not flip an admin/editor into an active reporter.
	userPhone := ""
	var userAlerts *bool
	userOptedOut := ""
	hasUser := false
	if b, _, e := s.doRest(ctx, "users", url.Values{
		"select": {"email,name,role,phone,whatsapp_alerts,whatsapp_opted_out_at"},
		"id":     {"eq." + id},
	}); e == nil {
		var rows []struct {
			Email              *string `json:"email"`
			Name               *string `json:"name"`
			Role               *string `json:"role"`
			Phone              *string `json:"phone"`
			WhatsAppAlerts     *bool   `json:"whatsapp_alerts"`
			WhatsAppOptedOutAt *string `json:"whatsapp_opted_out_at"`
		}
		if json.Unmarshal(b, &rows) == nil && len(rows) == 1 {
			hasUser = true
			if rows[0].Email != nil && email == "" {
				email = *rows[0].Email
			}
			if rows[0].Name != nil && *rows[0].Name != "" {
				name = *rows[0].Name
			}
			if rows[0].Role != nil && *rows[0].Role != "" {
				userRole = *rows[0].Role
			}
			if rows[0].Phone != nil {
				userPhone = strings.TrimSpace(*rows[0].Phone)
			}
			userAlerts = rows[0].WhatsAppAlerts
			if rows[0].WhatsAppOptedOutAt != nil {
				userOptedOut = strings.TrimSpace(*rows[0].WhatsAppOptedOutAt)
			}
		}
	}
	if name == "" {
		name = email
		if i := strings.Index(name, "@"); i > 0 {
			name = name[:i]
		}
	}
	if name == "" {
		name = id
	}
	activeReporter := userRole == "reporter"

	body, _, err := s.doRest(ctx, "reporters", url.Values{
		"select": {"id,full_name,email,is_reporter,phone,whatsapp_alerts,whatsapp_opted_out_at"},
		"id":     {"eq." + id},
	})
	if err == nil && strings.TrimSpace(string(body)) != "[]" {
		// Heal a profile that was created with the uid as its name or no email,
		// and keep reporter contact/WhatsApp settings in sync with the user row.
		var rows []struct {
			FullName           *string `json:"full_name"`
			Email              *string `json:"email"`
			IsReporter         *bool   `json:"is_reporter"`
			Phone              *string `json:"phone"`
			WhatsAppAlerts     *bool   `json:"whatsapp_alerts"`
			WhatsAppOptedOutAt *string `json:"whatsapp_opted_out_at"`
		}
		if json.Unmarshal(body, &rows) == nil && len(rows) == 1 {
			patch := map[string]any{}
			if (rows[0].FullName == nil || *rows[0].FullName == "" || *rows[0].FullName == id) && name != id {
				patch["full_name"] = name
			}
			if (rows[0].Email == nil || *rows[0].Email == "") && email != "" {
				patch["email"] = email
			}
			if rows[0].IsReporter == nil || *rows[0].IsReporter != activeReporter {
				patch["is_reporter"] = activeReporter
			}
			if hasUser {
				currentPhone := ""
				if rows[0].Phone != nil {
					currentPhone = strings.TrimSpace(*rows[0].Phone)
				}
				if userPhone != "" && currentPhone != userPhone {
					patch["phone"] = userPhone
				}
				if userAlerts != nil && (rows[0].WhatsAppAlerts == nil || *rows[0].WhatsAppAlerts != *userAlerts) {
					patch["whatsapp_alerts"] = *userAlerts
				}
				currentOptedOut := ""
				if rows[0].WhatsAppOptedOutAt != nil {
					currentOptedOut = strings.TrimSpace(*rows[0].WhatsAppOptedOutAt)
				}
				if userOptedOut != "" && currentOptedOut != userOptedOut {
					patch["whatsapp_opted_out_at"] = userOptedOut
				} else if userAlerts != nil && *userAlerts && currentOptedOut != "" {
					patch["whatsapp_opted_out_at"] = nil
				}
			}
			if len(patch) > 0 {
				_ = s.restPatch(ctx, "reporters", "id=eq."+url.QueryEscape(id), patch)
			}
		}
		return nil
	}
	row := map[string]any{
		"id":                        id,
		"full_name":                 name,
		"email":                     email,
		"default_tv_weight":         1.0,
		"default_radio_weight":      0.75,
		"default_website_weight":    0.5,
		"default_social_weight":     0.25,
		"default_live_tv_weight":    1.0,
		"default_live_radio_weight": 0.75,
		"active":                    true,
		"is_reporter":               activeReporter,
	}
	if userPhone != "" {
		row["phone"] = userPhone
	}
	if userAlerts != nil {
		row["whatsapp_alerts"] = *userAlerts
	}
	if userOptedOut != "" {
		row["whatsapp_opted_out_at"] = userOptedOut
	}
	if pid := s.defaultPlanID(ctx); pid != "" {
		row["plan_id"] = pid
	}
	if err := s.restPostRow(ctx, "reporters", row); err != nil {
		return err
	}
	log.Printf("[reporter] created profile for %s", id)
	return nil
}

func (s *server) fetchReporter(ctx context.Context, id string) (map[string]any, error) {
	body, _, err := s.doRest(ctx, "reporters", url.Values{
		"select": {"*,compensation_plans(name,plan_type,tv_rate,radio_rate,monthly_base_stories,base_amount,currency,quota_basis,threshold_fallback)"},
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
		return nil, fmt.Errorf("reporter profile not found")
	}
	return rows[0], nil
}

func reporterWeights(rep map[string]any) map[string]float64 {
	out := map[string]float64{}
	for _, p := range []string{"tv", "radio", "website", "social", "live_tv", "live_radio"} {
		v, ok := rep["default_"+p+"_weight"]
		f := toFloat(v)
		if !ok || f < 0 {
			f = 1
		}
		out[p] = f
	}
	return out
}

// ──────────────────────────── Stories ─────────────────────────────

type storyInput struct {
	Title          string   `json:"title"`
	Summary        string   `json:"summary"`
	Brief          string   `json:"brief"`
	ScriptHTML     string   `json:"scriptHtml"`
	WebArticleHTML string   `json:"webArticleHtml"`
	StoryDate      string   `json:"storyDate"`
	Program        string   `json:"program"`
	Platforms      []string `json:"platforms"`
	PitchID        string   `json:"pitchId"`
}

func normalizePlatforms(in []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, 2)
	for _, p := range in {
		p = strings.ToLower(strings.TrimSpace(p))
		if !validPlatform(p) {
			return nil, fmt.Errorf("invalid platform %q (expected tv or radio)", p)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one platform (tv or radio) is required")
	}
	return out, nil
}

func (s *server) storyByID(ctx context.Context, id string) (map[string]any, error) {
	body, _, err := s.doRest(ctx, "stories", url.Values{
		"select": {"*,story_filings(*,appeals(id,status,requested_at,resolved_at,reason)),story_media(*),story_download_jobs(*),reporters(full_name,email)"},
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
		return nil, fmt.Errorf("story not found")
	}
	return rows[0], nil
}

func (s *server) handleListStories(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if role == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "actor role is required"})
		return
	}

	qv := r.URL.Query()
	limit := atoiDefault(qv.Get("limit"), 50)
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	vals := url.Values{
		"select": {"id,reporter_id,title,summary,story_date,program,status,submitted_at,created_at,updated_at,source,external_source,external_id,joomla_article_id,joomla_article_state," +
			"reporters(full_name,email)," +
			"story_filings(id,platform,weight,status,submitted_at,review_note,reviewed_by,reviewed_at,review_reason_code,rejection_state,second_reviewed_at,review_escalated_at,daily_audit_id)," +
			"story_media(id,kind,mime_type,size_bytes,duration_s,status,created_at)"},
		"order": {"story_date.desc,created_at.desc"},
		"limit": {strconv.Itoa(limit)},
	}

	if role == "reporter" {
		if actorID == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "actor id is required"})
			return
		}
		vals.Set("reporter_id", "eq."+actorID)
	} else if isEditorRole(role) {
		if qv.Get("mine") == "1" {
			if actorID == "" {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "actor id is required"})
				return
			}
			vals.Set("reporter_id", "eq."+actorID)
		} else if id := strings.TrimSpace(qv.Get("reporterId")); id != "" {
			vals.Set("reporter_id", "eq."+id)
		}
	} else {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}

	if st := strings.TrimSpace(qv.Get("status")); st != "" {
		vals.Set("status", "eq."+st)
	}
	if date := strings.TrimSpace(qv.Get("date")); date != "" {
		if _, err := time.Parse("2006-01-02", date); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "date must be YYYY-MM-DD"})
			return
		}
		vals.Set("story_date", "eq."+date)
	}
	if from := strings.TrimSpace(qv.Get("from")); from != "" {
		vals.Set("story_date", "gte."+from)
	}
	if to := strings.TrimSpace(qv.Get("to")); to != "" {
		// PostgREST supports one operator per column via query params; the
		// `and=(...)` form is used when a range is needed.
		if from := vals.Get("story_date"); from != "" {
			vals.Del("story_date")
			vals.Set("and", fmt.Sprintf("(story_date.gte.%s,story_date.lte.%s)", strings.TrimPrefix(from, "gte."), to))
		} else {
			vals.Set("story_date", "lte."+to)
		}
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
	if rows == nil {
		rows = []map[string]any{}
	}
	s.attachAuditClosures(ctx, rows)
	s.attachFilingReviewers(ctx, rows)
	s.attachReporterAvatars(ctx, rows)
	writeJSON(w, http.StatusOK, map[string]any{"stories": rows})
}

func (s *server) handleGetStory(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	story, err := s.storyByID(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if role == "reporter" && toStr(story["reporter_id"]) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your story"})
		return
	}
	if !isEditorRole(role) && role != "reporter" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}
	story["can_edit"] = isStoryAuthorRole(role) &&
		toStr(story["reporter_id"]) == actorID &&
		(isEditableStoryStatus(toStr(story["status"])) || storyHasUnsubmittedFilings(story))
	story["can_download_media"] = storyCanDownloadMedia(story, role)
	s.attachAuditClosures(ctx, []map[string]any{story})
	s.attachFilingReviewers(ctx, []map[string]any{story})
	s.attachReporterAvatars(ctx, []map[string]any{story})
	writeJSON(w, http.StatusOK, map[string]any{"story": story})
}

func (s *server) handleCreateStory(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	if actorID == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "actor id is required"})
		return
	}
	var in storyInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&in); err != nil {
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
	storyDate := strings.TrimSpace(in.StoryDate)
	if storyDate == "" {
		storyDate = todayEAT()
	}
	if _, err := time.Parse("2006-01-02", storyDate); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "storyDate must be YYYY-MM-DD"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	var pitch map[string]any
	if strings.TrimSpace(in.PitchID) != "" {
		p, perr := s.pitchByID(ctx, strings.TrimSpace(in.PitchID))
		if perr != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": perr.Error()})
			return
		}
		if toStr(p["reporter_id"]) != actorID {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "this pitch is assigned to another reporter"})
			return
		}
		st := toStr(p["status"])
		if st != "approved" && st != "assigned" && st != "accepted" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "this pitch has not been approved for a story"})
			return
		}
		pitch = p
	}

	reporter, err := s.fetchReporter(ctx, actorID)
	if err != nil {
		// Editors/admins (and reporters) get an author profile on first filing.
		if e := s.ensureReporterRow(ctx, actorID, s.storyActorEmail(r), role); e == nil {
			reporter, err = s.fetchReporter(ctx, actorID)
		}
	}
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "author profile missing; ask an admin to complete your profile",
		})
		return
	}
	weights := reporterWeights(reporter)

	storyID := newUUID()
	storyRow := map[string]any{
		"id":               storyID,
		"reporter_id":      actorID,
		"title":            in.Title,
		"summary":          strings.TrimSpace(in.Summary),
		"brief":            strings.TrimSpace(in.Brief),
		"script_html":      in.ScriptHTML,
		"web_article_html": in.WebArticleHTML,
		"story_date":       storyDate,
		"program":          strings.TrimSpace(in.Program),
		"slug":             slugify(in.Title),
		"status":           "draft",
	}
	if err := s.restPostRow(ctx, "stories", storyRow); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	filings := make([]map[string]any, 0, len(platforms))
	for _, p := range platforms {
		weight := weights[p]
		filing := map[string]any{
			"id":       newUUID(),
			"story_id": storyID,
			"platform": p,
			"weight":   weight,
			"status":   "pending",
		}
		if err := s.restPostRow(ctx, "story_filings", filing); err != nil {
			log.Printf("[story] filing insert failed story=%s: %v", storyID, err)
		}
		filings = append(filings, filing)
	}

	s.recordStoryAudit(ctx, "story", storyID, "created", actorID, "", "draft", "", map[string]any{
		"platforms": platforms,
	})
	s.linkPitchToStory(ctx, pitch, storyID, actorID)

	storyRow["story_filings"] = filings
	storyRow["story_media"] = []map[string]any{}
	writeJSON(w, http.StatusCreated, map[string]any{"story": storyRow})
}

func (s *server) handleUpdateStory(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	var in storyInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&in); err != nil {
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
	storyDate := strings.TrimSpace(in.StoryDate)
	if storyDate == "" {
		storyDate = todayEAT()
	}

	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	existing, err := s.storyByID(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if toStr(existing["reporter_id"]) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your story"})
		return
	}
	status := toStr(existing["status"])
	if !isEditableStoryStatus(status) && !storyHasUnsubmittedFilings(existing) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "only draft, changes-requested, withdrawn or partially submitted stories can be edited"})
		return
	}

	reporter, err := s.fetchReporter(ctx, actorID)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "reporter profile missing"})
		return
	}
	weights := reporterWeights(reporter)

	if err := s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(id), map[string]any{
		"title":            in.Title,
		"summary":          strings.TrimSpace(in.Summary),
		"brief":            strings.TrimSpace(in.Brief),
		"script_html":      in.ScriptHTML,
		"web_article_html": in.WebArticleHTML,
		"story_date":       storyDate,
		"program":          strings.TrimSpace(in.Program),
		"slug":             slugify(in.Title),
	}); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}

	// Reconcile filings with the requested platforms.
	existingFilings, _ := existing["story_filings"].([]any)
	have := map[string]map[string]any{}
	for _, raw := range existingFilings {
		if m, ok := raw.(map[string]any); ok {
			have[toStr(m["platform"])] = m
		}
	}
	want := map[string]bool{}
	for _, p := range platforms {
		want[p] = true
		if _, ok := have[p]; ok {
			continue
		}
		weight := weights[p]
		if err := s.restPostRow(ctx, "story_filings", map[string]any{
			"id":       newUUID(),
			"story_id": id,
			"platform": p,
			"weight":   weight,
			"status":   "pending",
		}); err != nil {
			log.Printf("[story] add filing failed story=%s platform=%s: %v", id, p, err)
		}
	}
	for p, filing := range have {
		if want[p] {
			continue
		}
		if st := toStr(filing["status"]); st == "verified" || strings.TrimSpace(toStr(filing["submitted_at"])) != "" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "cannot remove a submitted or approved platform filing"})
			return
		}
		_ = s.restDelete(ctx, "story_filings", "id=eq."+url.QueryEscape(toStr(filing["id"])))
	}

	s.recordStoryAudit(ctx, "story", id, "updated", actorID, status, status, "", map[string]any{
		"platforms": platforms,
	})
	updated, _ := s.storyByID(ctx, id)
	writeJSON(w, http.StatusOK, map[string]any{"story": updated})
}

func (s *server) handleSubmitStory(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	var in struct {
		Platforms []string `json:"platforms"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil && err != io.EOF {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
			return
		}
	}
	requested := map[string]bool{}
	for _, p := range in.Platforms {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !validPlatform(p) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid platform"})
			return
		}
		requested[p] = true
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()

	story, err := s.storyByID(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if toStr(story["reporter_id"]) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your story"})
		return
	}
	status := toStr(story["status"])
	if !isEditableStoryStatus(status) && !storyHasUnsubmittedFilings(story) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "story is already submitted"})
		return
	}
	if closedAudit, err := s.dailyAuditClosure(ctx, actorID, toStr(story["story_date"])); err == nil && closedAudit != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": s.auditClosureMessage(ctx, closedAudit, "Reopen the day, or contact an editor to reopen it, before submitting."),
		})
		return
	}

	filings := storyFilingMaps(story)
	var target []map[string]any
	if len(requested) > 0 {
		for _, f := range filings {
			p := toStr(f["platform"])
			if !requested[p] {
				continue
			}
			if strings.TrimSpace(toStr(f["submitted_at"])) == "" || toStr(f["status"]) == "changes_requested" {
				target = append(target, f)
			}
		}
		if len(target) == 0 {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "selected platforms are not awaiting submission"})
			return
		}
	} else if isEditableStoryStatus(status) {
		target = filings
	} else {
		for _, f := range filings {
			if strings.TrimSpace(toStr(f["submitted_at"])) == "" || toStr(f["status"]) == "changes_requested" {
				target = append(target, f)
			}
		}
	}
	if len(target) == 0 {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "no platforms are awaiting submission"})
		return
	}

	script := strings.TrimSpace(toStr(story["script_html"]))
	webArticle := strings.TrimSpace(toStr(story["web_article_html"]))
	scriptText := strings.TrimSpace(stripHTML(script))
	webArticleText := strings.TrimSpace(stripHTML(webArticle))
	hasVideo := false
	hasAudio := false
	hasImage := false
	if mediaRows, ok := story["story_media"].([]any); ok {
		for _, raw := range mediaRows {
			m, ok := raw.(map[string]any)
			if !ok || toStr(m["status"]) != "ready" {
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
	needsTV, needsSocial, needsAudio, needsScript, needsWebsiteArticle, needsLiveProgram := false, false, false, false, false, false
	submitPlatforms := make([]string, 0, len(target))
	for _, f := range target {
		p := toStr(f["platform"])
		if p != "" {
			submitPlatforms = append(submitPlatforms, p)
		}
		switch p {
		case "tv":
			needsTV, needsScript = true, true
		case "live_tv":
			needsLiveProgram = true
		case "social":
			needsSocial, needsScript = true, true
		case "radio":
			needsAudio, needsScript = true, true
		case "live_radio":
			needsLiveProgram = true
		case "website":
			needsWebsiteArticle = true
		}
	}
	if needsLiveProgram && strings.TrimSpace(toStr(story["program"])) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "add the Live show / Program name for Live TV or Live Radio before submitting"})
		return
	}
	if needsTV && !hasVideo {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "TV requires a ready video upload"})
		return
	}
	if needsSocial && !hasVideo && !hasImage {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Social requires a ready image or video upload"})
		return
	}
	if needsAudio && !hasVideo && !hasAudio {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Radio requires a ready audio (or video) upload"})
		return
	}
	if needsScript && scriptText == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "add the Script before submitting (required for TV, Radio and Socials)"})
		return
	}
	if needsWebsiteArticle && webArticleText == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "add the Articles (Website) content before submitting"})
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(id), map[string]any{
		"submitted_at": now,
	}); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	for _, f := range target {
		if err := s.restPatch(ctx, "story_filings", "id=eq."+url.QueryEscape(toStr(f["id"])), map[string]any{
			"status":             "pending",
			"submitted_at":       now,
			"reviewed_by":        nil,
			"reviewed_at":        nil,
			"review_note":        nil,
			"review_reason_code": nil,
			"rejection_state":    "none",
			"second_reviewer_id": nil,
			"second_reviewed_at": nil,
		}); err != nil {
			log.Printf("[story] reset filing failed story=%s filing=%s: %v", id, toStr(f["id"]), err)
		}
	}
	s.recomputeStoryStatus(ctx, id)
	updated, _ := s.storyByID(ctx, id)
	nextStatus := toStr(updated["status"])
	s.recordStoryAudit(ctx, "story", id, "submitted", actorID, status, nextStatus, "", map[string]any{"platforms": submitPlatforms})
	s.queueStorySubmittedEmail(id, actorID, toStr(story["title"]), toStr(story["story_date"]), toStr(story["summary"]), submitPlatforms)
	s.queueStorySubmittedWhatsApp(id, actorID, toStr(story["title"]), toStr(story["story_date"]), toStr(story["summary"]), submitPlatforms)
	writeJSON(w, http.StatusOK, map[string]any{"story": updated})
}

func (s *server) handleWithdrawStory(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	story, err := s.storyByID(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if toStr(story["reporter_id"]) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your story"})
		return
	}
	status := toStr(story["status"])
	if status == "withdrawn" {
		writeJSON(w, http.StatusOK, map[string]any{"success": true})
		return
	}
	if status != "draft" && status != "submitted" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "only drafts or submitted stories can be withdrawn"})
		return
	}
	if err := s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(id), map[string]any{
		"status": "withdrawn",
	}); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	s.recordStoryAudit(ctx, "story", id, "withdrawn", actorID, status, "withdrawn", "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *server) handleDeleteStory(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancel()
	story, err := s.storyByID(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if toStr(story["reporter_id"]) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your story"})
		return
	}
	if !isDeletableStoryStatus(toStr(story["status"])) {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "only drafts, changes-requested or withdrawn stories can be deleted; withdraw a submitted story first"})
		return
	}
	if toStr(story["archived_at"]) != "" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "this story is archived and cannot be deleted"})
		return
	}
	if strings.TrimSpace(toStr(story["external_source"])) == "joomla" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "this story is linked to a published website article and cannot be deleted"})
		return
	}
	if articleID := strings.TrimSpace(toStr(story["joomla_article_id"])); articleID != "" {
		if state := toFloat(story["joomla_article_state"]); state != 0 {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "the linked Joomla article is published; unpublish/delete it before deleting this story"})
			return
		}
		if err := s.deleteJoomlaDraft(ctx, articleID); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "could not delete the linked Joomla draft: " + err.Error()})
			return
		}
	}

	filingsBody, _, err := s.doRest(ctx, "story_filings", url.Values{
		"select":   {"id,status,daily_audit_id"},
		"story_id": {"eq." + id},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var filings []map[string]any
	_ = json.Unmarshal(filingsBody, &filings)
	for _, f := range filings {
		if strings.TrimSpace(toStr(f["daily_audit_id"])) != "" || toStr(f["status"]) == "verified" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "this story has approved or audit-locked filings; contact an admin before deleting"})
			return
		}
	}

	mediaBody, _, err := s.doRest(ctx, "story_media", url.Values{
		"select":   {"id,provider,storage_key,archive_key"},
		"story_id": {"eq." + id},
	})
	if err == nil {
		var media []map[string]any
		_ = json.Unmarshal(mediaBody, &media)
		cfg := s.storyS3Config()
		for _, m := range media {
			provider := toStr(m["provider"])
			for _, key := range []string{toStr(m["storage_key"]), toStr(m["archive_key"])} {
				if key == "" {
					continue
				}
				switch provider {
				case "qnap_minio":
					if cfg != nil {
						_ = s.s3DeleteObject(ctx, cfg, key)
					}
				case "supabase":
					_ = s.storageDeleteObject(ctx, storyStorageBucket(), key)
				case "staging":
					parts := strings.Split(key, "/")
					if len(parts) >= 4 {
						_ = os.RemoveAll(filepath.Join(storyUploadRoot(), parts[3]))
					}
				}
			}
		}
	}
	if jobsBody, _, jerr := s.doRest(ctx, "story_download_jobs", url.Values{
		"select":   {"id"},
		"story_id": {"eq." + id},
	}); jerr == nil {
		var jobs []map[string]any
		_ = json.Unmarshal(jobsBody, &jobs)
		for _, job := range jobs {
			_ = os.RemoveAll(filepath.Join(storyUploadRoot(), "downloads", toStr(job["id"])))
		}
	}

	_ = s.restDelete(ctx, "filing_reviews", "story_id=eq."+url.QueryEscape(id))
	s.recordStoryAudit(ctx, "story", id, "deleted", actorID, toStr(story["status"]), "deleted", "Story and media deleted", map[string]any{
		"title": toStr(story["title"]),
	})
	if err := s.restDelete(ctx, "stories", "id=eq."+url.QueryEscape(id)); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// recordStoryAudit is best-effort: a failed audit write must not fail the action.
func (s *server) recordStoryAudit(ctx context.Context, entityType, entityID, action, actorID, from, to, note string, metadata map[string]any) {
	if metadata == nil {
		metadata = map[string]any{}
	}
	row := map[string]any{
		"entity_type": entityType,
		"entity_id":   entityID,
		"action":      action,
		"actor_id":    actorID,
		"from_status": from,
		"to_status":   to,
		"note":        note,
		"metadata":    metadata,
	}
	if err := s.restPostRow(ctx, "audit_events", row); err != nil {
		log.Printf("[story] audit event failed %s/%s %s: %v", entityType, entityID, action, err)
	}
}
