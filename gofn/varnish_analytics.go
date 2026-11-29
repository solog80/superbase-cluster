package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

type VarnishViewerSession struct {
	Stream       string // "stream" or "stream2"
	ClientIP     string // e.g. "154.72.217.98"
	SessionID    string // e.g. "75_" or "ua_1a2b3c4d"
	Category     string // "app", "browser", or "other"
	Client       string // e.g. "Android App", "iOS (iPhone)", "Chrome", "Firefox"
	SessionStart time.Time
	LastSeen     time.Time
	SessionSaved bool
}

type endedVarnishSession struct {
	Stream          string
	ClientIP        string
	SessionID       string
	SessionStart    time.Time
	SessionEnd      time.Time
	DurationSeconds int64
}

type MinuteSnapshot struct {
	Minute         time.Time
	Stream1Viewers int
	Stream2Viewers int
}

type VarnishWindowTracker struct {
	mu           sync.RWMutex
	sessions     map[string]*VarnishViewerSession // key = stream + ":" + ClientIP + ":" + SessionID
	history      []MinuteSnapshot
	lastSnapshot time.Time
}

// varnishMinSustainedPlayback is the minimum continuous playback span required
// before a Varnish session counts as an active live viewer (filters out short
// Home-screen prewarm bursts, accidental taps, and quick probes).
const varnishMinSustainedPlayback = 15 * time.Second

func (sess *VarnishViewerSession) isSustained() bool {
	return sess != nil && !sess.SessionStart.IsZero() && sess.LastSeen.Sub(sess.SessionStart) >= varnishMinSustainedPlayback
}

var globalVarnishTracker = &VarnishWindowTracker{
	sessions: make(map[string]*VarnishViewerSession),
}

func (vt *VarnishWindowTracker) RecordMinuteSnapshot() {
	vt.mu.Lock()
	defer vt.mu.Unlock()

	now := time.Now().UTC().Truncate(time.Minute)
	if !vt.lastSnapshot.IsZero() && now.Equal(vt.lastSnapshot) {
		return // Already recorded for this minute
	}

	cutoff := time.Now().Add(-30 * time.Second)
	s1 := 0
	s2 := 0
	for _, sess := range vt.sessions {
		if sess.LastSeen.After(cutoff) && sess.isSustained() {
			if sess.Stream == "stream" {
				s1++
			} else if sess.Stream == "stream2" {
				s2++
			}
		}
	}

	vt.history = append(vt.history, MinuteSnapshot{
		Minute:         now,
		Stream1Viewers: s1,
		Stream2Viewers: s2,
	})

	// Retain up to 1440 minutes (24 hours) of history
	if len(vt.history) > 1440 {
		vt.history = vt.history[len(vt.history)-1440:]
	}
	vt.lastSnapshot = now
}

// CurrentCounts returns the active 30s window concurrent viewer count for stream (Salt TV One) and stream2 (Salt TV Two).
func (vt *VarnishWindowTracker) CurrentCounts() (int, int) {
	vt.mu.RLock()
	defer vt.mu.RUnlock()

	cutoff := time.Now().Add(-30 * time.Second)
	s1, s2 := 0, 0
	for _, sess := range vt.sessions {
		if sess.LastSeen.After(cutoff) && sess.isSustained() {
			if sess.Stream == "stream" {
				s1++
			} else if sess.Stream == "stream2" {
				s2++
			}
		}
	}
	return s1, s2
}

func (s *server) persistVarnishSnapshot(ctx context.Context) error {
	s1, s2 := globalVarnishTracker.CurrentCounts()
	now := time.Now().UTC().Truncate(time.Minute)

	if s.outbox != nil {
		payload := varnishSnapshotJob{
			Timestamp: now, Stream1: s1, Stream2: s2, ReceivedAt: time.Now().UTC(),
		}
		_, err := s.outbox.Enqueue(
			outboxKindVarnishSnapshot,
			fmt.Sprintf("varnish|%d|%d|%d", now.Unix(), s1, s2),
			payload,
			payload.ReceivedAt,
		)
		return err
	}
	return s.insertVarnishSnapshot(ctx, now, s1, s2)
}

