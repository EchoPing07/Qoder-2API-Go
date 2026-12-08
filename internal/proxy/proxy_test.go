package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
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
	cfg     *config.Manager
	st      *store.Store
	keys    *apikey.Manager
	pool    *pool.Manager
	catalog *upstream.CatalogManager
	apiKey  string
	keyID   string
}

type accountSeed struct {
	ID             string
	PAT            string
	Note           string
	Region         string
	UserRemaining  float64
	AddOnRemaining float64
	TotalRemaining float64
	ManualDisabled bool
}

func newHarness(t *testing.T, fetchFn func(ctx context.Context, region string) (map[string]interface{}, error), seeds ...accountSeed) *testHarness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.PoolMaxRetry = 2
		c.MaxConcurrency = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	keys := apikey.New(st)
	t.Cleanup(keys.Close)
	createdKey, err := keys.Create("sk-test-proxy-key", "test-client")
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range seeds {
		acc := store.Account{
			ID:             s.ID,
			PAT:            s.PAT,
			Note:           s.Note,
			Region:         s.Region,
			UserRemaining:  s.UserRemaining,
			AddOnRemaining: s.AddOnRemaining,
			TotalRemaining: s.TotalRemaining,
			ManualDisabled: s.ManualDisabled,
		}
		if err := st.CreateAccount(&acc); err != nil {
			t.Fatal(err)
		}
	}

	p := pool.New(cfg, st)
	t.Cleanup(p.Close)

	if fetchFn == nil {
		fetchFn = defaultCatalogFetch
	}
	cat := upstream.NewCatalogManager(p, upstream.WithCatalogFetchFunc(fetchFn))
	t.Cleanup(cat.Close)

	return &testHarness{
		t:       t,
		cfg:     cfg,
		st:      st,
		keys:    keys,
		pool:    p,
		catalog: cat,
		apiKey:  createdKey.Key,
		keyID:   createdKey.ID,
	}
}

func (h *testHarness) newHandler(chatFn ChatFunc) (*Handler, http.Handler) {
	ph := New(h.cfg, h.st, h.keys, h.catalog, h.pool, WithChatFunc(chatFn))
	h.t.Cleanup(ph.Close)
	mux := http.NewServeMux()
	ph.RegisterRoutes(mux)
	return ph, ph.WrapCORS(mux)
}

func defaultCatalogFetch(_ context.Context, region string) (map[string]interface{}, error) {
	if region == upstream.RegionGlobal {
		return map[string]interface{}{
			"chat": []interface{}{
				map[string]interface{}{
					"key":          "claude_gl_key",
					"display_name": "Claude-Sonnet-4",
					"enable":       true,
					"is_vl":        true,
					"thinking_config": map[string]interface{}{
						"enabled": map[string]interface{}{
							"is_default": true,
							"efforts": map[string]interface{}{
								"low":    map[string]interface{}{},
								"high":   map[string]interface{}{"is_default": true},
								"xhigh":  map[string]interface{}{},
							},
						},
					},
				},
			},
		}, nil
	}
	return map[string]interface{}{
		"chat": []interface{}{
			map[string]interface{}{
				"key":          "qmodel_latest",
				"display_name": "Qwen4-Max",
				"enable":       true,
				"is_vl":        true,
				"thinking_config": map[string]interface{}{
					"disabled": map[string]interface{}{},
					"enabled": map[string]interface{}{
						"is_default": true,
						"efforts": map[string]interface{}{
							"low":    map[string]interface{}{},
							"medium": map[string]interface{}{"is_default": true},
							"high":   map[string]interface{}{},
						},
					},
				},
			},
			map[string]interface{}{
				"key":          "mmodel",
				"display_name": "MiniMax-M4",
				"enable":       true,
				"thinking_config": map[string]interface{}{
					"enabled": map[string]interface{}{
						"is_default": true,
						"efforts": map[string]interface{}{
							"high": map[string]interface{}{"is_default": true},
							"max":  map[string]interface{}{},
						},
					},
				},
			},
		},
	}, nil
}

