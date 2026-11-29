package main

import (
	"testing"
	"time"
)

func TestAggregateVarnishTvRowsAndMerge(t *testing.T) {
	epg := map[string][]tvEpgItem{
		"Salt TV One": {
			{
				StationID:   "Salt TV One",
				ProgramName: "ENJIRI",
				StartTime:   "01:00",
				EndTime:     "03:00",
				Days:        "Sunday, Monday",
				Thumbnail:   "https://example.com/enjiri.webp",
				TvProgramID: "salt_tv_one_enjiri_0100",
			},
			{
				StationID:   "Salt TV One",
				ProgramName: "Worship",
				StartTime:   "23:00",
				EndTime:     "01:00",
				Days:        "Saturday",
				Thumbnail:   "https://example.com/worship.webp",
				TvProgramID: "salt_tv_one_worship_2300",
			},
		},
		"Salt TV Two": {
			{
				StationID:   "Salt TV Two",
				ProgramName: "Music",
				StartTime:   "00:00",
				EndTime:     "24:00",
				Days:        "",
				Thumbnail:   "https://example.com/music.webp",
				TvProgramID: "salt_tv_two_music_0000",
			},
		},
	}

	// Sunday 2026-11-29 UTC
	t0030 := time.Date(2026, 11, 29, 0, 30, 0, 0, time.UTC) // Saturday crossover Worship
	t0115 := time.Date(2026, 11, 29, 1, 15, 0, 0, time.UTC) // Sunday ENJIRI
	t0116 := time.Date(2026, 11, 29, 1, 16, 0, 0, time.UTC) // Sunday ENJIRI

	rows := []varnishSnapshotRow{
		{Timestamp: t0030, Station: "Salt TV One", Viewers: 20},
		{Timestamp: t0115, Station: "Salt TV One", Viewers: 40},
		{Timestamp: t0116, Station: "Salt TV One", Viewers: 50},
		{Timestamp: t0115, Station: "Salt TV Two", Viewers: 15},
		{Timestamp: t0116, Station: "Salt TV Two", Viewers: 25},
	}

	sum := aggregateVarnishTvRows(rows, epg)
	if !sum.HasData {
		t.Fatal("expected HasData=true")
	}
	// Watch time: (20+40+50+15+25) * 60 = 150 * 60 = 9000s
	if sum.TotalWatchSeconds != 9000 {
		t.Fatalf("expected TotalWatchSeconds=9000, got %d", sum.TotalWatchSeconds)
	}
	// Combined peak on 2026-11-29: at 01:16 -> 50 + 25 = 75
	if sum.EstimatedUsers != 75 {
		t.Fatalf("expected EstimatedUsers=75, got %d", sum.EstimatedUsers)
	}
	// Shows: ENJIRI (peak 50), Music (peak 25), Worship (peak 20) -> TotalViews = 95
	if sum.TotalViews != 95 {
		t.Fatalf("expected TotalViews=95, got %d", sum.TotalViews)
	}
	if len(sum.Shows) != 3 {
		t.Fatalf("expected 3 shows, got %d", len(sum.Shows))
	}
	if str(sum.Shows[0]["contentName"]) != "ENJIRI" || int64(num(sum.Shows[0]["views"])) != 50 {
		t.Fatalf("unexpected top show: %+v", sum.Shows[0])
	}
	if sum.HourlyViews[1] != 75 || sum.HourlyViews[0] != 20 {
		t.Fatalf("unexpected hourly views: h0=%d h1=%d", sum.HourlyViews[0], sum.HourlyViews[1])
	}

	// Verify merge preserves radio + ondemand while replacing TV
	sum.VodViews = 12
	sum.VodUsers = 5
	sum.VodWatchSeconds = 600
	sum.WatchSessions = 20
	sum.AverageWatchSeconds = 450
	sum.WatchDistribution = buildOrderedBuckets("watch", 5, 6, 4, 3, 2, 0, 0)
	sum.TotalListenSeconds = 120000
	sum.ListenSessions = 100
	sum.AverageListenSeconds = 694
	sum.ListenDistribution = buildOrderedBuckets("listen", 30, 35, 20, 10, 5, 0, 0)

	merged := map[string]any{
		"totalViews":            float64(10),
		"uniqueUsers":           float64(4),
		"totalWatchTimeSeconds": float64(500),
		"topContent": []any{
			map[string]any{"contentType": "tv", "contentName": "Old App TV", "views": float64(5)},
			map[string]any{"contentType": "radio", "contentName": "ENJIIRI", "views": float64(71)},
			map[string]any{"contentType": "ondemand", "contentName": "Episode 1", "views": float64(12)},
		},
		"contentTypeBreakdown": []any{
			map[string]any{"type": "radio", "views": float64(132), "uniqueUsers": float64(49), "totalWatchTime": float64(350000)},
		},
		"stationPerformance": []any{
			map[string]any{"name": "Salt FM", "views": float64(100), "time": float64(350000)},
		},
	}

	s := &server{}
	s.mergeVarnishTvAnalytics(merged, sum)

	if merged["tvSource"] != "varnish_snapshots" {
		t.Fatalf("expected tvSource=varnish_snapshots, got %v", merged["tvSource"])
	}
	// totalWatchTimeSeconds = 9000 (TV) + 600 (VOD) = 9600
	if int64(num(merged["totalWatchTimeSeconds"])) != 9600 {
		t.Fatalf("expected totalWatchTimeSeconds=9600, got %v", merged["totalWatchTimeSeconds"])
	}
	// totalViews = 95 (TV) + 12 (VOD) + 132 (Radio) = 239
	if int64(num(merged["totalViews"])) != 239 {
		t.Fatalf("expected totalViews=239, got %v", merged["totalViews"])
	}
	// contentTypeBreakdown should have tv, radio, ondemand
	if len(asSlice(merged["contentTypeBreakdown"])) != 3 {
		t.Fatalf("expected 3 contentTypeBreakdown entries, got %d", len(asSlice(merged["contentTypeBreakdown"])))
	}
	// topContent should have 3 varnish TV + 1 radio + 1 ondemand = 5 items (Old App TV removed)
	tc := asSlice(merged["topContent"])
	if len(tc) != 5 {
		t.Fatalf("expected 5 topContent entries, got %d", len(tc))
	}
	if int64(num(merged["averageWatchTimeSeconds"])) != 450 {
		t.Fatalf("expected averageWatchTimeSeconds=450, got %v", merged["averageWatchTimeSeconds"])
	}
	if int64(num(merged["totalListeningTimeSeconds"])) != 120000 || int64(num(merged["averageListeningTimeSeconds"])) != 694 {
		t.Fatalf("unexpected listening totals: total=%v avg=%v", merged["totalListeningTimeSeconds"], merged["averageListeningTimeSeconds"])
	}
	if int64(num(merged["totalSessions"])) != 120 {
		t.Fatalf("expected totalSessions=120, got %v", merged["totalSessions"])
	}
	if len(asSlice(merged["watchTimeDistribution"])) != 14 {
		t.Fatalf("expected 14 watchTimeDistribution entries (7 watch + 7 listen), got %d", len(asSlice(merged["watchTimeDistribution"])))
	}
}