func (s *server) insertVarnishSnapshot(ctx context.Context, ts time.Time, stream1, stream2 int) error {
	db, err := s.tsdbDB(ctx)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		`INSERT INTO public.varnish_stream_snapshots (timestamp, stream, viewers)
         VALUES ($1, 'stream', $2), ($1, 'stream2', $3)`,
		ts.UTC(), stream1, stream2,
	)
	return err
}

func (vt *VarnishWindowTracker) GetHistory(requestedMinutes int) []map[string]any {
	vt.mu.RLock()
	defer vt.mu.RUnlock()

	if requestedMinutes < 1 {
		requestedMinutes = 30
	}
	if requestedMinutes > 1440 {
		requestedMinutes = 1440
	}

	cutoff := time.Now().UTC().Add(-time.Duration(requestedMinutes) * time.Minute)
	var result []map[string]any

	for _, snap := range vt.history {
		if snap.Minute.After(cutoff) || snap.Minute.Equal(cutoff) {
			minuteIso := snap.Minute.Format(time.RFC3339)
			result = append(result, map[string]any{
				"minute":  minuteIso,
				"stream":  "stream",
				"viewers": snap.Stream1Viewers,
			})
			result = append(result, map[string]any{
				"minute":  minuteIso,
				"stream":  "stream2",
				"viewers": snap.Stream2Viewers,
			})
		}
	}

	// If history has fewer than 2 snapshots (e.g. initial startup), pre-fill recent minutes with current counts
	if len(result) == 0 {
		now := time.Now().UTC().Truncate(time.Minute)
		s1 := 0
		s2 := 0
		cutoffSess := time.Now().Add(-30 * time.Second)
		for _, sess := range vt.sessions {
			if sess.LastSeen.After(cutoffSess) && sess.isSustained() {
				if sess.Stream == "stream" {
					s1++
				} else if sess.Stream == "stream2" {
					s2++
				}
			}
		}
		for i := requestedMinutes - 1; i >= 0; i-- {
			t := now.Add(-time.Duration(i) * time.Minute)
			mIso := t.Format(time.RFC3339)
			result = append(result, map[string]any{
				"minute":  mIso,
				"stream":  "stream",
				"viewers": s1,
			})
			result = append(result, map[string]any{
				"minute":  mIso,
				"stream":  "stream2",
				"viewers": s2,
			})
		}
	}

	return result
}

// extractRequestPath extracts the path portion from either a raw HTTP request
// line ("GET http://host/tv2/live/chunk.m3u8?x=1 HTTP/1.1") or a plain URI.
func extractRequestPath(rawURI string) string {
	s := strings.TrimSpace(rawURI)
	if fields := strings.Fields(s); len(fields) >= 2 && (fields[0] == "GET" || fields[0] == "HEAD" || fields[0] == "POST" || fields[0] == "OPTIONS") {
		s = fields[1]
	}
	if qIdx := strings.Index(s, "?"); qIdx != -1 {
		s = s[:qIdx]
	}
	return strings.ToLower(s)
}

// isLivePlaybackURI returns true only for actual HLS/DASH playlist or media
// segment requests, excluding preview thumbnails (_preview/, .webp, .jpg, etc.).
func isLivePlaybackURI(rawURI string) bool {
	p := extractRequestPath(rawURI)
	if p == "" || strings.Contains(p, "_preview") {
		return false
	}
	for _, ext := range []string{".m3u8", ".m4s", ".ts", ".mp4", ".mpd", ".aac", ".fmp4", ".cmfv", ".cmfa"} {
		if strings.HasSuffix(p, ext) {
			return true
		}
	}
	return false
}

// parseVarnishLogLine parses either the tab-delimited format
// ("<ip>\t<request>\t<user-agent>") or legacy space-delimited ("<ip> <request>").
func parseVarnishLogLine(line string) (ip, rawURI, userAgent string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", "", ""
	}
	if strings.Contains(line, "\t") {
		parts := strings.SplitN(line, "\t", 3)
		ip = strings.TrimSpace(parts[0])
		if len(parts) >= 2 {
			rawURI = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			userAgent = strings.TrimSpace(parts[2])
		}
		return ip, rawURI, userAgent
	}
	parts := strings.SplitN(line, " ", 2)
	if len(parts) == 2 {
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), ""
	}
	return "", "", ""
}

