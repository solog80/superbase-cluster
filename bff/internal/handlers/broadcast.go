package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

var tvSectionFields = map[string][]string{
	"broadcaster": {"broadcasterId", "broadcasterName"},
	"returnFeed": {
		"url", "latencyMs", "srtPassphrase", "srtSenderMode",
		"backend", "maxHeight", "autoplayOnLive", "startMuted",
	},
	"talkback": {
		"talkbackEnabled", "talkbackUrl", "talkbackLatencyMs", "talkbackPassphrase",
	},
	"encoder": {
		"encoderResolution", "encoderFps", "encoderBitrate", "encoderCodec",
		"audioBitrateBps", "mirrorFrontCamera", "oledPowerSaverEnabled",
		"oledPowerSaverTimeoutSeconds",
	},
	"recording": {
		"recordingEnabled", "recordingResolution", "recordingBitrate",
		"recordingFps", "recordingCodec",
	},
	"destinations": {"destinations"},
}

func (s *Server) applyMeshHeaders(req *http.Request) {
	req.Header.Set("apikey", s.cfg.MeshServiceKey)
	req.Header.Set("Authorization", "Bearer "+s.cfg.MeshServiceKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
}

func (s *Server) handleBroadcastConfigGet(w http.ResponseWriter, r *http.Request) {
	uid, err := s.firebase.VerifyRequest(r)
	if err != nil || uid == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}

	reqCtx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	target := s.cfg.MeshRestURL + "/broadcast_config?user_id=eq." + url.QueryEscape(uid) + "&select=tv,radio&limit=1"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "config read failed: " + err.Error()})
		return
	}
	s.applyMeshHeaders(req)

	resp, err := s.http.Do(req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "config read failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()

	data := map[string]any{}
	if resp.StatusCode == http.StatusOK {
		var rows []map[string]any
		if json.NewDecoder(resp.Body).Decode(&rows) == nil && len(rows) > 0 {
			data = rows[0]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"uid":     uid,
		"data":    data,
	})
}

func (s *Server) handleBroadcastConfigPost(w http.ResponseWriter, r *http.Request) {
	uid, err := s.firebase.VerifyRequest(r)
	if err != nil || uid == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if s.cfg.MeshServiceKey == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "MESH_SERVICE_KEY not configured"})
		return
	}

	var incoming map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&incoming); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "config write failed: " + err.Error()})
		return
	}

	// Read existing row for partial merge and admin lock enforcement.
	current := map[string]any{}
	{
		reqCtx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
		target := s.cfg.MeshRestURL + "/broadcast_config?user_id=eq." + url.QueryEscape(uid) + "&select=tv,radio&limit=1"
		if req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil); err == nil {
			s.applyMeshHeaders(req)
			if resp, err := s.http.Do(req); err == nil {
				var rows []map[string]any
				if resp.StatusCode == http.StatusOK && json.NewDecoder(resp.Body).Decode(&rows) == nil && len(rows) > 0 {
					current = rows[0]
				}
				_ = resp.Body.Close()
			}
		}
		cancel()
	}

	cleaned := enforceBroadcastLocks(current, incoming)
	merged := mergeConfigMap(current, cleaned)

	tvVal := merged["tv"]
	if tvVal == nil {
		tvVal = map[string]any{}
	}
	radioVal := merged["radio"]
	if radioVal == nil {
		radioVal = map[string]any{}
	}
	payload := map[string]any{
		"user_id": uid,
		"tv":      tvVal,
		"radio":   radioVal,
	}
	raw, _ := json.Marshal(payload)

	reqCtx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.cfg.MeshRestURL+"/broadcast_config?on_conflict=user_id", bytes.NewReader(raw))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "config write failed: " + err.Error()})
		return
	}
	s.applyMeshHeaders(req)
	req.Header.Set("Prefer", "resolution=merge-duplicates,return=representation")

	resp, err := s.http.Do(req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "config write failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": fmt.Sprintf("store failed (%d)", resp.StatusCode),
			"body":  string(body),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "uid": uid})
}

