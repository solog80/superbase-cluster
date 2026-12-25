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
	"strings"
	"time"
)

type reporterInviteInput struct {
	Email                  string   `json:"email"`
	FullName               string   `json:"fullName"`
	Phone                  string   `json:"phone"`
	EmployeeCode           string   `json:"employeeCode"`
	DefaultTVWeight        *float64 `json:"defaultTvWeight"`
	DefaultRadioWeight     *float64 `json:"defaultRadioWeight"`
	DefaultWebsiteWeight   *float64 `json:"defaultWebsiteWeight"`
	DefaultSocialWeight    *float64 `json:"defaultSocialWeight"`
	DefaultLiveTVWeight    *float64 `json:"defaultLiveTvWeight"`
	DefaultLiveRadioWeight *float64 `json:"defaultLiveRadioWeight"`
	PlanID                 string   `json:"planId"`
	IsReporter             *bool    `json:"isReporter"`
	JoomlaAuthorID         string   `json:"joomlaAuthorId"`
	JoomlaAuthorName       string   `json:"joomlaAuthorName"`
	WhatsAppAlerts         *bool    `json:"whatsappAlerts"`
	Role                   string   `json:"role"`
}

func inviteWeight(v *float64, fallback float64) float64 {
	if v == nil || *v < 0 {
		return fallback
	}
	return *v
}

func (s *server) handleCreateReporterInvite(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin role required"})
		return
	}
	var in reporterInviteInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.Email = strings.TrimSpace(strings.ToLower(in.Email))
	in.FullName = strings.TrimSpace(in.FullName)
	in.PlanID = strings.TrimSpace(in.PlanID)
	phoneNormalized, phoneOK := normalizeWhatsAppPhone(in.Phone)
	if in.Email != "" && !validEmail(in.Email) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid email is required (or leave it empty and provide a WhatsApp phone number)"})
		return
	}
	if in.Email == "" && !phoneOK {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "provide an email or a valid WhatsApp phone number"})
		return
	}
	if phoneOK {
		in.Phone = phoneNormalized
	}
	if in.FullName == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "full name is required"})
		return
	}
	inviteRole := strings.ToLower(strings.TrimSpace(in.Role))
	if inviteRole == "" {
		inviteRole = "reporter"
	}
	if inviteRole != "reporter" && inviteRole != "editor" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "role must be reporter or editor"})
		return
	}
	token, err := randomHex(32)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	expires := time.Now().UTC().Add(7 * 24 * time.Hour)
	isReporter := inviteRole == "reporter"
	if in.IsReporter != nil && inviteRole == "reporter" {
		isReporter = *in.IsReporter
	}
	whatsAppAlerts := false
	if in.WhatsAppAlerts != nil {
		whatsAppAlerts = *in.WhatsAppAlerts
	}
	row := map[string]any{
		"id":                        newUUID(),
		"email":                     nullIfEmpty(in.Email),
		"token":                     token,
		"full_name":                 in.FullName,
		"phone":                     strings.TrimSpace(in.Phone),
		"whatsapp_alerts":           whatsAppAlerts,
		"employee_code":             nullIfEmpty(strings.TrimSpace(in.EmployeeCode)),
		"default_tv_weight":         inviteWeight(in.DefaultTVWeight, 1.0),
		"default_radio_weight":      inviteWeight(in.DefaultRadioWeight, 0.75),
		"default_website_weight":    inviteWeight(in.DefaultWebsiteWeight, 0.5),
		"default_social_weight":     inviteWeight(in.DefaultSocialWeight, 0.25),
		"default_live_tv_weight":    inviteWeight(in.DefaultLiveTVWeight, 1.0),
		"default_live_radio_weight": inviteWeight(in.DefaultLiveRadioWeight, 0.75),
		"is_reporter":               isReporter,
		"role":                      inviteRole,
		"invited_by":                actorID,
		"expires_at":                expires.Format(time.RFC3339),
		"joomla_author_id":          nullIfEmpty(strings.TrimSpace(in.JoomlaAuthorID)),
		"joomla_author_name":        nullIfEmpty(strings.TrimSpace(in.JoomlaAuthorName)),
	}
	if in.PlanID != "" {
		row["plan_id"] = in.PlanID
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	if err := s.restPostRow(ctx, "reporter_invitations", row); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	base := strings.TrimSuffix(getenv("STORIES_APP_URL", "https://admin.saltmedia.ug"), "/")
	link := base + "/invite?token=" + url.QueryEscape(token)
	emailSent := false
	if in.Email == "" {
		log.Printf("[reporter-invite] phone-only invite link generated for %s", maskPhone(in.Phone))
	} else if s.mail == nil {
		log.Printf("[reporter-invite] SMTP not configured; link generated for %s", in.Email)
	} else {
		roleLabel := "reporter"
		roleArticle := "a"
		if inviteRole == "editor" {
			roleLabel = "editor"
			roleArticle = "an"
		}
		subject := "You're invited to Salt Media Story Desk as " + roleArticle + " " + roleLabel
		text := fmt.Sprintf("Hi %s,\n\nYou have been invited to join Salt Media's Story Desk as %s %s.\n\nSign in with Google using this email address (%s) to accept the invite:\n%s\n\nThe invite expires on %s.\n", in.FullName, roleArticle, roleLabel, in.Email, link, expires.In(eastAfrica).Format("2 Jan 2006"))
		content := fmt.Sprintf(`<p>Hi %s,</p><p>You have been invited to join Salt Media's Story Desk as an <strong>%s</strong>.</p><p>Sign in with <strong>Google</strong> using this email address (<strong>%s</strong>) to accept the invite.</p><p><a href="%s" style="display:inline-block;background:#3f51b5;color:#fff;padding:10px 16px;border-radius:6px;text-decoration:none;">Accept invite</a></p><p style="color:#6b7280;font-size:12px;">This invite expires on %s. If the button does not work, open %s</p>`, html.EscapeString(in.FullName), html.EscapeString(roleLabel), html.EscapeString(in.Email), html.EscapeString(link), expires.In(eastAfrica).Format("2 Jan 2006"), html.EscapeString(link))
		htmlBody := renderEmailHTML(subject, subject, content)
		if err := s.mail.send(in.Email, subject, text, htmlBody); err != nil {
			log.Printf("[reporter-invite] send failed to=%s: %v", in.Email, err)
		} else {
			emailSent = true
		}
	}
	whatsAppQueued := false
	if phone, ok := normalizeWhatsAppPhone(in.Phone); ok {
		whatsAppQueued = true
		s.queueReporterInviteWhatsApp(
			toStr(row["id"]),
			in.FullName,
			phone,
			link,
			expires.In(eastAfrica).Format("2 Jan 2006"),
			inviteRole,
		)
	}
	log.Printf("[reporter-invite] created id=%s email=%s phone=%s email_sent=%v", row["id"], in.Email, maskPhone(in.Phone), emailSent)
	writeJSON(w, http.StatusCreated, map[string]any{
		"success":        true,
		"invitationId":   row["id"],
		"inviteLink":     link,
		"expiresAt":      expires.Format(time.RFC3339),
		"emailSent":      emailSent,
		"whatsappQueued": whatsAppQueued,
		"role":           inviteRole,
	})
}

