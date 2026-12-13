package main

import "testing"

func TestParseWhatsAppPitchCompact(t *testing.T) {
	d, err := parseWhatsAppPitch("@pitch TV, Website: Budget speech delayed\nMinistry says the reading will happen next week.")
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "Budget speech delayed" {
		t.Fatalf("title=%q", d.Title)
	}
	if len(d.Platforms) != 2 || d.Platforms[0] != "tv" || d.Platforms[1] != "website" {
		t.Fatalf("platforms=%v", d.Platforms)
	}
	if d.Summary == "" || d.Brief == "" {
		t.Fatalf("expected summary and brief: %+v", d)
	}
}

func TestParseWhatsAppPitchLabelled(t *testing.T) {
	d, err := parseWhatsAppPitch("@pitch\nTitle: Fuel prices\nPlatforms: Radio / Website\nPriority: high\nDue: 2026-12-20\nSummary: Prices rose again.\nBrief: Details here.")
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "Fuel prices" || d.Priority != "high" || d.DueDate != "2026-12-20" {
		t.Fatalf("unexpected draft: %+v", d)
	}
	if len(d.Platforms) != 2 || d.Platforms[0] != "radio" || d.Platforms[1] != "website" {
		t.Fatalf("platforms=%v", d.Platforms)
	}
}

func TestParseWhatsAppPitchRequiresPlatformsAndBrief(t *testing.T) {
	if _, err := parseWhatsAppPitch("@pitch A simple pitch\nSome brief text"); err == nil {
		t.Fatal("expected missing platforms to fail")
	}
	if _, err := parseWhatsAppPitch("@pitch TV, Website: A simple pitch"); err == nil {
		t.Fatal("expected missing brief to fail")
	}
}

func TestParseWhatsAppPitchRejectsMissingTitle(t *testing.T) {
	if _, err := parseWhatsAppPitch("@pitch"); err == nil {
		t.Fatal("expected empty pitch to fail")
	}
}

func TestParseWhatsAppPitchPeriodSeparator(t *testing.T) {
	d, err := parseWhatsAppPitch("@pitch  TV, website. International day for special gifted people.\nBody text.")
	if err != nil {
		t.Fatal(err)
	}
	if d.Title != "International day for special gifted people." {
		t.Fatalf("title=%q", d.Title)
	}
	if len(d.Platforms) != 2 || d.Platforms[0] != "tv" || d.Platforms[1] != "website" {
		t.Fatalf("platforms=%v", d.Platforms)
	}
}