func enforceBroadcastLocks(current, incoming map[string]any) map[string]any {
	cleaned := make(map[string]any, len(incoming))
	for k, v := range incoming {
		cleaned[k] = v
	}

	locksFor := func(section string) map[string]any {
		if sec, ok := current[section].(map[string]any); ok {
			if locks, ok := sec["locks"].(map[string]any); ok {
				return locks
			}
		}
		return nil
	}

	for _, section := range []string{"tv", "radio"} {
		rawPatch, present := cleaned[section]
		if !present {
			continue
		}
		patchMap, ok := rawPatch.(map[string]any)
		if !ok {
			delete(cleaned, section)
			continue
		}
		copyMap := make(map[string]any, len(patchMap))
		for k, v := range patchMap {
			copyMap[k] = v
		}
		delete(copyMap, "locks")

		for lockKey, lockVal := range locksFor(section) {
			if locked, ok := lockVal.(bool); !ok || !locked {
				continue
			}
			if section == "tv" {
				if fields, ok := tvSectionFields[lockKey]; ok {
					for _, f := range fields {
						delete(copyMap, f)
					}
				} else {
					delete(copyMap, lockKey)
				}
			} else if section == "radio" && lockKey == "radio" {
				clear(copyMap)
			} else if section == "radio" {
				delete(copyMap, lockKey)
			}
		}
		cleaned[section] = copyMap
	}
	return cleaned
}

func mergeConfigMap(base, patch map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(patch))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range patch {
		curMap, curOK := out[k].(map[string]any)
		patchMap, patchOK := v.(map[string]any)
		if curOK && patchOK {
			out[k] = mergeConfigMap(curMap, patchMap)
		} else {
			out[k] = v
		}
	}
	return out
}

func (s *Server) handleBroadcastStatusPost(w http.ResponseWriter, r *http.Request) {
	uid, err := s.firebase.VerifyRequest(r)
	if err != nil || uid == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if s.cfg.MeshServiceKey == "" {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "MESH_SERVICE_KEY not configured"})
		return
	}

	var incoming map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&incoming); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "status write failed: " + err.Error()})
		return
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	broadcasterID := stringField(incoming, "broadcasterId")
	if broadcasterID == "" {
		broadcasterID = uid
	}
	thermalStatus := stringField(incoming, "thermalStatus")
	if thermalStatus == "" {
		thermalStatus = "UNKNOWN"
	}

	payload := map[string]any{
		"user_id":          uid,
		"broadcaster_id":   broadcasterID,
		"broadcaster_name": stringField(incoming, "broadcasterName"),
		"is_live":          boolField(incoming, "isLive"),
		"uptime":           intField(incoming, "uptime", 0),
		"bitrate":          intField(incoming, "bitrate", 0),
		"rtt_ms":           floatField(incoming, "rttMs", 0),
		"packets_dropped":  intField(incoming, "packetsDropped", 0),
		"bonding_active":   boolField(incoming, "bondingActive"),
		"bonding_wifi":     boolField(incoming, "bondingWifi"),
		"bonding_cell":     boolField(incoming, "bondingCell"),
		"wifi_bps":         intField(incoming, "wifiBps", 0),
		"cell_bps":         intField(incoming, "cellBps", 0),
		"audio_left_db":    floatField(incoming, "audioLeftDb", -60.0),
		"audio_right_db":   floatField(incoming, "audioRightDb", -60.0),
		"battery_temp":     floatField(incoming, "batteryTemp", 0.0),
		"thermal_status":   thermalStatus,
		"return_feed_url":  stringField(incoming, "returnFeedUrl"),
		"stream_url":       stringField(incoming, "streamUrl"),
		"talkback_active":  boolField(incoming, "talkbackActive"),
		"last_seen":        now,
		"updated_at":       now,
	}
	raw, _ := json.Marshal(payload)

	reqCtx, cancel := context.WithTimeout(r.Context(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.cfg.MeshRestURL+"/broadcast_status?on_conflict=user_id", bytes.NewReader(raw))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "status write failed: " + err.Error()})
		return
	}
	s.applyMeshHeaders(req)
	req.Header.Set("Prefer", "resolution=merge-duplicates,return=minimal")

	resp, err := s.http.Do(req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "status write failed: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"error": fmt.Sprintf("status store failed (%d)", resp.StatusCode),
			"body":  string(body),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "uid": uid})
}

func boolField(m map[string]any, key string) bool {
	b, _ := m[key].(bool)
	return b
}

func intField(m map[string]any, key string, def int) int {
	if n, ok := m[key].(float64); ok {
		return int(n)
	}
	return def
}

func floatField(m map[string]any, key string, def float64) float64 {
	if n, ok := m[key].(float64); ok {
		return n
	}
	return def
}
