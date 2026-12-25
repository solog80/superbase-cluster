package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ──────────────── USER MANAGEMENT WRITES (Supabase master, Firebase backup) ────────────────
// Mirrors functions/src/userManagement.js (createUser/updateUserRole/deleteUser) in the mesh.
// Firebase Auth stays the identity provider (create/role/delete), Supabase `users` is the data
// master, and Firestore mirrors the user doc. The read path (getUsersPaginated/searchUsers)
// lives in main.go.

const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

// firebaseAdminToken loads the service account and returns a cloud-platform
// access token + the Firebase project id.
func (s *server) firebaseAdminToken(ctx context.Context) (token, projectID string, err error) {
	sa, err := loadFCMSA()
	if err != nil {
		return "", "", err
	}
	if sa.ProjectID == "" {
		return "", "", fmt.Errorf("service account missing project_id")
	}
	tok, err := s.serviceAccountToken(ctx, sa, cloudPlatformScope)
	return tok, sa.ProjectID, err
}

// firebaseAuthRPC posts to the Firebase Auth admin API (identitytoolkit).
func (s *server) firebaseAuthRPC(ctx context.Context, token, projectID, method string, body any) (map[string]any, error) {
	u := "https://identitytoolkit.googleapis.com/v1/projects/" + url.PathEscape(projectID) + method
	payload, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("firebase auth %s: %d %s", method, resp.StatusCode, string(b))
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// firestoreSetUser mirrors a user doc to Firestore users/{uid}.
func (s *server) firestoreSetUser(ctx context.Context, token, projectID, uid string, fields map[string]any) error {
	doc := map[string]any{}
	for k, v := range fields {
		doc[k] = firestoreValue(v)
	}
	payload, _ := json.Marshal(map[string]any{"fields": doc})
	u := "https://firestore.googleapis.com/v1/projects/" + url.PathEscape(projectID) +
		"/databases/(default)/documents/users/" + url.PathEscape(uid)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("firestore set user %s: %d %s", uid, resp.StatusCode, string(b))
	}
	return nil
}

func (s *server) whatsAppUserPhone(ctx context.Context, uid string) string {
	if strings.TrimSpace(uid) == "" {
		return ""
	}
	body, _, err := s.doRest(ctx, "users", url.Values{
		"select": {"phone"},
		"id":     {"eq." + uid},
		"limit":  {"1"},
	})
	if err != nil {
		return ""
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
		return ""
	}
	return strings.TrimSpace(toStr(rows[0]["phone"]))
}

func (s *server) firestoreDeleteUser(ctx context.Context, token, projectID, uid string) error {
	u := "https://firestore.googleapis.com/v1/projects/" + url.PathEscape(projectID) +
		"/databases/(default)/documents/users/" + url.PathEscape(uid)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != 404 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return fmt.Errorf("firestore delete user %s: %d %s", uid, resp.StatusCode, string(b))
	}
	return nil
}

func firestoreValue(v any) map[string]any {
	switch t := v.(type) {
	case string:
		return map[string]any{"stringValue": t}
	case bool:
		return map[string]any{"booleanValue": t}
	case int:
		return map[string]any{"integerValue": fmt.Sprintf("%d", t)}
	case float64:
		return map[string]any{"doubleValue": t}
	case time.Time:
		return map[string]any{"timestampValue": t.UTC().Format(time.RFC3339)}
	case []string:
		values := make([]map[string]any, 0, len(t))
		for _, item := range t {
			values = append(values, map[string]any{"stringValue": item})
		}
		return map[string]any{"arrayValue": map[string]any{"values": values}}
	}
	return map[string]any{"nullValue": nil}
}

// allowedUserPageTags mirrors the page tags understood by the admin app's
// page-tag router. Roles stay unchanged; tags only narrow page views.
var allowedUserPageTags = map[string]bool{
	"all":             true,
	"dashboard":       true,
	"user-management": true,
	"email-accounts":  true,
	"news":            true,
	"pitches":         true,
	"stories":         true,
	"earnings":        true,
	"story-audit":     true,
	"library":         true,
	"reporters":       true,
	"payouts":         true,
	"appeals":         true,
	"chat":            true,
	"ondemand":        true,
	"broadcast":       true,
	"radio":           true,
	"radio-logs":      true,
	"tv":              true,
	"tv-logs":         true,
	"epg":             true,
	"analytics":       true,
	"events":          true,
	"hero-banners":    true,
	"monetization":    true,
	"ads":             true,
	"notifications":   true,
}