func doRequest(mux http.Handler, method, path, apiKey string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func decodeErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder) (msg, errType, code string) {
	t.Helper()
	var env struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("failed to decode error JSON (%q): %v", rec.Body.String(), err)
	}
	return env.Error.Message, env.Error.Type, env.Error.Code
}

func TestHealthEndpoint(t *testing.T) {
	h := newHarness(t, nil)
	_, mux := h.newHandler(nil)

	rec := doRequest(mux, http.MethodGet, "/health", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /health status = %d, want 200", rec.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["status"] != "ok" {
		t.Fatalf("GET /health body = %v, want status=ok", body)
	}
}

func TestModelsEndpointAuthDynamicRegionsAndZeroAccountIncrement(t *testing.T) {
	t.Run("requires bearer auth", func(t *testing.T) {
		h := newHarness(t, nil, accountSeed{ID: "cn-1", PAT: "pat-cn-1", Region: upstream.RegionCN})
		_, mux := h.newHandler(nil)

		rec := doRequest(mux, http.MethodGet, "/v1/models", "", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("missing auth status = %d, want 401", rec.Code)
		}
		recBad := doRequest(mux, http.MethodGet, "/v1/models", "sk-wrong", nil)
		if recBad.Code != http.StatusUnauthorized {
			t.Fatalf("invalid auth status = %d, want 401", recBad.Code)
		}
	})

	t.Run("cn only vs global only vs both regions", func(t *testing.T) {
		h := newHarness(t, nil,
			accountSeed{ID: "cn-1", PAT: "pat-cn-1", Region: upstream.RegionCN},
		)
		_, mux := h.newHandler(nil)

		rec := doRequest(mux, http.MethodGet, "/v1/models", h.apiKey, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Object string `json:"object"`
			Data   []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Object != "list" || len(payload.Data) != 2 {
			t.Fatalf("unexpected CN-only models payload: %+v", payload)
		}
		if payload.Data[0].ID != "qwen4-max" || payload.Data[1].ID != "minimax-m4" {
			t.Fatalf("expected lowercase CN IDs, got %+v", payload.Data)
		}

		// Add a Global account and verify both regions appear with gl/ prefix on global.
		if _, err := h.pool.AddAccount(context.Background(), "pat-gl-1", "GL1", upstream.RegionGlobal); err != nil {
			t.Fatal(err)
		}
		rec2 := doRequest(mux, http.MethodGet, "/v1/models", h.apiKey, nil)
		if rec2.Code != http.StatusOK {
			t.Fatalf("status = %d", rec2.Code)
		}
		payload.Data = nil
		if err := json.Unmarshal(rec2.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Data) != 3 {
			t.Fatalf("expected 3 models across CN+Global, got %+v", payload.Data)
		}
		ids := map[string]bool{}
		for _, m := range payload.Data {
			ids[m.ID] = true
		}
		for _, want := range []string{"qwen4-max", "minimax-m4", "gl/claude-sonnet-4"} {
			if !ids[want] {
				t.Errorf("missing expected model %q in %v", want, ids)
			}
		}

		// Zero account request increment or logs.
		for _, snap := range h.pool.ListAccounts() {
			if snap.SuccessCount != 0 || snap.ErrorCount != 0 || snap.LastUsedAt != 0 {
				t.Errorf("GET /v1/models must not touch account counters, got %+v", snap)
			}
		}
		logsRes, err := h.st.QueryLogs(store.LogFilter{Page: 1, PageSize: 20})
		if err != nil {
			t.Fatal(err)
		}
		if logsRes.Total != 0 {
			t.Errorf("GET /v1/models must not insert request logs, got %d", logsRes.Total)
		}
	})
}

func TestChatValidationAndReasoningPrecheck(t *testing.T) {
	h := newHarness(t, nil,
		accountSeed{ID: "cn-1", PAT: "pat-cn-1", Note: "CN1", Region: upstream.RegionCN, TotalRemaining: 100},
	)
	var chatCalls atomic.Int32
	_, mux := h.newHandler(func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
		chatCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		return nil
	})

	t.Run("missing or invalid auth returns 401", func(t *testing.T) {
		rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", "", strings.NewReader(`{"model":"qwen4-max","messages":[{"role":"user","content":"hi"}]}`))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
	})

	t.Run("invalid JSON returns 400 invalid_request_error", func(t *testing.T) {
		rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey, strings.NewReader(`{bad json`))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		_, errType, _ := decodeErrorEnvelope(t, rec)
		if errType != "invalid_request_error" {
			t.Errorf("type = %q, want invalid_request_error", errType)
		}
	})

	t.Run("oversized >48MiB body returns 400 invalid_request_error", func(t *testing.T) {
		oversized := bytes.NewBuffer(make([]byte, (48<<20)+1024))
		// Fill with valid prefix so decoder reads past limit.
		copy(oversized.Bytes(), `{"model":"qwen4-max","messages":[{"role":"user","content":"`)
		rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey, oversized)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("oversized body status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
		}
		_, errType, _ := decodeErrorEnvelope(t, rec)
		if errType != "invalid_request_error" {
			t.Errorf("type = %q, want invalid_request_error", errType)
		}
	})

	t.Run("missing or empty model or bare gl/ returns 400", func(t *testing.T) {
		for _, body := range []string{
			`{"messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"","messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"   ","messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"gl/","messages":[{"role":"user","content":"hi"}]}`,
			`{"model":"GL/  ","messages":[{"role":"user","content":"hi"}]}`,
		} {
			rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey, strings.NewReader(body))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("body %s: status = %d, want 400", body, rec.Code)
			}
			_, errType, _ := decodeErrorEnvelope(t, rec)
			if errType != "invalid_request_error" {
				t.Errorf("body %s: type = %q, want invalid_request_error", body, errType)
			}
		}
	})

	t.Run("unsupported model and legacy prefixes return 400", func(t *testing.T) {
		for _, model := range []string{"nonexistent-model", "cn/qwen4-max", "auto/qwen4-max", "global/qwen4-max"} {
			body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
			rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey, strings.NewReader(body))
			if rec.Code != http.StatusBadRequest {
				t.Errorf("model %q: status = %d, want 400", model, rec.Code)
			}
			_, errType, _ := decodeErrorEnvelope(t, rec)
			if errType != "invalid_request_error" {
				t.Errorf("model %q: type = %q, want invalid_request_error", model, errType)
			}
		}
	})

	t.Run("strict reasoning mismatch and disallowed none reject 400 without hitting pool", func(t *testing.T) {
		if err := h.cfg.Update(func(c *config.Config) error {
			c.ReasoningGuardEnabled = true
			c.ReasoningMismatchMode = config.ReasoningMismatchStrict
			c.ReasoningNoneFallback = false
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		// qwen4-max supports [low, medium, high]; xhigh is strict mismatch.
		recStrict := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
			strings.NewReader(`{"model":"Qwen4-Max","reasoning_effort":"xhigh","messages":[{"role":"user","content":"hi"}]}`))
		if recStrict.Code != http.StatusBadRequest {
			t.Fatalf("strict mismatch status = %d, want 400", recStrict.Code)
		}
		_, errType, _ := decodeErrorEnvelope(t, recStrict)
		if errType != "invalid_request_error" {
			t.Errorf("type = %q, want invalid_request_error", errType)
		}

		// MiniMax-M4 cannot disable thinking, and NoneFallback=false.
		recNone := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
			strings.NewReader(`{"model":"MiniMax-M4","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`))
		if recNone.Code != http.StatusBadRequest {
			t.Fatalf("disallowed none status = %d, want 400", recNone.Code)
		}

		if chatCalls.Load() != 0 {
			t.Fatalf("chatFn should NOT be called on upfront validation failure, got %d calls", chatCalls.Load())
		}
		snap, _ := h.pool.AccountSnapshotOf("cn-1")
		if snap.ErrorCount != 0 || !snap.Available || len(snap.ModelCooldowns) != 0 {
			t.Fatalf("account must not be consumed or punished on upfront 400, got %+v", snap)
		}
	})
}

