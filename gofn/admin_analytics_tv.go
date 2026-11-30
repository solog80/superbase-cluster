package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type durationBucket struct {
	Category string `json:"category"`
	Range    string `json:"range"`
	Count    int64  `json:"count"`
}

// varnishTvSummary holds Live TV analytics derived directly from Varnish
// minute-by-minute stream snapshots (capturing Web + Mobile + Smart TV) mapped
// to the TV EPG schedule, plus exact VOD totals and clean watch/listen session
// duration distributions for the same date window.
type varnishTvSummary struct {
	HasData                 bool
	Shows                   []map[string]any
	StationStats            map[string]*tvStationAgg
	TotalViews              int64
	TotalWatchSeconds       int64
	EstimatedUsers          int64
	HourlyViews             [24]int64
	HourlyTvAvg             [24]int64
	HourlyTvPeak            [24]int64
	HourlyRadioAvg          [24]int64
	HourlyRadioPeak         [24]int64
	VodViews                int64
	VodUsers                int64
	VodWatchSeconds         int64
	WatchSessions           int64
	AverageWatchSeconds     int64
	WatchDistribution       []durationBucket
	TotalListenSeconds      int64
	ListenSessions          int64
	ListenUsers             int64
	AverageListenSeconds    int64
	ListenDistribution      []durationBucket
	CompletionRates         []map[string]any
}

type varnishTvCacheEntry struct {
	summary   *varnishTvSummary
	expiresAt time.Time
}

