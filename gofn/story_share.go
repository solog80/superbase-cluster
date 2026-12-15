package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

func (s *server) storyShareSecret() string {
	if secret := strings.TrimSpace(os.Getenv("STORY_SHARE_SECRET")); secret != "" {
		return secret
	}
	return s.serviceKey
}

func (s *server) storyPublicAPIBase() string {
	base := strings.TrimSuffix(getenv("PUBLIC_URL", "https://edge.solofx.net"), "/")
	return base + "/api/v1"
}

func (s *server) signStoryTokenPayload(payload string) (string, error) {
	secret := s.storyShareSecret()
	if secret == "" {
		return "", fmt.Errorf("share secret is not configured")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + sig, nil
}

func (s *server) verifyStoryTokenPayload(token string) (string, error) {
	secret := s.storyShareSecret()
	if secret == "" {
		return "", fmt.Errorf("share secret is not configured")
	}
	parts := strings.SplitN(strings.TrimSpace(token), ".", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid link")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("invalid link")
	}
	got, err := hex.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("invalid link")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(raw)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return "", fmt.Errorf("invalid link")
	}
	return string(raw), nil
}

func (s *server) createStoryShareToken(mediaID string, expires time.Time) (string, error) {
	return s.createStoryMediaAccessToken(mediaID, expires, true)
}

func (s *server) createStoryMediaAccessToken(mediaID string, expires time.Time, allowDownload bool) (string, error) {
	payload := mediaID + "|" + strconv.FormatInt(expires.Unix(), 10)
	if !allowDownload {
		payload += "|nodl"
	}
	return s.signStoryTokenPayload(payload)
}

func (s *server) verifyStoryShareToken(token string) (string, bool, error) {
	raw, err := s.verifyStoryTokenPayload(token)
	if err != nil {
		return "", false, fmt.Errorf("invalid share link")
	}
	fields := strings.Split(raw, "|")
	if len(fields) < 2 || len(fields) > 3 || fields[0] == "" || fields[0] == "u" {
		return "", false, fmt.Errorf("invalid share link")
	}
	expUnix, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || time.Now().Unix() > expUnix {
		return "", false, fmt.Errorf("this share link has expired")
	}
	allowDownload := true
	if len(fields) == 3 {
		switch fields[2] {
		case "nodl":
			allowDownload = false
		default:
			return "", false, fmt.Errorf("invalid share link")
		}
	}
	return fields[0], allowDownload, nil
}

func (s *server) createStoryUploadToken(uploadID, reporterID string, expires time.Time) (string, error) {
	payload := "u|" + uploadID + "|" + reporterID + "|" + strconv.FormatInt(expires.Unix(), 10)
	return s.signStoryTokenPayload(payload)
}

func (s *server) verifyStoryUploadToken(token, uploadID string) (string, error) {
	raw, err := s.verifyStoryTokenPayload(token)
	if err != nil {
		return "", fmt.Errorf("invalid upload token")
	}
	fields := strings.Split(raw, "|")
	if len(fields) != 4 || fields[0] != "u" || fields[1] == "" || fields[2] == "" {
		return "", fmt.Errorf("invalid upload token")
	}
	if fields[1] != uploadID {
		return "", fmt.Errorf("upload token does not match upload session")
	}
	expUnix, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil || time.Now().Unix() > expUnix {
		return "", fmt.Errorf("upload session token has expired")
	}
	return fields[2], nil
}

func (s *server) handleCreateStoryMediaShare(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	row, err := s.storyMediaRow(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if role == "reporter" && mediaReporterID(row) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your media"})
		return
	}
	if !isEditorRole(role) && role != "reporter" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}
	if toStr(row["status"]) != "ready" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "media is not ready"})
		return
	}
	if isEditorRole(role) {
		story, _ := row["stories"].(map[string]any)
		if !storyCanDownloadMedia(story, role) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "media sharing is locked until the story has an approved filing"})
			return
		}
	}
	ttlHours := getenvInt64("STORY_SHARE_TTL_HOURS", 168)
	if ttlHours < 1 || ttlHours > 720 {
		ttlHours = 168
	}
	expires := time.Now().UTC().Add(time.Duration(ttlHours) * time.Hour)
	token, err := s.createStoryShareToken(id, expires)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	base := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/")
	writeJSON(w, http.StatusOK, map[string]any{
		"url":       base + "/api/stories/share/" + url.PathEscape(token),
		"expiresAt": expires.Format(time.RFC3339),
	})
}

func (s *server) handleSignStoryMedia(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	row, err := s.storyMediaRow(ctx, id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
		return
	}
	if role == "reporter" && mediaReporterID(row) != actorID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not your media"})
		return
	}
	if !isEditorRole(role) && role != "reporter" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not allowed"})
		return
	}
	if toStr(row["status"]) != "ready" {
		writeJSON(w, http.StatusConflict, map[string]any{"error": "media is not ready"})
		return
	}
	wantDownload := strings.TrimSpace(r.URL.Query().Get("download")) == "1"
	canDownload := true
	if isEditorRole(role) {
		story, _ := row["stories"].(map[string]any)
		canDownload = storyCanDownloadMedia(story, role)
	}
	if wantDownload && !canDownload {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "media download is locked until the story has an approved filing"})
		return
	}
	expires := time.Now().UTC().Add(time.Hour)
	token, err := s.createStoryMediaAccessToken(id, expires, canDownload)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	directURL := s.storyPublicAPIBase() + "/getSharedStoryMedia?token=" + url.QueryEscape(token)
	if wantDownload {
		directURL += "&download=1"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"url":       directURL,
		"expiresAt": expires.Format(time.RFC3339),
	})
}

func (s *server) handleGetSharedStoryMedia(w http.ResponseWriter, r *http.Request) {
	mediaID, allowDownload, err := s.verifyStoryShareToken(strings.TrimSpace(r.URL.Query().Get("token")))
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": err.Error()})
		return
	}
	download := strings.TrimSpace(r.URL.Query().Get("download")) == "1"
	if download && !allowDownload {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "media download is locked until the story has an approved filing"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	row, err := s.storyMediaRow(ctx, mediaID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "media not found"})
		return
	}
	if toStr(row["status"]) != "ready" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "media not found"})
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=300")
	s.serveStoryMedia(w, r, row, download)
}
