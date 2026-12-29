package handlers

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var pjsipExtRe = regexp.MustCompile(`^PJSIP/([^-]+)-`)

func (s *Server) radioAuthorized(r *http.Request) bool {
	if s.cfg.RadioControlKey == "" {
		return false
	}
	got := r.Header.Get("x-radio-key")
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.RadioControlKey)) == 1
}

func (s *Server) shouldRunRadioRealtimeSync() bool {
	if !s.amiClient.Config.IsConfigured() || s.cfg.MeshServiceKey == "" {
		return false
	}
	if s.cfg.RadioRealtimeSync == "true" {
		return true
	}
	return s.cfg.RadioRealtimeSync == "" && strings.Contains(s.cfg.MeshRestURL, "supabase-rest")
}

func channelSerial(channel string) int {
	idx := strings.LastIndexByte(channel, '-')
	if idx < 0 || idx == len(channel)-1 {
		return 0
	}
	n, _ := strconv.Atoi(channel[idx+1:])
	return n
}

func comrexChannel(participants []map[string]string) string {
	for _, p := range participants {
		if strings.HasPrefix(p["Channel"], "PJSIP/station-") {
			return p["Channel"]
		}
	}
	return ""
}

func (s *Server) dedupeParticipants(participants []map[string]string) []map[string]string {
	groups := make(map[string][]map[string]string)
	for _, p := range participants {
		cid := p["CallerIDNum"]
		if cid == "" || cid == "<unknown>" {
			continue
		}
		groups[cid] = append(groups[cid], p)
	}

	kicked := make(map[string]struct{})
	for _, grp := range groups {
		if len(grp) < 2 {
			continue
		}
		sort.Slice(grp, func(i, j int) bool {
			return channelSerial(grp[i]["Channel"]) < channelSerial(grp[j]["Channel"])
		})
		for _, old := range grp[:len(grp)-1] {
			ch := old["Channel"]
			if ch == "" {
				continue
			}
			if err := s.amiClient.Hangup(ch); err == nil {
				kicked[ch] = struct{}{}
			}
		}
	}

	if len(kicked) == 0 {
		return participants
	}
	out := make([]map[string]string, 0, len(participants))
	for _, p := range participants {
		if _, removed := kicked[p["Channel"]]; !removed {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) syncRadioConferenceState(ctx context.Context) {
	if !s.shouldRunRadioRealtimeSync() {
		return
	}
	participants, err := s.amiClient.ListParticipants(s.cfg.AsteriskConference)
	if err != nil {
		log.Printf("[Radio Realtime] AMI list failed: %v", err)
		return
	}
	participants = s.dedupeParticipants(participants)
	snapshot := map[string]any{
		"conference":     s.cfg.AsteriskConference,
		"comrex_in_room": comrexChannel(participants) != "",
		"participants":   participants,
	}
	serialized, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	s.radioSyncMu.Lock()
	if string(serialized) == s.lastRadioStateJSON {
		s.radioSyncMu.Unlock()
		return
	}
	s.radioSyncMu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.cfg.MeshRestURL+"/radio_conference_state?on_conflict=conference", bytes.NewReader(serialized))
	if err != nil {
		return
	}
	s.applyMeshHeaders(req)
	req.Header.Set("Prefer", "resolution=merge-duplicates,return=minimal")
	resp, err := s.http.Do(req)
	if err != nil {
		log.Printf("[Radio Realtime] upsert failed: %v", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		s.radioSyncMu.Lock()
		s.lastRadioStateJSON = string(serialized)
		s.radioSyncMu.Unlock()
	} else {
		body, _ := io.ReadAll(resp.Body)
		log.Printf("[Radio Realtime] upsert failed (%d): %s", resp.StatusCode, string(body))
	}
}

func (s *Server) readReplicatedConferenceParticipants(ctx context.Context) ([]map[string]string, bool) {
	if s.cfg.MeshServiceKey == "" {
		return nil, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	target := s.cfg.MeshRestURL + "/radio_conference_state?conference=eq." + url.QueryEscape(s.cfg.AsteriskConference) + "&select=participants&limit=1"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return nil, false
	}
	s.applyMeshHeaders(req)
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var rows []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, false
	}
	if len(rows) == 0 {
		return []map[string]string{}, true
	}
	rawList, _ := rows[0]["participants"].([]any)
	out := make([]map[string]string, 0, len(rawList))
	for _, item := range rawList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		row := make(map[string]string, len(m))
		for k, v := range m {
			if v == nil {
				row[k] = ""
			} else {
				row[k] = fmt.Sprintf("%v", v)
			}
		}
		out = append(out, row)
	}
	return out, true
}

