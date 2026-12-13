package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var storyReadmoreRE = regexp.MustCompile(`(?i)<hr[^>]*>`)

func splitStoryScript(body string) (intro, full string) {
	if loc := storyReadmoreRE.FindStringIndex(body); loc != nil {
		return strings.TrimSpace(body[:loc[0]]), strings.TrimSpace(body[loc[1]:])
	}
	return strings.TrimSpace(body), ""
}

func (s *server) storyHasWebsiteFiling(ctx context.Context, storyID string) (bool, error) {
	body, _, err := s.doRest(ctx, "story_filings", url.Values{
		"select":   {"id,platform,status"},
		"story_id": {"eq." + storyID},
	})
	if err != nil {
		return false, err
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		return false, err
	}
	for _, row := range rows {
		if toStr(row["platform"]) == "website" {
			return true, nil
		}
	}
	return false, nil
}

// createStoryJoomlaDraft creates an unpublished Joomla article for a reporter's
// website filing and links it via stories.joomla_article_id. Publication later
// reuses this link, so the auto-web hook does not create a duplicate story.
func (s *server) createStoryJoomlaDraft(ctx context.Context, storyID, actorID string) (string, error) {
	story, err := s.storyByID(ctx, storyID)
	if err != nil {
		return "", err
	}
	if existing := strings.TrimSpace(toStr(story["joomla_article_id"])); existing != "" {
		return existing, nil
	}
	if strings.TrimSpace(toStr(story["external_source"])) == "joomla" || strings.TrimSpace(toStr(story["external_id"])) != "" {
		return "", fmt.Errorf("this story is already linked to a published website article")
	}
	hasWebsite, err := s.storyHasWebsiteFiling(ctx, storyID)
	if err != nil {
		return "", err
	}
	if !hasWebsite {
		return "", fmt.Errorf("this story has no website filing")
	}
	title := strings.TrimSpace(toStr(story["title"]))
	if title == "" {
		return "", fmt.Errorf("story title is required")
	}
	script := strings.TrimSpace(toStr(story["web_article_html"]))
	if script == "" {
		// Legacy website stories stored their body in script_html.
		script = strings.TrimSpace(toStr(story["script_html"]))
	}
	if script == "" {
		return "", fmt.Errorf("add the Website article content before creating the Joomla article")
	}
	reporter, err := s.fetchReporter(ctx, toStr(story["reporter_id"]))
	if err != nil {
		return "", fmt.Errorf("reporter profile not found")
	}

	intro, full := splitStoryScript(script)
	if intro == "" {
		intro = script
	}
	metadesc := strings.TrimSpace(toStr(story["summary"]))
	if metadesc == "" {
		metadesc = truncateText(stripHTML(script), 240)
	}
	if len([]rune(metadesc)) > 240 {
		metadesc = truncateText(metadesc, 240)
	}
	catid := atoiDefault(getenv("JOOMLA_WEB_STORY_CATEGORY_ID", "13"), 13)
	if catid <= 0 {
		catid = 13
	}
	payload := map[string]any{
		"title":     title,
		"catid":     catid,
		"state":     0,
		"access":    1,
		"language":  "*",
		"introtext": intro,
		"fulltext":  full,
		"metadesc":  metadesc,
		"featured":  false,
	}
	if authorID := strings.TrimSpace(toStr(reporter["joomla_author_id"])); authorID != "" {
		if n, err := strconv.Atoi(authorID); err == nil && n > 0 {
			payload["created_by"] = n
		}
	}
	if name := strings.TrimSpace(toStr(reporter["full_name"])); name != "" {
		payload["created_by_alias"] = name
	}

	j := newJoomlaClient()
	if j.username == "" {
		return "", fmt.Errorf("Joomla API is not configured")
	}
	body, status, err := j.request(ctx, http.MethodPost, "content/articles", nil, payload)
	if err != nil {
		return "", err
	}
	if status >= 300 {
		return "", fmt.Errorf("Joomla article create failed (%d): %s", status, strings.TrimSpace(string(body)))
	}
	articleID := joomlaArticleID(body)
	if articleID == "" {
		return "", fmt.Errorf("Joomla did not return an article id")
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if err := s.restPatch(ctx, "stories", "id=eq."+url.QueryEscape(storyID), map[string]any{
		"joomla_article_id":    articleID,
		"joomla_article_state": 0,
		"updated_at":           now,
	}); err != nil {
		return articleID, err
	}
	s.recordStoryAudit(ctx, "story", storyID, "joomla_draft_created", actorID, "", "", "Linked unpublished Joomla draft #"+articleID, map[string]any{
		"joomla_article_id":    articleID,
		"joomla_article_state": 0,
	})
	log.Printf("[story-joomla] created draft article=%s story=%s reporter=%s", articleID, storyID, toStr(story["reporter_id"]))
	return articleID, nil
}

func (s *server) handleCreateStoryJoomlaDraft(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isEditorRole(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor or admin role required"})
		return
	}
	storyID := strings.TrimSpace(r.URL.Query().Get("id"))
	if storyID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	articleID, err := s.createStoryJoomlaDraft(ctx, storyID, actorID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":              true,
		"joomlaArticleId":      articleID,
		"joomlaArticleState":   0,
		"joomlaArticleEditUrl": "/news/" + articleID,
	})
}

func (s *server) deleteJoomlaDraft(ctx context.Context, articleID string) error {
	articleID = strings.TrimSpace(articleID)
	if articleID == "" {
		return nil
	}
	j := newJoomlaClient()
	if j.username == "" {
		return fmt.Errorf("Joomla API is not configured")
	}
	body, status, err := j.request(ctx, http.MethodPatch, "content/articles/"+url.PathEscape(articleID), nil, map[string]any{"state": -2})
	if err != nil {
		return err
	}
	if status >= 300 {
		return fmt.Errorf("trash failed (%d): %s", status, strings.TrimSpace(string(body)))
	}
	body, status, err = j.request(ctx, http.MethodDelete, "content/articles/"+url.PathEscape(articleID), nil, nil)
	if err != nil {
		return err
	}
	if status >= 300 && status != http.StatusNotFound && status != http.StatusNoContent {
		return fmt.Errorf("delete failed (%d): %s", status, strings.TrimSpace(string(body)))
	}
	return nil
}
