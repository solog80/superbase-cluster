package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Monthly payout statements.
//
// Rules:
//   per_story: TV count * tv_rate + Radio count * radio_rate
//   threshold: if quota_value >= threshold -> base_amount
//              else if threshold_fallback -> per-story amount
//   quota basis: count (stories) or weight (weighted filings)
//
// Approved/verified filings count immediately. A closed daily audit is only
// the archive/lock snapshot and is not a prerequisite for pay.

// ─────────────────────── Compensation plans ────────────────────────

type compensationPlanInput struct {
	ID                 string  `json:"id"`
	Name               string  `json:"name"`
	PlanType           string  `json:"planType"`
	MonthlyBaseStories int     `json:"monthlyBaseStories"`
	TVRate             float64 `json:"tvRate"`
	RadioRate          float64 `json:"radioRate"`
	WebsiteRate        float64 `json:"websiteRate"`
	SocialRate         float64 `json:"socialRate"`
	LiveTVRate         float64 `json:"liveTvRate"`
	LiveRadioRate      float64 `json:"liveRadioRate"`
	QuotaBasis         string  `json:"quotaBasis"`
	ThresholdFallback  *bool   `json:"thresholdFallback"`
	BaseAmount         float64 `json:"baseAmount"`
	Currency           string  `json:"currency"`
	EffectiveFrom      string  `json:"effectiveFrom"`
	EffectiveTo        string  `json:"effectiveTo"`
}

func (in *compensationPlanInput) row() (map[string]any, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}
	planType := strings.TrimSpace(in.PlanType)
	if planType == "" {
		planType = "per_story"
	}
	if planType != "per_story" && planType != "threshold" && planType != "permanent" {
		return nil, fmt.Errorf("planType must be per_story, threshold or permanent")
	}
	quotaBasis := strings.TrimSpace(in.QuotaBasis)
	if quotaBasis == "" {
		quotaBasis = "count"
	}
	if quotaBasis != "count" && quotaBasis != "weight" {
		return nil, fmt.Errorf("quotaBasis must be count or weight")
	}
	threshold := in.MonthlyBaseStories
	if planType != "permanent" && threshold <= 0 {
		threshold = 60
	}
	if planType == "permanent" && threshold < 0 {
		threshold = 0
	}
	tvRate := in.TVRate
	if tvRate < 0 {
		tvRate = 0
	}
	radioRate := in.RadioRate
	if radioRate < 0 {
		radioRate = 0
	}
	websiteRate := in.WebsiteRate
	if websiteRate < 0 {
		websiteRate = 0
	}
	socialRate := in.SocialRate
	if socialRate < 0 {
		socialRate = 0
	}
	liveTVRate := in.LiveTVRate
	if liveTVRate < 0 {
		liveTVRate = 0
	}
	liveRadioRate := in.LiveRadioRate
	if liveRadioRate < 0 {
		liveRadioRate = 0
	}
	currency := strings.TrimSpace(in.Currency)
	if currency == "" {
		currency = "UGX"
	}
	fallback := true
	if in.ThresholdFallback != nil {
		fallback = *in.ThresholdFallback
	}
	row := map[string]any{
		"name":                 name,
		"plan_type":            planType,
		"monthly_base_stories": threshold,
		"tv_rate":              tvRate,
		"radio_rate":           radioRate,
		"website_rate":         websiteRate,
		"social_rate":          socialRate,
		"live_tv_rate":         liveTVRate,
		"live_radio_rate":      liveRadioRate,
		"quota_basis":          quotaBasis,
		"threshold_fallback":   fallback,
		"base_amount":          in.BaseAmount,
		"currency":             currency,
	}
	if in.EffectiveFrom != "" {
		row["effective_from"] = in.EffectiveFrom
	}
	if in.EffectiveTo != "" {
		row["effective_to"] = in.EffectiveTo
	}
	return row, nil
}

func isPayoutOperator(role string) bool {
	return role == "admin" || role == "accounts"
}

func (s *server) handleListCompensationPlans(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if !isEditorRole(role) && role != "accounts" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "editor, admin or accounts role required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "compensation_plans", url.Values{
		"select": {"*"},
		"order":  {"name.asc"},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"plans": rows})
}

