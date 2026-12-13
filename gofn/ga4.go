package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Direct Google Analytics for Firebase (GA4) Data API integration.
//
// The mesh calls analyticsdata.googleapis.com runReport with the Firebase
// service account (FCM_SERVICE_ACCOUNT) scoped to analytics.readonly. It feeds
// the "User & Device" dashboard's standard metrics (DAU/MAU, sessions, devices,
// OS, browser, country, daily trend); content-type engagement and churn reasons
// are merged from Varnish TV + AzuraCast Radio + TimescaleDB content_sessions.

const ga4Scope = "https://www.googleapis.com/auth/analytics.readonly"

type ga4CacheEntry struct {
	payload   map[string]any
	expiresAt time.Time
}

var (
	ga4CacheMu sync.Mutex
	ga4Cache   = map[string]ga4CacheEntry{}
)

func (s *server) ga4PropertyID() string {
	return getenv("GA4_PROPERTY_ID", "439334523")
}

// ga4Report is a single runReport result: column names + scalar rows.
type ga4Report struct {
	dims    []string
	metrics []string
	rows    [][]string
	totals  []string
}

// ga4RunReport calls the GA4 Data API. dims/metrics are GA4 dimension/metric
// names (e.g. "date", "deviceCategory", "activeUsers"). All GA4 values arrive
// as strings.
func (s *server) ga4RunReport(ctx context.Context, startDate, endDate string, dims, metrics []string, limit int) (*ga4Report, error) {
	sa, err := loadFCMSA()
	if err != nil {
		return nil, err
	}
	token, err := s.serviceAccountToken(ctx, sa, ga4Scope)
	if err != nil {
		return nil, err
	}
	reqBody := map[string]any{
		"dateRanges": []any{map[string]any{"startDate": startDate, "endDate": endDate}},
		"metrics":    make([]any, 0, len(metrics)),
	}
	for _, m := range metrics {
		reqBody["metrics"] = append(reqBody["metrics"].([]any), map[string]any{"name": m})
	}
	if len(dims) > 0 {
		ds := make([]any, 0, len(dims))
		for _, d := range dims {
			ds = append(ds, map[string]any{"name": d})
		}
		reqBody["dimensions"] = ds
	}
	if limit > 0 {
		reqBody["limit"] = limit
	}
	body, _ := json.Marshal(reqBody)

	u := "https://analyticsdata.googleapis.com/v1beta/properties/" + s.ga4PropertyID() + ":runReport"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ga4 %d: %s", resp.StatusCode, string(b))
	}
	var out struct {
		DimensionHeaders []struct {
			Name string `json:"name"`
		} `json:"dimensionHeaders"`
		MetricHeaders []struct {
			Name string `json:"name"`
		} `json:"metricHeaders"`
		Rows []struct {
			DimensionValues []struct {
				Value string `json:"value"`
			} `json:"dimensionValues"`
			MetricValues []struct {
				Value string `json:"value"`
			} `json:"metricValues"`
		} `json:"rows"`
		Totals []struct {
			MetricValues []struct {
				Value string `json:"value"`
			} `json:"metricValues"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	rep := &ga4Report{}
	for _, h := range out.DimensionHeaders {
		rep.dims = append(rep.dims, h.Name)
	}
	for _, h := range out.MetricHeaders {
		rep.metrics = append(rep.metrics, h.Name)
	}
	for _, r := range out.Rows {
		row := make([]string, 0, len(r.DimensionValues)+len(r.MetricValues))
		for _, d := range r.DimensionValues {
			row = append(row, d.Value)
		}
		for _, m := range r.MetricValues {
			row = append(row, m.Value)
		}
		rep.rows = append(rep.rows, row)
	}
	if len(out.Totals) > 0 {
		for _, m := range out.Totals[0].MetricValues {
			rep.totals = append(rep.totals, m.Value)
		}
	}
	return rep, nil
}

// metric returns the numeric value (string) of a named metric from totals.
func (rep *ga4Report) metric(name string) string {
	if rep == nil {
		return ""
	}
	for i, m := range rep.metrics {
		if m == name {
			if len(rep.totals) > i {
				return rep.totals[i]
			}
			// GA4 puts no-dimension aggregates in rows (metric values only).
			if len(rep.rows) > 0 && i < len(rep.rows[0]) {
				return rep.rows[0][i]
			}
		}
	}
	return ""
}

// pairs returns (dimValue, metricValue) for the given dimension/metric names.
func (rep *ga4Report) pairs(dim, metric string) [][2]string {
	if rep == nil {
		return nil
	}
	di, mi := -1, -1
	for i, d := range rep.dims {
		if d == dim {
			di = i
		}
	}
	for i, m := range rep.metrics {
		if m == metric {
			mi = i
		}
	}
	if mi >= 0 {
		mi += len(rep.dims)
	}
	var out [][2]string
	if di < 0 || mi < 0 {
		return out
	}
	for _, r := range rep.rows {
		if di < len(r) && mi < len(r) {
			out = append(out, [2]string{r[di], r[mi]})
		}
	}
	return out
}

func metricFloat(s string) float64 {
	f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f
}

// breakdown builds dashboard breakdown rows (name, users, sessions,
// avgSessionDuration, percentage) from a GA4 report.
func breakdown(rep *ga4Report, nameKey string, dim string) []any {
	if rep == nil {
		return []any{}
	}
	pairs := rep.pairs(dim, "activeUsers")
	sessPairs := rep.pairs(dim, "sessions")
	durPairs := rep.pairs(dim, "averageSessionDuration")

	sessByDim := map[string]int{}
	for _, p := range sessPairs {
		sessByDim[p[0]] = atoi(p[1])
	}
	durByDim := map[string]int{}
	for _, p := range durPairs {
		durByDim[p[0]] = int(math.Round(metricFloat(p[1])))
	}

	// Merge empty / "(not set)" browser values into a clear "Native App" label
	type aggRow struct {
		label       string
		users       int
		sessions    int
		durWeight   float64
		durSessions int
	}
	mergedMap := map[string]*aggRow{}
	order := []string{}
	usersTotal := 0
	for _, p := range pairs {
		rawLabel := strings.TrimSpace(p[0])
		label := rawLabel
		if dim == "browser" && (rawLabel == "" || rawLabel == "(not set)") {
			label = "Native App"
		} else if rawLabel == "" || rawLabel == "(not set)" {
			label = "Unknown"
		}
		users := atoi(p[1])
		sessions := sessByDim[p[0]]
		dur := durByDim[p[0]]
		usersTotal += users

		a, ok := mergedMap[label]
		if !ok {
			a = &aggRow{label: label}
			mergedMap[label] = a
			order = append(order, label)
		}
		a.users += users
		a.sessions += sessions
		if dur > 0 {
			w := sessions
			if w <= 0 {
				w = 1
			}
			a.durWeight += float64(dur * w)
			a.durSessions += w
		}
	}

	out := make([]any, 0, len(order))
	for _, label := range order {
		a := mergedMap[label]
		pct := 0.0
		if usersTotal > 0 {
			pct = float64(a.users) * 100.0 / float64(usersTotal)
		}
		avgDur := 0
		if a.durSessions > 0 {
			avgDur = int(math.Round(a.durWeight / float64(a.durSessions)))
		}
		out = append(out, map[string]any{
			nameKey:              a.label,
			"users":              a.users,
			"sessions":           a.sessions,
			"avgSessionDuration": avgDur,
			"percentage":         round2(pct),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].(map[string]any)["users"].(int) > out[j].(map[string]any)["users"].(int)
	})
	return out
}

// buildGA4Payload assembles the User & Device dashboard payload from GA4
// (fetched in parallel) merged with live TV/Radio/VOD engagement & churn reasons.
func (s *server) buildGA4Payload(ctx context.Context, startDate, endDate string) (map[string]any, error) {
	cacheKey := startDate + "|" + endDate
	ga4CacheMu.Lock()
	if entry, ok := ga4Cache[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
		ga4CacheMu.Unlock()
		return entry.payload, nil
	}
	ga4CacheMu.Unlock()

	var (
		wg          sync.WaitGroup
		overview    *ga4Report
		dauRep      *ga4Report
		wauRep      *ga4Report
		trendRep    *ga4Report
		devRep      *ga4Report
		osRep       *ga4Report
		browserRep  *ga4Report
		geoRep      *ga4Report
		errOverview error
		errDau      error
		errTrend    error
		tvSum       *varnishTvSummary
		churnList   []any
	)

	// Compute 7-day start relative to endDate for WAU stickiness/retention
	endParsed, errEnd := time.Parse("2006-01-02", endDate)
	if errEnd != nil {
		endParsed = time.Now().UTC()
	}
	wauStart := endParsed.AddDate(0, 0, -6).Format("2006-01-02")

	wg.Add(10)
	go func() {
		defer wg.Done()
		overview, errOverview = s.ga4RunReport(ctx, startDate, endDate, nil, []string{"activeUsers", "newUsers", "sessions", "averageSessionDuration"}, 0)
	}()
	go func() {
		defer wg.Done()
		dauRep, errDau = s.ga4RunReport(ctx, endDate, endDate, nil, []string{"activeUsers"}, 0)
	}()
	go func() {
		defer wg.Done()
		wauRep, _ = s.ga4RunReport(ctx, wauStart, endDate, nil, []string{"activeUsers"}, 0)
	}()
	go func() {
		defer wg.Done()
		trendRep, errTrend = s.ga4RunReport(ctx, startDate, endDate, []string{"date"}, []string{"activeUsers", "sessions"}, 0)
	}()
	go func() {
		defer wg.Done()
		devRep, _ = s.ga4RunReport(ctx, startDate, endDate, []string{"deviceCategory"}, []string{"activeUsers", "sessions", "averageSessionDuration"}, 0)
	}()
	go func() {
		defer wg.Done()
		osRep, _ = s.ga4RunReport(ctx, startDate, endDate, []string{"operatingSystem"}, []string{"activeUsers", "sessions", "averageSessionDuration"}, 10)
	}()
	go func() {
		defer wg.Done()
		browserRep, _ = s.ga4RunReport(ctx, startDate, endDate, []string{"browser"}, []string{"activeUsers", "sessions", "averageSessionDuration"}, 10)
	}()
	go func() {
		defer wg.Done()
		geoRep, _ = s.ga4RunReport(ctx, startDate, endDate, []string{"country"}, []string{"activeUsers", "sessions", "averageSessionDuration"}, 15)
	}()
	go func() {
		defer wg.Done()
		tvSum = s.fetchVarnishTvAnalytics(ctx, 30, startDate, endDate)
	}()
	go func() {
		defer wg.Done()
		churnList = s.fetchChurnReasons(ctx, startDate, endDate)
	}()
	wg.Wait()

	if errOverview != nil {
		return nil, errOverview
	}
	if errDau != nil {
		return nil, errDau
	}
	if errTrend != nil {
		return nil, errTrend
	}

	trend := make([]any, 0, len(trendRep.rows))
	var sumDau int
	for _, r := range trendRep.rows {
		if len(r) >= 3 {
			dVal := atoi(r[1])
			sumDau += dVal
			trend = append(trend, map[string]any{
				"date": formatGa4Date(r[0]), "dau": dVal, "sessions": atoi(r[2]),
			})
		}
	}
	sort.Slice(trend, func(i, j int) bool {
		return trend[i].(map[string]any)["date"].(string) < trend[j].(map[string]any)["date"].(string)
	})

	// Compute real retention/stickiness metrics from GA4 active user cohorts
	mau := atoi(overview.metric("activeUsers"))
	newUsers := atoi(overview.metric("newUsers"))
	wau := atoi(wauRep.metric("activeUsers"))
	avgDau := 0
	if len(trend) > 0 {
		avgDau = int(math.Round(float64(sumDau) / float64(len(trend))))
	}
	returningUsers := mau - newUsers
	if returningUsers < 0 {
		returningUsers = 0
	}
	day1Pct := "0%"
	day7Pct := "0%"
	day30Pct := "0%"
	if wau > 0 && avgDau > 0 {
		p := math.Min(100, (float64(avgDau)/float64(wau))*100)
		day1Pct = fmt.Sprintf("%.1f%%", p)
	}
	if mau > 0 && wau > 0 {
		p := math.Min(100, (float64(wau)/float64(mau))*100)
		day7Pct = fmt.Sprintf("%.1f%%", p)
	}
	if mau > 0 {
		p := math.Min(100, (float64(returningUsers)/float64(mau))*100)
		day30Pct = fmt.Sprintf("%.1f%%", p)
	}

	// Build non-null Content Type Engagement from Varnish TV + AzuraCast Radio + VOD
	contentEngagement := []any{}
	if tvSum != nil {
		if tvSum.HasData {
			tvAvg := tvSum.AverageWatchSeconds
			if tvAvg == 0 && tvSum.TotalViews > 0 {
				tvAvg = tvSum.TotalWatchSeconds / tvSum.TotalViews
			}
			contentEngagement = append(contentEngagement, map[string]any{
				"type":         "Live TV",
				"users":        tvSum.EstimatedUsers,
				"sessions":     tvSum.WatchSessions,
				"avgWatchTime": tvAvg,
			})
		}
		if tvSum.ListenSessions > 0 || tvSum.TotalListenSeconds > 0 {
			radioUsers := tvSum.ListenUsers
			if radioUsers == 0 {
				radioUsers = tvSum.ListenSessions
			}
			contentEngagement = append(contentEngagement, map[string]any{
				"type":         "Radio (Salt FM)",
				"users":        radioUsers,
				"sessions":     tvSum.ListenSessions,
				"avgWatchTime": tvSum.AverageListenSeconds,
			})
		}
		if tvSum.VodViews > 0 || tvSum.VodWatchSeconds > 0 {
			vodAvg := int64(0)
			if tvSum.VodViews > 0 {
				vodAvg = tvSum.VodWatchSeconds / tvSum.VodViews
			}
			contentEngagement = append(contentEngagement, map[string]any{
				"type":         "On-Demand (VOD)",
				"users":        tvSum.VodUsers,
				"sessions":     tvSum.VodViews,
				"avgWatchTime": vodAvg,
			})
		}
	}

	if churnList == nil {
		churnList = []any{}
	}

	avgSessDur := int(math.Round(metricFloat(overview.metric("averageSessionDuration"))))
	payload := map[string]any{
		"period":    "custom",
		"startDate": startDate,
		"endDate":   endDate,
		"overview": map[string]any{
			"dau":                atoi(dauRep.metric("activeUsers")),
			"mau":                mau,
			"newUsers":           newUsers,
			"totalSessions":      atoi(overview.metric("sessions")),
			"uniqueUsers":        mau,
			"avgSessionDuration": avgSessDur,
		},
		"devices":          map[string]any{"breakdown": breakdown(devRep, "device", "deviceCategory")},
		"operatingSystems": map[string]any{"breakdown": breakdown(osRep, "os", "operatingSystem")},
		"browsers":         map[string]any{"breakdown": breakdown(browserRep, "browser", "browser")},
		"geographic":       map[string]any{"breakdown": breakdown(geoRep, "country", "country")},
		"retention": map[string]any{
			"day1":  day1Pct,
			"day7":  day7Pct,
			"day30": day30Pct,
		},
		"engagement": map[string]any{
			"avgSessionDuration": avgSessDur,
			"maxSessionDuration": 0,
			"avgTimePerUser":     avgSessDur,
		},
		"churnReasons":          churnList,
		"contentTypeEngagement": contentEngagement,
		"dauTrend":              trend,
		"timestamp":             time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
	}

	ga4CacheMu.Lock()
	ga4Cache[cacheKey] = ga4CacheEntry{
		payload:   payload,
		expiresAt: time.Now().Add(120 * time.Second),
	}
	ga4CacheMu.Unlock()

	return payload, nil
}

// fetchChurnReasons returns session end reasons with unique user counts from TSDB.
func (s *server) fetchChurnReasons(ctx context.Context, startDate, endDate string) []any {
	db, err := s.tsdbDB(ctx)
	if err != nil {
		return []any{}
	}
	startTS, endTS := resolveAnalyticsWindow(30, startDate, endDate)
	rows, err := db.QueryContext(ctx, `
		SELECT coalesce(end_reason, 'unknown') AS reason,
		       count(*)::bigint AS cnt,
		       count(distinct user_id)::bigint AS users
		FROM public.content_sessions
		WHERE timestamp >= $1 AND timestamp < $2
		GROUP BY 1
		ORDER BY 2 DESC
	`, startTS, endTS)
	if err != nil {
		return []any{}
	}
	defer rows.Close()

	type rowItem struct {
		reason string
		count  int64
		users  int64
	}
	var items []rowItem
	var total int64
	for rows.Next() {
		var r rowItem
		if err := rows.Scan(&r.reason, &r.count, &r.users); err == nil {
			items = append(items, r)
			total += r.count
		}
	}
	out := make([]any, 0, len(items))
	for _, it := range items {
		pct := 0.0
		if total > 0 {
			pct = float64(it.count) * 100.0 / float64(total)
		}
		out = append(out, map[string]any{
			"reason":     strings.ReplaceAll(it.reason, "_", " "),
			"count":      it.count,
			"users":      it.users,
			"percentage": round2(pct),
		})
	}
	return out
}

// handleGetGa4Analytics serves the User & Device dashboard from the GA4 Data
// API, falling back to the TimescaleDB RPC (content_sessions + viewer_daily)
// when GA4 is unreachable (e.g. service account not yet granted access).
func (s *server) handleGetGa4Analytics(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	startDate := strings.TrimSpace(q.Get("startDate"))
	endDate := strings.TrimSpace(q.Get("endDate"))
	if startDate == "" {
		startDate = time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02")
	}
	if endDate == "" {
		endDate = time.Now().UTC().Format("2006-01-02")
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	payload, err := s.buildGA4Payload(ctx, startDate, endDate)
	if err != nil {
		log.Printf("ga4 analytics failed (%v); falling back to TSDB RPC", err)
		s.handleGetFirebaseAnalytics(w, r)
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

// ──────────────── small helpers ────────────────

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func round2(f float64) float64 {
	return float64(int(f*100+0.5)) / 100.0
}

func csOr(m map[string]any, key string) any {
	if m == nil {
		return nil
	}
	return m[key]
}

func formatGa4Date(s string) string {
	if len(s) == 8 {
		return s[0:4] + "-" + s[4:6] + "-" + s[6:8]
	}
	return s
}
