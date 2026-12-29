package sessions

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"salt-bff/internal/auth"
)

const (
	otpCodeTTL              = 10 * time.Minute
	otpRequestThrottle      = 30 * time.Second
	otpMaxAttempts          = 5
	otpMaxIPRequestsPerHour = 20
)

var nonDigitsRe = regexp.MustCompile(`[^0-9]`)

// EmailOTP implements email one-time-code sign-in via the Go mesh SMTP relay
// and Firebase Admin custom-token minting.
type EmailOTP struct {
	store      *Store
	sa         *auth.ServiceAccount
	httpClient *http.Client
	goAPIURL   string
	relayKey   string
}

func NewEmailOTP(store *Store, sa *auth.ServiceAccount, client *http.Client, goAPIURL, relayKey string) *EmailOTP {
	return &EmailOTP{
		store:      store,
		sa:         sa,
		httpClient: client,
		goAPIURL:   strings.TrimRight(goAPIURL, "/"),
		relayKey:   strings.TrimSpace(relayKey),
	}
}

func (e *EmailOTP) RequestCode(ctx context.Context, email, ip string) error {
	addr := strings.ToLower(strings.TrimSpace(email))
	if !looksLikeEmail(addr) {
		return &AuthError{Code: "invalid_email", Message: "Enter a valid email", StatusCode: http.StatusBadRequest}
	}
	if e.sa == nil || e.relayKey == "" {
		return &AuthError{Code: "not_configured", Message: "Email sign-in is not configured on the server", StatusCode: http.StatusServiceUnavailable}
	}

	emailRLKey := otpKey("authotp:rl", addr)
	if _, exists, err := e.store.Get(ctx, emailRLKey); err != nil {
		return &AuthError{Code: "storage_unavailable", Message: "Temporary sign-in storage unavailable", StatusCode: http.StatusServiceUnavailable}
	} else if exists {
		return &AuthError{Code: "too_many_requests", Message: "Please wait a moment before requesting another code", StatusCode: http.StatusTooManyRequests}
	}

	if ip != "" && ip != "unknown" {
		ipKey := otpKey("authotp:ipl", ip)
		rawCount, _, err := e.store.Get(ctx, ipKey)
		if err != nil {
			return &AuthError{Code: "storage_unavailable", Message: "Temporary sign-in storage unavailable", StatusCode: http.StatusServiceUnavailable}
		}
		count, _ := strconv.Atoi(rawCount)
		if count >= otpMaxIPRequestsPerHour {
			return &AuthError{Code: "too_many_requests", Message: "Too many requests. Try again later.", StatusCode: http.StatusTooManyRequests}
		}
		if err := e.store.Set(ctx, ipKey, strconv.Itoa(count+1), time.Hour); err != nil {
			return &AuthError{Code: "storage_unavailable", Message: "Temporary sign-in storage unavailable", StatusCode: http.StatusServiceUnavailable}
		}
	}
	if err := e.store.Set(ctx, emailRLKey, "1", otpRequestThrottle); err != nil {
		return &AuthError{Code: "storage_unavailable", Message: "Temporary sign-in storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}

	uid, err := e.lookupUIDByEmail(ctx, addr)
	if err != nil {
		return err
	}
	if uid == "" {
		// Silent no-op: do not reveal whether the email has an account.
		return nil
	}

	code, err := newSixDigitCode()
	if err != nil {
		return &AuthError{Code: "server_error", Message: "Could not generate code", StatusCode: http.StatusInternalServerError}
	}
	record := map[string]any{
		"uid":       uid,
		"hash":      hashOTP(code),
		"attempts":  0,
		"expiresAt": time.Now().UTC().Add(otpCodeTTL).Format(time.RFC3339Nano),
	}
	rawRecord, _ := json.Marshal(record)
	codeKey := otpKey("authotp:code", addr)
	if err := e.store.Set(ctx, codeKey, string(rawRecord), otpCodeTTL); err != nil {
		return &AuthError{Code: "storage_unavailable", Message: "Temporary sign-in storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}

	if err := e.sendEmail(ctx, addr, code); err != nil {
		e.store.Delete(ctx, codeKey)
		return &AuthError{Code: "send_failed", Message: "Could not send the email. Please try again shortly.", StatusCode: http.StatusBadGateway}
	}
	return nil
}

func (e *EmailOTP) VerifyCode(ctx context.Context, email, code string) (map[string]any, error) {
	addr := strings.ToLower(strings.TrimSpace(email))
	entered := nonDigitsRe.ReplaceAllString(strings.TrimSpace(code), "")
	if !looksLikeEmail(addr) || len(entered) != 6 {
		return nil, &AuthError{Code: "invalid_code", Message: "Invalid or expired code", StatusCode: http.StatusBadRequest}
	}
	if e.sa == nil {
		return nil, &AuthError{Code: "not_configured", Message: "Email sign-in is not configured on the server", StatusCode: http.StatusServiceUnavailable}
	}

	codeKey := otpKey("authotp:code", addr)
	raw, ok, err := e.store.Get(ctx, codeKey)
	if err != nil {
		return nil, &AuthError{Code: "storage_unavailable", Message: "Temporary sign-in storage unavailable", StatusCode: http.StatusServiceUnavailable}
	}
	if !ok {
		return nil, &AuthError{Code: "invalid_code", Message: "Invalid or expired code", StatusCode: http.StatusBadRequest}
	}

	var record struct {
		UID       string `json:"uid"`
		Hash      string `json:"hash"`
		Attempts  int    `json:"attempts"`
		ExpiresAt string `json:"expiresAt"`
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		e.store.Delete(ctx, codeKey)
		return nil, &AuthError{Code: "invalid_code", Message: "Invalid or expired code", StatusCode: http.StatusBadRequest}
	}

	expiresAt, err := time.Parse(time.RFC3339Nano, record.ExpiresAt)
	if err != nil {
		expiresAt, err = time.Parse(time.RFC3339, record.ExpiresAt)
	}
	now := time.Now().UTC()
	if err != nil || now.After(expiresAt) {
		e.store.Delete(ctx, codeKey)
		return nil, &AuthError{Code: "invalid_code", Message: "Invalid or expired code", StatusCode: http.StatusBadRequest}
	}

	if record.Attempts >= otpMaxAttempts {
		e.store.Delete(ctx, codeKey)
		return nil, &AuthError{Code: "too_many_attempts", Message: "Too many incorrect attempts. Request a new code.", StatusCode: http.StatusBadRequest}
	}

	enteredHash := hashOTP(entered)
	if subtle.ConstantTimeCompare([]byte(enteredHash), []byte(record.Hash)) != 1 {
		record.Attempts++
		if record.Attempts >= otpMaxAttempts {
			e.store.Delete(ctx, codeKey)
		} else {
			updated, _ := json.Marshal(record)
			remaining := expiresAt.Sub(now)
			if remaining < time.Second {
				remaining = time.Second
			}
			_ = e.store.Set(ctx, codeKey, string(updated), remaining)
		}
		return nil, &AuthError{Code: "invalid_code", Message: "Invalid or expired code", StatusCode: http.StatusBadRequest}
	}

	e.store.Delete(ctx, codeKey)
	if record.UID == "" {
		return nil, &AuthError{Code: "invalid_code", Message: "Invalid or expired code", StatusCode: http.StatusBadRequest}
	}
	customToken, err := e.sa.MintCustomToken(record.UID)
	if err != nil {
		return nil, &AuthError{Code: "server_error", Message: "Could not mint token", StatusCode: http.StatusInternalServerError}
	}
	return map[string]any{
		"success":     true,
		"uid":         record.UID,
		"customToken": customToken,
	}, nil
}

func (e *EmailOTP) lookupUIDByEmail(ctx context.Context, email string) (string, error) {
	accessToken, err := e.sa.GoogleAccessToken(ctx, e.httpClient)
	if err != nil {
		return "", &AuthError{Code: "token_failed", Message: "Could not authenticate the server.", StatusCode: http.StatusBadGateway}
	}

	endpoint := fmt.Sprintf(
		"https://identitytoolkit.googleapis.com/v1/projects/%s/accounts:lookup",
		url.PathEscape(e.sa.ProjectID),
	)
	body, _ := json.Marshal(map[string]any{"email": []string{email}})
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", &AuthError{Code: "lookup_failed", Message: "Could not verify the account right now.", StatusCode: http.StatusBadGateway}
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return "", &AuthError{Code: "lookup_failed", Message: "Could not verify the account right now.", StatusCode: http.StatusBadGateway}
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		s := string(respBody)
		if strings.Contains(s, "EMAIL_NOT_FOUND") || strings.Contains(s, "USER_NOT_FOUND") ||
			resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound {
			return "", nil
		}
		return "", &AuthError{Code: "lookup_failed", Message: "Could not verify the account right now.", StatusCode: http.StatusBadGateway}
	}

	var decoded struct {
		Users []struct {
			LocalID string `json:"localId"`
		} `json:"users"`
	}
	if json.Unmarshal(respBody, &decoded) == nil && len(decoded.Users) > 0 {
		return decoded.Users[0].LocalID, nil
	}
	return "", nil
}

func (e *EmailOTP) sendEmail(ctx context.Context, email, code string) error {
	const subject = "Your Salt Media sign-in code"
	text := fmt.Sprintf(
		"Your Salt Media sign-in code\n\nEnter this code to sign in: %s\n\n"+
			"This code expires in 10 minutes. If you did not request this, you can "+
			"safely ignore this email — no one can sign in without the code.\n\n"+
			"Salt Media · saltmedia.ug\nThis is an automated message. Please do not reply.",
		code,
	)
	htmlBody := fmt.Sprintf(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s</title>
</head>
<body style="margin:0;padding:0;background-color:#f4f4f5;font-family:Arial,Helvetica,sans-serif;color:#111111;">
<div style="display:none;max-height:0;overflow:hidden;opacity:0;">Your Salt Media sign-in code is %s. It expires in 10 minutes.</div>
<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="background-color:#f4f4f5;">
<tr>
<td align="center" style="padding:24px 12px;">
<table role="presentation" width="100%%" cellpadding="0" cellspacing="0" border="0" style="max-width:600px;background-color:#ffffff;border-radius:14px;overflow:hidden;border:1px solid #e5e7eb;">
<tr>
<td style="background-color:#a40000;padding:20px 26px;">
<img src="https://admin.saltmedia.ug/SALT-MEDIA-Logo.png" alt="Salt Media" height="40" style="display:block;border:0;max-width:100%%;height:40px;">
</td>
</tr>
<tr>
<td style="padding:30px 26px 10px;font-size:15px;line-height:1.65;color:#222222;">
<p style="margin:0 0 6px;color:#a40000;font-size:11px;font-weight:bold;letter-spacing:1.5px;text-transform:uppercase;">Sign-in verification</p>
<h1 style="margin:0 0 14px;color:#111111;font-size:24px;line-height:1.25;font-weight:bold;">Your sign-in code</h1>
<p style="margin:0 0 18px;color:#374151;font-size:15px;line-height:1.65;">Enter this code to sign in to Salt Media:</p>
<table role="presentation" cellpadding="0" cellspacing="0" border="0" style="margin:0 0 18px;">
<tr>
<td style="background-color:#f7f7f7;border:1px solid #ececec;border-radius:10px;padding:18px 26px;font-size:32px;font-weight:bold;letter-spacing:8px;color:#a40000;font-family:Consolas,'Courier New',monospace;">%s</td>
</tr>
</table>
<p style="margin:0 0 6px;color:#374151;font-size:15px;line-height:1.65;">This code expires in <strong>10 minutes</strong>.</p>
<p style="margin:0;color:#6b7280;font-size:13px;line-height:1.6;">If you didn't request this, you can safely ignore this email — no one can sign in without the code.</p>
</td>
</tr>
<tr>
<td style="padding:18px 26px 26px;font-size:12px;line-height:1.6;color:#6b7280;border-top:1px solid #f0f0f0;">
Salt Media &middot; <a href="https://saltmedia.ug" style="color:#a40000;text-decoration:none;">saltmedia.ug</a><br>
This is an automated message. Please do not reply.
</td>
</tr>
</table>
</td>
</tr>
</table>
</body>
</html>`, subject, code, code)

	payload, _ := json.Marshal(map[string]any{
		"to":      email,
		"subject": subject,
		"text":    text,
		"html":    htmlBody,
	})
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, e.goAPIURL+"/sendSystemEmail", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("apikey", e.relayKey)
	req.Header.Set("Authorization", "Bearer "+e.relayKey)

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("sendSystemEmail returned %d", resp.StatusCode)
	}
	return nil
}

func newSixDigitCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

func hashOTP(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

func looksLikeEmail(email string) bool {
	if len(email) < 3 || len(email) > 254 {
		return false
	}
	at := strings.IndexByte(email, '@')
	if at <= 0 || at != strings.LastIndexByte(email, '@') {
		return false
	}
	domain := email[at+1:]
	return strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}

func otpKey(prefix, raw string) string {
	return prefix + ":" + base64.RawURLEncoding.EncodeToString([]byte(raw))
}