func (s *server) handleCreateCompensationPlan(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin role required"})
		return
	}
	var in compensationPlanInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	row, err := in.row()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	row["id"] = newUUID()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.restPostRow(ctx, "compensation_plans", row); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"plan": row})
}

func (s *server) handleUpdateCompensationPlan(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if role != "admin" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin role required"})
		return
	}
	var in compensationPlanInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	if strings.TrimSpace(in.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	row, err := in.row()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := s.restPatch(ctx, "compensation_plans", "id=eq."+url.QueryEscape(in.ID), row); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	row["id"] = in.ID
	writeJSON(w, http.StatusOK, map[string]any{"plan": row})
}

func (s *server) defaultPlanID(ctx context.Context) string {
	body, _, err := s.doRest(ctx, "compensation_plans", url.Values{
		"select": {"id"},
		"name":   {"eq.Standard per-story"},
		"limit":  {"1"},
	})
	if err != nil {
		return ""
	}
	var rows []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &rows) == nil && len(rows) > 0 {
		return rows[0].ID
	}
	return ""
}

func isPermanentPlan(plan map[string]any) bool {
	return plan != nil && toStr(plan["plan_type"]) == "permanent"
}

func reporterIsPermanent(reporter map[string]any) bool {
	plan, _ := reporter["compensation_plans"].(map[string]any)
	return isPermanentPlan(plan)
}

// ─────────────────────────── Statements ────────────────────────────

func monthPeriod(month string) (start, end string, err error) {
	t, err := time.Parse("2006-01", strings.TrimSpace(month))
	if err != nil {
		return "", "", fmt.Errorf("month must be YYYY-MM")
	}
	return t.Format("2006-01-02"), t.AddDate(0, 1, -1).Format("2006-01-02"), nil
}

func planNumber(plan map[string]any, key string, def float64) float64 {
	if plan == nil {
		return def
	}
	v := toFloat(plan[key])
	if v == 0 && def != 0 {
		// 0 is a legitimate rate/base amount, so only fall back for missing keys.
		if _, ok := plan[key]; !ok {
			return def
		}
	}
	return v
}

func planString(plan map[string]any, key, def string) string {
	if plan == nil {
		return def
	}
	v := strings.TrimSpace(toStr(plan[key]))
	if v == "" {
		return def
	}
	return v
}

