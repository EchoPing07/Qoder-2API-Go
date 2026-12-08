package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"qoder2api/internal/config"
	"qoder2api/internal/pool"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

const (
	bgProbeTimeout   = 30 * time.Second
	bgCatalogTimeout = 15 * time.Second
)

type accountView struct {
	pool.AccountSnapshot
	PATMasked string `json:"pat_masked"`
}

type poolView struct {
	Strategy             string          `json:"strategy"`
	SessionTTLMinutes    int             `json:"session_ttl_minutes"`
	MaxRetry             int             `json:"max_retry"`
	CoolMaxMinutes       int             `json:"cool_max_minutes"`
	ProbeIntervalMinutes int             `json:"probe_interval_minutes"`
	MemberCount          int             `json:"member_count"`
	AvailableNow         int             `json:"available_now"`
	CNCount              int             `json:"cn_count"`
	GlobalCount          int             `json:"global_count"`
	SessionCount         int             `json:"session_count"`
	StickyHitTotal       int64           `json:"sticky_hit_total"`
	StickyMissTotal      int64           `json:"sticky_miss_total"`
	EnvManaged           map[string]bool `json:"env_managed"`
}

func maskPAT(pat string) string {
	if len(pat) <= 8 {
		if pat == "" {
			return ""
		}
		return "****"
	}
	return pat[:4] + "****" + pat[len(pat)-4:]
}

func (a *Admin) patMaskMap() map[string]string {
	list, err := a.store.ListAccounts()
	if err != nil {
		return nil
	}
	m := make(map[string]string, len(list))
	for _, acc := range list {
		m[acc.ID] = maskPAT(acc.PAT)
	}
	return m
}

func (a *Admin) buildPoolView() poolView {
	c := a.cfg.Get()
	ps := a.pool.PoolStats()
	allEnv := a.cfg.EnvManaged()
	poolEnv := make(map[string]bool)
	for _, field := range []string{
		"pool_strategy",
		"pool_session_ttl_minutes",
		"pool_max_retry",
		"pool_cool_max_minutes",
		"probe_interval_minutes",
	} {
		if allEnv[field] {
			poolEnv[field] = true
		}
	}
	return poolView{
		Strategy:             ps.Strategy,
		SessionTTLMinutes:    c.PoolSessionTTLMinutes,
		MaxRetry:             c.PoolMaxRetry,
		CoolMaxMinutes:       c.PoolCoolMaxMinutes,
		ProbeIntervalMinutes: c.ProbeIntervalMinutes,
		MemberCount:          ps.MemberCount,
		AvailableNow:         ps.AvailableNow,
		CNCount:              ps.CNCount,
		GlobalCount:          ps.GlobalCount,
		SessionCount:         ps.SessionCount,
		StickyHitTotal:       ps.StickyHit,
		StickyMissTotal:      ps.StickyMiss,
		EnvManaged:           poolEnv,
	}
}

