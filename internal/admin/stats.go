package admin

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"qoder2api/internal/pool"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

const maxCycleCatchUps = 2400

type statsAccountQuota struct {
	UserTotal      float64 `json:"user_total"`
	UserRemaining  float64 `json:"user_remaining"`
	AddOnTotal     float64 `json:"addon_total"`
	AddOnRemaining float64 `json:"addon_remaining"`
	OrgCap         float64 `json:"org_cap"`
	OrgRemaining   float64 `json:"org_remaining"`
	OrgAvailable   bool    `json:"org_available"`
	NextResetAtMs  int64   `json:"next_reset_at_ms"`
	IsExceeded     bool    `json:"is_exceeded"`
	Plan           string  `json:"plan"`
	UserTag        string  `json:"user_tag"`
	OrgName        string  `json:"org_name"`
	CheckedAt      int64   `json:"checked_at"`
}

type accountStatRow struct {
	AccountID        string  `json:"account_id"`
	Note             string  `json:"note"`
	Region           string  `json:"region"`
	TotalRequests    int64   `json:"total_requests"`
	SuccessRequests  int64   `json:"success_requests"`
	FailedRequests   int64   `json:"failed_requests"`
	SuccessRate      float64 `json:"success_rate"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	Credits          float64 `json:"credits"`
}

type statsResponse struct {
	AccountID        string               `json:"account_id"`
	TotalRequests    int64                `json:"total_requests"`
	SuccessRequests  int64                `json:"success_requests"`
	FailedRequests   int64                `json:"failed_requests"`
	SuccessRate      float64              `json:"success_rate"`
	BilledRequests   int64                `json:"billed_requests"`
	PromptTokens     int64                `json:"prompt_tokens"`
	CompletionTokens int64                `json:"completion_tokens"`
	CachedTokens     int64                `json:"cached_tokens"`
	Credits          float64              `json:"credits"`
	AvgCredits       float64              `json:"avg_credits"`
	CycleCredits     float64              `json:"cycle_credits"`
	CycleStartMs     int64                `json:"cycle_start_ms"`
	NextResetMs      int64                `json:"next_reset_ms"`
	Account          *statsAccountQuota   `json:"account,omitempty"`
	ByModel          []store.ModelStatRow `json:"by_model"`
	ByAccount        []accountStatRow     `json:"by_account,omitempty"`
	Hourly           []store.HourStatRow  `json:"hourly"`
	RecentErrors     []store.RequestLog   `json:"recent_errors"`
}

func (a *Admin) handleStats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	accountID := strings.TrimSpace(q.Get("account_id"))
	if accountID == "" {
		accountID = "all"
	}
	isAll := accountID == "all"

	var selectedSnap pool.AccountSnapshot
	if !isAll {
		snap, ok := a.pool.AccountSnapshotOf(accountID)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "账号不存在")
			return
		}
		selectedSnap = snap
	}

	rng := strings.ToLower(strings.TrimSpace(q.Get("range")))
	switch rng {
	case "24h", "7d", "30d", "90d":
	default:
		rng = "all"
	}

	now := a.now()
	snaps := a.pool.ListAccounts()
	snapByID := make(map[string]pool.AccountSnapshot, len(snaps))
	for _, s := range snaps {
		snapByID[s.ID] = s
	}

	var resp statsResponse
	if rng == "all" {
		var err error
		resp, err = a.buildAllTimeStats(accountID, isAll, snaps, now)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	} else {
		var err error
		resp, err = a.buildRangeStats(accountID, isAll, rng, snapByID, now)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}

	if !isAll {
		resp.Account = &statsAccountQuota{
			UserTotal:      selectedSnap.UserTotal,
			UserRemaining:  selectedSnap.UserRemaining,
			AddOnTotal:     selectedSnap.AddOnTotal,
			AddOnRemaining: selectedSnap.AddOnRemaining,
			OrgCap:         selectedSnap.OrgCap,
			OrgRemaining:   selectedSnap.OrgRemaining,
			OrgAvailable:   selectedSnap.OrgAvailable,
			NextResetAtMs:  selectedSnap.NextResetAtMs,
			IsExceeded:     selectedSnap.IsExceeded,
			Plan:           selectedSnap.Plan,
			UserTag:        selectedSnap.UserTag,
			OrgName:        selectedSnap.OrgName,
			CheckedAt:      selectedSnap.CheckedAt,
		}
		cycleStartMs, nextResetMs := projectBillingCycle(selectedSnap.NextResetAtMs, now.UnixMilli(), now.Location())
		resp.CycleStartMs = cycleStartMs
		resp.NextResetMs = nextResetMs
		if cycleStartMs > 0 {
			cc, err := a.store.GetCycleCredits(accountID, cycleStartMs)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			resp.CycleCredits = cc
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (a *Admin) buildAllTimeStats(accountID string, isAll bool, snaps []pool.AccountSnapshot, now time.Time) (statsResponse, error) {
	sum, err := a.store.GetStatsSummary(accountID)
	if err != nil {
		return statsResponse{}, err
	}
	hourly, err := a.store.GetHourlyStats(accountID, 24, now)
	if err != nil {
		return statsResponse{}, err
	}
	if hourly == nil {
		hourly = []store.HourStatRow{}
	}
	byModel := sum.ByModel
	if byModel == nil {
		byModel = []store.ModelStatRow{}
	}
	errFilterAcc := ""
	if !isAll {
		errFilterAcc = accountID
	}
	recentErrRes, err := a.store.QueryLogs(store.LogFilter{
		AccountID: errFilterAcc,
		Status:    -1,
		Page:      1,
		PageSize:  10,
	})
	if err != nil {
		return statsResponse{}, err
	}
	recentErrors := []store.RequestLog{}
	if recentErrRes != nil && len(recentErrRes.Logs) > 0 {
		recentErrors = recentErrRes.Logs
	}

	resp := statsResponse{
		AccountID:        sum.AccountID,
		TotalRequests:    sum.TotalRequests,
		SuccessRequests:  sum.SuccessRequests,
		FailedRequests:   sum.FailedRequests,
		SuccessRate:      sum.SuccessRate,
		BilledRequests:   sum.BilledRequests,
		PromptTokens:     sum.PromptTokens,
		CompletionTokens: sum.CompletionTokens,
		CachedTokens:     sum.CachedTokens,
		Credits:          sum.Credits,
		AvgCredits:       sum.AvgCredits,
		ByModel:          byModel,
		Hourly:           hourly,
		RecentErrors:     recentErrors,
	}

	if isAll {
		byAcc := make([]accountStatRow, 0, len(snaps))
		for _, s := range snaps {
			accSum, err := a.store.GetStatsSummary(s.ID)
			if err != nil {
				return statsResponse{}, err
			}
			if accSum.TotalRequests == 0 {
				continue
			}
			byAcc = append(byAcc, accountStatRow{
				AccountID:        s.ID,
				Note:             s.Note,
				Region:           s.Region,
				TotalRequests:    accSum.TotalRequests,
				SuccessRequests:  accSum.SuccessRequests,
				FailedRequests:   accSum.FailedRequests,
				SuccessRate:      accSum.SuccessRate,
				PromptTokens:     accSum.PromptTokens,
				CompletionTokens: accSum.CompletionTokens,
				Credits:          accSum.Credits,
			})
		}
		sortAccountStats(byAcc)
		resp.ByAccount = byAcc
	}
	return resp, nil
}

func (a *Admin) buildRangeStats(accountID string, isAll bool, rng string, snapByID map[string]pool.AccountSnapshot, now time.Time) (statsResponse, error) {
	var window time.Duration
	var days int
	switch rng {
	case "24h":
		window = 24 * time.Hour
	case "7d":
		window = 7 * 24 * time.Hour
		days = 7
	case "30d":
		window = 30 * 24 * time.Hour
		days = 30
	case "90d":
		window = 90 * 24 * time.Hour
		days = 90
	}
	cutoffUnix := now.Add(-window).Unix()

	filterAcc := ""
	if !isAll {
		filterAcc = accountID
	}
	logs, err := a.fetchLogsForStats(filterAcc)
	if err != nil {
		return statsResponse{}, err
	}

	resp := statsResponse{
		AccountID:    accountID,
		ByModel:      []store.ModelStatRow{},
		Hourly:       []store.HourStatRow{},
		RecentErrors: []store.RequestLog{},
	}

	modelMap := make(map[string]*store.ModelStatRow)
	accMap := make(map[string]*accountStatRow)
	dayMap := make(map[string]*store.HourStatRow)

	for _, l := range logs {
		if l.CreatedAt < cutoffUnix {
			continue
		}
		isErr := l.StatusCode >= 400 || l.ErrorMsg != ""
		isSucc := l.StatusCode >= 200 && l.StatusCode < 400 && l.ErrorMsg == ""
		isBilled := l.Billable && l.Credits > 0
		credits := 0.0
		if l.Billable {
			credits = l.Credits
		}

		resp.TotalRequests++
		if isSucc {
			resp.SuccessRequests++
		}
		if isErr {
			resp.FailedRequests++
			if len(resp.RecentErrors) < 10 {
				resp.RecentErrors = append(resp.RecentErrors, l)
			}
		}
		if isBilled {
			resp.BilledRequests++
		}
		resp.PromptTokens += int64(l.PromptTokens)
		resp.CompletionTokens += int64(l.CompletionTokens)
		resp.CachedTokens += int64(l.CachedTokens)
		resp.Credits += credits

		if mName := strings.ToLower(strings.TrimSpace(l.Model)); mName != "" {
			mr := modelMap[mName]
			if mr == nil {
				mr = &store.ModelStatRow{Model: mName}
				modelMap[mName] = mr
			}
			mr.TotalRequests++
			if isSucc {
				mr.SuccessRequests++
			}
			if isErr {
				mr.FailedRequests++
			}
			if isBilled {
				mr.BilledRequests++
			}
			mr.PromptTokens += int64(l.PromptTokens)
			mr.CompletionTokens += int64(l.CompletionTokens)
			mr.CachedTokens += int64(l.CachedTokens)
			mr.Credits += credits
		}

		if isAll && l.AccountID != "" {
			ar := accMap[l.AccountID]
			if ar == nil {
				note := l.AccountNote
				region := l.Region
				if snap, ok := snapByID[l.AccountID]; ok {
					note = snap.Note
					region = snap.Region
				}
				ar = &accountStatRow{
					AccountID: l.AccountID,
					Note:      note,
					Region:    region,
				}
				accMap[l.AccountID] = ar
			}
			ar.TotalRequests++
			if isSucc {
				ar.SuccessRequests++
			}
			if isErr {
				ar.FailedRequests++
			}
			ar.PromptTokens += int64(l.PromptTokens)
			ar.CompletionTokens += int64(l.CompletionTokens)
			ar.Credits += credits
		}

		if days > 0 {
			dayKey := time.Unix(l.CreatedAt, 0).In(now.Location()).Format("2006-01-02")
			dr := dayMap[dayKey]
			if dr == nil {
				dr = &store.HourStatRow{Hour: dayKey}
				dayMap[dayKey] = dr
			}
			dr.TotalRequests++
			if isSucc {
				dr.SuccessRequests++
			}
			if isErr {
				dr.FailedRequests++
			}
			if isBilled {
				dr.BilledRequests++
			}
			tok := int64(l.TotalTokens)
			if tok <= 0 {
				tok = int64(l.PromptTokens + l.CompletionTokens)
			}
			dr.TotalTokens += tok
			dr.Credits += credits
		}
	}

	if resp.TotalRequests > 0 {
		resp.SuccessRate = float64(resp.SuccessRequests) / float64(resp.TotalRequests)
	}
	if resp.BilledRequests > 0 {
		resp.AvgCredits = resp.Credits / float64(resp.BilledRequests)
	}

	for _, mr := range modelMap {
		if mr.TotalRequests > 0 {
			mr.SuccessRate = float64(mr.SuccessRequests) / float64(mr.TotalRequests)
		}
		if mr.BilledRequests > 0 {
			mr.AvgCredits = mr.Credits / float64(mr.BilledRequests)
		}
		resp.ByModel = append(resp.ByModel, *mr)
	}
	sort.Slice(resp.ByModel, func(i, j int) bool {
		if resp.ByModel[i].TotalRequests != resp.ByModel[j].TotalRequests {
			return resp.ByModel[i].TotalRequests > resp.ByModel[j].TotalRequests
		}
		return resp.ByModel[i].Model < resp.ByModel[j].Model
	})

	if isAll {
		byAcc := make([]accountStatRow, 0, len(accMap))
		for _, ar := range accMap {
			if ar.TotalRequests > 0 {
				ar.SuccessRate = float64(ar.SuccessRequests) / float64(ar.TotalRequests)
			}
			byAcc = append(byAcc, *ar)
		}
		sortAccountStats(byAcc)
		resp.ByAccount = byAcc
	}

	if days == 0 {
		hourly, err := a.store.GetHourlyStats(accountID, 24, now)
		if err != nil {
			return statsResponse{}, err
		}
		if hourly != nil {
			resp.Hourly = hourly
		}
	} else {
		todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
		startDay := todayStart.AddDate(0, 0, -(days - 1))
		buckets := make([]store.HourStatRow, 0, days)
		for i := 0; i < days; i++ {
			d := startDay.AddDate(0, 0, i)
			key := d.Format("2006-01-02")
			row := store.HourStatRow{Hour: key, Label: d.Format("01-02")}
			if existing := dayMap[key]; existing != nil {
				row.TotalRequests = existing.TotalRequests
				row.SuccessRequests = existing.SuccessRequests
				row.FailedRequests = existing.FailedRequests
				row.BilledRequests = existing.BilledRequests
				row.TotalTokens = existing.TotalTokens
				row.Credits = existing.Credits
			}
			buckets = append(buckets, row)
		}
		resp.Hourly = buckets
	}

	return resp, nil
}

func (a *Admin) fetchLogsForStats(accountID string) ([]store.RequestLog, error) {
	const pageSize = 100
	var all []store.RequestLog
	for page := 1; ; page++ {
		res, err := a.store.QueryLogs(store.LogFilter{
			AccountID: accountID,
			Page:      page,
			PageSize:  pageSize,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, res.Logs...)
		if len(res.Logs) == 0 || len(all) >= res.Total {
			break
		}
	}
	return all, nil
}

func sortAccountStats(rows []accountStatRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].TotalRequests != rows[j].TotalRequests {
			return rows[i].TotalRequests > rows[j].TotalRequests
		}
		return rows[i].AccountID < rows[j].AccountID
	})
}

func projectBillingCycle(nextResetAtMs, nowMs int64, loc *time.Location) (cycleStartMs, nextResetMs int64) {
	if !upstream.PlausibleResetMs(nextResetAtMs) {
		return 0, 0
	}
	if loc == nil {
		loc = time.Local
	}
	nextMs := nextResetAtMs
	startMs := addMonthsMsIn(nextMs, -1, loc)
	for i := 0; nextMs > 0 && nowMs >= nextMs && i < maxCycleCatchUps; i++ {
		startMs = nextMs
		adv := addMonthsMsIn(nextMs, 1, loc)
		if adv <= nextMs {
			nextMs = 0
			break
		}
		nextMs = adv
	}
	if nextMs > 0 && nowMs >= nextMs {
		return 0, 0
	}
	return startMs, nextMs
}

func addMonthsMsIn(ms int64, n int, loc *time.Location) int64 {
	t := time.UnixMilli(ms).In(loc)
	target := time.Date(t.Year(), t.Month()+time.Month(n), 1, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc)
	last := time.Date(target.Year(), target.Month()+1, 0, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc).Day()
	day := t.Day()
	if day > last {
		day = last
	}
	return time.Date(target.Year(), target.Month(), day, t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), loc).UnixMilli()
}