func (s *server) computeStatementFields(ctx context.Context, reporter map[string]any, periodStart, periodEnd string) (map[string]any, error) {
	reporterID := toStr(reporter["id"])
	plan, _ := reporter["compensation_plans"].(map[string]any)

	planType := planString(plan, "plan_type", "per_story")
	quotaBasis := planString(plan, "quota_basis", "count")
	planName := planString(plan, "name", "Standard per-story")
	currency := planString(plan, "currency", "UGX")
	threshold := int(planNumber(plan, "monthly_base_stories", 60))
	tvRate := planNumber(plan, "tv_rate", 10000)
	radioRate := planNumber(plan, "radio_rate", 5000)
	websiteRate := planNumber(plan, "website_rate", 0)
	socialRate := planNumber(plan, "social_rate", 0)
	liveTVRate := planNumber(plan, "live_tv_rate", 0)
	liveRadioRate := planNumber(plan, "live_radio_rate", 0)
	baseAmount := planNumber(plan, "base_amount", 0)
	thresholdFallback := true
	if plan != nil {
		if v, ok := plan["threshold_fallback"].(bool); ok {
			thresholdFallback = v
		}
	}
	planID := ""
	if plan != nil {
		planID = toStr(plan["id"])
	}
	if planID == "" {
		planID = toStr(reporter["plan_id"])
	}
	if threshold <= 0 {
		threshold = 60
	}

	vals := url.Values{
		"select":      {"id,title,story_date,story_filings(id,platform,weight,status,daily_audit_id)"},
		"reporter_id": {"eq." + reporterID},
		"status":      {"not.in.(draft,withdrawn)"},
		"and":         {fmt.Sprintf("(story_date.gte.%s,story_date.lte.%s)", periodStart, periodEnd)},
	}
	body, _, err := s.doRest(ctx, "stories", vals)
	if err != nil {
		return nil, err
	}
	var stories []map[string]any
	if err := json.Unmarshal(body, &stories); err != nil {
		return nil, err
	}

	tvCount := 0
	radioCount := 0
	websiteCount := 0
	socialCount := 0
	liveTVCount := 0
	liveRadioCount := 0
	verifiedWeight := 0.0
	for _, story := range stories {
		filings, _ := story["story_filings"].([]any)
		maxWeight := 0.0
		verifiedInStory := 0
		for _, fr := range filings {
			f, _ := fr.(map[string]any)
			if w := toFloat(f["weight"]); w > maxWeight {
				maxWeight = w
			}
			if toStr(f["status"]) != "verified" {
				continue
			}
			verifiedInStory++
			switch toStr(f["platform"]) {
			case "tv":
				tvCount++
			case "radio":
				radioCount++
			case "website":
				websiteCount++
			case "social":
				socialCount++
			case "live_tv":
				liveTVCount++
			case "live_radio":
				liveRadioCount++
			}
		}
		if verifiedInStory == 0 {
			continue
		}
		// Story-level quota credit: max intended platform weight plus a small
		// derivative credit for additional verified platforms, capped 1.25.
		credit := maxWeight + 0.25*float64(verifiedInStory-1)
		if credit > 1.25 {
			credit = 1.25
		}
		verifiedWeight += credit
	}

	verifiedCount := tvCount + radioCount + websiteCount + socialCount + liveTVCount + liveRadioCount
	quotaValue := float64(verifiedCount)
	if quotaBasis == "weight" {
		quotaValue = verifiedWeight
	}
	perStory := float64(tvCount)*tvRate + float64(radioCount)*radioRate +
		float64(websiteCount)*websiteRate + float64(socialCount)*socialRate +
		float64(liveTVCount)*liveTVRate + float64(liveRadioCount)*liveRadioRate
	thresholdMet := false
	basePay := 0.0
	overage := 0.0
	total := 0.0
	switch planType {
	case "threshold":
		if quotaValue >= float64(threshold) {
			thresholdMet = true
			basePay = baseAmount
			total = baseAmount
		} else if thresholdFallback {
			overage = perStory
			total = perStory
		}
	default:
		overage = perStory
		total = perStory
	}

	breakdown := map[string]any{
		"tv_count":         tvCount,
		"radio_count":      radioCount,
		"website_count":    websiteCount,
		"social_count":     socialCount,
		"live_tv_count":    liveTVCount,
		"live_radio_count": liveRadioCount,
		"tv_rate":          tvRate,
		"radio_rate":       radioRate,
		"website_rate":     websiteRate,
		"social_rate":      socialRate,
		"live_tv_rate":     liveTVRate,
		"live_radio_rate":  liveRadioRate,
		"verified_count":   verifiedCount,
		"verified_weight":  verifiedWeight,
		"quota_basis":      quotaBasis,
		"quota_value":      quotaValue,
		"threshold":        threshold,
		"threshold_met":    thresholdMet,
		"plan_type":        planType,
		"base_amount":      basePay,
		"per_story_amount": perStory,
		"overage_amount":   overage,
		"total_amount":     total,
		"currency":         currency,
	}
	now := time.Now().UTC().Format(time.RFC3339)
	fields := map[string]any{
		"reporter_id":      reporterID,
		"period_start":     periodStart,
		"period_end":       periodEnd,
		"base_stories":     threshold,
		"verified_count":   verifiedCount,
		"verified_weight":  verifiedWeight,
		"base_amount":      basePay,
		"overage_amount":   overage,
		"total_amount":     total,
		"currency":         currency,
		"status":           "draft",
		"tv_count":         tvCount,
		"radio_count":      radioCount,
		"website_count":    websiteCount,
		"social_count":     socialCount,
		"live_tv_count":    liveTVCount,
		"live_radio_count": liveRadioCount,
		"plan_type":        planType,
		"quota_basis":      quotaBasis,
		"quota_value":      quotaValue,
		"threshold_met":    thresholdMet,
		"plan_name":        planName,
		"breakdown":        breakdown,
		"generated_at":     now,
	}
	if planID != "" {
		fields["plan_id"] = planID
	}

	return fields, nil
}

