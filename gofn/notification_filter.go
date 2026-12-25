package main

import (
	"regexp"
	"strings"
)

// Only explicit reserved prefixes mark an internal demo/test item. Real titles
// such as "Trial of a thief in court" must still notify editors.
var internalTestTitlePattern = regexp.MustCompile(`(?i)^\s*\[(demo|test|trial)\]`)

func isInternalTestTitle(title string) bool {
	return internalTestTitlePattern.MatchString(strings.TrimSpace(title))
}
