// Package apikey provides Bearer API key management, constant-time HTTP
// authentication middleware, and asynchronous usage recording backed by store.Store.
package apikey

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"qoder2api/internal/store"
)

// KeyInfo holds the authenticated API key metadata attached to the request context.
type KeyInfo struct {
	ID   string `json:"id"`
	Note string `json:"note"`
}

type ctxKey struct{}

// FromContext returns the authenticated KeyInfo stored in ctx, or nil if absent.
func FromContext(ctx context.Context) *KeyInfo {
	v, _ := ctx.Value(ctxKey{}).(*KeyInfo)
	return v
}

// WithContext attaches info to ctx.
func WithContext(ctx context.Context, info *KeyInfo) context.Context {
	return context.WithValue(ctx, ctxKey{}, info)
}

type usageUpdate struct {
	keyID  string
	tokens int64
	usedAt int64
}

// Manager manages API key caching, constant-time Bearer validation, and
// non-blocking usage persistence.
type Manager struct {
	st *store.Store

	mu    sync.RWMutex
	cache []store.APIKey

	usageMu sync.RWMutex
	closed  bool
	usageCh chan usageUpdate
	done    chan struct{}
}

// New creates an API key Manager, preloads keys from st, and starts the
// background usage persistence worker.
func New(st *store.Store) *Manager {
	m := &Manager{
		st:      st,
		usageCh: make(chan usageUpdate, 256),
		done:    make(chan struct{}),
	}
	if err := m.Reload(); err != nil {
		slog.Error("failed to load API keys cache", "error", err)
	}
	go m.usageWorker()
	return m
}

// Close stops accepting new usage updates, drains pending updates to st, and waits
// for the background worker to exit. Safe to call multiple times.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.usageMu.Lock()
	if m.closed {
		m.usageMu.Unlock()
		<-m.done
		return
	}
	m.closed = true
	close(m.usageCh)
	m.usageMu.Unlock()
	<-m.done
}

func (m *Manager) usageWorker() {
	defer close(m.done)
	for u := range m.usageCh {
		if err := m.st.IncrementAPIKeyUsage(u.keyID, u.tokens, u.usedAt); err != nil {
			slog.Error("failed to record API key usage", "key_id", u.keyID, "error", err)
		}
	}
}

// Reload refreshes the in-memory API key cache from the store.
func (m *Manager) Reload() error {
	keys, err := m.st.ListAPIKeys()
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.cache = keys
	m.mu.Unlock()
	return nil
}

// List returns all API keys from the store (including usage counters).
func (m *Manager) List() ([]store.APIKey, error) {
	return m.st.ListAPIKeys()
}

// Create creates a new API key (generating an "sk-" key when key is empty) and
// refreshes the in-memory cache.
func (m *Manager) Create(key, note string) (*store.APIKey, error) {
	entry := &store.APIKey{
		Key:  strings.TrimSpace(key),
		Note: strings.TrimSpace(note),
	}
	if err := m.st.CreateAPIKey(entry); err != nil {
		return nil, err
	}
	if err := m.Reload(); err != nil {
		slog.Warn("failed to refresh API key cache after create", "error", err)
	}
	return entry, nil
}

// UpdateNote updates an API key's note and refreshes the in-memory cache so
// authenticated requests immediately see the updated KeyInfo.Note.
func (m *Manager) UpdateNote(id, note string) error {
	if err := m.st.UpdateAPIKeyNote(id, strings.TrimSpace(note)); err != nil {
		return err
	}
	if err := m.Reload(); err != nil {
		slog.Warn("failed to refresh API key cache after note update", "error", err)
	}
	return nil
}

// Delete removes an API key by ID and refreshes the in-memory cache.
func (m *Manager) Delete(id string) error {
	if err := m.st.DeleteAPIKey(id); err != nil {
		return err
	}
	if err := m.Reload(); err != nil {
		slog.Warn("failed to refresh API key cache after delete", "error", err)
	}
	return nil
}

// ExtractBearerToken extracts an API key from Authorization: Bearer <key>
// (case-insensitive scheme) or falls back to X-API-Key.
func ExtractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
		if tok := strings.TrimSpace(auth[7:]); tok != "" {
			return tok
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-API-Key")); v != "" {
		return v
	}
	return ""
}

// Validate checks token against all cached keys using constant-time comparison
// without early exit so total comparison work does not leak match position.
func (m *Manager) Validate(token string) (KeyInfo, bool) {
	if token == "" {
		return KeyInfo{}, false
	}
	m.mu.RLock()
	keys := m.cache
	m.mu.RUnlock()

	tb := []byte(token)
	var matched KeyInfo
	found := false
	for i := range keys {
		if subtle.ConstantTimeCompare([]byte(keys[i].Key), tb) == 1 {
			matched = KeyInfo{ID: keys[i].ID, Note: keys[i].Note}
			found = true
		}
	}
	return matched, found
}

// Authenticate is an HTTP middleware enforcing Bearer API key authentication.
// On success, KeyInfo is attached to r.Context().
func (m *Manager) Authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, ok := m.AuthenticateRequest(w, r)
		if !ok {
			return
		}
		next.ServeHTTP(w, r.WithContext(WithContext(r.Context(), &info)))
	})
}

// AuthenticateRequest validates the incoming request's API key, writing a 401
// OpenAI-compatible JSON error and returning false when missing or invalid.
func (m *Manager) AuthenticateRequest(w http.ResponseWriter, r *http.Request) (KeyInfo, bool) {
	token := ExtractBearerToken(r)
	if token == "" {
		writeAuthError(w, http.StatusUnauthorized, "invalid_api_key", "Missing Authorization: Bearer <key>")
		return KeyInfo{}, false
	}
	info, ok := m.Validate(token)
	if !ok {
		writeAuthError(w, http.StatusUnauthorized, "invalid_api_key", "Invalid API key")
		return KeyInfo{}, false
	}
	return info, true
}

// RecordUsage asynchronously records one completed request and its token count
// for keyID. Drops with a warning if the queue is full so hot paths never block.
func (m *Manager) RecordUsage(keyID string, tokens int64) {
	if m == nil || keyID == "" {
		return
	}
	m.usageMu.RLock()
	defer m.usageMu.RUnlock()
	if m.closed {
		return
	}
	select {
	case m.usageCh <- usageUpdate{keyID: keyID, tokens: tokens, usedAt: time.Now().Unix()}:
	default:
		slog.Warn("API key usage queue full; dropping usage update", "key_id", keyID)
	}
}

func writeAuthError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    "invalid_request_error",
			"code":    code,
		},
	})
}