// computeStatement persists the computed fields as a draft payout statement.
func (s *server) computeStatement(ctx context.Context, reporter map[string]any, periodStart, periodEnd string) (map[string]any, error) {
	fields, err := s.computeStatementFields(ctx, reporter, periodStart, periodEnd)
	if err != nil {
		return nil, err
	}
	reporterID := toStr(reporter["id"])
	existingBody, _, err := s.doRest(ctx, "payout_statements", url.Values{
		"select":       {"id,status"},
		"reporter_id":  {"eq." + reporterID},
		"period_start": {"eq." + periodStart},
	})
	if err != nil {
		return nil, err
	}
	var existing []map[string]any
	_ = json.Unmarshal(existingBody, &existing)
	if len(existing) > 0 {
		id := toStr(existing[0]["id"])
		status := toStr(existing[0]["status"])
		if status == "approved" || status == "paid" {
			return nil, fmt.Errorf("statement is %s", status)
		}
		if err := s.restPatch(ctx, "payout_statements", "id=eq."+url.QueryEscape(id), fields); err != nil {
			return nil, err
		}
		fields["id"] = id
		return fields, nil
	}

	fields["id"] = newUUID()
	if err := s.restPostRow(ctx, "payout_statements", fields); err != nil {
		return nil, err
	}
	return fields, nil
}

func currentMonthEAT() string {
	return time.Now().In(eastAfrica).Format("2006-01")
}

func (s *server) myAccountability(ctx context.Context, reporterID, periodStart, periodEnd string) (map[string]any, error) {
	body, _, err := s.doRest(ctx, "stories", url.Values{
		"select":      {"id,status,submitted_at,story_filings(id,platform,status,rejection_state)"},
		"reporter_id": {"eq." + reporterID},
		"status":      {"not.in.(draft,withdrawn)"},
		"and":         {fmt.Sprintf("(story_date.gte.%s,story_date.lte.%s)", periodStart, periodEnd)},
	})
	if err != nil {
		return nil, err
	}
	var stories []map[string]any
	_ = json.Unmarshal(body, &stories)
	storyCounts := map[string]int{
		"total": 0, "submitted": 0, "verified": 0, "partially_verified": 0,
		"changes_requested": 0, "rejected": 0, "not_aired": 0,
	}
	filingCounts := map[string]int{
		"pending": 0, "verified": 0, "rejected": 0, "changes_requested": 0,
		"not_aired": 0, "disputed": 0,
	}
	for _, story := range stories {
		storyCounts["total"]++
		if toStr(story["submitted_at"]) != "" {
			storyCounts["submitted"]++
		}
		switch toStr(story["status"]) {
		case "verified":
			storyCounts["verified"]++
		case "partially_verified":
			storyCounts["partially_verified"]++
		case "rejected":
			storyCounts["rejected"]++
		case "not_aired":
			storyCounts["not_aired"]++
		case "changes_requested":
			storyCounts["changes_requested"]++
		}
		if filings, ok := story["story_filings"].([]any); ok {
			for _, raw := range filings {
				f, _ := raw.(map[string]any)
				if st := toStr(f["status"]); filingCounts[st] >= 0 {
					filingCounts[st]++
				}
			}
		}
	}
	return map[string]any{"stories": storyCounts, "filings": filingCounts}, nil
}

