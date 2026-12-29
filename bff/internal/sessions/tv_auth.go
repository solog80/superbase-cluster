package sessions

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"regexp"
	"strings"
	"time"

	"salt-bff/internal/auth"
)

//go:embed tv_login.html
var tvLoginHTMLTemplate string

const (
	tvSessionTTL   = 10 * time.Minute
	tvPollInterval = 2 * time.Second
	tvCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	tvCodeLength   = 8
)

var nonAlphaNumRe = regexp.MustCompile(`[^A-Z0-9]`)

// AuthError maps domain failures to exact Dart BFF HTTP status + error code JSON.
type AuthError struct {
	Code       string
	Message    string
	StatusCode int
}

func (e *AuthError) Error() string { return e.Code + ": " + e.Message }

// TVAuth implements the TV QR/code device-authorization flow.
type TVAuth struct {
	store      *Store
	sa         *auth.ServiceAccount
	publicBase string
}

func NewTVAuth(store *Store, sa *auth.ServiceAccount, publicBase string) *TVAuth {
	return &TVAuth{
		store:      store,
		sa:         sa,
		publicBase: strings.TrimRight(publicBase, "/"),
	}
}

func BuildTVLoginHTML(apiKey, projectID, authDomain, appID string) string {
	r := strings.NewReplacer(
		"__API_KEY__", apiKey,
		"__PROJECT_ID__", projectID,
		"__AUTH_DOMAIN__", authDomain,
		"__APP_ID__", appID,
	)
	return r.Replace(tvLoginHTMLTemplate)
}