// RecordHit processes a single log line without User-Agent (legacy wrapper).
func (vt *VarnishWindowTracker) RecordHit(ip, rawURI string) {
	vt.RecordHitWithUA(ip, rawURI, "")
}

// classifyVarnishUserAgent classifies a live viewer User-Agent into a high-level
// category ("app" | "browser" | "other") and a human-readable client label.
func classifyVarnishUserAgent(ua string) (category, client string) {
	u := strings.ToLower(strings.TrimSpace(ua))
	if u == "" || u == "-" {
		return "other", "Unknown"
	}
	switch {
	case strings.Contains(u, "saltmedia") || strings.Contains(u, "exoplayer") || strings.Contains(u, "dalvik"):
		return "app", "Android App"
	case strings.Contains(u, "applecoremedia"):
		if strings.Contains(u, "apple tv") {
			return "app", "Apple TV"
		}
		if strings.Contains(u, "ipad") {
			return "app", "iPadOS"
		}
		if strings.Contains(u, "macintosh") {
			return "browser", "macOS Safari"
		}
		return "app", "iOS (iPhone)"
	case strings.Contains(u, "edg/") || strings.Contains(u, "edga/") || strings.Contains(u, "edgios/"):
		return "browser", "Microsoft Edge"
	case strings.Contains(u, "firefox") || strings.Contains(u, "fxios"):
		return "browser", "Firefox"
	case strings.Contains(u, "opr/") || strings.Contains(u, "opera"):
		return "browser", "Opera"
	case strings.Contains(u, "chrome") || strings.Contains(u, "crios"):
		return "browser", "Chrome"
	case strings.Contains(u, "safari"):
		return "browser", "Safari"
	case strings.Contains(u, "vlc") || strings.Contains(u, "lavf") || strings.Contains(u, "ffmpeg") || strings.Contains(u, "mpv"):
		return "other", "External Player"
	case strings.Contains(u, "mozilla/5.0 (windows") || strings.Contains(u, "mozilla/5.0 (macintosh") || strings.Contains(u, "mozilla/5.0 (x11"):
		return "browser", "Web Browser"
	default:
		return "other", "Other"
	}
}

// RecordHitWithUA processes a single Varnish access log entry, distinguishing
// concurrent devices behind shared Wi-Fi/CGNAT IPs via ?session= or a hash of
// the User-Agent while ignoring non-playback requests like preview thumbnails.
func (vt *VarnishWindowTracker) RecordHitWithUA(ip, rawURI, userAgent string) {
	if ip == "" || ip == "-" {
		return
	}
	// Sanitize IP if port or proxy prefix attached
	if idx := strings.Index(ip, ":"); idx != -1 && !strings.Contains(ip, "]") && strings.Count(ip, ":") == 1 {
		ip = ip[:idx]
	}
	ip = strings.TrimSpace(ip)
	if net.ParseIP(ip) == nil {
		return // Reject malformed or mid-line chopped IP fragments
	}

	if !isLivePlaybackURI(rawURI) {
		return // Ignore preview thumbnails (.webp) and non-media requests
	}

	if ip != "" && ip != "-" {
		go globalGeoIPService.Lookup(ip)
	}

	// Identify stream name from request path (supports new /tv1/stream/ and /tv2/live/, and legacy /app/stream/)
	var stream string
	if strings.Contains(rawURI, "/tv2/") || strings.Contains(rawURI, "stream2") {
		stream = "stream2"
	} else if strings.Contains(rawURI, "/tv1/") || strings.Contains(rawURI, "/app/stream") || strings.Contains(rawURI, "stream") {
		stream = "stream"
	} else {
		return // Ignore non-live-stream traffic
	}

	// Extract session ID from query parameters if present
	sessionID := ""
	if qIdx := strings.Index(rawURI, "?"); qIdx != -1 {
		qs := rawURI[qIdx+1:]
		if sIdx := strings.Index(qs, "session="); sIdx != -1 {
			sub := qs[sIdx+8:]
			if amIdx := strings.Index(sub, "&"); amIdx != -1 {
				sessionID = sub[:amIdx]
			} else if spIdx := strings.Index(sub, " "); spIdx != -1 {
				sessionID = sub[:spIdx]
			} else {
				sessionID = sub
			}
		}
	}
	sessionID = strings.TrimSpace(sessionID)

	// When no explicit ?session= param is sent, hash User-Agent so distinct
	// devices/browsers behind shared Wi-Fi or mobile CGNAT IPs count separately.
	if sessionID == "" {
		ua := strings.TrimSpace(userAgent)
		if ua != "" && ua != "-" {
			sum := sha256.Sum256([]byte(ua))
			sessionID = "ua_" + hex.EncodeToString(sum[:4])
		}
	}

	category, clientLabel := classifyVarnishUserAgent(userAgent)

	key := fmt.Sprintf("%s:%s:%s", stream, ip, sessionID)

	now := time.Now()
	vt.mu.Lock()
	defer vt.mu.Unlock()
	if sess, ok := vt.sessions[key]; ok {
		if sess.SessionSaved || now.Sub(sess.LastSeen) > 90*time.Second {
			sess.SessionStart = now
			sess.SessionSaved = false
		}
		if sess.Category == "" || sess.Category == "other" {
			sess.Category = category
			sess.Client = clientLabel
		}
		sess.LastSeen = now
	} else {
		vt.sessions[key] = &VarnishViewerSession{
			Stream:       stream,
			ClientIP:     ip,
			SessionID:    sessionID,
			Category:     category,
			Client:       clientLabel,
			SessionStart: now,
			LastSeen:     now,
		}
	}
}