func TestVarnishSessionHarvester(t *testing.T) {
	vt := &VarnishWindowTracker{sessions: map[string]*VarnishViewerSession{}}
	now := time.Now()
	vt.sessions["stream:1.2.3.4:"] = &VarnishViewerSession{
		Stream:       "stream",
		ClientIP:     "1.2.3.4",
		SessionStart: now.Add(-15 * time.Minute),
		LastSeen:     now.Add(-2 * time.Minute),
	}
	vt.sessions["stream2:5.6.7.8:"] = &VarnishViewerSession{
		Stream:       "stream2",
		ClientIP:     "5.6.7.8",
		SessionStart: now.Add(-5 * time.Minute),
		LastSeen:     now.Add(-10 * time.Second), // still active
	}

	ended := vt.HarvestEndedSessions(90 * time.Second)
	if len(ended) != 1 {
		t.Fatalf("expected 1 ended session, got %d", len(ended))
	}
	if ended[0].Stream != "stream" || ended[0].DurationSeconds != 780 {
		t.Fatalf("unexpected ended session: %+v", ended[0])
	}
	// Second harvest should not double-emit
	if second := vt.HarvestEndedSessions(90 * time.Second); len(second) != 0 {
		t.Fatalf("expected 0 sessions on second harvest, got %d", len(second))
	}
}

