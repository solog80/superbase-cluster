package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"salt-bff/internal/cache"
	"salt-bff/internal/epg"
)

func (s *Server) handleEPG(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fromParam := q.Get("from")
	if fromParam == "" {
		fromParam = q.Get("radioFrom")
	}
	toParam := q.Get("to")
	if toParam == "" {
		toParam = q.Get("radioTo")
	}

	if fromParam != "" && toParam != "" {
		from, err1 := parseISO(fromParam)
		to, err2 := parseISO(toParam)
		if err1 == nil && err2 == nil && to.After(from) && to.Sub(from) <= 26*time.Hour {
			s.serveEPGWindow(w, r, from.UTC(), to.UTC())
			return
		}
	}

	// Legacy UTC-day EPG response (no window params).
	if entry, fresh := s.epgTodayCache.Peek(); entry != nil {
		if !fresh {
			go func() {
				_, _ = s.revalidateEPGToday(context.Background())
				_, _ = s.revalidateEPGFull(context.Background(), false)
			}()
		}
		tag := "BFF-RAM-STALE"
		if fresh {
			tag = "BFF-RAM-HIT"
		}
		entry.WriteJSON(w, r, http.StatusOK, tag)
		return
	}

	entry, err := s.revalidateEPGToday(r.Context())
	if err != nil || entry == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "Failed to fetch EPG across all providers (Supabase Mesh -> Redis)",
		})
		return
	}
	entry.WriteJSON(w, r, http.StatusOK, "BFF-RAM-MISS")
}

func (s *Server) serveEPGWindow(w http.ResponseWriter, r *http.Request, from, to time.Time) {
	refreshParam := r.URL.Query().Get("refresh")
	wantsRefresh := refreshParam == "1" || refreshParam == "true"

	fullEntry, fullFresh := s.epgFullCache.Peek()
	forced := false

	if wantsRefresh {
		s.epgMu.Lock()
		canForce := s.epgLastForcedAt.IsZero() || time.Since(s.epgLastForcedAt) > 2*time.Second
		if canForce {
			s.epgLastForcedAt = time.Now()
		}
		s.epgMu.Unlock()

		if canForce {
			if updated, err := s.revalidateEPGFull(r.Context(), true); err == nil && updated != nil {
				fullEntry = updated
				fullFresh = true
				forced = true
			}
		}
	}

	if !forced {
		if fullEntry == nil {
			s.epgMu.Lock()
			recentlyFailed := !s.epgFullLastFailedAt.IsZero() && time.Since(s.epgFullLastFailedAt) < time.Minute
			s.epgMu.Unlock()
			if !recentlyFailed {
				if updated, err := s.revalidateEPGFull(r.Context(), false); err == nil && updated != nil {
					fullEntry = updated
					fullFresh = true
				}
			}
		} else if !fullFresh {
			go func() {
				_, _ = s.revalidateEPGFull(context.Background(), false)
			}()
		}
	}

	sourceEntry := fullEntry
	isFull := fullEntry != nil
	if sourceEntry == nil {
		sourceEntry, _ = s.epgTodayCache.Peek()
		if sourceEntry == nil {
			sourceEntry, _ = s.revalidateEPGToday(r.Context())
		}
	}

	if sourceEntry == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "Failed to fetch EPG for the requested time window",
		})
		return
	}

	sourceMap, _ := sourceEntry.Meta.(map[string]any)
	winKey := fmt.Sprintf("%t|%s|%s", isFull, from.Format(time.RFC3339Nano), to.Format(time.RFC3339Nano))
	winEntry, _ := s.epgWindowCache.Get(winKey)
	if winEntry == nil {
		filtered := epg.FilterForWindow(sourceMap, from, to)
		raw, err := json.Marshal(filtered)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "EPG encode failed"})
			return
		}
		winEntry = cache.NewEncodedPayload(raw, nil)
		s.epgWindowCache.Put(winKey, winEntry)
	}

	tag := "BFF-RAM-FALLBACK"
	if forced && isFull {
		tag = "BFF-RAM-REFRESH"
	} else if isFull {
		if fullFresh {
			tag = "BFF-RAM-HIT"
		} else {
			tag = "BFF-RAM-STALE"
		}
	}
	winEntry.WriteJSON(w, r, http.StatusOK, tag)
}

func (s *Server) revalidateEPGToday(ctx context.Context) (*cache.EncodedPayload, error) {
	return s.epgTodayCache.Revalidate(func() (*cache.EncodedPayload, error) {
		if p, err := s.fetchEPGRPC(ctx, "get_today_epg", 4*time.Second); err == nil {
			s.epgWindowCache.Clear()
			log.Printf("[BFF EPG] revalidated today lineup from Supabase Mesh")
			return p, nil
		} else {
			log.Printf("[BFF EPG] today RPC error: %v", err)
		}

		if s.cfg.UpstashRedisToken != "" {
			if p, err := s.fetchEPGFromUpstash(ctx); err == nil {
				s.epgWindowCache.Clear()
				log.Printf("[BFF EPG] revalidated today lineup from Upstash Redis")
				return p, nil
			}
		}

		return nil, errors.New("all EPG today upstreams failed")
	})
}