func (s *server) handleMyPayout(w http.ResponseWriter, r *http.Request) {
	actorID, role := s.storyActor(r)
	if !isStoryAuthorRole(role) || actorID == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "reporter, editor or admin role required"})
		return
	}
	month := strings.TrimSpace(r.URL.Query().Get("month"))
	if month == "" {
		month = currentMonthEAT()
	}
	start, end, err := monthPeriod(month)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	body, _, err := s.doRest(ctx, "reporters", url.Values{
		"select": {"*,compensation_plans(*)"},
		"id":     {"eq." + actorID},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var reporters []map[string]any
	_ = json.Unmarshal(body, &reporters)
	if len(reporters) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "author profile not found"})
		return
	}
	reporter := reporters[0]
	if v, ok := reporter["is_reporter"].(bool); ok && !v {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "not an active reporter"})
		return
	}
	if reporterIsPermanent(reporter) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "permanent staff are paid a salary and do not have earnings statements"})
		return
	}

	live, err := s.computeStatementFields(ctx, reporter, start, end)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	live["status"] = "estimate"

	var statement map[string]any
	stBody, _, serr := s.doRest(ctx, "payout_statements", url.Values{
		"select":       {"*"},
		"reporter_id":  {"eq." + actorID},
		"period_start": {"eq." + start},
	})
	if serr == nil {
		var rows []map[string]any
		_ = json.Unmarshal(stBody, &rows)
		if len(rows) > 0 {
			statement = rows[0]
		}
	}

	accountability, aerr := s.myAccountability(ctx, actorID, start, end)
	if aerr != nil {
		accountability = map[string]any{}
	}

	plan := reporter["compensation_plans"]
	writeJSON(w, http.StatusOK, map[string]any{
		"month":       month,
		"periodStart": start,
		"periodEnd":   end,
		"profile": map[string]any{
			"id":        toStr(reporter["id"]),
			"full_name": toStr(reporter["full_name"]),
			"email":     toStr(reporter["email"]),
			"plan":      plan,
		},
		"live":           live,
		"statement":      statement,
		"accountability": accountability,
	})
}

