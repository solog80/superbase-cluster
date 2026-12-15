package main

import "testing"

func TestParseStoryFilingSelectionByName(t *testing.T) {
	pending := []map[string]any{
		{"id": "tv", "platform": "tv"},
		{"id": "radio", "platform": "radio"},
		{"id": "social", "platform": "social"},
	}
	got, ok := parseStoryFilingSelection("TV, Social media", pending)
	if !ok || len(got) != 2 || got[0] != "tv" || got[1] != "social" {
		t.Fatalf("got %v ok=%v", got, ok)
	}
	got, ok = parseStoryFilingSelection("radio and social", pending)
	if !ok || len(got) != 2 || got[0] != "radio" || got[1] != "social" {
		t.Fatalf("got %v ok=%v", got, ok)
	}
	got, ok = parseStoryFilingSelection("all", pending)
	if !ok || len(got) != 3 {
		t.Fatalf("all got %v ok=%v", got, ok)
	}
	if _, ok := parseStoryFilingSelection("1,2", pending); ok {
		t.Fatal("numbers should not be accepted")
	}
}
