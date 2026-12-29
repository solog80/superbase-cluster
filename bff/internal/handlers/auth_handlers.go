package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"salt-bff/internal/sessions"
)

func writeAuthError(w http.ResponseWriter, err error, fallbackCode, fallbackMsg string) {
	w.Header().Set("Cache-Control", "no-store")
	var ae *sessions.AuthError
	if errors.As(err, &ae) {
		writeJSON(w, ae.StatusCode, map[string]any{
			"success": false,
			"error":   ae.Code,
			"message": ae.Message,
		})
		return
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"success": false,
		"error":   fallbackCode,
		"message": fallbackMsg,
	})
}

func (s *Server) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceName string `json:"deviceName"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body)

	res, err := s.tvAuth.Start(r.Context(), body.DeviceName)
	if err != nil {
		writeAuthError(w, err, "server_error", "Could not start TV sign-in")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDevicePoll(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeviceSecret string `json:"deviceSecret"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body)

	res, err := s.tvAuth.Poll(r.Context(), body.DeviceSecret)
	if err != nil {
		writeAuthError(w, err, "server_error", "Could not check TV sign-in")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeviceApprove(w http.ResponseWriter, r *http.Request) {
	uid, err := s.firebase.VerifyRequest(r)
	if err != nil || uid == "" {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"success": false,
			"error":   "unauthorized",
			"message": "Sign in first",
		})
		return
	}

	var body struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body)

	if err := s.tvAuth.Approve(r.Context(), body.Code, uid, ""); err != nil {
		writeAuthError(w, err, "server_error", "Could not approve TV sign-in")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleOTPRequest(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body)

	if err := s.emailOTP.RequestCode(r.Context(), body.Email, clientIP(r)); err != nil {
		writeAuthError(w, err, "server_error", "Could not send a sign-in code")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"message": "If an account exists for that email, a sign-in code has been sent.",
	})
}

func (s *Server) handleOTPVerify(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Email string `json:"email"`
		Code  string `json:"code"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body)

	res, err := s.emailOTP.VerifyCode(r.Context(), body.Email, body.Code)
	if err != nil {
		writeAuthError(w, err, "server_error", "Could not verify the code")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleTVLoginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, s.tvLoginHTML)
}

func (s *Server) handleTVRedirect(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	loc := "/tv-login"
	if code != "" {
		loc = "/tv-login?code=" + url.QueryEscape(code)
	}
	http.Redirect(w, r, loc, http.StatusFound)
}