func (s *Server) loadConferenceParticipants(ctx context.Context) ([]map[string]string, int, string) {
	if !s.amiClient.Config.IsConfigured() && s.cfg.MeshServiceKey == "" {
		return nil, http.StatusInternalServerError, "ASTERISK_AMI_* not configured"
	}
	if s.amiClient.Config.IsConfigured() {
		list, err := s.amiClient.ListParticipants(s.cfg.AsteriskConference)
		if err != nil {
			return nil, http.StatusBadGateway, "AMI list failed: " + err.Error()
		}
		return list, http.StatusOK, ""
	}
	replicated, ok := s.readReplicatedConferenceParticipants(ctx)
	if !ok {
		return nil, http.StatusInternalServerError, "ASTERISK_AMI_* not configured"
	}
	return replicated, http.StatusOK, ""
}

func (s *Server) handleRadioParticipants(w http.ResponseWriter, r *http.Request) {
	if !s.radioAuthorized(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "unauthorized"})
		return
	}
	participants, code, errMsg := s.loadConferenceParticipants(r.Context())
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"error": errMsg})
		return
	}
	if s.amiClient.Config.IsConfigured() {
		participants = s.dedupeParticipants(participants)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":      true,
		"conference":   s.cfg.AsteriskConference,
		"participants": participants,
		"comrexInRoom": comrexChannel(participants) != "",
	})
}

func (s *Server) handleRadioPresenters(w http.ResponseWriter, r *http.Request) {
	if _, err := s.firebase.VerifyRequest(r); err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	participants, code, errMsg := s.loadConferenceParticipants(r.Context())
	if code != http.StatusOK {
		writeJSON(w, code, map[string]any{"error": errMsg})
		return
	}

	// Exclude studio/Comrex leg and read-only dedupe (never hang up from app directory).
	byCaller := make(map[string]map[string]string)
	order := make([]string, 0, len(participants))
	for _, p := range participants {
		ch := p["Channel"]
		if strings.HasPrefix(ch, "PJSIP/station-") || p["CallerIDNum"] == "100" {
			continue
		}
		cid := p["CallerIDNum"]
		key := cid
		if cid == "" || cid == "<unknown>" {
			key = "ch:" + ch
		}
		existing, exists := byCaller[key]
		if !exists {
			byCaller[key] = p
			order = append(order, key)
		} else if channelSerial(ch) > channelSerial(existing["Channel"]) {
			byCaller[key] = p
		}
	}

	presenters := make([]map[string]any, 0, len(order))
	for _, key := range order {
		p := byCaller[key]
		ch := p["Channel"]
		ext := ""
		if m := pjsipExtRe.FindStringSubmatch(ch); len(m) == 2 {
			ext = m[1]
		}
		name := p["CallerIDName"]
		if name == "" {
			name = p["CallerIDNum"]
		}
		if name == "" {
			name = "Presenter"
		}
		presenters = append(presenters, map[string]any{
			"name":      name,
			"extension": ext,
			"callerId":  p["CallerIDNum"],
			"muted":     p["Muted"] == "Yes",
			"avatarUrl": "",
		})
	}

	// Best-effort profile enrichment (Firebase photo -> dashboard avatarUrl -> mesh profile).
	if s.cfg.MeshServiceKey != "" && len(presenters) > 0 {
		s.enrichPresenters(r.Context(), presenters)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success":    true,
		"conference": s.cfg.AsteriskConference,
		"presenters": presenters,
	})
}

