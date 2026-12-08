package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qoder2api/internal/apikey"
	"qoder2api/internal/config"
	"qoder2api/internal/pool"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

type testHarness struct {
	t       *testing.T
	dir     string
	cfg     *config.Manager
	st      *store.Store
	pool    *pool.Manager
	catalog *upstream.CatalogManager
	keys    *apikey.Manager
	admin   *Admin
	mux     *http.ServeMux

	nowMu sync.Mutex
	now   time.Time

	probeMu   sync.Mutex
	probeFn   func(ctx context.Context, client *upstream.Client) (*upstream.AccountStatus, error)
	checkinMu sync.Mutex
	checkinFn func(ctx context.Context, client *upstream.Client) (upstream.CheckinResult, error)
	fetchMu   sync.Mutex
	fetchFn   func(ctx context.Context, region string) (map[string]any, error)
}

func newTestHarness(t *testing.T, opts ...func()) *testHarness {
	t.Helper()
	for _, fn := range opts {
		if fn != nil {
			fn()
		}
	}
	dir := t.TempDir()
	cfgMgr, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "qoder2api.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	h := &testHarness{
		t:   t,
		dir: dir,
		cfg: cfgMgr,
		st:  st,
		now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local),
	}
	clock := func() time.Time {
		h.nowMu.Lock()
		defer h.nowMu.Unlock()
		return h.now
	}

	h.pool = pool.New(
		cfgMgr,
		st,
		pool.WithClock(clock),
		pool.WithProbeFunc(func(ctx context.Context, client *upstream.Client) (*upstream.AccountStatus, error) {
			h.probeMu.Lock()
			fn := h.probeFn
			h.probeMu.Unlock()
			if fn != nil {
				return fn(ctx, client)
			}
			return &upstream.AccountStatus{
				Plan:    "Pro",
				UserTag: "Pro",
				UserQuota: &upstream.Quota{
					Total:     2000,
					Remaining: 1500,
				},
				NextResetAtMs: clock().Add(10 * 24 * time.Hour).UnixMilli(),
			}, nil
		}),
		pool.WithCheckinFunc(func(ctx context.Context, client *upstream.Client) (upstream.CheckinResult, error) {
			h.checkinMu.Lock()
			fn := h.checkinFn
			h.checkinMu.Unlock()
			if fn != nil {
				return fn(ctx, client)
			}
			return upstream.CheckinResult{
				Status:        "success",
				Message:       "签到成功 +10 积分",
				RewardCredits: 10,
			}, nil
		}),
	)

	h.catalog = upstream.NewCatalogManager(
		h.pool,
		upstream.WithCatalogClock(clock),
		upstream.WithCatalogFetchFunc(func(ctx context.Context, region string) (map[string]any, error) {
			h.fetchMu.Lock()
			fn := h.fetchFn
			h.fetchMu.Unlock()
			if fn != nil {
				return fn(ctx, region)
			}
			if region == upstream.RegionGlobal {
				return map[string]any{
					"chat": []any{
						map[string]any{
							"key":               "claude_4_5_sonnet",
							"display_name":      "Claude-Sonnet-4.5",
							"enable":            true,
							"price_factor":      1.5,
							"max_input_tokens":  200000,
							"max_output_tokens": 16384,
						},
					},
				}, nil
			}
			return map[string]any{
				"chat": []any{
					map[string]any{
						"key":              "qmodel_latest",
						"display_name":     "Qwen4-Max",
						"enable":           true,
						"price_factor":     0.4,
						"max_input_tokens": 1000000,
						// max_output_tokens intentionally omitted -> 0 (never 32000)
						"thinking_config": map[string]any{
							"disabled": map[string]any{"is_default": false},
							"enabled": map[string]any{
								"is_default": true,
								"efforts": map[string]any{
									"low":  map[string]any{},
									"high": map[string]any{"is_default": true},
								},
							},
						},
					},
				},
			}, nil
		}),
	)

	h.keys = apikey.New(st)
	h.admin = New(cfgMgr, st, h.pool, h.catalog, h.keys, WithClock(clock))
	h.mux = http.NewServeMux()
	h.admin.RegisterRoutes(h.mux)

	t.Cleanup(func() {
		h.admin.Close()
		h.catalog.Close()
		h.pool.Close()
		h.keys.Close()
		_ = h.st.Close()
	})
	return h
}

func (h *testHarness) advance(d time.Duration) {
	h.nowMu.Lock()
	h.now = h.now.Add(d)
	h.nowMu.Unlock()
}

