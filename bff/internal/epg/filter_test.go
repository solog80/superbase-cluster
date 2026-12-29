package epg

import (
	"slices"
	"testing"
	"time"
)

func makeProgram(name, days, start, end string) map[string]any {
	return map[string]any{
		"programName": name,
		"days":        days,
		"startTime":   start,
		"endTime":     end,
		"image":       "image-" + name,
	}
}

func samplePayload() map[string]any {
	return map[string]any{
		"success": true,
		"source":  "test",
		"data": map[string]any{
			"tv": map[string]any{
				"Salt TV One": map[string]any{
					"stationUrl":      "https://tv.example/live.m3u8",
					"stationImageUrl": nil,
					"programs": []any{
						makeProgram("ENJIRI", "Monday, Tuesday, Wednesday, Thursday, Friday", "01:00", "03:00"),
						makeProgram("MUSIC", "Monday, Tuesday, Wednesday, Thursday, Friday, Sunday", "21:00", "00:00"),
					},
				},
				"Salt TV Two": map[string]any{
					"stationUrl":      "https://tv2.example/live.m3u8",
					"stationImageUrl": nil,
					"programs": []any{
						makeProgram("WEEKEND", "Saturday", "03:00", "05:00"),
					},
				},
			},
			"radio": map[string]any{
				"stationUrl":      "https://radio.example/live.m3u8",
				"stationImageUrl": nil,
				"programs": []any{
					makeProgram("MUSIC", "Monday, Tuesday, Wednesday, Thursday, Friday, Sunday", "21:00", "00:00"),
					makeProgram("WEEKEND BREAKFAST", "Saturday", "03:00", "05:00"),
				},
			},
		},
	}
}

func programNames(raw any) []string {
	list, _ := raw.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			if name, ok := m["programName"].(string); ok {
				out = append(out, name)
			}
		}
	}
	return out
}

func TestFilterForWindow_NewYorkFriday(t *testing.T) {
	// Fri 2026-10-23 00:00 EDT = 04:00Z -> Sat 04:00Z.
	filtered := FilterForWindow(
		samplePayload(),
		time.Date(2026, 10, 23, 4, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 24, 4, 0, 0, 0, time.UTC),
	)

	data := filtered["data"].(map[string]any)
	tv := data["tv"].(map[string]any)
	one := tv["Salt TV One"].(map[string]any)
	oneNames := programNames(one["programs"])
	if !slices.Contains(oneNames, "MUSIC") || slices.Contains(oneNames, "ENJIRI") {
		t.Fatalf("unexpected Salt TV One programs: %v", oneNames)
	}

	two := tv["Salt TV Two"].(map[string]any)
	twoNames := programNames(two["programs"])
	if !slices.Contains(twoNames, "WEEKEND") {
		t.Fatalf("expected WEEKEND in Salt TV Two, got %v", twoNames)
	}

	radio := data["radio"].(map[string]any)
	radioNames := programNames(radio["programs"])
	if !slices.Contains(radioNames, "MUSIC") || !slices.Contains(radioNames, "WEEKEND BREAKFAST") {
		t.Fatalf("unexpected radio programs: %v", radioNames)
	}
}

func TestFilterForWindow_EATSaturdayOvernight(t *testing.T) {
	// Sat 2026-10-24 00:00 EAT = Fri 21:00Z -> Sat 21:00Z.
	filtered := FilterForWindow(
		samplePayload(),
		time.Date(2026, 10, 23, 21, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 24, 21, 0, 0, 0, time.UTC),
	)

	data := filtered["data"].(map[string]any)
	radioNames := programNames(data["radio"].(map[string]any)["programs"])
	if !slices.Contains(radioNames, "MUSIC") || !slices.Contains(radioNames, "WEEKEND BREAKFAST") {
		t.Fatalf("unexpected radio programs: %v", radioNames)
	}

	oneNames := programNames(data["tv"].(map[string]any)["Salt TV One"].(map[string]any)["programs"])
	if !slices.Contains(oneNames, "MUSIC") {
		t.Fatalf("expected MUSIC in Salt TV One, got %v", oneNames)
	}
}

func TestFilterForWindow_PreservesRadioMetadataWhenEmpty(t *testing.T) {
	filtered := FilterForWindow(
		samplePayload(),
		time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 20, 7, 0, 0, 0, time.UTC),
	)

	radio := filtered["data"].(map[string]any)["radio"].(map[string]any)
	if radio["stationUrl"] != "https://radio.example/live.m3u8" {
		t.Fatalf("expected stationUrl preserved, got %v", radio["stationUrl"])
	}
	if len(programNames(radio["programs"])) != 0 {
		t.Fatalf("expected empty radio programs, got %v", radio["programs"])
	}
}

func TestFilterForWindow_InterruptiveAbsoluteTimestamps(t *testing.T) {
	payload := samplePayload()
	radio := payload["data"].(map[string]any)["radio"].(map[string]any)
	progs := radio["programs"].([]any)
	progs = append(progs, map[string]any{
		"programName":    "SPECIAL EVENT",
		"days":           "Monday, Tuesday, Wednesday, Thursday, Friday, Saturday, Sunday",
		"startTime":      "00:00",
		"endTime":        "23:59",
		"isInterruptive": true,
		"shouldShow":     true,
		"startDate":      "2026-10-24T06:00:00+00:00",
		"endDate":        "2026-10-24T08:00:00+00:00",
	})
	radio["programs"] = progs

	overlapping := FilterForWindow(
		payload,
		time.Date(2026, 10, 24, 5, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 24, 9, 0, 0, 0, time.UTC),
	)
	if !slices.Contains(programNames(overlapping["data"].(map[string]any)["radio"].(map[string]any)["programs"]), "SPECIAL EVENT") {
		t.Fatalf("expected SPECIAL EVENT in overlapping window")
	}

	outside := FilterForWindow(
		payload,
		time.Date(2026, 10, 24, 9, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 24, 10, 0, 0, 0, time.UTC),
	)
	if slices.Contains(programNames(outside["data"].(map[string]any)["radio"].(map[string]any)["programs"]), "SPECIAL EVENT") {
		t.Fatalf("did not expect SPECIAL EVENT outside its window")
	}
}

func TestFilterForWindow_EmptyTVMapWhenNoStationOverlaps(t *testing.T) {
	filtered := FilterForWindow(
		samplePayload(),
		time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 20, 7, 0, 0, 0, time.UTC),
	)
	tv := filtered["data"].(map[string]any)["tv"].(map[string]any)
	if len(tv) != 0 {
		t.Fatalf("expected empty tv map, got %v", tv)
	}
}