// HarvestEndedSessions finds Varnish viewer sessions that have been idle for
// at least idleThreshold (e.g. 90s), marks them saved without removing them
// from the 120-minute GeoIP window, and returns their duration records.
func (vt *VarnishWindowTracker) HarvestEndedSessions(idleThreshold time.Duration) []endedVarnishSession {
	now := time.Now()
	cutoff := now.Add(-idleThreshold)

	vt.mu.Lock()
	defer vt.mu.Unlock()

	var ended []endedVarnishSession
	for _, sess := range vt.sessions {
		if sess.SessionSaved || !sess.LastSeen.Before(cutoff) {
			continue
		}
		sess.SessionSaved = true
		start := sess.SessionStart
		if start.IsZero() {
			start = sess.LastSeen
		}
		dur := int64(sess.LastSeen.Sub(start).Seconds())
		if dur < int64(varnishMinSustainedPlayback.Seconds()) {
			continue // Ignore short prewarm bursts / accidental taps (<15s)
		}
		if dur > 14400 {
			dur = 14400 // cap at 4 hours
		}
		ended = append(ended, endedVarnishSession{
			Stream:          sess.Stream,
			ClientIP:        sess.ClientIP,
			SessionID:       sess.SessionID,
			SessionStart:    start,
			SessionEnd:      sess.LastSeen,
			DurationSeconds: dur,
		})
	}
	return ended
}