var (
	varnishTvCacheMu sync.Mutex
	varnishTvCache   = map[string]varnishTvCacheEntry{}

	tvEpgCacheMu      sync.Mutex
	tvEpgCacheData    map[string][]tvEpgItem
	tvEpgCacheExpires time.Time
)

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

	// Daily combined peak viewers & hourly concurrent avg/peak (UTC 0..23)
	dailyCombinedPeak := map[string]int64{}
	dayHourCombinedPeak := map[string]int64{} // key: "YYYY-MM-DD|HH"
	var tvHourSum [24]int64
	var tvHourCnt [24]int64
	for minUnix, combined := range minuteCombined {
		t := time.Unix(minUnix, 0).UTC()
		h := t.Hour()
		tvHourSum[h] += combined
		tvHourCnt[h]++
		if combined > out.HourlyTvPeak[h] {
			out.HourlyTvPeak[h] = combined
		}
		dayKey := t.Format("2006-01-02")
		if combined > dailyCombinedPeak[dayKey] {
			dailyCombinedPeak[dayKey] = combined
		}
		dhKey := dayKey + "|" + strconv.Itoa(h)
		if combined > dayHourCombinedPeak[dhKey] {
			dayHourCombinedPeak[dhKey] = combined
		}
	}
	for h := 0; h < 24; h++ {
		if tvHourCnt[h] > 0 {
			out.HourlyTvAvg[h] = int64(math.Round(float64(tvHourSum[h]) / float64(tvHourCnt[h])))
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

	// Build show rows, station view sums, and real audience retention rates
	showList := make([]map[string]any, 0, len(shows))
	retentionList := make([]map[string]any, 0, len(shows))
	for _, sa := range shows {
		var views int64
		for _, dp := range sa.dailyPeaks {
			views += dp
		}
		avgViewers := int64(0)
		avgFloat := 0.0
		if sa.minutesCount > 0 {
			avgFloat = float64(sa.viewerSum) / float64(sa.minutesCount)
			avgViewers = int64(math.Round(avgFloat))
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

		// Real Live TV audience retention = avg concurrent viewers / peak viewers
		// (only include shows with >= 5 minutes of air time so spikes don't skew to 100%)
		if sa.minutesCount >= 5 && sa.peakViewers > 0 && sa.contentName != "Live Broadcast" {
			retention := int(math.Round((avgFloat / float64(sa.peakViewers)) * 100))
			if retention > 100 {
				retention = 100
			}
			if retention < 1 {
				retention = 1
			}
			retentionList = append(retentionList, map[string]any{
				"contentId":      sa.contentID,
				"contentName":    sa.contentName,
				"completionRate": retention,
				"sessionCount":   views,
				"station":        sa.station,
				"thumbnailUrl":   sa.thumbnailURL,
				"metricType":     "retention",
			})
		}
	}
	sort.SliceStable(showList, func(i, j int) bool {
		vi, vj := num(showList[i]["views"]), num(showList[j]["views"])
		if vi != vj {
			return vi > vj
		}
		return num(showList[i]["totalWatchTime"]) > num(showList[j]["totalWatchTime"])
	})
	sort.SliceStable(retentionList, func(i, j int) bool {
		ri, rj := num(retentionList[i]["completionRate"]), num(retentionList[j]["completionRate"])
		if ri != rj {
			return ri > rj
		}
		return num(retentionList[i]["sessionCount"]) > num(retentionList[j]["sessionCount"])
	})
	if len(retentionList) > 10 {
		retentionList = retentionList[:10]
	}
	out.Shows = showList
	out.CompletionRates = retentionList
	return out
}

// getTvEpgCached returns Salt TV One & Salt TV Two EPG schedules cached for 10 minutes.
func (s *server) getTvEpgCached(ctx context.Context) map[string][]tvEpgItem {
	tvEpgCacheMu.Lock()
	if tvEpgCacheData != nil && time.Now().Before(tvEpgCacheExpires) {
		data := tvEpgCacheData
		tvEpgCacheMu.Unlock()
		return data
	}
	tvEpgCacheMu.Unlock()

	data := s.fetchTvEpgPrograms(ctx)
	if len(data) > 0 {
		tvEpgCacheMu.Lock()
		tvEpgCacheData = data
		tvEpgCacheExpires = time.Now().Add(10 * time.Minute)
		tvEpgCacheMu.Unlock()
	}
	return data
}

func buildOrderedBuckets(category string, lt1, m1_5, m5_15, m15_30, m30_60, h1_2, h2p int64) []durationBucket {
	raw := []durationBucket{
		{Category: category, Range: "< 1 min", Count: lt1},
		{Category: category, Range: "1–5 min", Count: m1_5},
		{Category: category, Range: "5–15 min", Count: m5_15},
		{Category: category, Range: "15–30 min", Count: m15_30},
		{Category: category, Range: "30–60 min", Count: m30_60},
		{Category: category, Range: "1–2 hours", Count: h1_2},
		{Category: category, Range: "2+ hours", Count: h2p},
	}
	total := lt1 + m1_5 + m5_15 + m15_30 + m30_60 + h1_2 + h2p
	if total == 0 {
		return nil
	}
	return raw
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

// fetchVarnishTvAnalytics queries TimescaleDB varnish_stream_snapshots, VOD
// totals, clean watch session duration buckets, and date-range radio listening
// time/duration buckets. Cached for 60s per window so dashboard polls are fast.
func (s *server) fetchVarnishTvAnalytics(ctx context.Context, days int, startDate, endDate string) *varnishTvSummary {
	cacheKey := fmt.Sprintf("%d|%s|%s", days, startDate, endDate)
	varnishTvCacheMu.Lock()
	if entry, ok := varnishTvCache[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
		varnishTvCacheMu.Unlock()
		return entry.summary
	}
	varnishTvCacheMu.Unlock()

	db, err := s.tsdbDB(ctx)
	if err != nil {
		log.Printf("admin analytics: varnish tsdb unavailable: %v", err)
		return nil
	}
	startTS, endTS := resolveAnalyticsWindow(days, startDate, endDate)

	// Fetch EPG programs (cached 10m) & Varnish snapshots
	epgByStation := s.getTvEpgCached(ctx)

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

	// Run VOD totals, watch session distribution, radio total listening time,
	// and radio listener session distribution in parallel.
	var wg sync.WaitGroup
	wg.Add(4)

	// 1. Exact VOD totals
	go func() {
		defer wg.Done()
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
	}()

	// 2. Clean Watch Session duration distribution & average (filter out >4h stuck sessions)
	go func() {
		defer wg.Done()
		var sessions, avgSec, lt1, m1_5, m5_15, m15_30, m30_60, h1_2, h2p int64
		err := db.QueryRowContext(ctx, `
			SELECT count(*)::bigint,
			       coalesce(round(avg(total_watch_time_seconds)), 0)::bigint,
			       count(*) FILTER (WHERE total_watch_time_seconds < 60)::bigint,
			       count(*) FILTER (WHERE total_watch_time_seconds >= 60 AND total_watch_time_seconds < 300)::bigint,
			       count(*) FILTER (WHERE total_watch_time_seconds >= 300 AND total_watch_time_seconds < 900)::bigint,
			       count(*) FILTER (WHERE total_watch_time_seconds >= 900 AND total_watch_time_seconds < 1800)::bigint,
			       count(*) FILTER (WHERE total_watch_time_seconds >= 1800 AND total_watch_time_seconds < 3600)::bigint,
			       count(*) FILTER (WHERE total_watch_time_seconds >= 3600 AND total_watch_time_seconds < 7200)::bigint,
			       count(*) FILTER (WHERE total_watch_time_seconds >= 7200)::bigint
			FROM public.content_sessions
			WHERE timestamp >= $1 AND timestamp < $2
			  AND content_type IN ('tv', 'ondemand')
			  AND total_watch_time_seconds > 0
			  AND total_watch_time_seconds <= 14400
		`, startTS, endTS).Scan(&sessions, &avgSec, &lt1, &m1_5, &m5_15, &m15_30, &m30_60, &h1_2, &h2p)
		if err == nil && sessions > 0 {
			summary.WatchSessions = sessions
			summary.AverageWatchSeconds = avgSec
			summary.WatchDistribution = buildOrderedBuckets("watch", lt1, m1_5, m5_15, m15_30, m30_60, h1_2, h2p)
		}
	}()

	// 3. Exact Radio total listening time + clean hourly avg/peak from radio_nowplaying snapshots
	go func() {
		defer wg.Done()
		rRows, err := db.QueryContext(ctx, `
			SELECT extract(hour from snapshot_at AT TIME ZONE 'UTC')::int AS hr,
			       coalesce(sum(listeners_total), 0)::bigint * 60 AS listen_sec,
			       coalesce(round(avg(listeners_total)), 0)::bigint AS avg_l,
			       coalesce(max(listeners_total), 0)::bigint AS peak_l
			FROM public.radio_nowplaying
			WHERE snapshot_at >= $1 AND snapshot_at < $2
			  AND listeners_total > 0
			GROUP BY 1
		`, startTS, endTS)
		if err != nil {
			return
		}
		defer rRows.Close()
		var totalSec int64
		for rRows.Next() {
			var hr int
			var sec, avgL, peakL int64
			if err := rRows.Scan(&hr, &sec, &avgL, &peakL); err == nil {
				totalSec += sec
				if hr >= 0 && hr < 24 {
					summary.HourlyRadioAvg[hr] = avgL
					summary.HourlyRadioPeak[hr] = peakL
				}
			}
		}
		if totalSec > 0 {
			summary.TotalListenSeconds = totalSec
		}
	}()

	// 4. Exact Radio session duration distribution & average from radio_listeners
	go func() {
		defer wg.Done()
		var sessions, uniqUsers, avgSec, lt1, m1_5, m5_15, m15_30, m30_60, h1_2, h2p int64
		err := db.QueryRowContext(ctx, `
			WITH sess AS (
				SELECT ip_hash, connected_on, max(connected_time) AS dur
				FROM public.radio_listeners
				WHERE snapshot_at >= $1 AND snapshot_at < $2
				  AND connected_time > 0 AND connected_time <= 28800
				GROUP BY ip_hash, connected_on
			)
			SELECT count(*)::bigint,
			       count(distinct ip_hash)::bigint,
			       coalesce(round(avg(dur)), 0)::bigint,
			       count(*) FILTER (WHERE dur < 60)::bigint,
			       count(*) FILTER (WHERE dur >= 60 AND dur < 300)::bigint,
			       count(*) FILTER (WHERE dur >= 300 AND dur < 900)::bigint,
			       count(*) FILTER (WHERE dur >= 900 AND dur < 1800)::bigint,
			       count(*) FILTER (WHERE dur >= 1800 AND dur < 3600)::bigint,
			       count(*) FILTER (WHERE dur >= 3600 AND dur < 7200)::bigint,
			       count(*) FILTER (WHERE dur >= 7200)::bigint
			FROM sess
		`, startTS, endTS).Scan(&sessions, &uniqUsers, &avgSec, &lt1, &m1_5, &m5_15, &m15_30, &m30_60, &h1_2, &h2p)
		if err == nil && sessions > 0 {
			summary.ListenSessions = sessions
			summary.ListenUsers = uniqUsers
			summary.AverageListenSeconds = avgSec
			summary.ListenDistribution = buildOrderedBuckets("listen", lt1, m1_5, m5_15, m15_30, m30_60, h1_2, h2p)
		}
	}()

	wg.Wait()

	varnishTvCacheMu.Lock()
	varnishTvCache[cacheKey] = varnishTvCacheEntry{
		summary:   summary,
		expiresAt: time.Now().Add(60 * time.Second),
	}
	varnishTvCacheMu.Unlock()

	return summary
}

// mergeVarnishTvAnalytics merges Varnish Live TV analytics (Web + Mobile + Smart TV)
// and accurate watch/listen duration distributions into the getAdminAnalytics payload.
func (s *server) mergeVarnishTvAnalytics(merged map[string]any, tv *varnishTvSummary) {
	if tv == nil {
		return
	}

	if tv.HasData {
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

		// 2. Station performance: build strictly from clean sources (Varnish TV,
		// AzuraCast Radio, On-Demand VOD) and drop legacy unmapped 'Other' rows.
		var legacyRadioViews, legacyRadioTime int64
		for _, item := range asSlice(merged["stationPerformance"]) {
			m := mapAny(item)
			if str(m["name"]) == "Salt FM" {
				legacyRadioViews = int64(num(m["views"]))
				legacyRadioTime = int64(num(m["time"]))
				break
			}
		}
		spList := make([]any, 0, 4)
		for name, agg := range tv.StationStats {
			spList = append(spList, map[string]any{
				"name":  name,
				"type":  "tv",
				"views": agg.Views,
				"time":  agg.WatchSeconds,
			})
		}
		radioSpViews := tv.ListenSessions
		if radioSpViews == 0 {
			radioSpViews = legacyRadioViews
		}
		radioSpTime := tv.TotalListenSeconds
		if radioSpTime == 0 {
			radioSpTime = legacyRadioTime
		}
		if radioSpViews > 0 || radioSpTime > 0 {
			spList = append(spList, map[string]any{
				"name":  "Salt FM",
				"type":  "radio",
				"views": radioSpViews,
				"time":  radioSpTime,
			})
		}
		if tv.VodViews > 0 || tv.VodWatchSeconds > 0 {
			spList = append(spList, map[string]any{
				"name":  "On-Demand (VOD)",
				"type":  "ondemand",
				"views": tv.VodViews,
				"time":  tv.VodWatchSeconds,
			})
		}
		sort.SliceStable(spList, func(i, j int) bool {
			return num(mapAny(spList[i])["views"]) > num(mapAny(spList[j])["views"])
		})
		merged["stationPerformance"] = spList

		// 3. Content Type Breakdown: populate tv, radio, and ondemand cleanly.
		var radioViews, radioUsers float64
		existingCTB := asSlice(merged["contentTypeBreakdown"])
		var radioCTB map[string]any
		for _, item := range existingCTB {
			m := mapAny(item)
			if strings.ToLower(str(m["type"])) == "radio" {
				radioCTB = m
				radioViews = num(m["views"])
				radioUsers = num(m["uniqueUsers"])
				if tv.TotalListenSeconds > 0 {
					m["totalWatchTime"] = tv.TotalListenSeconds
				}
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
		prevWatch := int64(num(merged["totalWatchTimeSeconds"]))
		newWatch := tv.TotalWatchSeconds + tv.VodWatchSeconds
		if newWatch > prevWatch {
			merged["totalWatchTimeSeconds"] = newWatch
		}

		prevViews := int64(num(merged["totalViews"]))
		newViews := tv.TotalViews + tv.VodViews + int64(radioViews)
		if newViews > prevViews {
			merged["totalViews"] = newViews
		}

		prevUsers := int64(num(merged["uniqueUsers"]))
		newUsers := tv.EstimatedUsers + tv.VodUsers + int64(radioUsers)
		if newUsers > prevUsers {
			merged["uniqueUsers"] = newUsers
		}

		// 5. Peak Viewing Hours (UTC 0..23): strictly from clean Varnish Live TV
		// + AzuraCast Radio concurrent snapshots (never overwritten by legacy content_views).
		peakHours := make([]any, 0, 24)
		for h := 0; h < 24; h++ {
			tvAvg := tv.HourlyTvAvg[h]
			tvPeak := tv.HourlyTvPeak[h]
			rAvg := tv.HourlyRadioAvg[h]
			rPeak := tv.HourlyRadioPeak[h]
			peakHours = append(peakHours, map[string]any{
				"hour":      h,
				"views":     tvAvg + rAvg,
				"peak":      tvPeak + rPeak,
				"tvAvg":     tvAvg,
				"tvPeak":    tvPeak,
				"radioAvg":  rAvg,
				"radioPeak": rPeak,
			})
		}
		merged["peakViewingHours"] = peakHours
		merged["tvSource"] = "varnish_snapshots"
	}

	// 6. Accurate Average Watch Time (clean <=4h sessions, fallback to TV watch/views)
	if tv.AverageWatchSeconds > 0 {
		merged["averageWatchTimeSeconds"] = tv.AverageWatchSeconds
	} else if tv.TotalViews > 0 {
		merged["averageWatchTimeSeconds"] = tv.TotalWatchSeconds / tv.TotalViews
	}

	// 7. Accurate Radio Listening Time & Average Listening Session (date-range filtered!)
	if tv.TotalListenSeconds > 0 {
		merged["totalListeningTimeSeconds"] = tv.TotalListenSeconds
	} else if num(merged["totalListeningTimeSeconds"]) == 0 {
		// Fallback to radio contentTypeBreakdown totalWatchTime if nowplaying empty
		for _, item := range asSlice(merged["contentTypeBreakdown"]) {
			m := mapAny(item)
			if strings.ToLower(str(m["type"])) == "radio" && num(m["totalWatchTime"]) > 0 {
				merged["totalListeningTimeSeconds"] = int64(num(m["totalWatchTime"]))
				break
			}
		}
	}
	if tv.AverageListenSeconds > 0 {
		merged["averageListeningTimeSeconds"] = tv.AverageListenSeconds
	} else if tv.ListenSessions > 0 && tv.TotalListenSeconds > 0 {
		merged["averageListeningTimeSeconds"] = tv.TotalListenSeconds / tv.ListenSessions
	}

	// 8. Total Sessions across Watch + Listen
	if tv.WatchSessions > 0 {
		merged["watchSessions"] = tv.WatchSessions
	}
	if tv.ListenSessions > 0 {
		merged["listenSessions"] = tv.ListenSessions
	}
	if totalSess := tv.WatchSessions + tv.ListenSessions; totalSess > 0 {
		merged["totalSessions"] = totalSess
	}

	// 8b. Replace hardcoded 85% completion rates with real Live TV audience retention rates
	if len(tv.CompletionRates) > 0 {
		arr := make([]any, 0, len(tv.CompletionRates))
		for _, item := range tv.CompletionRates {
			arr = append(arr, item)
		}
		merged["topCompletionRates"] = arr
	}

	// 9. Ordered Watch & Listen Session Duration Distribution (date-range accurate!)
	dist := make([]any, 0, 14)
	for _, b := range tv.WatchDistribution {
		dist = append(dist, map[string]any{
			"category": b.Category,
			"range":    b.Range,
			"count":    b.Count,
		})
	}
	if len(tv.ListenDistribution) > 0 {
		for _, b := range tv.ListenDistribution {
			dist = append(dist, map[string]any{
				"category": b.Category,
				"range":    b.Range,
				"count":    b.Count,
			})
		}
	} else {
		// Keep existing radio fallback buckets if radio_listeners had no rows in range
		for _, item := range asSlice(merged["watchTimeDistribution"]) {
			if str(mapAny(item)["category"]) == "listen" {
				dist = append(dist, item)
			}
		}
	}
	if len(dist) > 0 {
		merged["watchTimeDistribution"] = dist
	}
}
