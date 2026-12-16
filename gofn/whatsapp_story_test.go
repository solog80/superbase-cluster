package main

import (
	"strings"
	"testing"
)

func TestWhatsAppFilePitchCommand(t *testing.T) {
	for _, msg := range []string{"FILE", "file", "  START ", "@file", "#start"} {
		if !isWhatsAppFilePitchCommand(msg) {
			t.Fatalf("expected %q to match file pitch command", msg)
		}
	}
	for _, msg := range []string{"file this later", "starting now", "@story", "hello"} {
		if isWhatsAppFilePitchCommand(msg) {
			t.Fatalf("did not expect %q to match file pitch command", msg)
		}
	}
}

func TestIsConvertiblePitchStatus(t *testing.T) {
	for _, st := range []string{"approved", "assigned", "accepted", " APPROVED "} {
		if !isConvertiblePitchStatus(st) {
			t.Fatalf("expected status %q to be convertible", st)
		}
	}
	for _, st := range []string{"pending", "rejected", "converted", "cancelled", ""} {
		if isConvertiblePitchStatus(st) {
			t.Fatalf("did not expect status %q to be convertible", st)
		}
	}
}

func TestFormatWhatsAppPitchPickerAndOptions(t *testing.T) {
	opts := []whatsAppPitchOption{
		{ID: "p1", Title: "Wakiso Road Works", Platforms: []string{"tv", "radio"}},
		{ID: "p2", Title: "Kampala Market Update", Platforms: []string{"website"}},
	}
	msg := formatWhatsAppPitchPicker(opts, true)
	for _, want := range []string{
		"Salt Media News Desk",
		"1. Wakiso Road Works (TV, Radio)",
		"2. Kampala Market Update (Website)",
		"0. New story (not from a pitch)",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("picker missing %q in:\n%s", want, msg)
		}
	}

	parsed := parseWhatsAppPitchOptions([]any{
		map[string]any{"id": "p1", "title": "Wakiso Road Works", "platforms": []any{"tv", "radio"}},
	})
	if len(parsed) != 1 || parsed[0].ID != "p1" || len(parsed[0].Platforms) != 2 {
		t.Fatalf("unexpected parsed options: %+v", parsed)
	}
}

func TestExtractWhatsAppMediaURLs(t *testing.T) {
	urls := extractWhatsAppMediaURLs("Here is the clip: https://drive.google.com/file/d/abc123/view?usp=sharing, thanks!")
	if len(urls) != 1 || urls[0] != "https://drive.google.com/file/d/abc123/view?usp=sharing" {
		t.Fatalf("unexpected urls: %+v", urls)
	}
	smashURLs := extractWhatsAppMediaURLs("https://fromsmash.com/ZHDFaKQn6e-dt")
	if len(smashURLs) != 1 || smashURLs[0] != "https://fromsmash.com/ZHDFaKQn6e-dt" {
		t.Fatalf("unexpected smash urls: %+v", smashURLs)
	}
	if got := extractWhatsAppMediaURLs("DONE"); len(got) != 0 {
		t.Fatalf("expected no urls for plain text, got %+v", got)
	}
}

func TestDetectStoryProviderFromSmash(t *testing.T) {
	if got := detectStoryProvider("https://fromsmash.com/ZHDFaKQn6e-dt"); got != "fromsmash" {
		t.Fatalf("expected fromsmash provider, got %q", got)
	}
	if got := storyProviderLabel("fromsmash"); got != "Smash" {
		t.Fatalf("expected Smash label, got %q", got)
	}
}