func normalizeUserPageTags(tags []string) ([]string, error) {
	if len(tags) > 32 {
		return nil, fmt.Errorf("too many tags")
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		if !allowedUserPageTags[t] {
			return nil, fmt.Errorf("invalid tag %q", raw)
		}
		if seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	if seen["all"] {
		return []string{"all"}, nil
	}
	return out, nil
}

func stringSliceFromAny(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if strings.TrimSpace(t) != "" {
			return []string{t}
		}
	}
	return nil
}

func userClaimsJSON(role string, tags []string) string {
	claims := map[string]any{"role": role}
	if len(tags) > 0 {
		claims["tags"] = tags
	}
	b, _ := json.Marshal(claims)
	return string(b)
}

// handleCreateUser mirrors createUser: creates the auth user, sets the role
// claim, upserts Supabase users and mirrors Firestore.
func (s *server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email          string   `json:"email"`
		Password       string   `json:"password"`
		Role           string   `json:"role"`
		Phone          string   `json:"phone"`
		WhatsAppAlerts *bool    `json:"whatsappAlerts"`
		Tags           []string `json:"tags"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body: " + err.Error()})
		return
	}
	if body.Email == "" || body.Password == "" || body.Role == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "email, password, and role are required"})
		return
	}
	if body.Role != "admin" && body.Role != "moderator" && body.Role != "editor" && body.Role != "reporter" && body.Role != "accounts" && body.Role != "viewer" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid role"})
		return
	}
	tags, err := normalizeUserPageTags(body.Tags)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if body.Role == "admin" && len(tags) == 0 {
		tags = []string{"all"}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	token, projectID, err := s.firebaseAdminToken(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	res, err := s.firebaseAuthRPC(ctx, token, projectID, "/accounts", map[string]any{
		"email": body.Email, "password": body.Password,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	uid, _ := res["localId"].(string)
	if uid == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "no localId from auth"})
		return
	}

	claims := userClaimsJSON(body.Role, tags)
	if _, err := s.firebaseAuthRPC(ctx, token, projectID, "/accounts:update", map[string]any{
		"localId": uid, "customAttributes": claims,
	}); err != nil {
		log.Printf("[createUser] set claims failed: %v", err)
	}

	userRow := map[string]any{
		"email": body.Email, "role": body.Role, "is_admin": body.Role == "admin", "tags": tags,
	}
	if phone, ok := normalizeWhatsAppPhone(body.Phone); ok {
		userRow["phone"] = phone
	} else if strings.TrimSpace(body.Phone) != "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid phone number"})
		return
	}
	if body.WhatsAppAlerts != nil {
		userRow["whatsapp_alerts"] = *body.WhatsAppAlerts
		if *body.WhatsAppAlerts {
			userRow["whatsapp_opted_out_at"] = nil
		}
	}
	_ = s.upsertSupabaseUserRow(ctx, uid, userRow)
	if body.WhatsAppAlerts != nil && *body.WhatsAppAlerts {
		if phone, ok := normalizeWhatsAppPhone(body.Phone); ok {
			s.queueWhatsAppContactCard("staff", uid, phone)
		}
	}
	if isStoryAuthorRole(body.Role) {
		if err := s.ensureReporterRow(ctx, uid, body.Email, body.Role); err != nil {
			log.Printf("[createUser] reporter profile failed: %v", err)
		}
	}
	if err := s.firestoreSetUser(ctx, token, projectID, uid, map[string]any{
		"email": body.Email, "role": body.Role, "isAdmin": body.Role == "admin", "tags": tags,
		"uid": uid, "createdAt": time.Now().UTC(),
	}); err != nil {
		log.Printf("[createUser] firestore mirror failed: %v", err)
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "uid": uid, "message": "User created"})
}

// handleUpdateUserRole mirrors updateUserRole.
func (s *server) handleUpdateUserRole(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID         string    `json:"userId"`
		NewRole        string    `json:"newRole"`
		Phone          *string   `json:"phone"`
		WhatsAppAlerts *bool     `json:"whatsappAlerts"`
		Tags           *[]string `json:"tags"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	if body.UserID == "" || body.NewRole == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "userId and newRole are required"})
		return
	}
	if body.NewRole != "admin" && body.NewRole != "moderator" && body.NewRole != "editor" && body.NewRole != "reporter" && body.NewRole != "accounts" && body.NewRole != "viewer" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid role"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	var tags []string
	if body.Tags != nil {
		var tagErr error
		tags, tagErr = normalizeUserPageTags(*body.Tags)
		if tagErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": tagErr.Error()})
			return
		}
	} else if raw, _, err := s.doRest(ctx, "users", url.Values{
		"select": {"tags"},
		"id":     {"eq." + url.QueryEscape(body.UserID)},
		"limit":  {"1"},
	}); err == nil {
		var rows []map[string]any
		if json.Unmarshal(raw, &rows) == nil && len(rows) > 0 {
			tags = stringSliceFromAny(rows[0]["tags"])
		}
	}
	if body.NewRole == "admin" && len(tags) == 0 {
		tags = []string{"all"}
	}

	token, projectID, err := s.firebaseAdminToken(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	claims := userClaimsJSON(body.NewRole, tags)
	if _, err := s.firebaseAuthRPC(ctx, token, projectID, "/accounts:update", map[string]any{
		"localId": body.UserID, "customAttributes": claims,
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	patch := map[string]any{
		"role": body.NewRole, "is_admin": body.NewRole == "admin", "tags": tags,
		"updated_at": time.Now().UTC().Format(time.RFC3339),
	}
	if body.Phone != nil {
		if phone, ok := normalizeWhatsAppPhone(*body.Phone); ok {
			patch["phone"] = phone
		} else if strings.TrimSpace(*body.Phone) == "" {
			patch["phone"] = nil
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid phone number"})
			return
		}
	}
	if body.WhatsAppAlerts != nil {
		patch["whatsapp_alerts"] = *body.WhatsAppAlerts
		if *body.WhatsAppAlerts {
			patch["whatsapp_opted_out_at"] = nil
		}
	}
	if err := s.restPatch(ctx, "users", "id=eq."+url.QueryEscape(body.UserID), patch); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	s.syncUserToIndexBestEffort(body.UserID)
	if body.WhatsAppAlerts != nil && *body.WhatsAppAlerts {
		phone := ""
		if body.Phone != nil {
			phone = *body.Phone
		} else {
			phone = s.whatsAppUserPhone(ctx, body.UserID)
		}
		s.queueWhatsAppContactCard("staff", body.UserID, phone)
	}
	if isStoryAuthorRole(body.NewRole) {
		if err := s.ensureReporterRow(ctx, body.UserID, "", body.NewRole); err != nil {
			log.Printf("[updateUserRole] reporter profile failed: %v", err)
		}
	}
	if err := s.firestoreSetUser(ctx, token, projectID, body.UserID, map[string]any{
		"role": body.NewRole, "isAdmin": body.NewRole == "admin", "tags": tags, "updatedAt": time.Now().UTC(),
	}); err != nil {
		log.Printf("[updateUserRole] firestore mirror failed: %v", err)
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Role updated"})
}

// handleDeleteUser mirrors deleteUser. Purges all matching UUIDs by userId and email.
func (s *server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID string `json:"userId"`
		Email  string `json:"email"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	if body.UserID == "" && body.Email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "userId or email is required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	token, projectID, err := s.firebaseAdminToken(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	uids := map[string]bool{}
	if body.UserID != "" {
		uids[body.UserID] = true
	}

	targetEmail := body.Email
	if targetEmail == "" && body.UserID != "" {
		raw, _, err := s.doRest(ctx, "users", url.Values{"select": {"email"}, "id": {"eq." + url.QueryEscape(body.UserID)}})
		if err == nil {
			var rows []struct {
				Email *string `json:"email"`
			}
			if json.Unmarshal(raw, &rows) == nil && len(rows) == 1 && rows[0].Email != nil {
				targetEmail = *rows[0].Email
			}
		}
	}

	if targetEmail != "" {
		raw, _, err := s.doRest(ctx, "users", url.Values{"select": {"id"}, "email": {"eq." + url.QueryEscape(targetEmail)}})
		if err == nil {
			var rows []struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(raw, &rows) == nil {
				for _, r := range rows {
					if r.ID != "" {
						uids[r.ID] = true
					}
				}
			}
		}
		_ = s.restDelete(ctx, "users", "email=eq."+url.QueryEscape(targetEmail))
	}

	for uid := range uids {
		_, _ = s.firebaseAuthRPC(ctx, token, projectID, "/accounts:delete", map[string]any{"localId": uid})
		_ = s.restDelete(ctx, "users", "id=eq."+url.QueryEscape(uid))
		_ = s.firestoreDeleteUser(ctx, token, projectID, uid)
		s.syncUserDeleteBestEffort(uid)
	}

	writeJSON(w, http.StatusOK, map[string]any{"success": true, "message": "User deleted"})
}

// upsertSupabaseUserRow inserts or patches a Supabase users row by id.
func (s *server) upsertSupabaseUserRow(ctx context.Context, uid string, data map[string]any) error {
	raw, _, err := s.doRest(ctx, "users", url.Values{"select": {"id"}, "id": {"eq." + url.QueryEscape(uid)}})
	if err != nil {
		return err
	}
	var existing []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &existing) == nil && len(existing) > 0 {
		if err := s.restPatch(ctx, "users", "id=eq."+url.QueryEscape(uid), data); err != nil {
			return err
		}
		s.syncUserToIndexBestEffort(uid)
		return nil
	}
	row := map[string]any{"id": uid}
	for k, v := range data {
		row[k] = v
	}
	row["created_at"] = time.Now().UTC().Format(time.RFC3339)
	row["updated_at"] = row["created_at"]
	if err := s.restPostRow(ctx, "users", row); err != nil {
		return err
	}
	s.syncUserToIndexBestEffort(uid)
	return nil
}

// ──────────────── INCREMENTAL SEARCH INDEX SYNC ────────────────
// The full indexer rebuilds saltmedia-users every 10 minutes. These helpers push
// a single user doc to OpenSearch right after an admin write so the change is
// searchable in ~1s instead of waiting for the next full rebuild. Best-effort:
// failures are logged and never block the write (the rebuild reconciles anyway).

const (
	osUsersIndex    = "saltmedia-users"
	userIndexFields = "id,name,email,user_name,profile_image_url,role,tags,is_admin,is_blocked,is_verified,is_anonymous,phone,whatsapp_alerts,whatsapp_opted_out_at,created_at,updated_at"
)

func (s *server) syncUserToIndexBestEffort(uid string) {
	if s.osClient == nil || strings.TrimSpace(uid) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.osUpsertUser(ctx, uid); err != nil {
			log.Printf("[os-sync] user %s upsert failed: %v", uid, err)
		}
	}()
}

func (s *server) syncUserDeleteBestEffort(uid string) {
	if s.osClient == nil || strings.TrimSpace(uid) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.osDeleteUser(ctx, uid); err != nil {
			log.Printf("[os-sync] user %s delete failed: %v", uid, err)
		}
	}()
}

// osUpsertUser reads the current row from the master and indexes it by id.
func (s *server) osUpsertUser(ctx context.Context, uid string) error {
	body, _, err := s.doRest(ctx, "users", url.Values{
		"select": {userIndexFields},
		"id":     {"eq." + url.QueryEscape(uid)},
		"limit":  {"1"},
	})
	if err != nil {
		return err
	}
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		return err
	}
	if len(rows) == 0 {
		// Row was removed; make sure a stale doc isn't left in the index.
		return s.osDeleteUser(ctx, uid)
	}
	payload, _ := json.Marshal(rows[0])
	u := fmt.Sprintf("%s/%s/_doc/%s", s.osURL, osUsersIndex, url.PathEscape(uid))
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth(s.osUser, s.osPass)
	resp, err := s.osClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("os index %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func (s *server) osDeleteUser(ctx context.Context, uid string) error {
	if s.osClient == nil {
		return nil
	}
	u := fmt.Sprintf("%s/%s/_doc/%s", s.osURL, osUsersIndex, url.PathEscape(uid))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(s.osUser, s.osPass)
	resp, err := s.osClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode != 404 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("os delete %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

// startUserIndexPoller keeps saltmedia-users fresh for writes that bypass this
// service (mobile app profile mirror / signups write straight to Supabase via
// PostgREST). It polls the master for rows whose updated_at advanced past a
// watermark and bulk-upserts them. The 10-minute full rebuild stays as the
// reconciliation/delete backstop. Interval via USER_INDEX_POLL_SECONDS.
func (s *server) startUserIndexPoller(ctx context.Context) {
	if s.osClient == nil {
		return
	}
	interval := 20 * time.Second
	if n, err := strconv.Atoi(os.Getenv("USER_INDEX_POLL_SECONDS")); err == nil && n >= 5 {
		interval = time.Duration(n) * time.Second
	}
	// Start slightly in the past so writes during a restart aren't missed.
	watermark := time.Now().UTC().Add(-10 * time.Minute)
	delWatermark := time.Now().UTC().Add(-15 * time.Minute)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if wm, n, err := s.pollUsersSince(ctx, watermark); err != nil {
					log.Printf("[user-index-poll] upsert: %v", err)
				} else {
					if wm.After(watermark) {
						watermark = wm
					}
					if n > 0 {
						log.Printf("[user-index-poll] indexed %d changed user(s)", n)
					}
				}
				if dwm, n, err := s.pollUserDeletions(ctx, delWatermark); err != nil {
					log.Printf("[user-index-poll] delete: %v", err)
				} else {
					if dwm.After(delWatermark) {
						delWatermark = dwm
					}
					if n > 0 {
						log.Printf("[user-index-poll] removed %d deleted user(s)", n)
					}
				}
			}
		}
	}()
}

// pollUsersSince fetches (a few pages of) users changed since `since`, bulk
// upserts them into OpenSearch, and returns the newest timestamp + total rows.
// A 60s overlap makes it resilient to equal-timestamp page boundaries and
// client clock skew (re-indexing a doc by id is idempotent).
func (s *server) pollUsersSince(ctx context.Context, since time.Time) (time.Time, int, error) {
	cursor := since
	total := 0
	const pageSize = 500
	overlap := 60 * time.Second
	for page := 0; page < 5; page++ {
		queryFrom := cursor.Add(-overlap).UTC().Format(time.RFC3339Nano)
		body, _, err := s.doRest(ctx, "users", url.Values{
			"select":     {userIndexFields},
			"updated_at": {"gt." + queryFrom},
			"order":      {"updated_at.asc"},
			"limit":      {strconv.Itoa(pageSize)},
		})
		if err != nil {
			return cursor, total, err
		}
		var rows []map[string]any
		if err := json.Unmarshal(body, &rows); err != nil {
			return cursor, total, err
		}
		if len(rows) == 0 {
			break
		}
		if err := s.osBulkIndexUsers(ctx, rows); err != nil {
			return cursor, total, err
		}
		total += len(rows)
		next := cursor
		for _, r := range rows {
			if ts, ok := r["updated_at"].(string); ok {
				if t, e := time.Parse(time.RFC3339Nano, ts); e == nil && t.After(next) {
					next = t
				}
			}
		}
		if !next.After(cursor) || len(rows) < pageSize {
			if next.After(cursor) {
				cursor = next
			}
			break
		}
		cursor = next
	}
	// Clamp to now so a client-supplied future timestamp can't stall the cursor.
	if now := time.Now().UTC(); cursor.After(now) {
		cursor = now
	}
	return cursor, total, nil
}

func (s *server) osBulkIndexUsers(ctx context.Context, rows []map[string]any) error {
	if s.osClient == nil || len(rows) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, r := range rows {
		id := strings.TrimSpace(fmt.Sprint(r["id"]))
		if id == "" || id == "<nil>" {
			continue
		}
		doc, _ := json.Marshal(r)
		fmt.Fprintf(&buf, `{"index":{"_index":%q,"_id":%q}}`+"\n", osUsersIndex, id)
		buf.Write(doc)
		buf.WriteByte('\n')
	}
	if buf.Len() == 0 {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.osURL+"/_bulk", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.SetBasicAuth(s.osUser, s.osPass)
	resp, err := s.osClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("os bulk %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

// pollUserDeletions removes docs for users deleted from the master. It reads the
// user_search_tombstones table (filled by a DB trigger on users DELETE, see
// migration 043) and bulk-deletes the matching ids from OpenSearch. Needed
// because app self-deletes hit Supabase directly and never call this service.
func (s *server) pollUserDeletions(ctx context.Context, since time.Time) (time.Time, int, error) {
	cursor := since
	total := 0
	const pageSize = 500
	overlap := 60 * time.Second
	for page := 0; page < 5; page++ {
		queryFrom := cursor.Add(-overlap).UTC().Format(time.RFC3339Nano)
		body, _, err := s.doRest(ctx, "user_search_tombstones", url.Values{
			"select":     {"id,deleted_at"},
			"deleted_at": {"gt." + queryFrom},
			"order":      {"deleted_at.asc"},
			"limit":      {strconv.Itoa(pageSize)},
		})
		if err != nil {
			return cursor, total, err
		}
		var rows []struct {
			ID        string `json:"id"`
			DeletedAt string `json:"deleted_at"`
		}
		if err := json.Unmarshal(body, &rows); err != nil {
			return cursor, total, err
		}
		if len(rows) == 0 {
			break
		}
		ids := make([]string, 0, len(rows))
		next := cursor
		for _, r := range rows {
			if strings.TrimSpace(r.ID) != "" {
				ids = append(ids, r.ID)
			}
			if t, e := time.Parse(time.RFC3339Nano, r.DeletedAt); e == nil && t.After(next) {
				next = t
			}
		}
		if err := s.osBulkDeleteUsers(ctx, ids); err != nil {
			return cursor, total, err
		}
		total += len(ids)
		if !next.After(cursor) || len(rows) < pageSize {
			if next.After(cursor) {
				cursor = next
			}
			break
		}
		cursor = next
	}
	if now := time.Now().UTC(); cursor.After(now) {
		cursor = now
	}
	// Prune tombstones we'll never need again (kept 1h; poll window is 15m).
	_ = s.restDelete(ctx, "user_search_tombstones",
		"deleted_at=lt."+url.QueryEscape(time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)))
	return cursor, total, nil
}

func (s *server) osBulkDeleteUsers(ctx context.Context, ids []string) error {
	if s.osClient == nil || len(ids) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			continue
		}
		fmt.Fprintf(&buf, `{"delete":{"_index":%q,"_id":%q}}`+"\n", osUsersIndex, id)
	}
	if buf.Len() == 0 {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.osURL+"/_bulk", &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.SetBasicAuth(s.osUser, s.osPass)
	resp, err := s.osClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("os bulk delete %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (s *server) handleRegisterGoogleUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UID      string `json:"uid"`
		Email    string `json:"email"`
		Name     string `json:"name"`
		PhotoURL string `json:"photoUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.UID = strings.TrimSpace(in.UID)
	in.Email = strings.TrimSpace(strings.ToLower(in.Email))
	if in.UID == "" || in.Email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "uid and email are required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	body, _, err := s.doRest(ctx, "users", url.Values{
		"select": {"id,email,name,role"},
		"id":     {"eq." + in.UID},
		"limit":  {"1"},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if len(rows) > 0 {
		role := strings.TrimSpace(toStr(rows[0]["role"]))
		if role == "" {
			role = "viewer"
			_ = s.restPatch(ctx, "users", "id=eq."+url.QueryEscape(in.UID), map[string]any{"role": role, "updated_at": time.Now().UTC().Format(time.RFC3339)})
		}
		writeJSON(w, http.StatusOK, map[string]any{"role": role, "created": false})
		return
	}

	now := time.Now().UTC().Format(time.RFC3339)
	row := map[string]any{
		"id":          in.UID,
		"email":       in.Email,
		"name":        strings.TrimSpace(in.Name),
		"role":        "viewer",
		"is_admin":    false,
		"is_verified": true,
		"created_at":  now,
		"updated_at":  now,
	}
	if strings.TrimSpace(in.PhotoURL) != "" {
		row["profile_image_url"] = strings.TrimSpace(in.PhotoURL)
	}
	if err := s.restPostRow(ctx, "users", row); err != nil {
		// A concurrent request may have inserted the user; check once more.
		if b, _, e := s.doRest(ctx, "users", url.Values{"select": {"role"}, "id": {"eq." + in.UID}, "limit": {"1"}}); e == nil {
			var existing []map[string]any
			if json.Unmarshal(b, &existing) == nil && len(existing) > 0 {
				writeJSON(w, http.StatusOK, map[string]any{"role": toStr(existing[0]["role"]), "created": false})
				return
			}
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	s.syncUserToIndexBestEffort(in.UID)
	writeJSON(w, http.StatusCreated, map[string]any{"role": "viewer", "created": true})
}
