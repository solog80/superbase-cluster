package main

import (
	"context"
	"encoding/json"
	"log"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// varnishTvSummary holds Live TV analytics derived directly from Varnish
// minute-by-minute stream snapshots (capturing Web + Mobile + Smart TV) mapped
// to the TV EPG schedule, plus exact VOD totals for the same date window.
type varnishTvSummary struct {
	HasData           bool
	Shows             []map[string]any
	StationStats      map[string]*tvStationAgg
	TotalViews        int64
	TotalWatchSeconds int64
	EstimatedUsers    int64
	HourlyViews       [24]int64
	VodViews          int64
	VodUsers          int64
	VodWatchSeconds   int64
}

type tvStationAgg struct {
	Name         string
	Views        int64
	WatchSeconds int64
	PeakViewers  int64
}

type tvEpgItem struct {
	StationID   string `json:"station_id"`
	ProgramName string `json:"program_name"`
	StartTime   string `json:"start_time"`
	EndTime     string `json:"end_time"`
	Days        string `json:"days"`
	Thumbnail   string `json:"thumbnail"`
	Image       string `json:"image"`
	TvProgramID string `json:"tv_program_id"`
}

// resolveAnalyticsWindow mirrors get_analytics_metrics(p_days, p_start, p_end).
func resolveAnalyticsWindow(days int, startDate, endDate string) (time.Time, time.Time) {
	now := time.Now().UTC()
	if startDate != "" && endDate != "" {
		st, err1 := time.Parse("2006-01-02", startDate)
		et, err2 := time.Parse("2006-01-02", endDate)
		if err1 == nil && err2 == nil {
			return st.UTC(), et.UTC().AddDate(0, 0, 1)
		}
	}
	if startDate != "" {
		if st, err := time.Parse("2006-01-02", startDate); err == nil {
			return st.UTC(), now
		}
	}
	if days <= 0 {
		days = 30
	}
	return now.AddDate(0, 0, -days), now
}

func parseHHMMMinutes(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if strings.Contains(s, "T") {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t.UTC().Hour()*60 + t.UTC().Minute(), true
		}
	}
	parts := strings.Split(s, ":")
	if len(parts) < 2 {
		return 0, false
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return 0, false
	}
	return (h%24)*60 + m, true
}

func epgDayMatches(daysStr, dayLower string) bool {
	daysStr = strings.TrimSpace(daysStr)
	if daysStr == "" {
		return true
	}
	for _, part := range strings.Split(daysStr, ",") {
		d := strings.ToLower(strings.TrimSpace(part))
		if d == "" {
			continue
		}
		if d == dayLower || d == "daily" || d == "everyday" || d == "all" {
			return true
		}
	}
	return false
}

// matchTvEpgProgram finds the TV EPG program airing at timestamp ts (UTC) on
// the given station using the same UTC schedule rules as useLiveTvStats.ts.
func matchTvEpgProgram(programs []tvEpgItem, ts time.Time) *tvEpgItem {
	if len(programs) == 0 {
		return nil
	}
	utc := ts.UTC()
	today := strings.ToLower(utc.Weekday().String())
	yesterday := strings.ToLower(utc.AddDate(0, 0, -1).Weekday().String())
	targetMin := utc.Hour()*60 + utc.Minute()

	for i := range programs {
		p := &programs[i]
		startMin, ok1 := parseHHMMMinutes(p.StartTime)
		endMin, ok2 := parseHHMMMinutes(p.EndTime)
		if !ok1 || !ok2 {
			continue
		}
		if endMin == 0 && startMin > 0 {
			endMin = 1440
		}
		isToday := epgDayMatches(p.Days, today)
		isYesterday := epgDayMatches(p.Days, yesterday)

		switch {
		case endMin > startMin:
			if isToday && targetMin >= startMin && targetMin < endMin {
				return p
			}
		case endMin < startMin:
			if (isToday && targetMin >= startMin) || (isYesterday && targetMin < endMin) {
				return p
			}
		default:
			if isToday {
				return p
			}
		}
	}
	return nil
}

