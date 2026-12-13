package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// recordWebStory mirrors a published Joomla web article into the reporter's
// Story Desk as a verified website filing. Only active reporters get an entry.
// Editors/admins who are not active reporters are skipped.

var htmlTagRE = regexp.MustCompile(`<[^>]*>`)

func stripHTML(s string) string {
	s = htmlTagRE.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return strings.Join(strings.Fields(s), " ")
}

func truncateText(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func reporterIsActive(reporter map[string]any) bool {
	if v, ok := reporter["is_reporter"].(bool); ok {
		return v
	}
	return true
}

func joomlaArticleID(body []byte) string {
	var wrap struct {
		Data struct {
			ID any `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &wrap) != nil {
		return ""
	}
	if wrap.Data.ID == nil {
		return ""
	}
	id := strings.TrimSpace(fmt.Sprint(wrap.Data.ID))
	if id == "" || id == "<nil>" || id == "0" {
		return ""
	}
	return id
}

func webStoryDate(payload map[string]any) string {
	if pub := strings.TrimSpace(toStr(payload["publish_up"])); len(pub) >= 10 {
		if _, err := time.Parse("2006-01-02", pub[:10]); err == nil {
			return pub[:10]
		}
	}
	return todayEAT()
}

func webStoryScript(payload map[string]any) string {
	intro := strings.TrimSpace(toStr(payload["introtext"]))
	full := strings.TrimSpace(toStr(payload["fulltext"]))
	switch {
	case intro == "" && full == "":
		return ""
	case full == "":
		return intro
	case intro == "":
		return full
	default:
		return intro + "\n<hr id=\"system-readmore\" />\n" + full
	}
}

func webStorySummary(payload map[string]any, script string) string {
	if meta := strings.TrimSpace(toStr(payload["metadesc"])); meta != "" {
		return meta
	}
	plain := stripHTML(script)
	if plain == "" {
		return ""
	}
	return truncateText(plain, 240)
}

func (s *server) joomlaUserName(ctx context.Context, id string) string {
	j := newJoomlaClient()
	if j.username == "" {
		return ""
	}
	body, status, err := j.request(ctx, http.MethodGet, "users/"+url.PathEscape(id), nil, nil)
	if err != nil || status >= 300 {
		return ""
	}
	var wrap struct {
		Data struct {
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &wrap) != nil {
		return ""
	}
	return strings.TrimSpace(wrap.Data.Attributes.Name)
}

// webStoryTargetReporter resolves the author selected on the Joomla article to
// a reporter account. Preference: explicit Joomla author mapping, then exact
// reporter name, then the logged-in publisher (if they are an active reporter).
func (s *server) webStoryTargetReporter(ctx context.Context, r *http.Request, actorID, role string, payload map[string]any) (map[string]any, error) {
	joomlaID := strings.TrimSpace(toStr(payload["created_by"]))
	if joomlaID != "" {
		if f := toFloat(payload["created_by"]); f > 0 {
			joomlaID = fmt.Sprintf("%.0f", f)
		}
	}
	authorName := strings.TrimSpace(toStr(payload["created_by_alias"]))
	if authorName == "" && joomlaID != "" {
		authorName = s.joomlaUserName(ctx, joomlaID)
	}

	if joomlaID != "" {
		body, _, err := s.doRest(ctx, "reporters", url.Values{
			"select":           {"*"},
			"joomla_author_id": {"eq." + joomlaID},
			"is_reporter":      {"eq.true"},
			"limit":            {"1"},
		})
		if err == nil {
			var rows []map[string]any
			_ = json.Unmarshal(body, &rows)
			if len(rows) > 0 && reporterIsActive(rows[0]) {
				return rows[0], nil
			}
		}
	}
	if authorName != "" {
		body, _, err := s.doRest(ctx, "reporters", url.Values{
			"select":      {"*"},
			"full_name":   {"ilike." + authorName},
			"is_reporter": {"eq.true"},
			"limit":       {"2"},
		})
		if err == nil {
			var rows []map[string]any
			_ = json.Unmarshal(body, &rows)
			if len(rows) == 1 && reporterIsActive(rows[0]) {
				return rows[0], nil
			}
		}
	}

	// Fallback: the logged-in publisher, but only if they are an active reporter.
	if err := s.ensureReporterRow(ctx, actorID, s.storyActorEmail(r), role); err != nil {
		return nil, err
	}
	rep, err := s.fetchReporter(ctx, actorID)
	if err != nil {
		return nil, err
	}
	if reporterIsActive(rep) {
		return rep, nil
	}
	return nil, nil
}

func (s *server) recordWebStory(ctx context.Context, r *http.Request, articleID string, payload map[string]any) {
	actorID, role := s.storyActor(r)
	if actorID == "" || articleID == "" || !isStoryAuthorRole(role) {
		return
	}
	title := strings.TrimSpace(toStr(payload["title"]))
	storyDate := webStoryDate(payload)
	script := webStoryScript(payload)
	summary := webStorySummary(payload, script)
	autoVerify := isEditorRole(role)
	now := time.Now().UTC().Format(time.RFC3339)

	reporter, err := s.webStoryTargetReporter(ctx, r, actorID, role, payload)
	if err != nil {
		log.Printf("[web-story] resolve reporter failed actor=%s: %v", actorID, err)
		return
	}
	if reporter == nil {
		return
	}
	reporterID := toStr(reporter["id"])
	if reporterID == "" {
		return
	}
	weight := toFloat(reporter["default_website_weight"])
	if weight <= 0 {
		weight = 0.5
	}

	// Find an existing story for this article: either an already-recorded web
	// story (external mapping) or a reporter story that was linked to an
	// unpublished Joomla draft at approval time.
	body, _, qerr := s.doRest(ctx, "stories", url.Values{
		"select": {"id,reporter_id,status,archived_at"},
		"or":     {"(and(external_source.eq.joomla,external_id.eq." + articleID + "),joomla_article_id.eq." + articleID + ")"},
	})
	var existing []map[string]any
	if qerr == nil {
		_ = json.Unmarshal(body, &existing)
	}

	if len(existing) > 0 {
		story := existing[0]
		storyID := toStr(story["id"])
		// Do not take over another reporter's story or edit an archived day.
		if toStr(story["reporter_id"]) != reporterID || toStr(story["archived_at"]) != "" {
			return
		}
		filingsBody, _, ferr := s.doRest(ctx, "story_filings", url.Values{
			"select":   {"id,platform,status,daily_audit_id"},
			"story_id": {"eq." + storyID},
		})
		if ferr != nil {
			log.Printf("[web-story] load filings failed story=%s: %v", storyID, ferr)
			return
		}
		var filings []map[string]any
		_ = json.Unmarshal(filingsBody, &filings)
		var webFiling map[string]any
		for _, f := range filings {
			if d := strings.TrimSpace(toStr(f["daily_audit_id"])); d != "" {
				return // locked by a closed audit
			}
			if toStr(f["platform"]) == "website" {
				webFiling = f
			}
		}

		patch := map[string]any{}
		if title != "" {
			patch["title"] = title
		}
		if summary != "" {
			patch["summary"] = summary
		}
		if script != "" {
			patch["script_html"] = script
			patch["web_article_html"] = script
		}
		if storyDate != "" {
			patch["story_date"] = storyDate
		}
		patch["external_source"] = "joomla"
		patch["external_id"] = articleID
		patch["joomla_article_id"] = articleID
		patch["joomla_article_state"] = 1
		if err := s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), patch); err != nil {
			log.Printf("[web-story] update failed story=%s: %v", storyID, err)
			return
		}

		if webFiling == nil {
			filingStatus := "pending"
			reviewedBy := any(nil)
			reviewedAt := any(nil)
			if autoVerify {
				filingStatus = "verified"
				reviewedBy = actorID
				reviewedAt = now
			}
			filing := map[string]any{
				"id":           newUUID(),
				"story_id":     storyID,
				"platform":     "website",
				"weight":       weight,
				"status":       filingStatus,
				"submitted_at": now,
				"reviewed_by":  reviewedBy,
				"reviewed_at":  reviewedAt,
				"review_note":  "Auto-approved from website publication",
			}
			if err := s.restPostRow(ctx, "story_filings", filing); err != nil {
				log.Printf("[web-story] add filing failed story=%s: %v", storyID, err)
				return
			}
			s.recordFilingReview(ctx, filing, story, "auto_web", filingStatus, "", "Auto-approved from website publication", actorID)
		} else if autoVerify && toStr(webFiling["status"]) == "pending" {
			if err := s.restPatch(ctx, "story_filings", "id=eq."+url.QueryEscape(toStr(webFiling["id"])), map[string]any{
				"status":      "verified",
				"reviewed_by": actorID,
				"reviewed_at": now,
				"review_note": "Auto-approved from website publication",
			}); err != nil {
				log.Printf("[web-story] verify filing failed story=%s: %v", storyID, err)
				return
			}
		}
		if autoVerify && (webFiling == nil || toStr(webFiling["status"]) == "pending") {
			s.queueStoryReviewEmail(storyID, reporterID, actorID, "website", "", "", "verified", "none", title, storyDate)
			s.queueStoryReviewWhatsApp(storyID, reporterID, actorID, "website", "", "", "verified", "none", title, storyDate)
		}
		s.recomputeStoryStatus(ctx, storyID)
		if autoVerify {
			s.markPayoutStatementsStale(ctx, reporterID, storyDate)
		}
		return
	}

	// Create a new Story Desk story for the web publication.
	if title == "" {
		return
	}
	storyID := newUUID()
	filingStatus := "pending"
	reviewedBy := any(nil)
	reviewedAt := any(nil)
	if autoVerify {
		filingStatus = "verified"
		reviewedBy = actorID
		reviewedAt = now
	}
	storyRow := map[string]any{
		"id":               storyID,
		"reporter_id":      reporterID,
		"title":            title,
		"summary":          summary,
		"script_html":      script,
		"web_article_html": script,
		"story_date":       storyDate,
		"status":           "submitted",
		"external_source":  "joomla",
		"external_id":      articleID,
	}
	if err := s.restPostRow(ctx, "stories", storyRow); err != nil {
		log.Printf("[web-story] create failed article=%s: %v", articleID, err)
		return
	}
	filing := map[string]any{
		"id":           newUUID(),
		"story_id":     storyID,
		"platform":     "website",
		"weight":       weight,
		"status":       filingStatus,
		"submitted_at": now,
		"reviewed_by":  reviewedBy,
		"reviewed_at":  reviewedAt,
		"review_note":  "Auto-approved from website publication",
	}
	if err := s.restPostRow(ctx, "story_filings", filing); err != nil {
		log.Printf("[web-story] create filing failed story=%s: %v", storyID, err)
		return
	}
	s.recordFilingReview(ctx, filing, storyRow, "auto_web", filingStatus, "", "Auto-approved from website publication", actorID)
	s.recordStoryAudit(ctx, "story", storyID, "created_from_web", actorID, "", "submitted", "", map[string]any{
		"article_id": articleID,
		"platform":   "website",
	})
	s.recomputeStoryStatus(ctx, storyID)
	if autoVerify {
		s.markPayoutStatementsStale(ctx, reporterID, storyDate)
	}
	if filingStatus == "verified" {
		s.queueStoryReviewEmail(storyID, reporterID, actorID, "website", "", "", "verified", "none", title, storyDate)
		s.queueStoryReviewWhatsApp(storyID, reporterID, actorID, "website", "", "", "verified", "none", title, storyDate)
	}
	log.Printf("[web-story] recorded article=%s story=%s reporter=%s", articleID, storyID, actorID)
}

// handleRecordWebStory is a service-key-only backfill/manual entry point for
// mirroring a published web article into a reporter's Story Desk.
func (s *server) handleRecordWebStory(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ArticleID      string `json:"articleId"`
		Title          string `json:"title"`
		Summary        string `json:"summary"`
		ScriptHTML     string `json:"scriptHtml"`
		StoryDate      string `json:"storyDate"`
		CreatedBy      any    `json:"createdBy"`
		CreatedByAlias string `json:"createdByAlias"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.ArticleID = strings.TrimSpace(in.ArticleID)
	in.Title = strings.TrimSpace(in.Title)
	if in.ArticleID == "" || in.Title == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "articleId and title are required"})
		return
	}
	payload := map[string]any{
		"title":            in.Title,
		"metadesc":         in.Summary,
		"introtext":        in.ScriptHTML,
		"fulltext":         "",
		"publish_up":       in.StoryDate,
		"created_by":       in.CreatedBy,
		"created_by_alias": in.CreatedByAlias,
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	s.recordWebStory(ctx, r, in.ArticleID, payload)
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}