func (t *TVAuth) Start(ctx context.Context, deviceName string) (map[string]any, error) {
	code, err := newTVCode()
	if err != nil {
		return nil, &AuthError{Code: "server_error", Message: "Could not generate code", StatusCode: http.StatusInternalServerError}
	}
	secret, err := newRandomToken(32)
	if err != nil {
		return nil, &AuthError{Code: "server_error", Message: "Could not generate secret", StatusCode: http.StatusInternalServerError}
	}

	now := time.Now().UTC()
	expiresAt := now.Add(tvSessionTTL)
	session := map[string]any{
		"status":    "pending",
		"createdAt": now.Format(time.RFC3339Nano),
		"expiresAt": expiresAt.Format(time.RFC3339Nano),
	}
	if trimmed := strings.TrimSpace(deviceName); trimmed != "" {
		session["deviceName"] = trimmed
	}

	raw, _ := json.Marshal(session)
	sessionKey := "tvlogin:session:" + secret
	codeKey := "tvlogin:code:" + code
	if err := t.store.Set(ctx, sessionKey, string(raw), tvSessionTTL); err != nil {
		return nil, &AuthError{Code: "storage_unavailable", Message: "Session storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}
	if err := t.store.Set(ctx, codeKey, secret, tvSessionTTL); err != nil {
		t.store.Delete(ctx, sessionKey)
		return nil, &AuthError{Code: "storage_unavailable", Message: "Session storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}

	return map[string]any{
		"success":         true,
		"deviceSecret":    secret,
		"userCode":        displayTVCode(code),
		"verificationUrl": t.publicBase + "/tv-login?code=" + code,
		"expiresIn":       int(tvSessionTTL.Seconds()),
		"pollInterval":    int(tvPollInterval.Seconds()),
	}, nil
}

func (t *TVAuth) Poll(ctx context.Context, deviceSecret string) (map[string]any, error) {
	secret := strings.TrimSpace(deviceSecret)
	if secret == "" {
		return nil, &AuthError{Code: "missing_secret", Message: "Missing device secret", StatusCode: http.StatusBadRequest}
	}
	key := "tvlogin:session:" + secret
	raw, ok, err := t.store.Get(ctx, key)
	if err != nil {
		return nil, &AuthError{Code: "storage_unavailable", Message: "Session storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}
	if !ok {
		return nil, &AuthError{Code: "expired", Message: "This code has expired", StatusCode: http.StatusBadRequest}
	}

	var session map[string]any
	if err := json.Unmarshal([]byte(raw), &session); err != nil || isSessionExpired(session) {
		t.store.Delete(ctx, key)
		return nil, &AuthError{Code: "expired", Message: "This code has expired", StatusCode: http.StatusBadRequest}
	}

	status, _ := session["status"].(string)
	if status != "approved" {
		return map[string]any{
			"success":   true,
			"status":    "pending",
			"expiresAt": session["expiresAt"],
		}, nil
	}

	if t.sa == nil {
		return nil, &AuthError{
			Code:       "not_configured",
			Message:    "TV sign-in is not configured on the server",
			StatusCode: http.StatusServiceUnavailable,
		}
	}

	uid, _ := session["uid"].(string)
	if uid == "" {
		return nil, &AuthError{Code: "invalid_session", Message: "Invalid session", StatusCode: http.StatusBadRequest}
	}
	customToken, err := t.sa.MintCustomToken(uid)
	if err != nil {
		return nil, &AuthError{Code: "server_error", Message: "Could not mint token", StatusCode: http.StatusInternalServerError}
	}

	return map[string]any{
		"success":     true,
		"status":      "approved",
		"customToken": customToken,
		"expiresAt":   session["expiresAt"],
	}, nil
}

func (t *TVAuth) Approve(ctx context.Context, code, uid, email string) error {
	if strings.TrimSpace(uid) == "" {
		return &AuthError{Code: "unauthorized", Message: "Not signed in", StatusCode: http.StatusUnauthorized}
	}
	normalized := normalizeTVCode(code)
	if len(normalized) != tvCodeLength {
		return &AuthError{Code: "invalid_code", Message: "Enter the code shown on your TV", StatusCode: http.StatusBadRequest}
	}

	codeKey := "tvlogin:code:" + normalized
	secret, ok, err := t.store.Get(ctx, codeKey)
	if err != nil {
		return &AuthError{Code: "storage_unavailable", Message: "Session storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}
	if !ok || strings.TrimSpace(secret) == "" {
		return &AuthError{Code: "invalid_code", Message: "That code is invalid or has expired", StatusCode: http.StatusBadRequest}
	}

	sessionKey := "tvlogin:session:" + strings.TrimSpace(secret)
	raw, ok, err := t.store.Get(ctx, sessionKey)
	if err != nil {
		return &AuthError{Code: "storage_unavailable", Message: "Session storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}
	var session map[string]any
	if !ok || json.Unmarshal([]byte(raw), &session) != nil || isSessionExpired(session) {
		t.store.Delete(ctx, codeKey)
		t.store.Delete(ctx, sessionKey)
		return &AuthError{Code: "invalid_code", Message: "That code is invalid or has expired", StatusCode: http.StatusBadRequest}
	}

	existingUID, _ := session["uid"].(string)
	if status, _ := session["status"].(string); status == "approved" && existingUID != "" && existingUID != uid {
		return &AuthError{Code: "already_approved", Message: "This code has already been used", StatusCode: http.StatusConflict}
	}

	session["status"] = "approved"
	session["uid"] = uid
	session["approvedAt"] = time.Now().UTC().Format(time.RFC3339Nano)
	if trimmedEmail := strings.TrimSpace(email); trimmedEmail != "" {
		session["email"] = trimmedEmail
	}
	updated, _ := json.Marshal(session)
	if err := t.store.Set(ctx, sessionKey, string(updated), tvSessionTTL); err != nil {
		return &AuthError{Code: "storage_unavailable", Message: "Session storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}
	return nil
}

func newTVCode() (string, error) {
	max := big.NewInt(int64(len(tvCodeAlphabet)))
	var b strings.Builder
	b.Grow(tvCodeLength)
	for range tvCodeLength {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(tvCodeAlphabet[n.Int64()])
	}
	return b.String(), nil
}

func newRandomToken(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func normalizeTVCode(code string) string {
	return nonAlphaNumRe.ReplaceAllString(strings.ToUpper(code), "")
}

func displayTVCode(code string) string {
	if len(code) <= 4 {
		return code
	}
	return code[:4] + "-" + code[4:]
}

func isSessionExpired(session map[string]any) bool {
	raw, _ := session["expiresAt"].(string)
	if raw == "" {
		return true
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			return time.Now().UTC().After(t)
		}
	}
	return true
}
