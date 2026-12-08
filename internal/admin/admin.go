// Package admin provides the v2 HTTP JSON management API (/admin/api/*) for
// authentication, dual-region account pool management, dynamic model catalog
// inspection/refresh, API key CRUD, request logs, stats, and global config.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"qoder2api/internal/apikey"
	"qoder2api/internal/config"
	"qoder2api/internal/pool"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

const adminMaxBody = 1 << 16 // 64 KiB cap for admin JSON request bodies.

// Option configures optional Admin settings (primarily for unit tests).
type Option func(*Admin)

// WithClock overrides time.Now inside Admin (for session TTL, rate limit, and stats tests).
func WithClock(now func() time.Time) Option {
	return func(a *Admin) {
		if now != nil {
			a.nowFn = now
		}
	}
}

// Admin serves all /admin/api/* JSON endpoints and owns in-memory admin sessions,
// login IP rate limiting, and lifecycle tracking for background probe/refresh tasks.
type Admin struct {
	cfg     *config.Manager
	store   *store.Store
	pool    *pool.Manager
	catalog *upstream.CatalogManager
	keys    *apikey.Manager

	sessionMu sync.Mutex
	sessions  map[string]time.Time
	limiter   *loginLimiter
	nowFn     func() time.Time

	bgMu     sync.Mutex
	bgClosed bool
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWg     sync.WaitGroup
}

// New constructs an Admin API server backed by cfg, st, poolMgr, catalog, and keys.
func New(
	cfg *config.Manager,
	st *store.Store,
	poolMgr *pool.Manager,
	catalog *upstream.CatalogManager,
	keys *apikey.Manager,
	opts ...Option,
) *Admin {
	bgCtx, bgCancel := context.WithCancel(context.Background())
	a := &Admin{
		cfg:      cfg,
		store:    st,
		pool:     poolMgr,
		catalog:  catalog,
		keys:     keys,
		sessions: make(map[string]time.Time),
		nowFn:    time.Now,
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	a.limiter = newLoginLimiter(a.nowFn)
	return a
}

// RegisterRoutes mounts all v2 /admin/api/* endpoints on mux using Go 1.22+
// method-pattern routing. Legacy v1 routes (/admin/api/pat, switch, weight,
// auto, check, bare /auth) are intentionally omitted so they return 404.
func (a *Admin) RegisterRoutes(mux *http.ServeMux) {
	// Auth endpoints (public)
	mux.HandleFunc("GET /admin/api/auth/status", a.handleAuthStatus)
	mux.HandleFunc("POST /admin/api/login", a.handleLogin)
	mux.HandleFunc("POST /admin/api/logout", a.handleLogout)

	// Protected endpoints (require authenticated session cookie)
	mux.HandleFunc("POST /admin/api/password", a.requireAuth(a.handlePassword))

	mux.HandleFunc("GET /admin/api/accounts", a.requireAuth(a.handleListAccounts))
	mux.HandleFunc("POST /admin/api/accounts", a.requireAuth(a.handleCreateAccount))
	mux.HandleFunc("DELETE /admin/api/accounts", a.requireAuth(a.handleDeleteAccount))
	mux.HandleFunc("POST /admin/api/accounts/note", a.requireAuth(a.handleAccountNote))
	mux.HandleFunc("POST /admin/api/accounts/toggle", a.requireAuth(a.handleAccountToggle))
	mux.HandleFunc("POST /admin/api/accounts/probe", a.requireAuth(a.handleAccountProbe))
	mux.HandleFunc("POST /admin/api/accounts/clear-cool", a.requireAuth(a.handleAccountClearCool))
	mux.HandleFunc("POST /admin/api/accounts/checkin", a.requireAuth(a.handleAccountCheckin))
	mux.HandleFunc("POST /admin/api/accounts/checkin-setting", a.requireAuth(a.handleAccountCheckinSetting))

	mux.HandleFunc("POST /admin/api/pool/settings", a.requireAuth(a.handlePoolSettings))
	mux.HandleFunc("POST /admin/api/pool/reset-sessions", a.requireAuth(a.handlePoolResetSessions))

	mux.HandleFunc("GET /admin/api/models", a.requireAuth(a.handleModels))
	mux.HandleFunc("POST /admin/api/models/refresh", a.requireAuth(a.handleModelsRefresh))

	mux.HandleFunc("GET /admin/api/keys", a.requireAuth(a.handleListKeys))
	mux.HandleFunc("POST /admin/api/keys", a.requireAuth(a.handleCreateKey))
	mux.HandleFunc("POST /admin/api/keys/note", a.requireAuth(a.handleKeyNote))
	mux.HandleFunc("DELETE /admin/api/keys", a.requireAuth(a.handleDeleteKey))

	mux.HandleFunc("GET /admin/api/logs", a.requireAuth(a.handleLogs))
	mux.HandleFunc("GET /admin/api/stats", a.requireAuth(a.handleStats))

	mux.HandleFunc("GET /admin/api/config", a.requireAuth(a.handleGetConfig))
	mux.HandleFunc("PUT /admin/api/config", a.requireAuth(a.handleUpdateConfig))
}

// Close cancels any background catalog-refresh or account-probe goroutines
// launched by Admin (e.g. on account creation) and waits for them to exit.
// Safe to call multiple times.
func (a *Admin) Close() {
	if a == nil {
		return
	}
	a.bgMu.Lock()
	if !a.bgClosed {
		a.bgClosed = true
		if a.bgCancel != nil {
			a.bgCancel()
		}
	}
	a.bgMu.Unlock()
	a.bgWg.Wait()
}

func (a *Admin) now() time.Time {
	if a != nil && a.nowFn != nil {
		return a.nowFn()
	}
	return time.Now()
}

func (a *Admin) launchBgTask(timeout time.Duration, fn func(ctx context.Context)) {
	a.bgMu.Lock()
	if a.bgClosed {
		a.bgMu.Unlock()
		return
	}
	a.bgWg.Add(1)
	a.bgMu.Unlock()

	go func() {
		defer a.bgWg.Done()
		ctx := a.bgCtx
		var cancel context.CancelFunc
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(a.bgCtx, timeout)
			defer cancel()
		}
		fn(ctx)
	}()
}

func readJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, adminMaxBody)
	return json.NewDecoder(r.Body).Decode(dst)
}

// readOptionalJSON decodes JSON like readJSON, treating an empty body (io.EOF) as no-op.
func readOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	err := readJSON(w, r, dst)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
