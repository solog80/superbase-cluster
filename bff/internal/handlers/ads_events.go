package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"time"

	"salt-bff/internal/cache"
)

func (s *Server) handleAds(w http.ResponseWriter, r *http.Request) {
	placement := r.URL.Query().Get("placement")

	reqCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	u, err := url.Parse(s.cfg.MeshRestURL + "/ads_api")
	if err == nil {
		q := u.Query()
		q.Set("select", "*")
		q.Set("status", "eq.active")
		q.Set("order", "priority.desc")
		u.RawQuery = q.Encode()

		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
		if reqErr == nil {
			req.Header.Set("Accept", "application/json")
			if s.cfg.MeshServiceKey != "" {
				req.Header.Set("apikey", s.cfg.MeshServiceKey)
				req.Header.Set("Authorization", "Bearer "+s.cfg.MeshServiceKey)
			}
			if resp, doErr := s.http.Do(req); doErr == nil {
				defer resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var rawAds []any
					if json.NewDecoder(resp.Body).Decode(&rawAds) == nil {
						if placement != "" {
							filtered := make([]any, 0, len(rawAds))
							for _, item := range rawAds {
								ad, ok := item.(map[string]any)
								if !ok {
									continue
								}
								placements, _ := ad["placementType"].([]any)
								for _, p := range placements {
									if ps, ok := p.(string); ok && ps == placement {
										filtered = append(filtered, ad)
										break
									}
								}
							}
							rawAds = filtered
						}
						writeJSON(w, http.StatusOK, map[string]any{
							"success": true,
							"source":  "bff-supabase-rest",
							"ads":     rawAds,
						})
						return
					}
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"source":  "bff",
		"ads":     []any{},
	})
}

func (s *Server) handleActiveEvents(w http.ResponseWriter, r *http.Request) {
	if entry, fresh := s.activeEventsCache.Peek(); entry != nil {
		if !fresh {
			go func() {
				_, _ = s.revalidateActiveEvents(context.Background())
			}()
		}
		tag := "BFF-RAM-STALE"
		if fresh {
			tag = "BFF-RAM-HIT"
		}
		entry.WriteJSON(w, r, http.StatusOK, tag)
		return
	}

	if entry, err := s.revalidateActiveEvents(r.Context()); err == nil && entry != nil {
		entry.WriteJSON(w, r, http.StatusOK, "BFF-RAM-MISS")
		return
	}

	// Fallback to Upstash Redis key `events:active`
	if s.cfg.UpstashRedisToken != "" {
		reqCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.UpstashRedisURL+"/get/events:active", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+s.cfg.UpstashRedisToken)
			req.Header.Set("Accept", "application/json")
			if resp, err := s.http.Do(req); err == nil {
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(resp.StatusCode)
				_, _ = w.Write(body)
				return
			}
		}
	}

	writeJSON(w, http.StatusInternalServerError, map[string]any{
		"error": "Failed to fetch active events",
	})
}

func (s *Server) revalidateActiveEvents(ctx context.Context) (*cache.EncodedPayload, error) {
	return s.activeEventsCache.Revalidate(func() (*cache.EncodedPayload, error) {
		active, err := s.fetchActiveEventsFromMesh(ctx)
		if err != nil {
			log.Printf("[BFF events:active] mesh lookup error: %v", err)
			return nil, err
		}
		inner, err := json.Marshal(active)
		if err != nil {
			return nil, err
		}
		outer, err := json.Marshal(map[string]any{"result": string(inner)})
		if err != nil {
			return nil, err
		}
		return cache.NewEncodedPayload(outer, nil), nil
	})
}

func (s *Server) fetchActiveEventsFromMesh(ctx context.Context) (map[string]any, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	nowISO := time.Now().UTC().Format(time.RFC3339)
	u, err := url.Parse(s.cfg.MeshRestURL + "/events")
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("select", "id,title,presenter,image_url,platform,stations,enable_chat,start_date,end_date")
	q.Set("start_date", "lte."+nowISO)
	q.Set("end_date", "gte."+nowISO)
	q.Set("limit", "1")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if s.cfg.MeshServiceKey != "" {
		req.Header.Set("apikey", s.cfg.MeshServiceKey)
		req.Header.Set("Authorization", "Bearer "+s.cfg.MeshServiceKey)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var rows []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return map[string]any{"tv": nil, "radio": nil}, nil
	}

	e := rows[0]
	platform, _ := e["platform"].(string)
	if platform == "" {
		platform = "both"
	}
	enableChat := any(true)
	if v, ok := e["enable_chat"]; ok && v != nil {
		enableChat = v
	}
	stations := any([]any{})
	if v, ok := e["stations"]; ok && v != nil {
		stations = v
	}
	event := map[string]any{
		"id":          e["id"],
		"title":       e["title"],
		"imageUrl":    e["image_url"],
		"presenter":   e["presenter"],
		"startDate":   e["start_date"],
		"endDate":     e["end_date"],
		"stations":    stations,
		"enableChat":  enableChat,
		"enable_chat": enableChat,
	}
	var tvEvent, radioEvent any
	if platform == "tv" || platform == "both" {
		tvEvent = event
	}
	if platform == "radio" || platform == "both" {
		radioEvent = event
	}
	return map[string]any{"tv": tvEvent, "radio": radioEvent}, nil
}

// Keep unused errors import impossible if refactored.
var _ = errors.New