// startVarnishSessionHarvester periodically persists ended Varnish Live TV
// sessions (Web + Mobile + Smart TV) into TimescaleDB content_sessions.
func (s *server) startVarnishSessionHarvester() {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			ended := globalVarnishTracker.HarvestEndedSessions(90 * time.Second)
			if len(ended) == 0 {
				continue
			}
			now := time.Now().UTC()
			epgCtx, epgCancel := context.WithTimeout(context.Background(), 5*time.Second)
			epgByStation := s.getTvEpgCached(epgCtx)
			epgCancel()

			rows := make([]map[string]any, 0, len(ended))
			for _, es := range ended {
				uidSeed := es.ClientIP
				if es.SessionID != "" {
					uidSeed = es.ClientIP + "|" + es.SessionID
				}
				sum := sha256.Sum256([]byte(uidSeed))
				uid := "tv_" + hex.EncodeToString(sum[:8])
				station := "Salt TV One"
				cid := "Salt TV One"
				if es.Stream == "stream2" {
					station = "Salt TV Two"
					cid = "Salt TV Two"
				}
				var progDur any
				if matched := matchTvEpgProgram(epgByStation[station], es.SessionEnd); matched != nil {
					if matched.TvProgramID != "" {
						cid = matched.TvProgramID
					} else if strings.TrimSpace(matched.ProgramName) != "" {
						cid = strings.TrimSpace(matched.ProgramName)
					}
					if sMin, ok1 := parseHHMMMinutes(matched.StartTime); ok1 {
						if eMin, ok2 := parseHHMMMinutes(matched.EndTime); ok2 {
							durMin := eMin - sMin
							if durMin <= 0 {
								durMin += 1440
							}
							progDur = float64(durMin * 60)
						}
					}
				}
				rows = append(rows, map[string]any{
					"user_id":                  uid,
					"content_id":               cid,
					"content_type":             "tv",
					"session_start_time":       es.SessionStart.UTC(),
					"total_watch_time_seconds": float64(es.DurationSeconds),
					"end_reason":               "stream_ended",
					"program_duration_seconds": progDur,
					"timestamp":                es.SessionEnd.UTC(),
					"received_at":              now,
				})
			}
			if s.outbox != nil {
				payload := analyticsRowsJob{Table: "content_sessions", Rows: rows, ReceivedAt: now}
				dedupe := fmt.Sprintf("varnish_sess|%d|%d", now.Unix(), len(rows))
				if _, err := s.outbox.Enqueue(outboxKindAnalyticsRows, dedupe, payload, now); err != nil {
					log.Printf("[VarnishSessions] outbox enqueue failed: %v", err)
				}
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				if err := s.insertRowsJSON(ctx, "content_sessions", rows); err != nil {
					log.Printf("[VarnishSessions] insert failed: %v", err)
				}
				cancel()
			}
		}
	}()
}

// CleanupExpired prunes sessions older than windowDuration.
func (vt *VarnishWindowTracker) CleanupExpired(windowDuration time.Duration) {
	vt.mu.Lock()
	defer vt.mu.Unlock()
	cutoff := time.Now().Add(-windowDuration)
	for k, sess := range vt.sessions {
		if sess.LastSeen.Before(cutoff) {
			delete(vt.sessions, k)
		}
	}
}

func (vt *VarnishWindowTracker) StartCleanupLoop(interval, windowDuration time.Duration) {
	ticker := time.NewTicker(interval)
	for range ticker.C {
		vt.CleanupExpired(windowDuration)
	}
}

func (vt *VarnishWindowTracker) GetActiveViewerIPs(windowDuration time.Duration) []string {
	vt.mu.RLock()
	defer vt.mu.RUnlock()

	cutoff := time.Now().Add(-windowDuration)
	ipMap := make(map[string]bool)
	for _, sess := range vt.sessions {
		if sess.LastSeen.After(cutoff) && sess.isSustained() {
			if sess.ClientIP != "" && sess.ClientIP != "-" {
				ipMap[sess.ClientIP] = true
			}
		}
	}

	ips := make([]string, 0, len(ipMap))
	for ip := range ipMap {
		ips = append(ips, ip)
	}
	return ips
}

type PlatformSummary struct {
	App     int `json:"app"`
	Browser int `json:"browser"`
	Other   int `json:"other"`
}

type ClientBreakdownItem struct {
	Client   string `json:"client"`
	Category string `json:"category"` // "app" | "browser" | "other"
	Viewers  int    `json:"viewers"`
	TV1      int    `json:"tv1"`
	TV2      int    `json:"tv2"`
}

type LiveStatsSummary struct {
	TotalViewers    int                        `json:"viewers"`
	StreamCounts    map[string]int             `json:"streams"`
	Platforms       PlatformSummary            `json:"platforms"`
	StreamPlatforms map[string]PlatformSummary `json:"stream_platforms"`
	Clients         []ClientBreakdownItem      `json:"clients"`
	WindowSeconds   int                        `json:"window_seconds"`
}

