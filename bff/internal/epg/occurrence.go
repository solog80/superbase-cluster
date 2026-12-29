package epg

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Occurrence represents one concrete UTC airing interval [StartUTC, EndUTC).
type Occurrence struct {
	StartUTC time.Time
	EndUTC   time.Time
}

func (o Occurrence) Duration() time.Duration {
	return o.EndUTC.Sub(o.StartUTC)
}

func (o Occurrence) Contains(utc time.Time) bool {
	return !utc.Before(o.StartUTC) && utc.Before(o.EndUTC)
}

const dayMinutes = 24 * 60

func timeToMinutes(v any) (int, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 {
		return 0, false
	}
	hour, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	minute, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return 0, false
	}
	if hour < 0 || hour > 24 || minute < 0 || minute > 59 {
		return 0, false
	}
	return hour*60 + minute, true
}

func parseDate(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, true
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return time.Time{}, false
		}
		for _, layout := range []string{
			time.RFC3339Nano,
			time.RFC3339,
			"2006-01-02T15:04:05.999999",
			"2006-01-02T15:04:05",
			"2006-01-02 15:04:05",
		} {
			if parsed, err := time.Parse(layout, s); err == nil {
				return parsed, true
			}
		}
	}
	return time.Time{}, false
}

func parseDays(v any) map[string]struct{} {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return nil
	}
	out := make(map[string]struct{})
	for _, part := range strings.Split(s, ",") {
		d := strings.ToLower(strings.TrimSpace(part))
		if d != "" {
			out[d] = struct{}{}
		}
	}
	return out
}

func utcDate(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

func weekdayName(t time.Time) string {
	return strings.ToLower(t.UTC().Weekday().String())
}

// OccurrencesForWindow returns every UTC occurrence of program that overlaps
// [fromUTC, toUTC). Mirrors packages/saltmedia_shared/lib/src/epg/epg_occurrence.dart.
func OccurrencesForWindow(program map[string]any, fromUTC, toUTC time.Time) []Occurrence {
	from := fromUTC.UTC()
	to := toUTC.UTC()
	if !to.After(from) {
		return nil
	}
	if shouldShow, ok := program["shouldShow"].(bool); ok && !shouldShow {
		return nil
	}

	// Interruptive events carry authoritative absolute timestamps.
	if isInt, ok := program["isInterruptive"].(bool); ok && isInt {
		eventStart, okS := parseDate(program["startDate"])
		eventEnd, okE := parseDate(program["endDate"])
		if okS && okE {
			start := eventStart.UTC()
			end := eventEnd.UTC()
			if !end.After(start) {
				return nil
			}
			if !start.Before(to) || !end.After(from) {
				return nil
			}
			return []Occurrence{{StartUTC: start, EndUTC: end}}
		}
	}

	days := parseDays(program["days"])
	if len(days) == 0 {
		return nil
	}

	startMin, okS := timeToMinutes(program["startTime"])
	endMin, okE := timeToMinutes(program["endTime"])
	if !okS || !okE {
		return nil
	}

	endAbs := endMin
	if endAbs <= startMin {
		endAbs += dayMinutes
	}

	var occurrences []Occurrence
	seen := make(map[string]struct{})

	firstDate := utcDate(from).AddDate(0, 0, -2)
	lastDate := utcDate(to)
	progName, _ := program["programName"].(string)

	for date := firstDate; !date.After(lastDate); date = date.AddDate(0, 0, 1) {
		if _, ok := days[weekdayName(date)]; !ok {
			continue
		}

		start := date.Add(time.Duration(startMin) * time.Minute)
		end := date.Add(time.Duration(endAbs) * time.Minute)
		if !start.Before(to) || !end.After(from) {
			continue
		}

		key := fmt.Sprintf("%d:%d:%s", start.UnixMicro(), end.UnixMicro(), progName)
		if _, dup := seen[key]; !dup {
			seen[key] = struct{}{}
			occurrences = append(occurrences, Occurrence{StartUTC: start, EndUTC: end})
		}
	}

	sort.Slice(occurrences, func(i, j int) bool {
		return occurrences[i].StartUTC.Before(occurrences[j].StartUTC)
	})
	return occurrences
}
