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
}