func TestVarnishRecordHitWithUAAndPreviewFilter(t *testing.T) {
	vt := &VarnishWindowTracker{
		sessions: make(map[string]*VarnishViewerSession),
	}

	// Preview thumbnails must NOT count as live viewers
	ip, uri, ua := parseVarnishLogLine("41.210.157.218\tGET http://stream.salttelevision.com/tv1/stream_preview/thumb.webp?t=123 HTTP/1.1\tMozilla/5.0 Firefox/161.0")
	vt.RecordHitWithUA(ip, uri, ua)
	ip, uri, ua = parseVarnishLogLine("41.210.157.218\tGET http://stream.salttelevision.com/tv2/live_preview/thumb.webp?t=123 HTTP/1.1\tMozilla/5.0 Firefox/161.0")
	vt.RecordHitWithUA(ip, uri, ua)

	s1, s2 := vt.CurrentCounts()
	if s1 != 0 || s2 != 0 {
		t.Fatalf("expected preview thumbnails to be ignored (0,0), got (%d,%d)", s1, s2)
	}

	// Same Wi-Fi IP watching Salt TV Two on Firefox (video + audio + .m4s) and iPhone (video + audio)
	lines := []string{
		"41.210.157.218\tGET http://stream.salttelevision.com/tv2/live/chunklist_3_video_llhls.m3u8?_HLS_msn=1 HTTP/1.1\tMozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:161.0) Gecko/20100101 Firefox/161.0",
		"41.210.157.218\tGET http://stream.salttelevision.com/tv2/live/chunklist_1_audio_llhls.m3u8?_HLS_msn=1 HTTP/1.1\tMozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:161.0) Gecko/20100101 Firefox/161.0",
		"41.210.157.218\tGET http://stream.salttelevision.com/tv2/live/seg_3_1_video_llhls.m4s HTTP/1.1\tMozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:161.0) Gecko/20100101 Firefox/161.0",
		"41.210.157.218\tGET http://stream.salttelevision.com/tv2/live/chunklist_4_video_llhls.m3u8?_HLS_msn=2 HTTP/1.1\tAppleCoreMedia/1.0.0.24B156 (iPhone; U; CPU OS 27_2_1 like Mac OS X; en_us)",
		"41.210.157.218\tGET http://stream.salttelevision.com/tv2/live/part_1_2_0_audio_llhls.m4s HTTP/1.1\tAppleCoreMedia/1.0.0.24B156 (iPhone; U; CPU OS 27_2_1 like Mac OS X; en_us)",
	}
	for _, l := range lines {
		pIP, pURI, pUA := parseVarnishLogLine(l)
		vt.RecordHitWithUA(pIP, pURI, pUA)
	}

	// Brand-new burst (<15s sustained playback, e.g. Home prewarm) must be filtered out
	s1, s2 = vt.CurrentCounts()
	if s1 != 0 || s2 != 0 {
		t.Fatalf("expected (0, 0) viewers before 15s sustained playback, got (%d, %d)", s1, s2)
	}

	// Simulate sustained playback (>= 15s) for both devices
	for _, sess := range vt.sessions {
		sess.SessionStart = sess.LastSeen.Add(-20 * time.Second)
	}

	s1, s2 = vt.CurrentCounts()
	if s1 != 0 || s2 != 2 {
		t.Fatalf("expected (0, 2) viewers for Mac Firefox + iPhone on same IP after >=15s, got (%d, %d)", s1, s2)
	}

	// Verify platform & client breakdown on GetStats
	st := vt.GetStats(30 * time.Second)
	if st.Platforms.App != 1 || st.Platforms.Browser != 1 || st.Platforms.Other != 0 {
		t.Fatalf("expected App=1 Browser=1 Other=0, got %+v", st.Platforms)
	}
	if len(st.Clients) != 2 {
		t.Fatalf("expected 2 client breakdown rows, got %+v", st.Clients)
	}
	if st.StreamPlatforms["tv2/live"].App != 1 || st.StreamPlatforms["tv2/live"].Browser != 1 {
		t.Fatalf("expected tv2/live App=1 Browser=1, got %+v", st.StreamPlatforms["tv2/live"])
	}

	// Chopped / invalid IPs must be rejected
	vt.RecordHitWithUA("157.218", "GET /tv2/live/chunk.m3u8 HTTP/1.1", "Mozilla/5.0 Firefox/161.0")
	if _, s2After := vt.CurrentCounts(); s2After != 2 {
		t.Fatalf("expected malformed IP to be ignored, got s2=%d", s2After)
	}
}