func (s *server) handleGenerateStatements(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if !isPayoutOperator(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin or accounts role required"})
		return
	}
	var in struct {
		Month string `json:"month"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	start, end, err := monthPeriod(in.Month)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()

	body, _, err := s.doRest(ctx, "reporters", url.Values{
		"select":      {"*,compensation_plans(*)"},
		"active":      {"eq.true"},
		"is_reporter": {"eq.true"},
		"order":       {"full_name.asc"},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var reporters []map[string]any
	_ = json.Unmarshal(body, &reporters)

	statements := make([]map[string]any, 0, len(reporters))
	errors := map[string]string{}
	for _, reporter := range reporters {
		if reporterIsPermanent(reporter) {
			continue
		}
		st, err := s.computeStatement(ctx, reporter, start, end)
		if err != nil {
			errors[toStr(reporter["id"])] = err.Error()
			continue
		}
		statements = append(statements, st)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"month":       strings.TrimSpace(in.Month),
		"periodStart": start,
		"periodEnd":   end,
		"statements":  statements,
		"errors":      errors,
	})
}

func (s *server) handleListStatements(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if !isPayoutOperator(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin or accounts role required"})
		return
	}
	qv := r.URL.Query()
	vals := url.Values{
		"select": {"*,reporters(full_name,email,employee_code)"},
		"order":  {"period_start.desc,total_amount.desc"},
		"limit":  {"500"},
	}
	if month := strings.TrimSpace(qv.Get("month")); month != "" {
		start, _, err := monthPeriod(month)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		vals.Set("period_start", "eq."+start)
	}
	if reporterID := strings.TrimSpace(qv.Get("reporterId")); reporterID != "" {
		vals.Set("reporter_id", "eq."+reporterID)
	}
	if status := strings.TrimSpace(qv.Get("status")); status != "" {
		vals.Set("status", "eq."+status)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	body, _, err := s.doRest(ctx, "payout_statements", vals)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"statements": rows})
}

func (s *server) updateStatementStatus(w http.ResponseWriter, r *http.Request, action string) {
	actorID, role := s.storyActor(r)
	if !isPayoutOperator(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin or accounts role required"})
		return
	}
	var in struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
		return
	}
	if strings.TrimSpace(in.ID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	body, _, err := s.doRest(ctx, "payout_statements", url.Values{
		"select": {"id,status"},
		"id":     {"eq." + in.ID},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var rows []map[string]any
	_ = json.Unmarshal(body, &rows)
	if len(rows) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "statement not found"})
		return
	}
	current := toStr(rows[0]["status"])
	patch := map[string]any{}
	switch action {
	case "approve":
		if current != "draft" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "only draft statements can be approved; generate stale statements again first"})
			return
		}
		patch["status"] = "approved"
		patch["approved_by"] = actorID
		patch["approved_at"] = time.Now().UTC().Format(time.RFC3339)
	case "paid":
		if current != "approved" && current != "paid" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "only approved statements can be marked paid"})
			return
		}
		patch["status"] = "paid"
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action"})
		return
	}
	if err := s.restPatch(ctx, "payout_statements", "id=eq."+url.QueryEscape(in.ID), patch); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *server) handleApproveStatement(w http.ResponseWriter, r *http.Request) {
	s.updateStatementStatus(w, r, "approve")
}

func (s *server) handleMarkPaid(w http.ResponseWriter, r *http.Request) {
	s.updateStatementStatus(w, r, "paid")
}

// listPayoutEstimates returns live earnings for every active reporter without
// creating statements, so the payouts screen can show the whole newsroom as
// soon as a month is selected.
func (s *server) handleListPayoutEstimates(w http.ResponseWriter, r *http.Request) {
	_, role := s.storyActor(r)
	if !isPayoutOperator(role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "admin or accounts role required"})
		return
	}
	month := strings.TrimSpace(r.URL.Query().Get("month"))
	if month == "" {
		month = currentMonthEAT()
	}
	start, end, err := monthPeriod(month)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
	defer cancel()
	body, _, err := s.doRest(ctx, "reporters", url.Values{
		"select":      {"*,compensation_plans(*)"},
		"active":      {"eq.true"},
		"is_reporter": {"eq.true"},
		"order":       {"full_name.asc"},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	var reporters []map[string]any
	_ = json.Unmarshal(body, &reporters)
	rows := make([]map[string]any, 0, len(reporters))
	errors := map[string]string{}
	for _, reporter := range reporters {
		if reporterIsPermanent(reporter) {
			continue
		}
		fields, err := s.computeStatementFields(ctx, reporter, start, end)
		if err != nil {
			errors[toStr(reporter["id"])] = err.Error()
			continue
		}
		reporterID := toStr(reporter["id"])
		fields["id"] = "estimate:" + reporterID
		fields["reporter_id"] = reporterID
		fields["status"] = "estimate"
		fields["reporters"] = map[string]any{
			"full_name":     toStr(reporter["full_name"]),
			"email":         toStr(reporter["email"]),
			"employee_code": toStr(reporter["employee_code"]),
		}
		rows = append(rows, fields)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"month":       month,
		"periodStart": start,
		"periodEnd":   end,
		"estimates":   rows,
		"errors":      errors,
	})
}

// markPayoutStatementsStale flags draft/approved statements for the reporter's
// month when a new approval/review changes the live earnings. Paid statements
// are immutable. Generate statements can then refresh stale drafts.
func (s *server) markPayoutStatementsStale(ctx context.Context, reporterID, storyDate string) {
	storyDate = strings.TrimSpace(storyDate)
	if len(storyDate) < 7 || reporterID == "" {
		return
	}
	monthStart := storyDate[:7] + "-01"
	body, _, err := s.doRest(ctx, "payout_statements", url.Values{
		"select":       {"id,status"},
		"reporter_id":  {"eq." + reporterID},
		"period_start": {"eq." + monthStart},
		"status":       {"in.(draft,approved)"},
	})
	if err != nil {
		return
	}
	var rows []map[string]any
	if json.Unmarshal(body, &rows) != nil {
		return
	}
	for _, row := range rows {
		id := toStr(row["id"])
		if id == "" {
			continue
		}
		if err := s.restPatch(ctx, "payout_statements", "id=eq."+url.QueryEscape(id), map[string]any{
			"status": "stale",
		}); err == nil {
			log.Printf("[payout] marked statement stale id=%s reporter=%s month=%s", id, reporterID, storyDate[:7])
		}
	}
}