func (s *Server) revalidateEPGFull(ctx context.Context, force bool) (*cache.EncodedPayload, error) {
	return s.epgFullCache.Revalidate(func() (*cache.EncodedPayload, error) {
		s.epgMu.Lock()
		recentlyFailed := !force && !s.epgFullLastFailedAt.IsZero() && time.Since(s.epgFullLastFailedAt) < time.Minute
		s.epgMu.Unlock()
		if recentlyFailed {
			if existing, _ := s.epgFullCache.Peek(); existing == nil {
				return nil, errors.New("epg full backoff active")
			}
		}

		p, err := s.fetchEPGRPC(ctx, "get_epg_full", 6*time.Second)
		if err != nil {
			s.epgMu.Lock()
			s.epgFullLastFailedAt = time.Now()
			s.epgMu.Unlock()
			log.Printf("[BFF EPG] full lineup RPC error: %v", err)
			return nil, err
		}
		s.epgMu.Lock()
		s.epgFullLastFailedAt = time.Time{}
		s.epgMu.Unlock()
		s.epgWindowCache.Clear()
		log.Printf("[BFF EPG] revalidated full lineup from Supabase Mesh")
		return p, nil
	})
}

func (s *Server) fetchEPGRPC(ctx context.Context, rpcName string, timeout time.Duration) (*cache.EncodedPayload, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.SupabaseRPCURL(rpcName), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}

	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, err
	}
	data, ok := decoded["data"].(map[string]any)
	if !ok {
		data = decoded
	}
	tv, _ := data["tv"].(map[string]any)
	radio, _ := data["radio"].(map[string]any)
	if len(tv) == 0 && len(radio) == 0 {
		return nil, errors.New("empty epg payload")
	}
	if tv == nil {
		tv = map[string]any{}
	}
	if radio == nil {
		radio = map[string]any{}
	}
	payload := map[string]any{
		"success": true,
		"source":  "bff-supabase-mesh",
		"data": map[string]any{
			"tv":    tv,
			"radio": radio,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return cache.NewEncodedPayload(raw, payload), nil
}

func (s *Server) fetchEPGFromUpstash(ctx context.Context) (*cache.EncodedPayload, error) {
	today := time.Now().UTC().Format("2006-01-02")
	tvData := s.fetchUpstashJSONMap(ctx, "epg:today:tv:"+today)
	if len(tvData) == 0 {
		tvData = s.fetchUpstashJSONMap(ctx, "epg:full:tv:latest")
	}
	radioData := s.fetchUpstashJSONMap(ctx, "epg:today:radio:"+today)
	if len(radioData) == 0 {
		radioData = s.fetchUpstashJSONMap(ctx, "epg:full:radio:latest")
	}
	if len(tvData) == 0 && len(radioData) == 0 {
		return nil, errors.New("empty redis epg")
	}
	if tvData == nil {
		tvData = map[string]any{}
	}
	if radioData == nil {
		radioData = map[string]any{}
	}
	payload := map[string]any{
		"success": true,
		"source":  "bff-redis",
		"data": map[string]any{
			"tv":    tvData,
			"radio": radioData,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return cache.NewEncodedPayload(raw, payload), nil
}

func (s *Server) fetchUpstashJSONMap(ctx context.Context, key string) map[string]any {
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.UpstashRedisURL+"/get/"+key, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.UpstashRedisToken)
	req.Header.Set("Accept", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var decoded map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil
	}
	rawVal := decoded["result"]
	if str, ok := rawVal.(string); ok {
		var m map[string]any
		if json.Unmarshal([]byte(str), &m) == nil {
			return m
		}
		return nil
	}
	if m, ok := rawVal.(map[string]any); ok {
		return m
	}
	return nil
}

func (s *Server) handleEPGPurge(w http.ResponseWriter, r *http.Request) {
	s.epgTodayCache.Purge()
	s.epgFullCache.Purge()
	s.epgWindowCache.Clear()
	s.epgMu.Lock()
	s.epgFullLastFailedAt = time.Time{}
	s.epgLastForcedAt = time.Time{}
	s.epgMu.Unlock()

	urls := append(
		[]string{s.cfg.PublicBFFURL + "/api/v1/bff/epg"},
		s.purger.RememberedContaining("api/v1/bff/epg")...,
	)
	s.purger.PurgeURLs(r.Context(), urls)

	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"message":   "BFF EPG RAM cache purged successfully",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	})
}

func parseISO(s string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid timestamp: %s", s)
}