func (s *server) handleValidateReporterInvite(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "token is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "reporter_invitations", url.Values{
		"select": {"id,email,full_name,expires_at,claimed_at"},
		"token":  {"eq." + token},
		"limit":  {"1"},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if len(rows) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "invite not found"})
		return
	}
	inv := rows[0]
	if toStr(inv["claimed_at"]) != "" {
		writeJSON(w, http.StatusGone, map[string]any{"error": "this invite has already been used"})
		return
	}
	exp, parseErr := time.Parse(time.RFC3339, toStr(inv["expires_at"]))
	if parseErr == nil && time.Now().After(exp) {
		writeJSON(w, http.StatusGone, map[string]any{"error": "this invite has expired"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"fullName":  toStr(inv["full_name"]),
		"email":     toStr(inv["email"]),
		"role":      inviteRole(inv),
		"expiresAt": toStr(inv["expires_at"]),
	})
}

func toBoolValue(v any) bool {
	b, _ := v.(bool)
	return b
}

func inviteRole(inv map[string]any) string {
	role := strings.ToLower(strings.TrimSpace(toStr(inv["role"])))
	if role == "editor" {
		return "editor"
	}
	return "reporter"
}

func (s *server) handleClaimReporterInvite(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Token    string `json:"token"`
		UID      string `json:"uid"`
		Email    string `json:"email"`
		PhotoURL string `json:"photoUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	in.Token = strings.TrimSpace(in.Token)
	in.UID = strings.TrimSpace(in.UID)
	in.Email = strings.TrimSpace(strings.ToLower(in.Email))
	if in.Token == "" || in.UID == "" || in.Email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "token, uid and email are required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "reporter_invitations", url.Values{
		"select": {"*"},
		"token":  {"eq." + in.Token},
		"limit":  {"1"},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if len(rows) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "invite not found"})
		return
	}
	inv := rows[0]
	if toStr(inv["claimed_at"]) != "" {
		writeJSON(w, http.StatusGone, map[string]any{"error": "this invite has already been used"})
		return
	}
	exp, parseErr := time.Parse(time.RFC3339, toStr(inv["expires_at"]))
	if parseErr == nil && time.Now().After(exp) {
		writeJSON(w, http.StatusGone, map[string]any{"error": "this invite has expired"})
		return
	}
	if invitedEmail := strings.TrimSpace(toStr(inv["email"])); invitedEmail != "" && !strings.EqualFold(invitedEmail, in.Email) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "sign in with the Google account matching the invited email address"})
		return
	}
	inviteRole := inviteRole(inv)

	// Do not silently downgrade an existing staff account.
	if ub, _, err := s.doRest(ctx, "users", url.Values{"select": {"role"}, "id": {"eq." + in.UID}, "limit": {"1"}}); err == nil {
		var users []map[string]any
		_ = json.Unmarshal(ub, &users)
		if len(users) > 0 {
			switch toStr(users[0]["role"]) {
			case "admin", "editor", "moderator", "accounts":
				writeJSON(w, http.StatusConflict, map[string]any{"error": "this Google account already belongs to staff; ask an admin to add a reporter profile instead"})
				return
			}
		}
	}

	token, projectID, err := s.firebaseAdminToken(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "could not set the " + inviteRole + " role: " + err.Error()})
		return
	}
	if _, err := s.firebaseAuthRPC(ctx, token, projectID, "/accounts:update", map[string]any{
		"localId":          in.UID,
		"customAttributes": fmt.Sprintf(`{"role":"%s"}`, inviteRole),
	}); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "could not set the " + inviteRole + " role: " + err.Error()})
		return
	}
	userPatch := map[string]any{
		"email":    in.Email,
		"name":     toStr(inv["full_name"]),
		"role":     inviteRole,
		"is_admin": false,
	}
	if phone, ok := normalizeWhatsAppPhone(toStr(inv["phone"])); ok {
		userPatch["phone"] = phone
	}
	if alerts, _ := inv["whatsapp_alerts"].(bool); alerts {
		userPatch["whatsapp_alerts"] = true
		userPatch["whatsapp_opted_out_at"] = nil
	} else if _, has := inv["whatsapp_alerts"]; has {
		userPatch["whatsapp_alerts"] = false
	}
	if strings.TrimSpace(in.PhotoURL) != "" {
		userPatch["profile_image_url"] = strings.TrimSpace(in.PhotoURL)
	}
	if err := s.upsertSupabaseUserRow(ctx, in.UID, userPatch); err != nil {
		log.Printf("[reporter-invite] claim user sync failed uid=%s email=%s: %v", in.UID, in.Email, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "could not update user profile: " + err.Error()})
		return
	}

	if err := s.ensureReporterRow(ctx, in.UID, in.Email, inviteRole); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "could not create reporter profile: " + err.Error()})
		return
	}
	reporterPhone := toStr(inv["phone"])
	if normalized, ok := normalizeWhatsAppPhone(reporterPhone); ok {
		reporterPhone = normalized
	}
	reporterPatch := map[string]any{
		"full_name":                 toStr(inv["full_name"]),
		"email":                     in.Email,
		"phone":                     reporterPhone,
		"employee_code":             nilOrJSON(inv["employee_code"]),
		"default_tv_weight":         toFloat(inv["default_tv_weight"]),
		"default_radio_weight":      toFloat(inv["default_radio_weight"]),
		"default_website_weight":    toFloat(inv["default_website_weight"]),
		"default_social_weight":     toFloat(inv["default_social_weight"]),
		"default_live_tv_weight":    toFloat(inv["default_live_tv_weight"]),
		"default_live_radio_weight": toFloat(inv["default_live_radio_weight"]),
		"is_reporter":               inviteRole == "reporter" && toBoolValue(inv["is_reporter"]),
		"whatsapp_alerts":           inv["whatsapp_alerts"],
		"active":                    true,
		"joomla_author_id":          nilOrJSON(inv["joomla_author_id"]),
		"joomla_author_name":        nilOrJSON(inv["joomla_author_name"]),
	}
	if alerts, _ := inv["whatsapp_alerts"].(bool); alerts {
		reporterPatch["whatsapp_opted_out_at"] = nil
	}
	if pid := toStr(inv["plan_id"]); pid != "" {
		reporterPatch["plan_id"] = pid
	}
	if err := s.restPatch(ctx, "reporters", "id=eq."+url.QueryEscape(in.UID), reporterPatch); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "could not update reporter profile: " + err.Error()})
		return
	}
	if alerts, _ := inv["whatsapp_alerts"].(bool); alerts {
		s.queueWhatsAppContactCard("reporter", in.UID, toStr(inv["phone"]))
	}
	invitePatch := map[string]any{
		"claimed_at":  time.Now().UTC().Format(time.RFC3339),
		"claimed_uid": in.UID,
	}
	if strings.TrimSpace(toStr(inv["email"])) == "" {
		invitePatch["email"] = in.Email
	}
	if err := s.restPatch(ctx, "reporter_invitations", "id=eq."+url.QueryEscape(toStr(inv["id"])), invitePatch); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "could not mark invite used: " + err.Error()})
		return
	}
	log.Printf("[reporter-invite] claimed id=%s uid=%s email=%s", inv["id"], in.UID, in.Email)
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "role": inviteRole})
}