func (h *testHarness) do(method, path string, body any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	h.t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if raw, ok := body.(string); ok {
			buf.WriteString(raw)
		} else if err := json.NewEncoder(&buf).Encode(body); err != nil {
			h.t.Fatalf("encode request body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = "127.0.0.1:45678"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	return rec
}

func (h *testHarness) loginCookie(password string) *http.Cookie {
	h.t.Helper()
	if password == "" {
		password = config.DefaultAdminPassword
	}
	rec := h.do(http.MethodPost, "/admin/api/login", map[string]string{"password": password})
	if rec.Code != http.StatusOK {
		h.t.Fatalf("login failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	h.t.Fatal("missing admin_session cookie on login")
	return nil
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode JSON failed: %v (body=%s)", err, rec.Body.String())
	}
	return m
}

func assertHasKeys(t *testing.T, m map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			t.Errorf("missing expected JSON key %q in %v", k, m)
		}
	}
}

func TestAuthLifecycleRateLimitPasswordAndProtectedEndpoints(t *testing.T) {
	h := newTestHarness(t)

	// 1. Unauthenticated status & protected endpoints
	rec := h.do(http.MethodGet, "/admin/api/auth/status", nil)
	if rec.Code != http.StatusOK || decodeMap(t, rec)["authenticated"] != false {
		t.Fatalf("unexpected auth status: %d %s", rec.Code, rec.Body.String())
	}

	protected := []struct{ method, path string }{
		{http.MethodPost, "/admin/api/password"},
		{http.MethodGet, "/admin/api/accounts"},
		{http.MethodPost, "/admin/api/accounts"},
		{http.MethodDelete, "/admin/api/accounts?id=1"},
		{http.MethodPost, "/admin/api/accounts/note"},
		{http.MethodPost, "/admin/api/accounts/toggle"},
		{http.MethodPost, "/admin/api/accounts/probe"},
		{http.MethodPost, "/admin/api/accounts/clear-cool"},
		{http.MethodPost, "/admin/api/accounts/checkin"},
		{http.MethodPost, "/admin/api/accounts/checkin-setting"},
		{http.MethodPost, "/admin/api/pool/settings"},
		{http.MethodPost, "/admin/api/pool/reset-sessions"},
		{http.MethodGet, "/admin/api/models"},
		{http.MethodPost, "/admin/api/models/refresh"},
		{http.MethodGet, "/admin/api/keys"},
		{http.MethodPost, "/admin/api/keys"},
		{http.MethodPost, "/admin/api/keys/note"},
		{http.MethodDelete, "/admin/api/keys?id=1"},
		{http.MethodGet, "/admin/api/logs"},
		{http.MethodGet, "/admin/api/stats"},
		{http.MethodGet, "/admin/api/config"},
		{http.MethodPut, "/admin/api/config"},
	}
	for _, ep := range protected {
		r := h.do(ep.method, ep.path, "{}")
		if r.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without auth = %d, want 401", ep.method, ep.path, r.Code)
		}
	}

	// 2. Wrong password triggers 401 then 429 rate limit
	rFail := h.do(http.MethodPost, "/admin/api/login", map[string]string{"password": "wrong"})
	if rFail.Code != http.StatusUnauthorized {
		t.Fatalf("wrong login status = %d, want 401", rFail.Code)
	}
	rLocked := h.do(http.MethodPost, "/admin/api/login", map[string]string{"password": config.DefaultAdminPassword})
	if rLocked.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited login status = %d, want 429", rLocked.Code)
	}
	if rLocked.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429")
	}

	// Advance clock past 1s backoff -> login succeeds with secure cookie attributes
	h.advance(2 * time.Second)
	cookie := h.loginCookie(config.DefaultAdminPassword)
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || len(cookie.Value) != 64 {
		t.Fatalf("unexpected cookie attributes: %+v", cookie)
	}

	rec = h.do(http.MethodGet, "/admin/api/auth/status", nil, cookie)
	if rec.Code != http.StatusOK || decodeMap(t, rec)["authenticated"] != true {
		t.Fatalf("expected authenticated=true, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. Password change: wrong current -> 401, valid -> 200 & old session invalidated
	rBadPw := h.do(http.MethodPost, "/admin/api/password", map[string]string{
		"current_password": "nope",
		"new_password":     "new-pass-123",
	}, cookie)
	if rBadPw.Code != http.StatusUnauthorized {
		t.Fatalf("bad current password = %d, want 401", rBadPw.Code)
	}
	rChangePw := h.do(http.MethodPost, "/admin/api/password", map[string]string{
		"current_password": config.DefaultAdminPassword,
		"new_password":     "new-pass-123",
	}, cookie)
	if rChangePw.Code != http.StatusOK {
		t.Fatalf("change password = %d %s, want 200", rChangePw.Code, rChangePw.Body.String())
	}
	if rOld := h.do(http.MethodGet, "/admin/api/keys", nil, cookie); rOld.Code != http.StatusUnauthorized {
		t.Fatalf("old session after password change = %d, want 401", rOld.Code)
	}

	newCookie := h.loginCookie("new-pass-123")
	// 4. Logout clears session
	rOut := h.do(http.MethodPost, "/admin/api/logout", nil, newCookie)
	if rOut.Code != http.StatusOK {
		t.Fatalf("logout = %d", rOut.Code)
	}
	if rAfter := h.do(http.MethodGet, "/admin/api/keys", nil, newCookie); rAfter.Code != http.StatusUnauthorized {
		t.Fatalf("session after logout = %d, want 401", rAfter.Code)
	}
}

func TestPasswordEnvManagedRejected(t *testing.T) {
	h := newTestHarness(t, func() {
		t.Setenv("QODER_ADMIN_PASSWORD", "env-secret")
	})
	cookie := h.loginCookie("env-secret")
	rec := h.do(http.MethodPost, "/admin/api/password", map[string]string{
		"current_password": "env-secret",
		"new_password":     "other",
	}, cookie)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when password env-managed, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestAccountsPoolCatalogLifecycleAndContract(t *testing.T) {
	h := newTestHarness(t)

	var cnRefreshCalls, glRefreshCalls, probeCalls atomic.Int32
	cnDone := make(chan struct{}, 4)
	glDone := make(chan struct{}, 4)
	probeDone := make(chan struct{}, 8)

	h.fetchMu.Lock()
	h.fetchFn = func(ctx context.Context, region string) (map[string]any, error) {
		if region == upstream.RegionGlobal {
			glRefreshCalls.Add(1)
			defer func() { glDone <- struct{}{} }()
			return map[string]any{
				"chat": []any{
					map[string]any{
						"key":               "claude_sonnet",
						"display_name":      "Claude-Sonnet-4.5",
						"enable":            true,
						"price_factor":      1.5,
						"max_input_tokens":  200000,
						"max_output_tokens": 16384,
					},
				},
			}, nil
		}
		cnRefreshCalls.Add(1)
		defer func() { cnDone <- struct{}{} }()
		return map[string]any{
			"chat": []any{
				map[string]any{
					"key":              "qmodel_latest",
					"display_name":     "Qwen4-Max",
					"enable":           true,
					"price_factor":     0.4,
					"max_input_tokens": 1000000,
					"thinking_config": map[string]any{
						"disabled": map[string]any{"is_default": false},
						"enabled": map[string]any{
							"is_default": true,
							"efforts": map[string]any{
								"low":  map[string]any{},
								"high": map[string]any{"is_default": true},
							},
						},
					},
				},
			},
		}, nil
	}
	h.fetchMu.Unlock()

	h.probeMu.Lock()
	h.probeFn = func(ctx context.Context, client *upstream.Client) (*upstream.AccountStatus, error) {
		probeCalls.Add(1)
		defer func() { probeDone <- struct{}{} }()
		return &upstream.AccountStatus{
			Plan:    "Pro",
			UserTag: "Pro",
			OrgName: "Acme",
			UserQuota: &upstream.Quota{
				Total:     2000,
				Remaining: 1200,
			},
			AddOnQuota: &upstream.Quota{
				Total:     500,
				Remaining: 400,
			},
			OrgResourcePackage: &upstream.OrgResourcePackage{
				Cap:       100,
				Remaining: 50,
				Available: true,
			},
			NextResetAtMs: h.now.Add(5 * 24 * time.Hour).UnixMilli(),
		}, nil
	}
	h.probeMu.Unlock()

	cookie := h.loginCookie("")

	// 1. Add first CN account -> 201, triggers catalog refresh AND async probe
	rec := h.do(http.MethodPost, "/admin/api/accounts", map[string]string{
		"pat":    "pt-cn-first-secret-1234",
		"note":   "CN Primary",
		"region": "cn",
	}, cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create cn1 = %d %s", rec.Code, rec.Body.String())
	}
	cn1 := decodeMap(t, rec)
	cn1ID := cn1["id"].(string)
	if cn1["pat_masked"] != "pt-c****1234" {
		t.Fatalf("unexpected pat_masked: %v", cn1["pat_masked"])
	}
	if _, leaked := cn1["pat"]; leaked {
		t.Fatal("plaintext pat must not be returned")
	}

	select {
	case <-cnDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first-account CN catalog refresh")
	}
	select {
	case <-probeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async probe on new account")
	}
	// Give CatalogManager a brief moment to release slot after fetchFn returns
	deadline := time.Now().Add(2 * time.Second)
	for h.catalog.CachedCatalog("cn") == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.catalog.CachedCatalog("cn") == nil {
		t.Fatal("expected CN catalog to be populated after first account added")
	}

	// 2. Add second CN account -> probes, does NOT trigger another first-account catalog refresh
	rec = h.do(http.MethodPost, "/admin/api/accounts", map[string]string{
		"pat":    "pt-cn-second-secret-5678",
		"note":   "CN Backup",
		"region": "cn",
	}, cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create cn2 = %d %s", rec.Code, rec.Body.String())
	}
	cn2ID := decodeMap(t, rec)["id"].(string)
	select {
	case <-probeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async probe on cn2")
	}
	if cnRefreshCalls.Load() != 1 {
		t.Fatalf("CN catalog refresh calls = %d, want 1 (only first account)", cnRefreshCalls.Load())
	}

	// 3. Add first Global account -> triggers Global catalog refresh AND probe
	rec = h.do(http.MethodPost, "/admin/api/accounts", map[string]string{
		"pat":    "pt-gl-first-secret-9999",
		"note":   "Global Primary",
		"region": "global",
	}, cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create gl1 = %d %s", rec.Code, rec.Body.String())
	}
	gl1ID := decodeMap(t, rec)["id"].(string)
	select {
	case <-glDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first-account Global catalog refresh")
	}
	select {
	case <-probeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async probe on gl1")
	}
	if glRefreshCalls.Load() != 1 {
		t.Fatalf("Global catalog refresh calls = %d, want 1", glRefreshCalls.Load())
	}

	// Wait until probe state has been applied to cn1
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if snap, ok := h.pool.AccountSnapshotOf(cn1ID); ok && snap.CheckedAt > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 4. Add a model cooldown & sticky session binding to verify GET /admin/api/accounts & clear-cool & reset-sessions
	h.pool.NoteError(cn1ID, "sess-1", "qwen4-max", upstream.ClassifiedError{
		Kind:    upstream.ErrKindModelRate,
		Message: "429 limit",
	})
	h.pool.Bind("sess-1", "qwen4-max", cn2ID)
	h.pool.Bind("sess-2", "qwen4-max", cn2ID)

	rec = h.do(http.MethodGet, "/admin/api/accounts", nil, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/accounts = %d %s", rec.Code, rec.Body.String())
	}
	accResp := decodeMap(t, rec)
	accts := accResp["accounts"].([]any)
	if len(accts) != 3 {
		t.Fatalf("accounts len = %d, want 3", len(accts))
	}
	firstAcc := accts[0].(map[string]any)
	assertHasKeys(t, firstAcc,
		"id", "pat_masked", "note", "region", "created_at",
		"manual_disabled", "manual_disabled_at", "auto_disabled", "auto_disabled_at", "auto_disabled_msg", "quota_fail_streak",
		"plan", "user_tag", "org_name", "total_cap", "total_remaining", "user_total", "user_remaining",
		"addon_total", "addon_remaining", "org_cap", "org_remaining", "org_available", "next_reset_at_ms",
		"is_exceeded", "checked_at", "last_probe_ok", "last_probe_msg",
		"auto_checkin", "checkin_time", "last_checkin_at", "last_checkin_status", "last_checkin_msg",
		"inflight", "capacity", "bound_sessions", "success_count", "error_count", "model_cooldowns",
	)
	cools := firstAcc["model_cooldowns"].([]any)
	if len(cools) != 1 {
		t.Fatalf("expected 1 model_cooldown on cn1, got %v", cools)
	}
	assertHasKeys(t, cools[0].(map[string]any), "model", "until", "reset_at", "code", "reason", "hits")

	poolObj := accResp["pool"].(map[string]any)
	assertHasKeys(t, poolObj,
		"strategy", "session_ttl_minutes", "max_retry", "cool_max_minutes", "probe_interval_minutes",
		"member_count", "available_now", "session_count", "sticky_hit_total", "sticky_miss_total", "env_managed",
	)
	if int(poolObj["session_count"].(float64)) != 2 {
		t.Fatalf("session_count = %v, want 2", poolObj["session_count"])
	}

	// 5. Note, toggle, clear-cool, checkin, checkin-setting, probe, reset-sessions, pool settings
	if r := h.do(http.MethodPost, "/admin/api/accounts/note", map[string]string{"id": cn1ID, "note": "Renamed CN"}, cookie); r.Code != http.StatusOK {
		t.Fatalf("note = %d %s", r.Code, r.Body.String())
	}
	if r := h.do(http.MethodPost, "/admin/api/accounts/clear-cool", map[string]string{"id": cn1ID, "model": "Qwen4-Max"}, cookie); r.Code != http.StatusOK {
		t.Fatalf("clear-cool = %d %s", r.Code, r.Body.String())
	}
	if snap, _ := h.pool.AccountSnapshotOf(cn1ID); len(snap.ModelCooldowns) != 0 {
		t.Fatalf("expected cooldowns cleared, got %+v", snap.ModelCooldowns)
	}

	if r := h.do(http.MethodPost, "/admin/api/accounts/toggle", map[string]any{"id": cn1ID, "disabled": true}, cookie); r.Code != http.StatusOK {
		t.Fatalf("toggle disable = %d", r.Code)
	}
	// Probing manually disabled account reports skipped=true
	rProbeSkipped := h.do(http.MethodPost, "/admin/api/accounts/probe", map[string]string{"id": cn1ID}, cookie)
	if rProbeSkipped.Code != http.StatusOK || decodeMap(t, rProbeSkipped)["skipped"] != true {
		t.Fatalf("probe disabled = %d %s", rProbeSkipped.Code, rProbeSkipped.Body.String())
	}
	// Re-enable
	if r := h.do(http.MethodPost, "/admin/api/accounts/toggle", map[string]any{"id": cn1ID, "disabled": false}, cookie); r.Code != http.StatusOK {
		t.Fatalf("toggle enable = %d", r.Code)
	}

	// Single probe + 30s manual rate limit -> 429
	rProbe := h.do(http.MethodPost, "/admin/api/accounts/probe", map[string]string{"id": cn1ID}, cookie)
	if rProbe.Code != http.StatusOK {
		t.Fatalf("single probe = %d %s", rProbe.Code, rProbe.Body.String())
	}
	probeJSON := decodeMap(t, rProbe)
	assertHasKeys(t, probeJSON, "ok", "skipped", "msg", "total_remaining")
	if probeJSON["ok"] != true {
		t.Fatalf("expected ok=true, got %v", probeJSON)
	}
	<-probeDone
	rProbeFast := h.do(http.MethodPost, "/admin/api/accounts/probe", map[string]string{"id": cn1ID}, cookie)
	if rProbeFast.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on immediate re-probe, got %d", rProbeFast.Code)
	}

	// Advance 31s -> probe all
	h.advance(31 * time.Second)
	rProbeAll := h.do(http.MethodPost, "/admin/api/accounts/probe", map[string]any{}, cookie)
	if rProbeAll.Code != http.StatusOK {
		t.Fatalf("probe all = %d %s", rProbeAll.Code, rProbeAll.Body.String())
	}
	allItems := decodeMap(t, rProbeAll)["items"].([]any)
	if len(allItems) != 3 {
		t.Fatalf("probe all items = %d, want 3", len(allItems))
	}
	for range allItems {
		<-probeDone
	}

	// Checkin & checkin-setting
	rCkSet := h.do(http.MethodPost, "/admin/api/accounts/checkin-setting", map[string]any{
		"id":           cn1ID,
		"auto_checkin": true,
		"checkin_time": "09:45",
	}, cookie)
	if rCkSet.Code != http.StatusOK {
		t.Fatalf("checkin-setting = %d %s", rCkSet.Code, rCkSet.Body.String())
	}
	rCkBad := h.do(http.MethodPost, "/admin/api/accounts/checkin-setting", map[string]any{
		"id":           cn1ID,
		"auto_checkin": true,
		"checkin_time": "99:99",
	}, cookie)
	if rCkBad.Code != http.StatusBadRequest {
		t.Fatalf("bad checkin_time = %d, want 400", rCkBad.Code)
	}
	rCk := h.do(http.MethodPost, "/admin/api/accounts/checkin", map[string]string{"id": cn1ID}, cookie)
	if rCk.Code != http.StatusOK {
		t.Fatalf("checkin = %d %s", rCk.Code, rCk.Body.String())
	}
	ckObj := decodeMap(t, rCk)
	assertHasKeys(t, ckObj, "status", "message", "reward_credits")
	if ckObj["status"] != "success" || ckObj["reward_credits"].(float64) != 10 {
		t.Fatalf("unexpected checkin result: %v", ckObj)
	}

	// Pool settings & reset sessions
	rPoolSet := h.do(http.MethodPost, "/admin/api/pool/settings", map[string]any{
		"pool_strategy":            "credits_first",
		"pool_session_ttl_minutes": 90,
		"pool_max_retry":           4,
		"pool_cool_max_minutes":    120,
		"probe_interval_minutes":   30,
	}, cookie)
	if rPoolSet.Code != http.StatusOK {
		t.Fatalf("pool settings = %d %s", rPoolSet.Code, rPoolSet.Body.String())
	}
	if cfg := h.cfg.Get(); cfg.PoolStrategy != "credits_first" || cfg.PoolSessionTTLMinutes != 90 || cfg.PoolMaxRetry != 4 || cfg.PoolCoolMaxMinutes != 120 || cfg.ProbeIntervalMinutes != 30 {
		t.Fatalf("pool config mismatch: %+v", cfg)
	}

	rReset := h.do(http.MethodPost, "/admin/api/pool/reset-sessions", "{}", cookie)
	if rReset.Code != http.StatusOK {
		t.Fatalf("reset-sessions = %d %s", rReset.Code, rReset.Body.String())
	}
	if int(decodeMap(t, rReset)["cleared"].(float64)) != 2 {
		t.Fatalf("cleared = %v, want 2", decodeMap(t, rReset)["cleared"])
	}
	if h.pool.SessionCount() != 0 {
		t.Fatalf("expected 0 sessions after reset, got %d", h.pool.SessionCount())
	}

	// 6. Models GET & refresh (check lowercase gl/, real max_output_tokens, 5s anti-spam)
	rModels := h.do(http.MethodGet, "/admin/api/models", nil, cookie)
	if rModels.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/models = %d %s", rModels.Code, rModels.Body.String())
	}
	mResp := decodeMap(t, rModels)
	regions := mResp["regions"].(map[string]any)
	cnReg := regions["cn"].(map[string]any)
	glReg := regions["global"].(map[string]any)
	assertHasKeys(t, cnReg, "region", "has_accounts", "count", "fetched_at", "last_attempt_at", "last_error", "inflight", "models")
	cnModel := cnReg["models"].([]any)[0].(map[string]any)
	if cnModel["id"] != "qwen4-max" || int(cnModel["max_output_tokens"].(float64)) != 0 {
		t.Fatalf("unexpected cn model (must be lowercase and real max_output_tokens=0, never 32000): %v", cnModel)
	}
	assertHasKeys(t, cnModel, "id", "display_name", "key", "region", "price_factor", "has_price", "is_free", "is_new", "is_vl", "max_input_tokens", "max_output_tokens", "context_options", "thinking", "status", "tags")

	glModel := glReg["models"].([]any)[0].(map[string]any)
	if glModel["id"] != "gl/claude-sonnet-4.5" || int(glModel["max_output_tokens"].(float64)) != 16384 {
		t.Fatalf("unexpected global model: %v", glModel)
	}

	// Manual refresh runs (clock advanced 31s earlier), then immediate repeat hits 5s anti-spam; after 6s it runs again
	rRef1 := h.do(http.MethodPost, "/admin/api/models/refresh", "{}", cookie)
	if rRef1.Code != http.StatusOK {
		t.Fatalf("refresh 1 = %d", rRef1.Code)
	}
	<-cnDone
	<-glDone
	if cnRefreshCalls.Load() != 2 || glRefreshCalls.Load() != 2 {
		t.Fatalf("expected manual refresh to run, calls=(%d,%d)", cnRefreshCalls.Load(), glRefreshCalls.Load())
	}
	rRefAntiSpam := h.do(http.MethodPost, "/admin/api/models/refresh", "{}", cookie)
	if rRefAntiSpam.Code != http.StatusOK {
		t.Fatalf("refresh anti-spam = %d", rRefAntiSpam.Code)
	}
	if cnRefreshCalls.Load() != 2 || glRefreshCalls.Load() != 2 {
		t.Fatalf("expected 5s anti-spam to skip refresh, calls=(%d,%d)", cnRefreshCalls.Load(), glRefreshCalls.Load())
	}
	h.advance(6 * time.Second)
	rRef2 := h.do(http.MethodPost, "/admin/api/models/refresh", "{}", cookie)
	if rRef2.Code != http.StatusOK {
		t.Fatalf("refresh 2 = %d", rRef2.Code)
	}
	<-cnDone
	<-glDone
	if cnRefreshCalls.Load() != 3 || glRefreshCalls.Load() != 3 {
		t.Fatalf("expected refresh after 6s, calls=(%d,%d)", cnRefreshCalls.Load(), glRefreshCalls.Load())
	}

	// 7. Delete account: deleting cn1 keeps CN catalog (cn2 remains); deleting gl1 clears Global catalog
	if err := h.st.RecordRequestStat(store.StatDelta{AccountID: gl1ID, Model: "gl/claude-sonnet-4.5", Success: true}); err != nil {
		t.Fatal(err)
	}
	rDelCN1 := h.do(http.MethodDelete, "/admin/api/accounts?id="+cn1ID, nil, cookie)
	if rDelCN1.Code != http.StatusOK || decodeMap(t, rDelCN1)["status"] != "deleted" {
		t.Fatalf("delete cn1 = %d %s", rDelCN1.Code, rDelCN1.Body.String())
	}
	if h.catalog.CachedCatalog("cn") == nil {
		t.Fatal("CN catalog must remain while cn2 is still in pool")
	}

	rDelGL1 := h.do(http.MethodDelete, "/admin/api/accounts?id="+gl1ID, nil, cookie)
	if rDelGL1.Code != http.StatusOK {
		t.Fatalf("delete gl1 = %d %s", rDelGL1.Code, rDelGL1.Body.String())
	}
	if h.catalog.CachedCatalog("global") != nil {
		t.Fatal("Global catalog must be cleared after last global account deleted")
	}
	if stGL, err := h.st.GetStatsSummary(gl1ID); err != nil || stGL.TotalRequests != 0 {
		t.Fatalf("expected deleted account stats cleaned up, got %+v err=%v", stGL, err)
	}
}