func TestPoolExhaustedDistinguishesNoRegionAccountsVsAllDisabled(t *testing.T) {
	h := newHarness(t, nil,
		accountSeed{ID: "cn-1", PAT: "pat-cn-1", Note: "CN1", Region: upstream.RegionCN, ManualDisabled: true},
	)
	_, mux := h.newHandler(nil)

	// Global region has zero accounts configured.
	recNoReg := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
		strings.NewReader(`{"model":"gl/claude-sonnet-4","messages":[{"role":"user","content":"hi"}]}`))
	if recNoReg.Code != http.StatusServiceUnavailable {
		t.Fatalf("no region accounts status = %d, want 503", recNoReg.Code)
	}
	msg1, type1, code1 := decodeErrorEnvelope(t, recNoReg)
	if type1 != "service_unavailable" || code1 != "pool_exhausted" {
		t.Fatalf("got type=%q code=%q, want service_unavailable / pool_exhausted", type1, code1)
	}
	if !strings.Contains(strings.ToLower(msg1), "no accounts configured") {
		t.Errorf("expected clear no-accounts-configured message, got %q", msg1)
	}

	// CN region has an account, but it is disabled.
	recDisabled := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
		strings.NewReader(`{"model":"qwen4-max","messages":[{"role":"user","content":"hi"}]}`))
	if recDisabled.Code != http.StatusServiceUnavailable {
		t.Fatalf("all disabled status = %d, want 503", recDisabled.Code)
	}
	msg2, type2, code2 := decodeErrorEnvelope(t, recDisabled)
	if type2 != "service_unavailable" || code2 != "pool_exhausted" {
		t.Fatalf("got type=%q code=%q, want service_unavailable / pool_exhausted", type2, code2)
	}
	if !strings.Contains(strings.ToLower(msg2), "disabled or cooling down") {
		t.Errorf("expected disabled/cooling message, got %q", msg2)
	}
}

