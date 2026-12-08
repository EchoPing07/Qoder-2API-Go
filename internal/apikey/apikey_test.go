package apikey

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"qoder2api/internal/store"
)

func newTestManager(t *testing.T) (*Manager, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr := New(st)
	t.Cleanup(mgr.Close)
	return mgr, st
}

func TestCreateListDeleteAndValidate(t *testing.T) {
	mgr, _ := newTestManager(t)

	k1, err := mgr.Create("", "auto-gen")
	if err != nil {
		t.Fatalf("Create auto: %v", err)
	}
	if k1.ID == "" || len(k1.Key) < 10 || k1.Note != "auto-gen" {
		t.Fatalf("unexpected auto key: %+v", k1)
	}

	k2, err := mgr.Create("sk-custom-key-1234", "custom")
	if err != nil {
		t.Fatalf("Create custom: %v", err)
	}
	if _, err := mgr.Create("sk-custom-key-1234", "dup"); !errors.Is(err, store.ErrDuplicateKey) {
		t.Fatalf("expected ErrDuplicateKey, got %v", err)
	}

	keys, err := mgr.List()
	if err != nil || len(keys) != 2 {
		t.Fatalf("List = %d, err=%v", len(keys), err)
	}

	info, ok := mgr.Validate(k2.Key)
	if !ok || info.ID != k2.ID || info.Note != "custom" {
		t.Fatalf("Validate failed: ok=%v info=%+v", ok, info)
	}
	if err := mgr.UpdateNote(k2.ID, "  updated-note  "); err != nil {
		t.Fatalf("UpdateNote: %v", err)
	}
	info, ok = mgr.Validate(k2.Key)
	if !ok || info.ID != k2.ID || info.Note != "updated-note" {
		t.Fatalf("Validate after UpdateNote failed: ok=%v info=%+v", ok, info)
	}
	if err := mgr.UpdateNote("non-existent", "x"); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("expected ErrKeyNotFound for missing key, got %v", err)
	}
	if _, ok := mgr.Validate("sk-wrong"); ok {
		t.Fatal("wrong key should not validate")
	}

	if err := mgr.Delete(k2.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok := mgr.Validate(k2.Key); ok {
		t.Fatal("deleted key should not validate")
	}
}

func TestAuthenticateMiddleware(t *testing.T) {
	mgr, _ := newTestManager(t)
	k, err := mgr.Create("sk-bearer-valid", "prod-client")
	if err != nil {
		t.Fatal(err)
	}

	handler := mgr.Authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := FromContext(r.Context())
		if info == nil || info.ID != k.ID || info.Note != "prod-client" {
			t.Errorf("unexpected KeyInfo in context: %+v", info)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))

	// 1. Missing header -> 401 OpenAI JSON error
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rec.Code)
	}
	var errBody struct {
		Error struct {
			Type string `json:"type"`
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode error JSON: %v", err)
	}
	if errBody.Error.Code != "invalid_api_key" || errBody.Error.Type != "invalid_request_error" {
		t.Fatalf("unexpected error body: %+v", errBody)
	}

	// 2. Wrong Bearer token -> 401
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer sk-invalid")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec.Code)
	}

	// 3. Valid Bearer (case-insensitive scheme) -> 200
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "bearer sk-bearer-valid")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid bearer status = %d, want 200", rec.Code)
	}

	// 4. Valid X-API-Key fallback -> 200
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("X-API-Key", "sk-bearer-valid")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid X-API-Key status = %d, want 200", rec.Code)
	}
}

func TestRecordUsageAsyncDrainAndCloseSafety(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mgr := New(st)
	k, err := mgr.Create("sk-usage-test", "usage")
	if err != nil {
		t.Fatal(err)
	}

	mgr.RecordUsage(k.ID, 120)
	mgr.RecordUsage(k.ID, 80)
	mgr.Close()
	// Calling Close twice and RecordUsage after Close must not panic.
	mgr.Close()
	mgr.RecordUsage(k.ID, 999)

	got, err := st.GetAPIKey(k.ID)
	if err != nil || got == nil {
		t.Fatalf("GetAPIKey: %v", err)
	}
	if got.TotalRequests != 2 || got.TotalTokens != 200 || got.LastUsedAt == 0 {
		t.Fatalf("usage not persisted on drain: %+v", got)
	}
}