func (vt *VarnishWindowTracker) GetStats(windowDuration time.Duration) LiveStatsSummary {
	vt.mu.RLock()
	defer vt.mu.RUnlock()

	cutoff := time.Now().Add(-windowDuration)
	streamCounts := map[string]int{
		"tv1/stream":          0,
		"tv2/live":            0,
		"tv1/stream/abr.m3u8": 0,
		"tv2/live/abr.m3u8":   0,
	}
	var platforms PlatformSummary
	tv1Plat := PlatformSummary{}
	tv2Plat := PlatformSummary{}
	clientMap := map[string]*ClientBreakdownItem{}
	total := 0

	for _, sess := range vt.sessions {
		if sess.LastSeen.After(cutoff) && sess.isSustained() {
			total++
			cat := sess.Category
			if cat == "" {
				cat = "other"
			}
			cl := sess.Client
			if cl == "" {
				cl = "Unknown"
			}

			switch cat {
			case "app":
				platforms.App++
			case "browser":
				platforms.Browser++
			default:
				platforms.Other++
			}

			item, ok := clientMap[cl]
			if !ok {
				item = &ClientBreakdownItem{Client: cl, Category: cat}
				clientMap[cl] = item
			}
			item.Viewers++

			if sess.Stream == "stream" {
				streamCounts["tv1/stream"]++
				streamCounts["tv1/stream/abr.m3u8"]++
				item.TV1++
				switch cat {
				case "app":
					tv1Plat.App++
				case "browser":
					tv1Plat.Browser++
				default:
					tv1Plat.Other++
				}
			} else if sess.Stream == "stream2" {
				streamCounts["tv2/live"]++
				streamCounts["tv2/live/abr.m3u8"]++
				item.TV2++
				switch cat {
				case "app":
					tv2Plat.App++
				case "browser":
					tv2Plat.Browser++
				default:
					tv2Plat.Other++
				}
			}
		}
	}

	clients := make([]ClientBreakdownItem, 0, len(clientMap))
	for _, item := range clientMap {
		clients = append(clients, *item)
	}
	sort.Slice(clients, func(i, j int) bool {
		if clients[i].Viewers != clients[j].Viewers {
			return clients[i].Viewers > clients[j].Viewers
		}
		return clients[i].Client < clients[j].Client
	})

	return LiveStatsSummary{
		TotalViewers: total,
		StreamCounts: streamCounts,
		Platforms:    platforms,
		StreamPlatforms: map[string]PlatformSummary{
			"tv1/stream": tv1Plat,
			"tv2/live":   tv2Plat,
		},
		Clients:       clients,
		WindowSeconds: int(windowDuration.Seconds()),
	}
}

// startVarnishUDPListener opens a UDP socket to receive real-time Varnish log lines.
func startVarnishUDPListener(port string) {
	pc, err := net.ListenPacket("udp", ":"+port)
	if err != nil {
		log.Printf("[VarnishUDP] Failed to listen on :%s: %v", port, err)
		return
	}
	defer pc.Close()
	log.Printf("[VarnishUDP] Listening for Varnish logs on UDP port :%s", port)

	buf := make([]byte, 65535)
	dropNextFirst := false
	for {
		n, _, err := pc.ReadFrom(buf)
		if err != nil {
			log.Printf("[VarnishUDP] Read error: %v", err)
			time.Sleep(1 * time.Second)
			continue
		}
		chunk := string(buf[:n])
		lines := strings.Split(chunk, "\n")
		// nc -u chunks stdin on buffer boundaries, splitting lines mid-IP or mid-UA.
		// Drop both halves of any split line across multi-line datagrams so truncated
		// IPs/User-Agents never spawn phantom viewer keys.
		if dropNextFirst && len(lines) > 1 {
			lines = lines[1:]
		}
		incompleteTail := len(lines) > 1 && !strings.HasSuffix(chunk, "\n")
		if incompleteTail {
			lines = lines[:len(lines)-1]
		}
		dropNextFirst = incompleteTail
		for _, line := range lines {
			ip, rawURI, ua := parseVarnishLogLine(line)
			if ip != "" && rawURI != "" {
				globalVarnishTracker.RecordHitWithUA(ip, rawURI, ua)
			}
		}
	}
}

// handleIngestVarnishLog enables HTTP POST batch ingestion of Varnish log lines.
func (s *server) handleIngestVarnishLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	lines := strings.Split(string(body), "\n")
	count := 0
	for _, line := range lines {
		ip, rawURI, ua := parseVarnishLogLine(line)
		if ip != "" && rawURI != "" {
			globalVarnishTracker.RecordHitWithUA(ip, rawURI, ua)
			count++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "ingested": count})
}
