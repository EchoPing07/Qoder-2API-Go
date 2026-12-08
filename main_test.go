package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"qoder2api/internal/proxy"
	"qoder2api/internal/scheduler"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

func mockCatalogFetch(_ context.Context, region string) (map[string]any, error) {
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
					"thinking_config": map[string]any{
						"enabled": map[string]any{
							"is_default": true,
							"efforts": map[string]any{
								"low":   map[string]any{},
								"high":  map[string]any{"is_default": true},
								"xhigh": map[string]any{},
							},
						},
					},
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

func doReq(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		switch v := body.(type) {
		case string:
			buf.WriteString(v)
		default:
			if err := json.NewEncoder(&buf).Encode(v); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.RemoteAddr = "127.0.0.1:45678"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeJSONMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode JSON: %v (body=%s)", err, string(raw))
	}
	return m
}

func TestAdminAPIAndWebUIRoutesCoexist(t *testing.T) {
	dir := t.TempDir()
	a, err := newApp(store.ResolveDataPaths(dir, ""), appOptions{
		version:     "v2.0.0-test",
		catalogOpts: []upstream.CatalogOption{upstream.WithCatalogFetchFunc(mockCatalogFetch)},
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = a.shutdown(ctx)
	})

	cases := []struct {
		method string
		path   string
		code   int
	}{
		{http.MethodGet, "/", http.StatusFound},
		{http.MethodGet, "/health", http.StatusOK},
		{http.MethodPost, "/health", http.StatusMethodNotAllowed},
		{http.MethodGet, "/admin", http.StatusOK},
		{http.MethodGet, "/admin/models", http.StatusOK},
		{http.MethodGet, "/admin/accounts", http.StatusOK},
		{http.MethodGet, "/admin/keys", http.StatusOK},
		{http.MethodGet, "/admin/logs", http.StatusOK},
		{http.MethodGet, "/admin/settings", http.StatusOK},
		{http.MethodGet, "/admin/assets/app.js", http.StatusOK},
		{http.MethodGet, "/admin/assets/app.css", http.StatusOK},
		{http.MethodGet, "/admin/assets/alpine.js", http.StatusOK},
		{http.MethodGet, "/admin/api/auth/status", http.StatusOK},
		{http.MethodGet, "/admin/api/stats", http.StatusUnauthorized},
		{http.MethodPost, "/admin/api/login", http.StatusBadRequest},
		// Legacy v1 endpoints must be absent.
		{http.MethodGet, "/admin/api/pat", http.StatusNotFound},
		{http.MethodPost, "/admin/api/pat", http.StatusNotFound},
		{http.MethodGet, "/admin/api/auth", http.StatusNotFound},
		{http.MethodPost, "/admin/api/accounts/switch", http.StatusNotFound},
		{http.MethodPost, "/admin/api/accounts/weight", http.StatusNotFound},
		{http.MethodPost, "/admin/api/accounts/auto", http.StatusNotFound},
		{http.MethodPost, "/admin/api/accounts/check", http.StatusNotFound},
	}

	for _, c := range cases {
		rec := doReq(t, a.handler, c.method, c.path, nil, nil)
		if rec.Code != c.code {
			t.Errorf("%s %s = %d, want %d (body=%s)", c.method, c.path, rec.Code, c.code, rec.Body.String())
		}
		if c.path == "/" && rec.Header().Get("Location") != "/admin" {
			t.Errorf("GET / Location = %q, want /admin", rec.Header().Get("Location"))
		}
	}
}

func TestLegacyMigrationAndEndToEndApp(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "data.json")
	migratedPassword := "legacy-pass-2026"
	migratedKey := "sk-migrated-e2e-key-0001"

	legacyPayload := map[string]any{
		"host":                 "127.0.0.1",
		"port":                 19090,
		"password":             migratedPassword,
		"cors_enabled":         true,
		"cors_origins":         "https://client.example.com",
		"chat_timeout_seconds": 150,
		"idle_timeout_seconds": 240,
		"log_retention_days":   30,
		"log_max_entries":      1500,
		"checkin_time":         "09:30",
		"api_keys": []map[string]any{
			{"id": "key-mig-1", "key": migratedKey, "note": "Migrated Key", "created_at": 1700000000},
		},
		"accounts": []map[string]any{
			{
				"id":         "acc-cn-1",
				"pat":        "pat-cn-migrated-secret-1111",
				"note":       "CN Primary",
				"region":     "cn",
				"created_at": 1700000001,
				"snapshot": map[string]any{
					"remaining":        1200,
					"total":            2000,
					"plan":             "Pro",
					"is_exceeded":      false,
					"next_reset_at_ms": time.Now().Add(48 * time.Hour).UnixMilli(),
					"checked_at":       time.Now().Unix(),
				},
			},
			{
				"id":         "acc-gl-1",
				"pat":        "pat-gl-migrated-secret-2222",
				"note":       "GL Primary",
				"region":     "global",
				"created_at": 1700000002,
				"snapshot": map[string]any{
					"remaining":        800,
					"total":            1000,
					"plan":             "Pro",
					"is_exceeded":      false,
					"next_reset_at_ms": time.Now().Add(48 * time.Hour).UnixMilli(),
					"checked_at":       time.Now().Unix(),
				},
			},
		},
		"logs": []map[string]any{
			{
				"id": 1, "key_id": "key-mig-1", "key_note": "Migrated Key",
				"model": "Qwen4-Max", "stream": false, "account_id": "acc-cn-1",
				"account_note": "CN Primary", "region": "cn", "status_code": 200,
				"created_at": 1700001000,
			},
		},
	}
	raw, err := json.MarshalIndent(legacyPayload, "", "  ")
	if err != nil {
		t.Fatalf("marshal legacy data.json: %v", err)
	}
	if err := os.WriteFile(legacyPath, raw, 0o600); err != nil {
		t.Fatalf("write legacy data.json: %v", err)
	}

	var chatCallsMu sync.Mutex
	var chatModels []string
	var chatAccounts []string

	paths := store.ResolveDataPaths(dir, "")
	a, err := newApp(paths, appOptions{
		version:     "v2.1.0",
		catalogOpts: []upstream.CatalogOption{upstream.WithCatalogFetchFunc(mockCatalogFetch)},
		proxyOpts: []proxy.Option{proxy.WithChatFunc(func(_ context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
			chatCallsMu.Lock()
			chatModels = append(chatModels, opts.ExternalModel)
			chatAccounts = append(chatAccounts, client.ID())
			chatCallsMu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			return json.NewEncoder(w).Encode(map[string]any{
				"id":     "chatcmpl-test",
				"object": "chat.completion",
				"model":  opts.ExternalModel,
				"choices": []map[string]any{
					{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"},
				},
			})
		})},
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := a.shutdown(ctx); err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	// 1. Verify legacy migration artifacts.
	if _, err := os.Stat(paths.ConfigPath); err != nil {
		t.Fatalf("config.json missing after migration: %v", err)
	}
	if _, err := os.Stat(paths.DBPath); err != nil {
		t.Fatalf("qoder2api.db missing after migration: %v", err)
	}
	if _, err := os.Stat(legacyPath + ".bak"); err != nil {
		t.Fatalf("data.json.bak missing after migration: %v", err)
	}
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("data.json still exists after migration (err=%v)", err)
	}

	// 2. Admin login with migrated plaintext password (now bcrypt in config.json).
	loginRec := doReq(t, a.handler, http.MethodPost, "/admin/api/login", map[string]string{"password": migratedPassword}, nil)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("migrated login status = %d, want 200 (body=%s)", loginRec.Code, loginRec.Body.String())
	}
	badLogin := doReq(t, a.handler, http.MethodPost, "/admin/api/login", map[string]string{"password": "wrong-password"}, nil)
	if badLogin.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d, want 401", badLogin.Code)
	}
	var sessionCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == "admin_session" {
			sessionCookie = c
			break
		}
	}
	if sessionCookie == nil {
		t.Fatal("missing admin_session cookie")
	}

	// 3. Authenticated Admin API checks.
	acctsRec := doReq(t, a.handler, http.MethodGet, "/admin/api/accounts", nil, nil, sessionCookie)
	if acctsRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/accounts = %d: %s", acctsRec.Code, acctsRec.Body.String())
	}
	acctsJSON := decodeJSONMap(t, acctsRec.Body.Bytes())
	acctList, _ := acctsJSON["accounts"].([]any)
	if len(acctList) != 2 {
		t.Fatalf("migrated account count = %d, want 2", len(acctList))
	}

	keysRec := doReq(t, a.handler, http.MethodGet, "/admin/api/keys", nil, nil, sessionCookie)
	if keysRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/keys = %d: %s", keysRec.Code, keysRec.Body.String())
	}
	keysJSON := decodeJSONMap(t, keysRec.Body.Bytes())
	keyList, _ := keysJSON["keys"].([]any)
	if len(keyList) != 1 {
		t.Fatalf("migrated key count = %d, want 1", len(keyList))
	}

	cfgRec := doReq(t, a.handler, http.MethodGet, "/admin/api/config", nil, nil, sessionCookie)
	if cfgRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/config = %d: %s", cfgRec.Code, cfgRec.Body.String())
	}
	cfgJSON := decodeJSONMap(t, cfgRec.Body.Bytes())
	for _, field := range []string{"reasoning_guard_enabled", "reasoning_mismatch_mode", "reasoning_none_fallback"} {
		if _, ok := cfgJSON[field]; !ok {
			t.Errorf("GET /admin/api/config missing D21 field %q", field)
		}
	}
	if cfgJSON["cors_enabled"] != true || cfgJSON["cors_origins"] != "https://client.example.com" {
		t.Errorf("unexpected migrated CORS config: %v", cfgJSON)
	}

	// 4. WebUI HTML pages.
	for _, p := range []string{"/admin", "/admin/models", "/admin/accounts"} {
		pageRec := doReq(t, a.handler, http.MethodGet, p, nil, nil)
		if pageRec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", p, pageRec.Code)
		}
		if ct := pageRec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("GET %s Content-Type = %q, want text/html", p, ct)
		}
	}

	// 5. Health + CORS + /v1/models auth & dynamic dual-region output.
	healthRec := doReq(t, a.handler, http.MethodGet, "/health", nil, map[string]string{
		"Origin": "https://client.example.com",
	})
	if healthRec.Code != http.StatusOK {
		t.Fatalf("GET /health = %d, want 200", healthRec.Code)
	}
	if got := healthRec.Header().Get("Access-Control-Allow-Origin"); got != "https://client.example.com" {
		t.Errorf("CORS header = %q, want https://client.example.com", got)
	}

	unauthModels := doReq(t, a.handler, http.MethodGet, "/v1/models", nil, nil)
	if unauthModels.Code != http.StatusUnauthorized {
		t.Fatalf("GET /v1/models without key = %d, want 401", unauthModels.Code)
	}

	authHdr := map[string]string{"Authorization": "Bearer " + migratedKey}
	modelsRec := doReq(t, a.handler, http.MethodGet, "/v1/models", nil, authHdr)
	if modelsRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models with migrated key = %d: %s", modelsRec.Code, modelsRec.Body.String())
	}
	modelsJSON := decodeJSONMap(t, modelsRec.Body.Bytes())
	dataArr, _ := modelsJSON["data"].([]any)
	seenModels := map[string]bool{}
	for _, item := range dataArr {
		if m, ok := item.(map[string]any); ok {
			if id, ok := m["id"].(string); ok {
				seenModels[id] = true
			}
		}
	}
	if !seenModels["qwen4-max"] || !seenModels["gl/claude-sonnet-4.5"] {
		t.Fatalf("unexpected /v1/models IDs: %v", seenModels)
	}

	// Admin models endpoint now sees populated dual-region catalogs too.
	adminModelsRec := doReq(t, a.handler, http.MethodGet, "/admin/api/models", nil, nil, sessionCookie)
	if adminModelsRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/api/models = %d: %s", adminModelsRec.Code, adminModelsRec.Body.String())
	}
	adminModelsJSON := decodeJSONMap(t, adminModelsRec.Body.Bytes())
	regionsMap, _ := adminModelsJSON["regions"].(map[string]any)
	if regionsMap["cn"] == nil || regionsMap["global"] == nil {
		t.Fatalf("GET /admin/api/models missing cn/global regions: %v", adminModelsJSON)
	}

	// 6. Chat completions: missing model -> 400; gl/ mixed-case -> canonical lowercase gl/claude-sonnet-4.5.
	missingModelRec := doReq(t, a.handler, http.MethodPost, "/v1/chat/completions", map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, authHdr)
	if missingModelRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /v1/chat/completions missing model = %d, want 400 (%s)", missingModelRec.Code, missingModelRec.Body.String())
	}

	chatRec := doReq(t, a.handler, http.MethodPost, "/v1/chat/completions", map[string]any{
		"model":    "GL/Claude-Sonnet-4.5",
		"messages": []map[string]any{{"role": "user", "content": "hello"}},
	}, authHdr)
	if chatRec.Code != http.StatusOK {
		t.Fatalf("POST /v1/chat/completions = %d, want 200 (%s)", chatRec.Code, chatRec.Body.String())
	}
	chatCallsMu.Lock()
	if len(chatModels) != 1 || chatModels[0] != "gl/claude-sonnet-4.5" || chatAccounts[0] != "acc-gl-1" {
		t.Errorf("unexpected routed chat call: models=%v accounts=%v", chatModels, chatAccounts)
	}
	chatCallsMu.Unlock()

	// 7. Legacy /admin/api/pat must return 404/405 even when authenticated.
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		patRec := doReq(t, a.handler, method, "/admin/api/pat", nil, nil, sessionCookie)
		if patRec.Code != http.StatusNotFound && patRec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /admin/api/pat = %d, want 404 or 405", method, patRec.Code)
		}
	}
}