type varnishSnapshotRow struct {
	Timestamp time.Time
	Station   string
	Viewers   int
}

// aggregateVarnishTvRows aggregates Varnish per-minute stream snapshots against
// the TV EPG schedule into show, station, hourly, and total metrics.
func aggregateVarnishTvRows(rows []varnishSnapshotRow, epgByStation map[string][]tvEpgItem) *varnishTvSummary {
	out := &varnishTvSummary{
		StationStats: map[string]*tvStationAgg{},
	}
	if len(rows) == 0 {
		return out
	}
	out.HasData = true

	type showAgg struct {
		contentID    string
		contentName  string
		station      string
		thumbnailURL string
		startTime    string
		endTime      string
		days         string
		watchSeconds int64
		viewerSum    int64
		minutesCount int64
		peakViewers  int64
		dailyPeaks   map[string]int64
	}

	shows := map[string]*showAgg{}
	minuteCombined := map[int64]int64{}

	for _, r := range rows {
		if r.Viewers <= 0 {
			continue
		}
		v := int64(r.Viewers)
		utc := r.Timestamp.UTC()
		dayKey := utc.Format("2006-01-02")

		// Station totals
		st, ok := out.StationStats[r.Station]
		if !ok {
			st = &tvStationAgg{Name: r.Station}
			out.StationStats[r.Station] = st
		}
		st.WatchSeconds += v * 60
		if v > st.PeakViewers {
			st.PeakViewers = v
		}
		out.TotalWatchSeconds += v * 60

		// Combined concurrent viewers per minute across TV1 + TV2
		minUnix := utc.Truncate(time.Minute).Unix()
		minuteCombined[minUnix] += v

		// Match to TV EPG show
		matched := matchTvEpgProgram(epgByStation[r.Station], utc)
		progName := "Live Broadcast"
		contentID := "varnish_tv_" + strings.ToLower(strings.ReplaceAll(r.Station, " ", "_")) + "_live"
		thumb := ""
		startT, endT, days := "", "", ""
		if matched != nil {
			progName = strings.TrimSpace(matched.ProgramName)
			if progName == "" {
				progName = "Live Broadcast"
			}
			if matched.TvProgramID != "" {
				contentID = matched.TvProgramID
			} else {
				contentID = "varnish_tv_" + strings.ToLower(strings.ReplaceAll(r.Station+"_"+progName, " ", "_"))
			}
			thumb = firstNonEmpty(strings.TrimSpace(matched.Thumbnail), strings.TrimSpace(matched.Image))
			startT = matched.StartTime
			endT = matched.EndTime
			days = matched.Days
		}

		showKey := r.Station + "|" + progName
		sa, ok := shows[showKey]
		if !ok {
			sa = &showAgg{
				contentID:    contentID,
				contentName:  progName,
				station:      r.Station,
				thumbnailURL: thumb,
				startTime:    startT,
				endTime:      endT,
				days:         days,
				dailyPeaks:   map[string]int64{},
			}
			shows[showKey] = sa
		}
		if sa.thumbnailURL == "" && thumb != "" {
			sa.thumbnailURL = thumb
		}
		sa.watchSeconds += v * 60
		sa.viewerSum += v
		sa.minutesCount++
		if v > sa.peakViewers {
			sa.peakViewers = v
		}
		if v > sa.dailyPeaks[dayKey] {
			sa.dailyPeaks[dayKey] = v
		}
	}

	// Daily combined peak viewers & hourly combined peak viewers (per day, summed across days)
	dailyCombinedPeak := map[string]int64{}
	dayHourCombinedPeak := map[string]int64{} // key: "YYYY-MM-DD|HH"
	for minUnix, combined := range minuteCombined {
		t := time.Unix(minUnix, 0).UTC()
		dayKey := t.Format("2006-01-02")
		if combined > dailyCombinedPeak[dayKey] {
			dailyCombinedPeak[dayKey] = combined
		}
		dhKey := dayKey + "|" + strconv.Itoa(t.Hour())
		if combined > dayHourCombinedPeak[dhKey] {
			dayHourCombinedPeak[dhKey] = combined
		}
	}
	for _, peak := range dailyCombinedPeak {
		out.EstimatedUsers += peak
	}
	for dhKey, peak := range dayHourCombinedPeak {
		if idx := strings.IndexByte(dhKey, '|'); idx >= 0 {
			if h, err := strconv.Atoi(dhKey[idx+1:]); err == nil && h >= 0 && h < 24 {
				out.HourlyViews[h] += peak
			}
		}
	}

	// Build show rows & station view sums
	showList := make([]map[string]any, 0, len(shows))
	for _, sa := range shows {
		var views int64
		for _, dp := range sa.dailyPeaks {
			views += dp
		}
		avgViewers := int64(0)
		if sa.minutesCount > 0 {
			avgViewers = int64(math.Round(float64(sa.viewerSum) / float64(sa.minutesCount)))
		}
		if st, ok := out.StationStats[sa.station]; ok {
			st.Views += views
		}
		out.TotalViews += views

		showList = append(showList, map[string]any{
			"contentId":      sa.contentID,
			"contentName":    sa.contentName,
			"contentType":    "tv",
			"station":        sa.station,
			"thumbnailUrl":   sa.thumbnailURL,
			"views":          views,
			"totalWatchTime": sa.watchSeconds,
			"avgViewers":     avgViewers,
			"peakViewers":    sa.peakViewers,
			"startTime":      sa.startTime,
			"endTime":        sa.endTime,
			"days":           sa.days,
			"source":         "varnish",
		})
	}
	sort.SliceStable(showList, func(i, j int) bool {
		vi, vj := num(showList[i]["views"]), num(showList[j]["views"])
		if vi != vj {
			return vi > vj
		}
		return num(showList[i]["totalWatchTime"]) > num(showList[j]["totalWatchTime"])
	})
	out.Shows = showList
	return out
}