func (a *Admin) handleListAccounts(w http.ResponseWriter, r *http.Request) {
	snaps := a.pool.ListAccounts()
	masks := a.patMaskMap()
	views := make([]accountView, 0, len(snaps))
	for _, s := range snaps {
		if s.ModelCooldowns == nil {
			s.ModelCooldowns = []pool.CoolView{}
		}
		views = append(views, accountView{
			AccountSnapshot: s,
			PATMasked:       masks[s.ID],
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"accounts": views,
		"pool":     a.buildPoolView(),
	})
}

func (a *Admin) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PAT    string `json:"pat"`
		Note   string `json:"note"`
		Region string `json:"region"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	pat := strings.TrimSpace(body.PAT)
	if pat == "" {
		writeJSONError(w, http.StatusBadRequest, "令牌不能为空")
		return
	}
	normRegion := upstream.NormalizeRegion(body.Region)
	isFirstInRegion := !a.pool.HasRegionAccounts(normRegion)

	snap, err := a.pool.AddAccount(r.Context(), pat, body.Note, normRegion)
	if err != nil {
		if errors.Is(err, store.ErrDuplicateAccount) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Asynchronously probe the newly added account and, if this is the first
	// account in its region, immediately warm the regional model catalog.
	a.launchBgTask(bgProbeTimeout, func(ctx context.Context) {
		_, _ = a.pool.ProbeAccount(ctx, snap.ID, false)
	})
	if isFirstInRegion && a.catalog != nil {
		a.launchBgTask(bgCatalogTimeout, func(ctx context.Context) {
			_, _, _ = a.catalog.ForceRefreshRegion(ctx, normRegion, true)
		})
	}

	if snap.ModelCooldowns == nil {
		snap.ModelCooldowns = []pool.CoolView{}
	}
	writeJSON(w, http.StatusCreated, accountView{
		AccountSnapshot: snap,
		PATMasked:       maskPAT(pat),
	})
}

func (a *Admin) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 id 参数")
		return
	}
	snap, ok := a.pool.AccountSnapshotOf(id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "账号不存在")
		return
	}
	if err := a.pool.DeleteAccount(id); err != nil {
		if errors.Is(err, pool.ErrNoAccount) || errors.Is(err, store.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, "账号不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = a.store.DeleteAccountStats(id)
	if a.catalog != nil && !a.pool.HasRegionAccounts(snap.Region) {
		a.catalog.ClearRegion(snap.Region)
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (a *Admin) handleAccountNote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 id 参数")
		return
	}
	if err := a.pool.UpdateNote(id, strings.TrimSpace(body.Note)); err != nil {
		if errors.Is(err, pool.ErrNoAccount) || errors.Is(err, store.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, "账号不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *Admin) handleAccountToggle(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID       string `json:"id"`
		Disabled bool   `json:"disabled"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 id 参数")
		return
	}
	if err := a.pool.SetManualDisabled(id, body.Disabled); err != nil {
		if errors.Is(err, pool.ErrNoAccount) || errors.Is(err, store.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, "账号不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *Admin) handleAccountProbe(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := readOptionalJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	id := strings.TrimSpace(body.ID)
	if id != "" {
		res, err := a.pool.ProbeAccount(r.Context(), id, true)
		if err != nil {
			switch {
			case errors.Is(err, pool.ErrNoAccount) || errors.Is(err, store.ErrAccountNotFound):
				writeJSONError(w, http.StatusNotFound, "账号不存在")
			case errors.Is(err, pool.ErrProbeTooFrequent):
				writeJSONError(w, http.StatusTooManyRequests, err.Error())
			default:
				writeJSONError(w, http.StatusBadGateway, err.Error())
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              res.OK,
			"skipped":         res.Skipped,
			"msg":             res.Msg,
			"total_remaining": res.Quota.TotalRemaining,
		})
		return
	}

	results := a.pool.ProbeAll(r.Context(), true)
	type probeItem struct {
		ID             string  `json:"id"`
		OK             bool    `json:"ok"`
		Skipped        bool    `json:"skipped"`
		Msg            string  `json:"msg"`
		TotalRemaining float64 `json:"total_remaining"`
	}
	items := make([]probeItem, 0, len(results))
	for _, res := range results {
		items = append(items, probeItem{
			ID:             res.AccountID,
			OK:             res.OK,
			Skipped:        res.Skipped,
			Msg:            res.Msg,
			TotalRemaining: res.Quota.TotalRemaining,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (a *Admin) handleAccountClearCool(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	id := strings.TrimSpace(body.ID)
	model := strings.TrimSpace(body.Model)
	if id == "" || model == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 id 或 model 参数")
		return
	}
	if err := a.pool.ClearCool(id, model); err != nil {
		if errors.Is(err, pool.ErrNoAccount) || errors.Is(err, store.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, "账号不存在")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *Admin) handleAccountCheckin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 id 参数")
		return
	}
	res, err := a.pool.ManualCheckin(r.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, pool.ErrNoAccount) || errors.Is(err, store.ErrAccountNotFound):
			writeJSONError(w, http.StatusNotFound, "账号不存在")
		case errors.Is(err, pool.ErrCheckinInProgress):
			writeJSONError(w, http.StatusConflict, err.Error())
		default:
			writeJSONError(w, http.StatusBadGateway, "签到失败: "+err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         res.Status,
		"message":        res.Message,
		"reward_credits": res.RewardCredits,
	})
}

func (a *Admin) handleAccountCheckinSetting(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID          string `json:"id"`
		AutoCheckin bool   `json:"auto_checkin"`
		CheckinTime string `json:"checkin_time"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 id 参数")
		return
	}
	if err := a.pool.UpdateCheckinSetting(id, body.AutoCheckin, body.CheckinTime); err != nil {
		if errors.Is(err, pool.ErrNoAccount) || errors.Is(err, store.ErrAccountNotFound) {
			writeJSONError(w, http.StatusNotFound, "账号不存在")
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *Admin) handlePoolSettings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PoolStrategy          *string `json:"pool_strategy"`
		PoolSessionTTLMinutes *int    `json:"pool_session_ttl_minutes"`
		PoolMaxRetry          *int    `json:"pool_max_retry"`
		PoolCoolMaxMinutes    *int    `json:"pool_cool_max_minutes"`
		ProbeIntervalMinutes  *int    `json:"probe_interval_minutes"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}

	prev := a.cfg.Get()
	env := a.cfg.EnvManaged()

	for _, errMsg := range []string{
		checkEnvPin(env, "pool_strategy", body.PoolStrategy, prev.PoolStrategy, strings.TrimSpace),
		checkEnvPin(env, "pool_session_ttl_minutes", body.PoolSessionTTLMinutes, prev.PoolSessionTTLMinutes, nil),
		checkEnvPin(env, "pool_max_retry", body.PoolMaxRetry, prev.PoolMaxRetry, nil),
		checkEnvPin(env, "pool_cool_max_minutes", body.PoolCoolMaxMinutes, prev.PoolCoolMaxMinutes, nil),
		checkEnvPin(env, "probe_interval_minutes", body.ProbeIntervalMinutes, prev.ProbeIntervalMinutes, nil),
	} {
		if errMsg != "" {
			writeJSONError(w, http.StatusBadRequest, errMsg)
			return
		}
	}

	if err := a.cfg.Update(func(c *config.Config) error {
		if body.PoolStrategy != nil {
			c.PoolStrategy = strings.TrimSpace(*body.PoolStrategy)
		}
		if body.PoolSessionTTLMinutes != nil {
			c.PoolSessionTTLMinutes = *body.PoolSessionTTLMinutes
		}
		if body.PoolMaxRetry != nil {
			c.PoolMaxRetry = *body.PoolMaxRetry
		}
		if body.PoolCoolMaxMinutes != nil {
			c.PoolCoolMaxMinutes = *body.PoolCoolMaxMinutes
		}
		if body.ProbeIntervalMinutes != nil {
			c.ProbeIntervalMinutes = *body.ProbeIntervalMinutes
		}
		return nil
	}); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"pool":   a.buildPoolView(),
	})
}

func (a *Admin) handlePoolResetSessions(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if err := readOptionalJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	cleared := a.pool.SessionCount()
	a.pool.ResetSessions()
	writeJSON(w, http.StatusOK, map[string]int{"cleared": cleared})
}

func envManagedErrMsg(field string) string {
	return fmt.Sprintf("配置项 %s 由环境变量管理，无法在面板中修改", field)
}

func checkEnvPin[T comparable](env map[string]bool, field string, ptr *T, cur T, norm func(T) T) string {
	if ptr == nil || !env[field] {
		return ""
	}
	v := *ptr
	if norm != nil {
		v = norm(v)
	}
	if v != cur {
		return envManagedErrMsg(field)
	}
	return ""
}
