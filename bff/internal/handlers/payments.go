package handlers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"
)

func clientIP(r *http.Request) string {
	if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" {
		return cf
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	return "unknown"
}

// proxyPayment is the keyless client front door for Yo! and MTN MoMo payments.
// The service key never leaves the BFF, and the real client IP is forwarded so
// salt-gofn enforces Postgres rate limits per user IP.
func (s *Server) proxyPayment(functionName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")

		if s.cfg.MeshServiceKey == "" {
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"error": "MESH_SERVICE_KEY not configured",
			})
			return
		}

		rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"status": "Error",
				"reason": "Invalid request body",
			})
			return
		}
		if len(bytes.TrimSpace(rawBody)) == 0 {
			rawBody = []byte("{}")
		}

		reqCtx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()

		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.cfg.GoAPIURL+"/"+functionName, bytes.NewReader(rawBody))
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "Error",
				"reason": "Payment service unavailable",
			})
			return
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("apikey", s.cfg.MeshServiceKey)
		req.Header.Set("Authorization", "Bearer "+s.cfg.MeshServiceKey)
		req.Header.Set("X-Client-IP", clientIP(r))

		resp, err := s.http.Do(req)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "Error",
				"reason": "Payment service unavailable",
			})
			return
		}
		defer resp.Body.Close()

		respBody, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
	}
}