// fetchTvEpgPrograms loads Salt TV One & Salt TV Two schedules from Supabase PostgREST.
func (s *server) fetchTvEpgPrograms(ctx context.Context) map[string][]tvEpgItem {
	byStation := map[string][]tvEpgItem{}
	raw, _, err := s.doRest(ctx, "epg_programs", url.Values{
		"select":     {"station_id,program_name,start_time,end_time,days,thumbnail,image,tv_program_id"},
		"station_id": {"in.(Salt TV One,Salt TV Two)"},
	})
	if err != nil {
		log.Printf("admin analytics: fetchTvEpgPrograms failed: %v", err)
		return byStation
	}
	var items []tvEpgItem
	if err := json.Unmarshal(raw, &items); err != nil {
		log.Printf("admin analytics: fetchTvEpgPrograms unmarshal failed: %v", err)
		return byStation
	}
	for _, it := range items {
		byStation[it.StationID] = append(byStation[it.StationID], it)
	}
	return byStation
}

// fetchVarnishTvAnalytics queries TimescaleDB varnish_stream_snapshots + VOD
// totals for the requested window and maps TV snapshots onto the TV EPG.
func (s *server) fetchVarnishTvAnalytics(ctx context.Context, days int, startDate, endDate string) *varnishTvSummary {
	db, err := s.tsdbDB(ctx)
	if err != nil {
		log.Printf("admin analytics: varnish tsdb unavailable: %v", err)
		return nil
	}
	startTS, endTS := resolveAnalyticsWindow(days, startDate, endDate)

	// Fetch EPG programs & Varnish snapshots
	epgByStation := s.fetchTvEpgPrograms(ctx)

	qRows, err := db.QueryContext(ctx, `
		SELECT timestamp,
		       CASE WHEN stream IN ('tv2/live', 'stream2') THEN 'Salt TV Two' ELSE 'Salt TV One' END AS station,
		       viewers
		FROM public.varnish_stream_snapshots
		WHERE timestamp >= $1 AND timestamp < $2 AND viewers > 0
		ORDER BY timestamp ASC
	`, startTS, endTS)
	if err != nil {
		log.Printf("admin analytics: varnish_stream_snapshots query failed: %v", err)
		return nil
	}
	defer qRows.Close()

	var snapRows []varnishSnapshotRow
	for qRows.Next() {
		var r varnishSnapshotRow
		if err := qRows.Scan(&r.Timestamp, &r.Station, &r.Viewers); err == nil {
			snapRows = append(snapRows, r)
		}
	}

	summary := aggregateVarnishTvRows(snapRows, epgByStation)

	// Fetch exact VOD (ondemand) totals for the same window so we can keep VOD
	// cleanly separated from Varnish TV totals.
	_ = db.QueryRowContext(ctx, `
		SELECT coalesce(sum(total_views), 0)::bigint,
		       coalesce(sum(unique_users), 0)::bigint
		FROM public.content_views_daily
		WHERE content_type = 'ondemand' AND bucket >= $1 AND bucket < $2
	`, startTS, endTS).Scan(&summary.VodViews, &summary.VodUsers)

	var vodWatch float64
	_ = db.QueryRowContext(ctx, `
		SELECT coalesce(sum(total_watch_time), 0)
		FROM public.watch_progress_daily
		WHERE content_type = 'ondemand' AND bucket >= $1 AND bucket < $2
	`, startTS, endTS).Scan(&vodWatch)
	summary.VodWatchSeconds = int64(math.Round(vodWatch))

	return summary
}

