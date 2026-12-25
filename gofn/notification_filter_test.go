package main

import "testing"

func TestIsInternalTestTitle(t *testing.T) {
	cases := map[string]bool{
		"[DEMO] Reporter walkthrough":     true,
		"[test] Something":                true,
		"  [Trial] Practice story":        true,
		"Trial of a thief in court":       false,
		"Demo of new parliament building": false,
		"Trials begin for murder suspect": false,
		"[DEMOLITION] not a marker":       false,
		"Story about [demo] culture":      false,
	}
	for title, want := range cases {
		if got := isInternalTestTitle(title); got != want {
			t.Errorf("isInternalTestTitle(%q) = %v, want %v", title, got, want)
		}
	}
}