func TestFailoverRetryOnRetryableErrors(t *testing.T) {
	cases := []struct {
		name           string
		err1           error
		wantStatusAll  int
		wantTypeAll    string
		wantRetryAfter string
		checkAcc1      func(t *testing.T, snap pool.AccountSnapshot)
	}{
		{
			name:          "401 credential never returns 401 and auto-disables account",
			err1:          &upstream.AuthError{StatusCode: 401, Detail: "invalid token"},
			wantStatusAll: http.StatusBadGateway,
			wantTypeAll:   "upstream_error",
			checkAcc1: func(t *testing.T, snap pool.AccountSnapshot) {
				if snap.AutoDisabled != store.AutoDisabledCredential {
					t.Errorf("AutoDisabled = %q, want credential", snap.AutoDisabled)
				}
			},
		},
		{
			name:           "10605 busy cools model and retries",
			err1:           &upstream.BusyError{StatusCode: 403, Code: upstream.QoderBusyCode, Message: "busy", RetryAfter: 4 * time.Second},
			wantStatusAll:  http.StatusTooManyRequests,
			wantTypeAll:    "rate_limit_error",
			wantRetryAfter: "4",
			checkAcc1: func(t *testing.T, snap pool.AccountSnapshot) {
				if len(snap.ModelCooldowns) != 1 || snap.ModelCooldowns[0].Code != "10605" {
					t.Errorf("expected 10605 model cooldown, got %+v", snap.ModelCooldowns)
				}
			},
		},
		{
			name:           "429 rate limit cools model and passes Retry-After",
			err1:           &upstream.UpstreamError{StatusCode: 429, Body: "rate limit", RetryAfter: 7 * time.Second},
			wantStatusAll:  http.StatusTooManyRequests,
			wantTypeAll:    "rate_limit_error",
			wantRetryAfter: "7",
			checkAcc1: func(t *testing.T, snap pool.AccountSnapshot) {
				if len(snap.ModelCooldowns) != 1 || snap.ModelCooldowns[0].Code != "429" {
					t.Errorf("expected 429 model cooldown, got %+v", snap.ModelCooldowns)
				}
			},
		},
		{
			name:          "402 quota exhausted cools on 1st hit and passes through status when exhausted",
			err1:          &upstream.UpstreamError{StatusCode: 402, Body: "quota exhausted"},
			wantStatusAll: http.StatusPaymentRequired,
			wantTypeAll:   "insufficient_quota",
			checkAcc1: func(t *testing.T, snap pool.AccountSnapshot) {
				if snap.QuotaFailStreak != 1 || len(snap.ModelCooldowns) != 1 {
					t.Errorf("expected QuotaFailStreak=1 and 1 cooldown, got streak=%d cools=%+v", snap.QuotaFailStreak, snap.ModelCooldowns)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+" -> failover succeeds on 2nd account", func(t *testing.T) {
			h := newHarness(t, nil,
				accountSeed{ID: "acc-1", PAT: "pat-1", Note: "A1", Region: upstream.RegionCN, TotalRemaining: 100},
				accountSeed{ID: "acc-2", PAT: "pat-2", Note: "A2", Region: upstream.RegionCN, TotalRemaining: 100},
			)
			var attempts atomic.Int32
			_, mux := h.newHandler(func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
				n := attempts.Add(1)
				if n == 1 {
					return tc.err1
				}
				if opts.UsageSink != nil {
					opts.UsageSink(&upstream.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, Credits: 0.25, Billable: true})
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"ok"}`))
				return nil
			})

			rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
				strings.NewReader(`{"model":"qwen4-max","messages":[{"role":"user","content":"hi"}]}`))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
			}
			if attempts.Load() != 2 {
				t.Fatalf("attempts = %d, want 2", attempts.Load())
			}
			// Find which account failed first via snapshots.
			snaps := h.pool.ListAccounts()
			var failedSnap pool.AccountSnapshot
			for _, s := range snaps {
				if s.ErrorCount > 0 {
					failedSnap = s
				}
				if s.Inflight != 0 {
					t.Errorf("account %s leaked inflight=%d", s.ID, s.Inflight)
				}
			}
			tc.checkAcc1(t, failedSnap)
		})

		t.Run(tc.name+" -> all fail returns mapped upstream error", func(t *testing.T) {
			h := newHarness(t, nil,
				accountSeed{ID: "acc-1", PAT: "pat-1", Note: "A1", Region: upstream.RegionCN, TotalRemaining: 100},
			)
			_, mux := h.newHandler(func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
				return tc.err1
			})

			rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
				strings.NewReader(`{"model":"qwen4-max","messages":[{"role":"user","content":"hi"}]}`))
			if rec.Code != tc.wantStatusAll {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatusAll, rec.Body.String())
			}
			_, errType, _ := decodeErrorEnvelope(t, rec)
			if errType != tc.wantTypeAll {
				t.Errorf("type = %q, want %q", errType, tc.wantTypeAll)
			}
			if tc.wantRetryAfter != "" && rec.Header().Get("Retry-After") != tc.wantRetryAfter {
				t.Errorf("Retry-After = %q, want %q", rec.Header().Get("Retry-After"), tc.wantRetryAfter)
			}
		})
	}
}

func TestNoRetryAndNoPunishOn500_400_Transport(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantType   string
	}{
		{
			name:       "500 server error",
			err:        &upstream.UpstreamError{StatusCode: 500, Body: "internal server error"},
			wantStatus: http.StatusBadGateway,
			wantType:   "upstream_error",
		},
		{
			name:       "400 upstream bad params",
			err:        &upstream.UpstreamError{StatusCode: 400, Body: "invalid tool schema"},
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
		},
		{
			name:       "transport network error",
			err:        &url.Error{Op: "Post", URL: "https://gateway.qoder.com.cn", Err: errors.New("connection refused")},
			wantStatus: http.StatusBadGateway,
			wantType:   "upstream_error",
		},
		{
			name:       "client canceled",
			err:        context.Canceled,
			wantStatus: 499,
			wantType:   "client_canceled",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil,
				accountSeed{ID: "acc-1", PAT: "pat-1", Region: upstream.RegionCN, TotalRemaining: 100},
				accountSeed{ID: "acc-2", PAT: "pat-2", Region: upstream.RegionCN, TotalRemaining: 100},
			)
			var attempts atomic.Int32
			_, mux := h.newHandler(func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
				attempts.Add(1)
				return tc.err
			})

			rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
				strings.NewReader(`{"model":"qwen4-max","messages":[{"role":"user","content":"hi"}]}`))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			_, errType, _ := decodeErrorEnvelope(t, rec)
			if errType != tc.wantType {
				t.Errorf("type = %q, want %q", errType, tc.wantType)
			}
			if attempts.Load() != 1 {
				t.Fatalf("attempts = %d, want 1 (must NOT retry)", attempts.Load())
			}
			for _, snap := range h.pool.ListAccounts() {
				if !snap.Available || snap.AutoDisabled != "" || len(snap.ModelCooldowns) != 0 {
					t.Errorf("account %s must NOT be disabled or cooled, got %+v", snap.ID, snap)
				}
			}
		})
	}
}

func TestMidStreamErrorNoRetryStillPenalizesAndLogs(t *testing.T) {
	h := newHarness(t, nil,
		accountSeed{ID: "acc-1", PAT: "pat-1", Note: "A1", Region: upstream.RegionCN, TotalRemaining: 100},
		accountSeed{ID: "acc-2", PAT: "pat-2", Note: "A2", Region: upstream.RegionCN, TotalRemaining: 100},
	)
	var attempts atomic.Int32
	var firstAccID string
	ph, mux := h.newHandler(func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
		attempts.Add(1)
		firstAccID = client.ID()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"))
		return &upstream.StreamReportedError{
			Err: &upstream.UpstreamError{StatusCode: 429, Body: "mid-stream limit", RetryAfter: 30 * time.Second},
		}
	})

	rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
		strings.NewReader(`{"model":"Qwen4-Max","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	ph.Close() // flush async logs/stats

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers already committed)", rec.Code)
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (mid-stream must NOT retry)", attempts.Load())
	}

	snap, ok := h.pool.AccountSnapshotOf(firstAccID)
	if !ok || len(snap.ModelCooldowns) != 1 || snap.ModelCooldowns[0].Model != "qwen4-max" {
		t.Fatalf("expected cooldown on (%s, qwen4-max), got %+v", firstAccID, snap.ModelCooldowns)
	}
	if bound := h.pool.SessionCount(); bound != 0 {
		t.Fatalf("mid-stream error must unbind sticky session, got SessionCount=%d", bound)
	}

	logsRes, err := h.st.QueryLogs(store.LogFilter{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if logsRes.Total != 1 || logsRes.Logs[0].StatusCode != 200 || logsRes.Logs[0].ErrorMsg == "" || logsRes.Logs[0].Model != "qwen4-max" {
		t.Fatalf("unexpected mid-stream log entry: %+v", logsRes.Logs)
	}
}

func TestNonBillableDoesNotDeductCreditsAndMethodRouting(t *testing.T) {
	h := newHarness(t, nil,
		accountSeed{ID: "cn-1", PAT: "pat-cn-1", Note: "CN1", Region: upstream.RegionCN, UserRemaining: 50, TotalRemaining: 50},
	)
	ph, mux := h.newHandler(func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
		if opts.UsageSink != nil {
			opts.UsageSink(&upstream.Usage{
				PromptTokens:     20,
				CompletionTokens: 10,
				TotalTokens:      30,
				Credits:          2.0,
				Billable:         false,
			})
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"ok"}`))
		return nil
	})

	rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey,
		strings.NewReader(`{"model":"qwen4-max","messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	snap, _ := h.pool.AccountSnapshotOf("cn-1")
	if snap.UserRemaining != 50 || snap.TotalRemaining != 50 {
		t.Fatalf("non-billable request must not deduct credits, got user=%.2f total=%.2f", snap.UserRemaining, snap.TotalRemaining)
	}

	// Go 1.22+ method-matched routes reject wrong HTTP methods with 405.
	if r := doRequest(mux, http.MethodGet, "/v1/chat/completions", h.apiKey, nil); r.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /v1/chat/completions status = %d, want 405", r.Code)
	}
	if r := doRequest(mux, http.MethodPost, "/v1/models", h.apiKey, nil); r.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /v1/models status = %d, want 405", r.Code)
	}

	ph.Close()
	stats, err := h.st.GetStatsSummary("cn-1")
	if err != nil {
		t.Fatal(err)
	}
	if stats.BilledRequests != 0 || stats.Credits != 0 || stats.PromptTokens != 20 || stats.CompletionTokens != 10 {
		t.Fatalf("non-billable stats mismatch: %+v", stats)
	}
}

func TestSuccessPassiveCreditsDeductionLoggingStatsAndCanonicalModel(t *testing.T) {
	h := newHarness(t, nil,
		accountSeed{ID: "gl-1", PAT: "pat-gl-1", Note: "GL1", Region: upstream.RegionGlobal, UserRemaining: 50, TotalRemaining: 80},
	)

	var seenExtModel string
	var seenInflight int64
	var seenSeed json.Number
	ph, mux := h.newHandler(func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
		seenExtModel = opts.ExternalModel
		seenInflight = h.pool.Inflight(client.ID())
		seenSeed, _ = reqBody["seed"].(json.Number)
		if opts.UsageSink != nil {
			opts.UsageSink(&upstream.Usage{
				PromptTokens:     120,
				CompletionTokens: 45,
				TotalTokens:      165,
				PromptTokensDetails: &upstream.Detail{
					CachedTokens: 30,
				},
				Credits:  1.5,
				Billable: true,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","model":"` + opts.ExternalModel + `"}`))
		return nil
	})

	reqBody := `{"model":"GL/Claude-Sonnet-4","seed":9007199254740993,"messages":[{"role":"user","content":"hello"}]}`
	rec := doRequest(mux, http.MethodPost, "/v1/chat/completions", h.apiKey, strings.NewReader(reqBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	if seenExtModel != "gl/claude-sonnet-4" {
		t.Errorf("ExternalModel = %q, want gl/claude-sonnet-4", seenExtModel)
	}
	if seenInflight != 1 {
		t.Errorf("inflight during chat = %d, want 1", seenInflight)
	}
	if seenSeed.String() != "9007199254740993" {
		t.Errorf("UseNumber seed = %q, want 9007199254740993", seenSeed.String())
	}
	if got := h.pool.Inflight("gl-1"); got != 0 {
		t.Errorf("inflight after request = %d, want 0", got)
	}

	// Passive credits deduction.
	snap, _ := h.pool.AccountSnapshotOf("gl-1")
	if snap.UserRemaining != 48.5 || snap.TotalRemaining != 78.5 {
		t.Errorf("passive credits deduction mismatch: user=%.2f total=%.2f, want 48.5 / 78.5",
			snap.UserRemaining, snap.TotalRemaining)
	}

	// Close handlers/managers to drain async workers before inspecting SQLite.
	ph.Close()
	h.keys.Close()

	// API Key usage recorded.
	k, err := h.st.GetAPIKey(h.keyID)
	if err != nil {
		t.Fatal(err)
	}
	if k.TotalRequests != 1 || k.TotalTokens != 165 {
		t.Errorf("API key usage = %+v, want requests=1 tokens=165", k)
	}

	// Request log recorded with lowercase gl/ model and region.
	logsRes, err := h.st.QueryLogs(store.LogFilter{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if logsRes.Total != 1 {
		t.Fatalf("expected 1 log, got %d", logsRes.Total)
	}
	l := logsRes.Logs[0]
	if l.Model != "gl/claude-sonnet-4" || l.Region != upstream.RegionGlobal ||
		l.AccountID != "gl-1" || l.PromptTokens != 120 || l.CompletionTokens != 45 ||
		l.TotalTokens != 165 || l.CachedTokens != 30 || l.Credits != 1.5 || !l.Billable || l.StatusCode != 200 {
		t.Errorf("unexpected request log row: %+v", l)
	}

	// Stats summary recorded with lowercase gl/ model.
	stats, err := h.st.GetStatsSummary("gl-1")
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalRequests != 1 || stats.SuccessRequests != 1 || stats.BilledRequests != 1 ||
		stats.Credits != 1.5 || stats.PromptTokens != 120 || stats.CompletionTokens != 45 || stats.CachedTokens != 30 {
		t.Errorf("unexpected stats summary: %+v", stats)
	}
	if len(stats.ByModel) != 1 || stats.ByModel[0].Model != "gl/claude-sonnet-4" {
		t.Errorf("unexpected ByModel stats: %+v", stats.ByModel)
	}
}

func TestCreditsEndpoint(t *testing.T) {
	h := newHarness(t, nil,
		accountSeed{ID: "cn-1", PAT: "pat-cn-1", Region: "cn", UserRemaining: 1000.1, TotalRemaining: 1200.1},
		accountSeed{ID: "gl-1", PAT: "pat-gl-1", Region: "global", UserRemaining: 500.2, TotalRemaining: 500.2},
		accountSeed{ID: "cn-disabled", PAT: "pat-cn-2", Region: "cn", UserRemaining: 999, TotalRemaining: 999, ManualDisabled: true},
	)
	_, mux := h.newHandler(nil)

	// 1. Missing API key returns 401.
	rec := doRequest(mux, http.MethodGet, "/v1/credits", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /v1/credits = %d, want 401", rec.Code)
	}

	// 2. Enabled by default: returns total available credits across usable accounts
	// on data.total_usage (default client key), data.total_credits, data.remaining, and data.total_remaining.
	rec = doRequest(mux, http.MethodGet, "/v1/credits", h.apiKey, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/credits = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var payload struct {
		Data struct {
			TotalCredits      float64 `json:"total_credits"`
			TotalUsage        float64 `json:"total_usage"`
			Remaining         float64 `json:"remaining"`
			TotalRemaining    float64 `json:"total_remaining"`
			CNRemaining       float64 `json:"cn_remaining"`
			GlobalRemaining   float64 `json:"global_remaining"`
			AvailableAccounts int     `json:"available_accounts"`
			TotalAccounts     int     `json:"total_accounts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /v1/credits: %v", err)
	}
	d := payload.Data
	if d.TotalUsage != 1700.3 || d.TotalCredits != 1700.3 || d.Remaining != 1700.3 || d.TotalRemaining != 1700.3 {
		t.Fatalf("unexpected credit balance fields: %+v", d)
	}
	if d.CNRemaining != 1200.1 || d.GlobalRemaining != 500.2 || d.AvailableAccounts != 2 || d.TotalAccounts != 3 {
		t.Fatalf("unexpected credit metadata: %+v", d)
	}

	// 3. Hot-disabling CreditsEndpointEnabled causes /v1/credits to return 404.
	if err := h.cfg.Update(func(c *config.Config) error {
		c.CreditsEndpointEnabled = false
		return nil
	}); err != nil {
		t.Fatalf("disable credits endpoint: %v", err)
	}
	rec = doRequest(mux, http.MethodGet, "/v1/credits", h.apiKey, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled /v1/credits = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
}