// mergeVarnishTvAnalytics merges Varnish Live TV analytics (Web + Mobile + Smart TV)
// into the getAdminAnalytics payload, mirroring mergeRadioAnalytics.
func (s *server) mergeVarnishTvAnalytics(merged map[string]any, tv *varnishTvSummary) {
	if tv == nil || !tv.HasData {
		return
	}

	// 1. Replace topContent TV rows with Varnish-backed TV shows, while keeping
	// up to top 20 items per content type so neither TV, Radio, nor VOD gets squeezed out.
	existingTC := asSlice(merged["topContent"])
	var radioItems, vodItems, otherItems []any
	for _, c := range existingTC {
		ct := strings.ToLower(str(mapAny(c)["contentType"]))
		switch ct {
		case "tv":
			// replaced by Varnish TV shows below
		case "radio":
			radioItems = append(radioItems, c)
		case "ondemand":
			vodItems = append(vodItems, c)
		default:
			otherItems = append(otherItems, c)
		}
	}
	tvItems := make([]any, 0, minInt(len(tv.Shows), 20))
	for i := 0; i < len(tv.Shows) && i < 20; i++ {
		tvItems = append(tvItems, tv.Shows[i])
	}
	if len(radioItems) > 20 {
		radioItems = radioItems[:20]
	}
	if len(vodItems) > 20 {
		vodItems = vodItems[:20]
	}

	all := make([]any, 0, len(tvItems)+len(radioItems)+len(vodItems)+len(otherItems))
	all = append(all, tvItems...)
	all = append(all, radioItems...)
	all = append(all, vodItems...)
	all = append(all, otherItems...)
	sort.SliceStable(all, func(i, j int) bool {
		return num(mapAny(all[i])["views"]) > num(mapAny(all[j])["views"])
	})
	merged["topContent"] = all

	// 2. Station performance: replace/insert Salt TV One & Salt TV Two with Varnish metrics.
	existingSP := asSlice(merged["stationPerformance"])
	spByName := map[string]map[string]any{}
	for _, item := range existingSP {
		m := mapAny(item)
		name := str(m["name"])
		if name != "" {
			spByName[name] = m
		}
	}
	for name, agg := range tv.StationStats {
		spByName[name] = map[string]any{
			"name":  name,
			"views": agg.Views,
			"time":  agg.WatchSeconds,
		}
	}
	spList := make([]any, 0, len(spByName))
	for _, m := range spByName {
		spList = append(spList, m)
	}
	sort.SliceStable(spList, func(i, j int) bool {
		return num(mapAny(spList[i])["views"]) > num(mapAny(spList[j])["views"])
	})
	merged["stationPerformance"] = spList

	// 3. Content Type Breakdown: populate tv, radio, and ondemand cleanly.
	var radioViews, radioUsers, radioWatch float64
	existingCTB := asSlice(merged["contentTypeBreakdown"])
	var radioCTB map[string]any
	for _, item := range existingCTB {
		m := mapAny(item)
		if strings.ToLower(str(m["type"])) == "radio" {
			radioCTB = m
			radioViews = num(m["views"])
			radioUsers = num(m["uniqueUsers"])
			radioWatch = num(m["totalWatchTime"])
			break
		}
	}
	ctb := []any{
		map[string]any{
			"type":           "tv",
			"views":          tv.TotalViews,
			"uniqueUsers":    tv.EstimatedUsers,
			"totalWatchTime": tv.TotalWatchSeconds,
		},
	}
	if radioCTB != nil {
		ctb = append(ctb, radioCTB)
	}
	if tv.VodViews > 0 || tv.VodWatchSeconds > 0 {
		ctb = append(ctb, map[string]any{
			"type":           "ondemand",
			"views":          tv.VodViews,
			"uniqueUsers":    tv.VodUsers,
			"totalWatchTime": tv.VodWatchSeconds,
		})
	}
	merged["contentTypeBreakdown"] = ctb

	// 4. Top-level KPIs (Overview & Watch Time pages):
	// Total Watch Time (Video) = Varnish TV watch time + VOD watch time.
	prevWatch := int64(num(merged["totalWatchTimeSeconds"]))
	newWatch := tv.TotalWatchSeconds + tv.VodWatchSeconds
	if newWatch > prevWatch {
		merged["totalWatchTimeSeconds"] = newWatch
	}

	// Total Views = TV (Varnish Web+App) + VOD + Radio.
	prevViews := int64(num(merged["totalViews"]))
	newViews := tv.TotalViews + tv.VodViews + int64(radioViews)
	if newViews > prevViews {
		merged["totalViews"] = newViews
	}

	// Unique Users = max(app uniqueUsers, Varnish daily peak TV + VOD + Radio).
	prevUsers := int64(num(merged["uniqueUsers"]))
	newUsers := tv.EstimatedUsers + tv.VodUsers + int64(radioUsers)
	if newUsers > prevUsers {
		merged["uniqueUsers"] = newUsers
	}

	// Keep radio watch time undisturbed; refresh averageWatchTimeSeconds if 0.
	if num(merged["averageWatchTimeSeconds"]) == 0 && tv.TotalViews > 0 {
		merged["averageWatchTimeSeconds"] = tv.TotalWatchSeconds / tv.TotalViews
	}
	_ = radioWatch

	// 5. Peak Viewing Hours (UTC 0..23): combine Varnish hourly peak traffic with app hours.
	appHourly := map[int]int64{}
	for _, hItem := range asSlice(merged["peakViewingHours"]) {
		m := mapAny(hItem)
		h := int(num(m["hour"]))
		if h >= 0 && h < 24 {
			appHourly[h] = int64(num(m["views"]))
		}
	}
	peakHours := make([]any, 0, 24)
	for h := 0; h < 24; h++ {
		v := tv.HourlyViews[h]
		if appHourly[h] > v {
			v = appHourly[h]
		}
		peakHours = append(peakHours, map[string]any{
			"hour":  h,
			"views": v,
		})
	}
	merged["peakViewingHours"] = peakHours
	merged["tvSource"] = "varnish_snapshots"
}