func TestGracefulShutdownOrderAndNoLeaks(t *testing.T) {
	dir := t.TempDir()
	paths := store.ResolveDataPaths(dir, "")

	reqEntered := make(chan struct{})
	releaseReq := make(chan struct{})

	a, err := newApp(paths, appOptions{
		version:     "v2.0.0-shutdown",
		catalogOpts: []upstream.CatalogOption{upstream.WithCatalogFetchFunc(mockCatalogFetch)},
		schedulerOpts: []scheduler.Option{
			scheduler.WithCatalogStartupDelay(time.Hour),
			scheduler.WithCatalogRefreshInterval(time.Hour),
			scheduler.WithProbeTickInterval(time.Hour),
			scheduler.WithCheckinTickInterval(time.Hour),
			scheduler.WithMaintenanceInterval(time.Hour),
		},
		proxyOpts: []proxy.Option{proxy.WithChatFunc(func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
			close(reqEntered)
			<-releaseReq
			w.Header().Set("Content-Type", "application/json")
			return json.NewEncoder(w).Encode(map[string]any{
				"id":     "chatcmpl-drain",
				"object": "chat.completion",
				"model":  opts.ExternalModel,
				"choices": []map[string]any{
					{"index": 0, "message": map[string]any{"role": "assistant", "content": "drained"}, "finish_reason": "stop"},
				},
			})
		})},
	})
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}

	if err := a.store.CreateAccount(&store.Account{
		ID:             "acc-drain-1",
		PAT:            "pat-drain-secret",
		Region:         "cn",
		TotalRemaining: 100,
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	a.pool.Load()
	key, err := a.keys.Create("sk-drain-test-key", "drain")
	if err != nil {
		t.Fatalf("keys.Create: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	a.sched.Start()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- a.srv.Serve(ln)
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	t.Cleanup(client.CloseIdleConnections)

	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/v1/chat/completions",
			strings.NewReader(`{"model":"qwen4-max","messages":[{"role":"user","content":"drain"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key.Key)
		resp, err := client.Do(req)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	select {
	case <-reqEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight request to enter chat handler")
	}

	// Start shutdown while the request is in-flight: HTTP drain must wait for it.
	shutDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutDone <- a.shutdown(ctx)
	}()

	select {
	case err := <-shutDone:
		t.Fatalf("shutdown returned before in-flight HTTP request completed: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseReq)

	select {
	case err := <-errCh:
		t.Fatalf("in-flight HTTP request failed: %v", err)
	case resp := <-respCh:
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "drained") {
			t.Fatalf("unexpected in-flight response: %d %s", resp.StatusCode, string(body))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight HTTP response")
	}

	select {
	case err := <-shutDone:
		if err != nil {
			t.Fatalf("shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}

	if err := <-serveDone; err != nil && err != http.ErrServerClosed {
		t.Fatalf("Serve returned unexpected error: %v", err)
	}

	// Idempotent second shutdown call must succeed immediately.
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := a.shutdown(ctx2); err != nil {
		t.Fatalf("second shutdown error: %v", err)
	}

	client.CloseIdleConnections()

	// Verify zero leaked internal worker goroutines remain.
	leaked := waitForNoInternalGoroutines(t, 2*time.Second)
	if leaked != "" {
		t.Fatalf("leaked internal goroutines after shutdown:\n%s", leaked)
	}

	// Verify SQLite closed cleanly and persisted the drained request log before close.
	db, err := sql.Open("sqlite", paths.DBPath)
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	defer db.Close()

	var integrity string
	if err := db.QueryRow(`PRAGMA integrity_check;`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("sqlite integrity_check = %q, err=%v", integrity, err)
	}
	var logCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM request_logs WHERE model = 'qwen4-max' AND status_code = 200;`).Scan(&logCount); err != nil {
		t.Fatalf("query request_logs: %v", err)
	}
	if logCount != 1 {
		t.Fatalf("persisted request_logs count = %d, want 1 (async proxy log was not drained)", logCount)
	}
}

func waitForNoInternalGoroutines(t *testing.T, timeout time.Duration) string {
	t.Helper()
	prefixes := []string{
		"qoder2api/internal/scheduler.",
		"qoder2api/internal/pool.",
		"qoder2api/internal/proxy.",
		"qoder2api/internal/apikey.",
		"qoder2api/internal/admin.",
	}
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		stack := string(buf[:n])
		var bad []string
		for _, block := range strings.Split(stack, "\n\n") {
			for _, p := range prefixes {
				if strings.Contains(block, p) {
					bad = append(bad, block)
					break
				}
			}
		}
		if len(bad) == 0 {
			return ""
		}
		if time.Now().After(deadline) {
			return strings.Join(bad, "\n\n")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