func TestKeysLogsAndStatsEndpoints(t *testing.T) {
	h := newTestHarness(t)
	cookie := h.loginCookie("")

	// 1. API Keys CRUD
	rCreate := h.do(http.MethodPost, "/admin/api/keys", map[string]string{"key": "sk-test-custom-1", "note": "Cursor"}, cookie)
	if rCreate.Code != http.StatusCreated {
		t.Fatalf("create key = %d %s", rCreate.Code, rCreate.Body.String())
	}
	keyObj := decodeMap(t, rCreate)
	keyID := keyObj["id"].(string)

	rDup := h.do(http.MethodPost, "/admin/api/keys", map[string]string{"key": "sk-test-custom-1"}, cookie)
	if rDup.Code != http.StatusConflict {
		t.Fatalf("dup key = %d, want 409", rDup.Code)
	}

	rList := h.do(http.MethodGet, "/admin/api/keys", nil, cookie)
	if rList.Code != http.StatusOK {
		t.Fatalf("list keys = %d", rList.Code)
	}
	keysArr := decodeMap(t, rList)["keys"].([]any)
	if len(keysArr) != 1 {
		t.Fatalf("keys len = %d, want 1", len(keysArr))
	}
	assertHasKeys(t, keysArr[0].(map[string]any), "id", "key", "note", "created_at", "total_requests", "total_tokens", "last_used_at")

	rNote := h.do(http.MethodPost, "/admin/api/keys/note", map[string]string{"id": keyID, "note": "Cursor Pro"}, cookie)
	if rNote.Code != http.StatusOK {
		t.Fatalf("update key note = %d %s", rNote.Code, rNote.Body.String())
	}
	if rNoteMissing := h.do(http.MethodPost, "/admin/api/keys/note", map[string]string{"id": "missing", "note": "x"}, cookie); rNoteMissing.Code != http.StatusNotFound {
		t.Fatalf("update missing key note = %d, want 404", rNoteMissing.Code)
	}
	if rNoteEmptyID := h.do(http.MethodPost, "/admin/api/keys/note", map[string]string{"id": "", "note": "x"}, cookie); rNoteEmptyID.Code != http.StatusBadRequest {
		t.Fatalf("update key note empty id = %d, want 400", rNoteEmptyID.Code)
	}
	rList2 := h.do(http.MethodGet, "/admin/api/keys", nil, cookie)
	keysArr2 := decodeMap(t, rList2)["keys"].([]any)
	if got := keysArr2[0].(map[string]any)["note"]; got != "Cursor Pro" {
		t.Fatalf("updated key note = %v, want Cursor Pro", got)
	}

	// 2. Seed accounts, stats, and logs
	acc1, err := h.pool.AddAccount(context.Background(), "pt-stats-1", "Main", "cn")
	if err != nil {
		t.Fatal(err)
	}
	acc2, err := h.pool.AddAccount(context.Background(), "pt-stats-2", "Backup", "global")
	if err != nil {
		t.Fatal(err)
	}
	// Persist probe quota on acc1 with NextResetAtMs 10 days from h.now
	resetMs := h.now.Add(10 * 24 * time.Hour).UnixMilli()
	rawAcc1, _ := h.st.GetAccount(acc1.ID)
	rawAcc1.Plan = "Pro"
	rawAcc1.UserTag = "Pro"
	rawAcc1.UserTotal = 2000
	rawAcc1.UserRemaining = 1400
	rawAcc1.TotalCap = 2000
	rawAcc1.TotalRemaining = 1400
	rawAcc1.NextResetAtMs = resetMs
	rawAcc1.CheckedAt = h.now.Unix()
	rawAcc1.LastProbeOK = true
	if err := h.st.SaveAccountState(rawAcc1); err != nil {
		t.Fatal(err)
	}
	h.pool.Load()

	// Record summary & logs across 24h, 3d, and 20d
	logsToSeed := []store.RequestLog{
		{
			KeyID: keyID, KeyNote: "Cursor", AccountID: acc1.ID, AccountNote: "Main", Region: "cn",
			Model: "qwen4-max", Stream: true, PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150, CachedTokens: 20,
			Credits: 0.5, Billable: true, DurationMs: 320, StatusCode: 200, CreatedAt: h.now.Add(-1 * time.Hour).Unix(),
		},
		{
			KeyID: keyID, KeyNote: "Cursor", AccountID: acc1.ID, AccountNote: "Main", Region: "cn",
			Model: "qwen4-max", Stream: false, PromptTokens: 80, CompletionTokens: 0, TotalTokens: 80,
			Credits: 0.3, Billable: true, DurationMs: 210, StatusCode: 200, CreatedAt: h.now.Add(-3 * 24 * time.Hour).Unix(),
		},
		{
			KeyID: keyID, KeyNote: "Cursor", AccountID: acc2.ID, AccountNote: "Backup", Region: "global",
			Model: "gl/claude-sonnet-4.5", Stream: true, PromptTokens: 200, CompletionTokens: 100, TotalTokens: 300,
			Credits: 1.5, Billable: true, DurationMs: 500, StatusCode: 429, ErrorMsg: "rate limited", CreatedAt: h.now.Add(-20 * 24 * time.Hour).Unix(),
		},
	}
	for i := range logsToSeed {
		l := &logsToSeed[i]
		if err := h.st.InsertLog(l); err != nil {
			t.Fatal(err)
		}
		if err := h.st.RecordRequestStat(store.StatDelta{
			AccountID:        l.AccountID,
			Model:            l.Model,
			Success:          l.StatusCode < 400 && l.ErrorMsg == "",
			Billed:           l.Billable,
			PromptTokens:     int64(l.PromptTokens),
			CompletionTokens: int64(l.CompletionTokens),
			CachedTokens:     int64(l.CachedTokens),
			Credits:          l.Credits,
			UpdatedAt:        l.CreatedAt,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Logs query filters
	rLogs := h.do(http.MethodGet, "/admin/api/logs?region=global&status=error&page=1&page_size=10", nil, cookie)
	if rLogs.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/logs = %d %s", rLogs.Code, rLogs.Body.String())
	}
	logsResp := decodeMap(t, rLogs)
	if int(logsResp["total"].(float64)) != 1 {
		t.Fatalf("logs total = %v, want 1", logsResp["total"])
	}
	logRow := logsResp["logs"].([]any)[0].(map[string]any)
	assertHasKeys(t, logRow,
		"id", "key_id", "key_note", "account_id", "account_note", "region", "model",
		"stream", "prompt_tokens", "completion_tokens", "total_tokens", "cached_tokens",
		"credits", "billable", "duration_ms", "status_code", "error_msg", "created_at",
	)

	// 4. Stats all-time + single-account + ranges (24h, 7d, 30d)
	rStatsAll := h.do(http.MethodGet, "/admin/api/stats", nil, cookie)
	if rStatsAll.Code != http.StatusOK {
		t.Fatalf("stats all = %d %s", rStatsAll.Code, rStatsAll.Body.String())
	}
	sAll := decodeMap(t, rStatsAll)
	assertHasKeys(t, sAll,
		"account_id", "total_requests", "success_requests", "failed_requests", "success_rate",
		"billed_requests", "prompt_tokens", "completion_tokens", "cached_tokens", "credits",
		"avg_credits", "cycle_credits", "cycle_start_ms", "next_reset_ms", "by_model", "by_account", "hourly", "recent_errors",
	)
	if int(sAll["total_requests"].(float64)) != 3 || len(sAll["by_account"].([]any)) != 2 || len(sAll["hourly"].([]any)) != 24 {
		t.Fatalf("unexpected all stats: %v", sAll)
	}
	if len(sAll["recent_errors"].([]any)) != 1 {
		t.Fatalf("expected 1 recent error in all stats, got %v", sAll["recent_errors"])
	}
	hourly0 := sAll["hourly"].([]any)[0].(map[string]any)
	assertHasKeys(t, hourly0, "hour", "label", "total_requests", "total_tokens", "credits")

	rStatsAcc1 := h.do(http.MethodGet, "/admin/api/stats?account_id="+acc1.ID, nil, cookie)
	if rStatsAcc1.Code != http.StatusOK {
		t.Fatalf("stats acc1 = %d %s", rStatsAcc1.Code, rStatsAcc1.Body.String())
	}
	sAcc1 := decodeMap(t, rStatsAcc1)
	if _, hasByAcc := sAcc1["by_account"]; hasByAcc {
		t.Fatal("by_account should be omitted for single account view")
	}
	acctQuota := sAcc1["account"].(map[string]any)
	assertHasKeys(t, acctQuota,
		"user_total", "user_remaining", "addon_total", "addon_remaining",
		"org_cap", "org_remaining", "org_available", "next_reset_at_ms",
		"is_exceeded", "plan", "user_tag", "org_name", "checked_at",
	)
	if sAcc1["cycle_credits"].(float64) != 0.8 || int64(sAcc1["next_reset_ms"].(float64)) != resetMs {
		t.Fatalf("cycle mismatch: cycle_credits=%v next_reset_ms=%v", sAcc1["cycle_credits"], sAcc1["next_reset_ms"])
	}

	rStats24h := h.do(http.MethodGet, "/admin/api/stats?range=24h", nil, cookie)
	if rStats24h.Code != http.StatusOK || int(decodeMap(t, rStats24h)["total_requests"].(float64)) != 1 {
		t.Fatalf("24h stats mismatch: %d %s", rStats24h.Code, rStats24h.Body.String())
	}
	rStats7d := h.do(http.MethodGet, "/admin/api/stats?range=7d", nil, cookie)
	s7d := decodeMap(t, rStats7d)
	if int(s7d["total_requests"].(float64)) != 2 || len(s7d["hourly"].([]any)) != 7 {
		t.Fatalf("7d stats mismatch: %v", s7d)
	}
	rStats30d := h.do(http.MethodGet, "/admin/api/stats?range=30d", nil, cookie)
	s30d := decodeMap(t, rStats30d)
	if int(s30d["total_requests"].(float64)) != 3 || len(s30d["hourly"].([]any)) != 30 {
		t.Fatalf("30d stats mismatch: %v", s30d)
	}
	if len(s30d["recent_errors"].([]any)) != 1 {
		t.Fatalf("30d recent_errors mismatch: %v", s30d["recent_errors"])
	}
	rStats90d := h.do(http.MethodGet, "/admin/api/stats?range=90d", nil, cookie)
	s90d := decodeMap(t, rStats90d)
	if int(s90d["total_requests"].(float64)) != 3 || len(s90d["hourly"].([]any)) != 90 {
		t.Fatalf("90d stats mismatch: %v", s90d)
	}

	if rMissing := h.do(http.MethodGet, "/admin/api/stats?account_id=nope", nil, cookie); rMissing.Code != http.StatusNotFound {
		t.Fatalf("missing account stats = %d, want 404", rMissing.Code)
	}

	// 5. Delete key
	if rDel := h.do(http.MethodDelete, "/admin/api/keys?id="+keyID, nil, cookie); rDel.Code != http.StatusOK {
		t.Fatalf("delete key = %d %s", rDel.Code, rDel.Body.String())
	}
	if rDelMissing := h.do(http.MethodDelete, "/admin/api/keys?id="+keyID, nil, cookie); rDelMissing.Code != http.StatusNotFound {
		t.Fatalf("delete missing key = %d, want 404", rDelMissing.Code)
	}
}

func TestConfigReasoningRoundTripEnvProtectionAndLegacyRoutes(t *testing.T) {
	h := newTestHarness(t, func() {
		t.Setenv("QODER_PORT", "19090")
		t.Setenv("QODER_POOL_STRATEGY", "balanced")
	})
	cookie := h.loginCookie("")

	// 1. GET config reports env_managed and all D21 fields
	rGet := h.do(http.MethodGet, "/admin/api/config", nil, cookie)
	if rGet.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/config = %d", rGet.Code)
	}
	cfgObj := decodeMap(t, rGet)
	assertHasKeys(t, cfgObj,
		"host", "port", "chat_timeout_seconds", "idle_timeout_seconds", "max_concurrency",
		"log_retention_days", "log_max_entries", "default_checkin_time",
		"cors_enabled", "cors_origins",
		"reasoning_guard_enabled", "reasoning_mismatch_mode", "reasoning_none_fallback",
		"credits_endpoint_enabled",
		"env_managed",
	)
	if int(cfgObj["port"].(float64)) != 19090 {
		t.Fatalf("port = %v, want 19090", cfgObj["port"])
	}
	envMap := cfgObj["env_managed"].(map[string]any)
	if envMap["port"] != true || envMap["pool_strategy"] != true {
		t.Fatalf("env_managed = %v", envMap)
	}

	// 2. Attempting to modify env-managed port or pool_strategy is rejected with 400
	rEnvCfg := h.do(http.MethodPut, "/admin/api/config", map[string]any{"port": 8080}, cookie)
	if rEnvCfg.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 modifying env-managed port, got %d", rEnvCfg.Code)
	}
	rEnvPool := h.do(http.MethodPost, "/admin/api/pool/settings", map[string]any{"pool_strategy": "reset_first"}, cookie)
	if rEnvPool.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 modifying env-managed pool_strategy, got %d", rEnvPool.Code)
	}

	// 3. Hot update reasoning & credits config (no restart hint when host/port/max_concurrency unchanged)
	rPutHot := h.do(http.MethodPut, "/admin/api/config", map[string]any{
		"reasoning_guard_enabled":  false,
		"reasoning_mismatch_mode":  "strict",
		"reasoning_none_fallback":  false,
		"credits_endpoint_enabled": false,
		"cors_enabled":             true,
		"cors_origins":             "https://app.example.com",
	}, cookie)
	if rPutHot.Code != http.StatusOK {
		t.Fatalf("PUT hot config = %d %s", rPutHot.Code, rPutHot.Body.String())
	}
	hotResp := decodeMap(t, rPutHot)
	if _, hasRestart := hotResp["restart"]; hasRestart {
		t.Fatalf("unexpected restart hint when host/port/max_concurrency unchanged: %v", hotResp)
	}
	if hotResp["reasoning_guard_enabled"] != false || hotResp["reasoning_mismatch_mode"] != "strict" ||
		hotResp["reasoning_none_fallback"] != false || hotResp["credits_endpoint_enabled"] != false {
		t.Fatalf("reasoning/credits round-trip failed: %v", hotResp)
	}

	// 4. Changing max_concurrency emits restart hint
	rPutConc := h.do(http.MethodPut, "/admin/api/config", map[string]any{"max_concurrency": 3}, cookie)
	if rPutConc.Code != http.StatusOK {
		t.Fatalf("PUT concurrency = %d %s", rPutConc.Code, rPutConc.Body.String())
	}
	if restart, _ := decodeMap(t, rPutConc)["restart"].(string); restart == "" {
		t.Fatal("expected restart hint when max_concurrency changed")
	}

	// 5. Legacy v1 routes return 404; wrong HTTP methods on v2 routes return 405
	legacyRoutes := []struct{ method, path string }{
		{http.MethodGet, "/admin/api/pat"},
		{http.MethodPost, "/admin/api/pat"},
		{http.MethodPost, "/admin/api/accounts/switch"},
		{http.MethodPost, "/admin/api/accounts/weight"},
		{http.MethodGet, "/admin/api/accounts/auto"},
		{http.MethodPost, "/admin/api/accounts/auto"},
		{http.MethodPost, "/admin/api/accounts/check"},
		{http.MethodGet, "/admin/api/auth"},
	}
	for _, lr := range legacyRoutes {
		if r := h.do(lr.method, lr.path, nil, cookie); r.Code != http.StatusNotFound {
			t.Errorf("legacy %s %s = %d, want 404", lr.method, lr.path, r.Code)
		}
	}

	wrongMethods := []struct{ method, path string }{
		{http.MethodGet, "/admin/api/login"},
		{http.MethodPost, "/admin/api/config"},
		{http.MethodPost, "/admin/api/auth/status"},
		{http.MethodGet, "/admin/api/models/refresh"},
	}
	for _, wm := range wrongMethods {
		if r := h.do(wm.method, wm.path, nil, cookie); r.Code != http.StatusMethodNotAllowed {
			t.Errorf("wrong method %s %s = %d, want 405", wm.method, wm.path, r.Code)
		}
	}
}

func TestCloseCancelsAndWaitsForBackgroundTasks(t *testing.T) {
	h := newTestHarness(t)
	started := make(chan struct{})
	cancelled := make(chan struct{})

	h.probeMu.Lock()
	h.probeFn = func(ctx context.Context, _ *upstream.Client) (*upstream.AccountStatus, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		return nil, ctx.Err()
	}
	h.probeMu.Unlock()

	cookie := h.loginCookie("")
	rec := h.do(http.MethodPost, "/admin/api/accounts", map[string]string{
		"pat":    "pt-close-test-123456",
		"region": "cn",
	}, cookie)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create account = %d %s", rec.Code, rec.Body.String())
	}

	<-started
	done := make(chan struct{})
	go func() {
		h.admin.Close()
		close(done)
	}()

	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("Close() did not cancel background probe context")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close() did not return after background task exited")
	}
}
