package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const defaultServiceRoleKey = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJyb2xlIjoic2VydmljZV9yb2xlIiwiaXNzIjoic3VwYWJhc2UiLCJpYXQiOjE3ODczMzYyOTQsImV4cCI6MTk0NTAxNjI5NH0.ahzM4MIlGI6rkukPDvIQH0HkPx4dU95Pdn-Ewl-9C4s"

// handleChat serves live room chat messages directly from PostgREST.
// Explicitly NEVER cached (neither in RAM nor at Cloudflare).
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	roomID := q.Get("roomId")
	if roomID == "" {
		roomID = q.Get("room_id")
	}
	if roomID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "roomId parameter is required"})
		return
	}

	limit := 30
	if ls := q.Get("limit"); ls != "" {
		if n, err := strconv.Atoi(ls); err == nil && n > 0 {
			limit = n
		}
	}

	serviceKey := s.cfg.ServiceRoleKey
	if serviceKey == "" {
		serviceKey = defaultServiceRoleKey
	}

	reqCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	u, err := url.Parse(s.cfg.GoMeshURL + "/chat_messages")
	if err == nil {
		uq := u.Query()
		uq.Set("select", "id,room_id,user_id,user_name,message_content,is_admin_message,source,sender_external_id,sender_external_name,created_at")
		uq.Set("room_id", "eq."+roomID)
		uq.Set("order", "created_at.desc")
		uq.Set("limit", strconv.Itoa(limit))
		u.RawQuery = uq.Encode()

		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
		if err == nil {
			req.Header.Set("Accept", "application/json")
			req.Header.Set("apikey", serviceKey)
			req.Header.Set("Authorization", "Bearer "+serviceKey)

			if resp, err := s.http.Do(req); err == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var messages any
					if json.NewDecoder(resp.Body).Decode(&messages) == nil {
						writeJSON(w, http.StatusOK, map[string]any{
							"success":  true,
							"source":   "bff-supabase-mesh",
							"messages": messages,
						})
						return
					}
				}
			} else {
				log.Printf("[BFF Chat] error fetching chat messages: %v", err)
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"source":   "bff",
		"messages": []any{},
	})
}

// handleRedisProxy proxies generic Upstash REST GET commands while hiding
// UPSTASH_REDIS_REST_TOKEN from client apps. Note: GET .../get/events:active
// is matched by the more-specific handleActiveEvents route.
func (s *Server) handleRedisProxy(w http.ResponseWriter, r *http.Request) {
	command := r.PathValue("command")
	key := r.PathValue("key")

	reqCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	target := s.cfg.UpstashRedisURL + "/" + url.PathEscape(command) + "/" + url.PathEscape(key)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Redis proxy error: " + err.Error()})
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.UpstashRedisToken)
	req.Header.Set("Accept", "application/json")

	resp, err := s.http.Do(req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Redis proxy error: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(body)
}

func (s *Server) handleRedisSet(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	ttl := r.URL.Query().Get("ex")
	if ttl == "" {
		ttl = "21600"
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Failed reading body"})
		return
	}

	reqCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	u, err := url.Parse(s.cfg.UpstashRedisURL + "/set/" + url.PathEscape(key))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Redis SET error: " + err.Error()})
		return
	}
	uq := u.Query()
	uq.Set("ex", ttl)
	u.RawQuery = uq.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, u.String(), bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Redis SET error: " + err.Error()})
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.UpstashRedisToken)
	req.Header.Set("Content-Type", "text/plain")

	resp, err := s.http.Do(req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Redis SET error: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	if key == "events:active" {
		s.activeEventsCache.Purge()
		go s.purger.PurgeURLs(context.Background(), []string{
			s.cfg.PublicBFFURL + "/api/v1/bff/redis/get/events:active",
		})
	}

	respBody, _ := io.ReadAll(resp.Body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}