func (s *Server) enrichPresenters(ctx context.Context, presenters []map[string]any) {
	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.cfg.MeshRestURL+"/broadcast_config?select=user_id,radio", nil)
	if err != nil {
		return
	}
	s.applyMeshHeaders(req)
	resp, err := s.http.Do(req)
	if err != nil {
		return
	}
	var cfgRows []map[string]any
	if resp.StatusCode == http.StatusOK {
		_ = json.NewDecoder(resp.Body).Decode(&cfgRows)
	}
	_ = resp.Body.Close()

	byExt := make(map[string]map[string]any)
	for _, row := range cfgRows {
		radio, ok := row["radio"].(map[string]any)
		if !ok {
			continue
		}
		for _, cand := range []string{stringField(radio, "extension"), stringField(radio, "username")} {
			if c := strings.ToLower(strings.TrimSpace(cand)); c != "" {
				byExt[c] = row
			}
		}
	}

	uidSet := make(map[string]struct{})
	uids := make([]string, 0)
	for _, p := range presenters {
		ext := strings.ToLower(stringField(p, "extension"))
		if row := byExt[ext]; row != nil {
			if uid := stringField(row, "user_id"); uid != "" {
				if _, seen := uidSet[uid]; !seen {
					uidSet[uid] = struct{}{}
					uids = append(uids, uid)
				}
			}
		}
	}
	if len(uids) == 0 {
		return
	}

	meshUsers := make(map[string]map[string]any)
	uReqCtx, uCancel := context.WithTimeout(ctx, 6*time.Second)
	filter := "in.(" + strings.Join(uids, ",") + ")"
	uReq, err := http.NewRequestWithContext(uReqCtx, http.MethodGet, s.cfg.MeshRestURL+"/users?id="+url.QueryEscape(filter)+"&select=id,name,profile_image_url", nil)
	if err == nil {
		s.applyMeshHeaders(uReq)
		if uResp, err := s.http.Do(uReq); err == nil {
			if uResp.StatusCode == http.StatusOK {
				var list []map[string]any
				if json.NewDecoder(uResp.Body).Decode(&list) == nil {
					for _, u := range list {
						if id := stringField(u, "id"); id != "" {
							meshUsers[id] = u
						}
					}
				}
			}
			_ = uResp.Body.Close()
		}
	}
	uCancel()

	authUsers := s.firebase.LookupAccounts(ctx, uids)

	for _, p := range presenters {
		ext := strings.ToLower(stringField(p, "extension"))
		row := byExt[ext]
		if row == nil {
			continue
		}
		uid := stringField(row, "user_id")
		radio, _ := row["radio"].(map[string]any)
		mesh := meshUsers[uid]
		fb := authUsers[uid]

		name := firstNonEmpty(
			stringField(fb, "displayName"),
			stringField(mesh, "name"),
			stringField(radio, "name"),
			stringField(p, "name"),
		)
		avatar := firstNonEmpty(
			stringField(fb, "photoUrl"),
			stringField(radio, "avatarUrl"),
			stringField(mesh, "profile_image_url"),
		)
		p["name"] = name
		p["avatarUrl"] = avatar
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (s *Server) handleRadioMute(w http.ResponseWriter, r *http.Request) {
	if !s.radioAuthorized(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "unauthorized"})
		return
	}
	if !s.amiClient.Config.IsConfigured() {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ASTERISK_AMI_* not configured"})
		return
	}

	var body map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	channel := stringField(body, "channel")
	if channel == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "channel required"})
		return
	}
	muted := body["muted"] == true || body["muted"] == "true"

	if err := s.amiClient.SetMuted(s.cfg.AsteriskConference, channel, muted); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "AMI mute failed: " + err.Error()})
		return
	}
	go s.syncRadioConferenceState(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"channel": channel,
		"muted":   muted,
	})
}

func (s *Server) handleRadioComrex(w http.ResponseWriter, r *http.Request) {
	if !s.radioAuthorized(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "unauthorized"})
		return
	}
	if !s.amiClient.Config.IsConfigured() {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "ASTERISK_AMI_* not configured"})
		return
	}

	var body map[string]any
	if err := json.NewDecoder(io.LimitReader(r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	connect := body["connected"] == true || body["connected"] == "true"

	participants, err := s.amiClient.ListParticipants(s.cfg.AsteriskConference)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Comrex control failed: " + err.Error()})
		return
	}
	station := comrexChannel(participants)

	if connect {
		if station != "" {
			writeJSON(w, http.StatusOK, map[string]any{
				"success":       true,
				"connected":     true,
				"alreadyInRoom": true,
				"channel":       station,
			})
			return
		}

		callerID := fmt.Sprintf(`"%s" <100>`, s.cfg.AsteriskStudioLabel)
		if err := s.amiClient.OriginateIntoConference(
			s.cfg.AsteriskComrexEndpoint,
			s.cfg.AsteriskConference,
			s.cfg.AsteriskConferenceBridge,
			s.cfg.AsteriskConferenceUser,
			callerID,
		); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Comrex control failed: " + err.Error()})
			return
		}

		for range 10 {
			time.Sleep(500 * time.Millisecond)
			list, err := s.amiClient.ListParticipants(s.cfg.AsteriskConference)
			if err != nil {
				continue
			}
			station = comrexChannel(list)
			if station != "" {
				break
			}
		}
		if station == "" {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"error": "Comrex did not join. Is it registered to this server and auto-answering?",
			})
			return
		}

		go s.syncRadioConferenceState(context.Background())
		writeJSON(w, http.StatusOK, map[string]any{
			"success":   true,
			"connected": true,
			"channel":   station,
		})
		return
	}

	if station == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"success":   true,
			"connected": false,
			"already":   true,
		})
		return
	}
	if err := s.amiClient.Hangup(station); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Comrex control failed: " + err.Error()})
		return
	}
	go s.syncRadioConferenceState(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{
		"success":   true,
		"connected": false,
		"channel":   station,
	})
}
