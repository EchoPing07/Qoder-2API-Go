package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func sampleModelListPayload() map[string]interface{} {
	return map[string]interface{}{
		"chat": []interface{}{
			map[string]interface{}{
				"key":               "auto",
				"display_name":      "Auto",
				"enable":            true,
				"is_vl":             true,
				"max_input_tokens":  180000,
				"price_factor":      0.5,
			},
			map[string]interface{}{
				"key":               "qbot-auto",
				"display_name":      "QBot-Auto",
				"enable":            true,
			},
			map[string]interface{}{
				"key":              "qmodel_latest",
				"display_name":     "Qwen4-Max",
				"enable":           true,
				"is_vl":            true,
				"is_free":          false,
				"is_new":           true,
				"status":           "idle",
				"tags":             []interface{}{"new", "flagship"},
				"price_factor":     0.4,
				"max_input_tokens": 180000,
				"context_config": map[string]interface{}{
					"1M":   map[string]interface{}{"token_count": 1000000},
					"200K": map[string]interface{}{"token_count": 200000, "is_default": true},
					"400K": map[string]interface{}{"token_count": 400000},
				},
				"thinking_config": map[string]interface{}{
					"disabled": map[string]interface{}{},
					"enabled": map[string]interface{}{
						"is_default": true,
						"efforts": map[string]interface{}{
							"xhigh":  map[string]interface{}{},
							"low":    map[string]interface{}{},
							"medium": map[string]interface{}{"is_default": true},
						},
					},
				},
			},
			map[string]interface{}{
				"key":               "mmodel",
				"display_name":      "MiniMax-M4",
				"enable":            true,
				"is_vl":             false,
				"is_free":           true,
				"price_factor":      0,
				"max_input_tokens":  200000,
				"max_output_tokens": 64000,
				"thinking_config": map[string]interface{}{
					"enabled": map[string]interface{}{
						"is_default": true,
						"efforts": map[string]interface{}{
							"max":  map[string]interface{}{},
							"high": map[string]interface{}{"is_default": true},
						},
					},
				},
			},
			map[string]interface{}{
				"key":          "disabled_model",
				"display_name": "Disabled-Model",
				"enable":       false,
			},
		},
		"app": []interface{}{
			map[string]interface{}{
				"key":              "qmodel_latest",
				"display_name":     "Qwen4-Max",
				"enable":           true,
				"max_input_tokens": 999, // chat must win over app
			},
			map[string]interface{}{
				"key":          "lmodel",
				"display_name": "QoDuck",
				"enable":       true,
				"is_vl":        true,
			},
		},
		"quest": []interface{}{
			map[string]interface{}{
				"key":          "quest_only",
				"display_name": "Quest-Special",
				"enable":       true,
			},
		},
	}
}

func TestParseRegionCatalogMetadataAndNo32KExposure(t *testing.T) {
	now := time.Unix(1700000000, 0)
	cat, err := ParseRegionCatalog(RegionCN, sampleModelListPayload(), now)
	if err != nil {
		t.Fatalf("ParseRegionCatalog failed: %v", err)
	}
	if _, ok := cat.ByKey["auto"]; ok {
		t.Error("auto must be excluded")
	}
	if _, ok := cat.ByKey["qbot-auto"]; ok {
		t.Error("qbot-auto must be excluded")
	}
	if _, ok := cat.ByID["disabled-model"]; ok {
		t.Error("enable=false model must be excluded")
	}
	if len(cat.Ordered) != 4 {
		t.Fatalf("expected 4 models, got %d", len(cat.Ordered))
	}

	qwen, ok := cat.ByID["qwen4-max"]
	if !ok {
		t.Fatal("qwen4-max missing")
	}
	if qwen.DisplayName != "Qwen4-Max" || qwen.Key != "qmodel_latest" {
		t.Errorf("unexpected identity fields: %+v", qwen)
	}
	// Crucial D22: upstream omitted max_output_tokens -> MUST be 0, never 32000.
	if qwen.MaxOutputTokens != 0 {
		t.Errorf("MaxOutputTokens = %d, want 0 when upstream omits it", qwen.MaxOutputTokens)
	}
	if qwen.MaxInputTokens != 180000 {
		t.Errorf("MaxInputTokens = %d, want 180000 (chat scene must beat app)", qwen.MaxInputTokens)
	}
	if !qwen.HasPrice || qwen.PriceFactor != 0.4 {
		t.Errorf("price = (%v, %v), want (0.4, true)", qwen.PriceFactor, qwen.HasPrice)
	}
	if !qwen.IsVL || !qwen.IsNew || qwen.IsFree || qwen.Status != "idle" {
		t.Errorf("flags mismatch: %+v", qwen)
	}
	if len(qwen.ContextOptions) != 3 || qwen.ContextOptions[0] != "200K" || qwen.ContextOptions[1] != "400K" || qwen.ContextOptions[2] != "1M" {
		t.Errorf("ContextOptions = %v, want [200K 400K 1M]", qwen.ContextOptions)
	}
	if !qwen.Thinking.HasConfig || !qwen.Thinking.CanDisable || !qwen.Thinking.CanEnable || !qwen.Thinking.DefaultOn {
		t.Errorf("thinking meta mismatch: %+v", qwen.Thinking)
	}
	if qwen.Thinking.DefaultEffort != "medium" {
		t.Errorf("DefaultEffort = %q, want medium", qwen.Thinking.DefaultEffort)
	}
	if len(qwen.Thinking.Efforts) != 3 || qwen.Thinking.Efforts[0] != "low" || qwen.Thinking.Efforts[1] != "medium" || qwen.Thinking.Efforts[2] != "xhigh" {
		t.Errorf("Efforts = %v, want [low medium xhigh]", qwen.Thinking.Efforts)
	}

	mm, ok := cat.ByID["minimax-m4"]
	if !ok {
		t.Fatal("minimax-m4 missing")
	}
	if mm.MaxOutputTokens != 64000 {
		t.Errorf("minimax-m4 MaxOutputTokens = %d, want 64000", mm.MaxOutputTokens)
	}
	if !mm.HasPrice || mm.PriceFactor != 0 || !mm.IsFree {
		t.Errorf("0x free model mismatch: %+v", mm)
	}
	if !mm.Thinking.HasConfig || mm.Thinking.CanDisable || !mm.Thinking.CanEnable {
		t.Errorf("forced-thinking model mismatch: %+v", mm.Thinking)
	}
	if len(mm.Thinking.Efforts) != 2 || mm.Thinking.Efforts[0] != "high" || mm.Thinking.Efforts[1] != "max" {
		t.Errorf("minimax efforts = %v, want [high max]", mm.Thinking.Efforts)
	}

	// App and additional scenes are merged.
	if _, ok := cat.ByID["qoduck"]; !ok {
		t.Error("app-only qoduck missing")
	}
	if _, ok := cat.ByID["quest-special"]; !ok {
		t.Error("quest-only quest-special missing")
	}
}

func TestParseRegionCatalogAgainstCapturedRealDump(t *testing.T) {
	rawBytes, err := os.ReadFile(filepath.Join("..", "..", "probe", "catalog_local.json"))
	if err != nil {
		t.Skipf("captured catalog dump unavailable: %v", err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(rawBytes, &doc); err != nil {
		t.Fatalf("unmarshal dump: %v", err)
	}
	cat, err := ParseRegionCatalog(RegionCN, doc, time.Now())
	if err != nil {
		t.Fatalf("ParseRegionCatalog failed: %v", err)
	}
	if len(cat.Ordered) == 0 {
		t.Fatal("expected models from real dump")
	}
	for _, e := range cat.Ordered {
		if e.MaxOutputTokens == 32000 {
			t.Errorf("model %s exposed fake 32000 MaxOutputTokens", e.ID)
		}
	}
}

// 1000 misses within 60s must trigger only 1 upstream fetch (D6).
func TestCatalogManager1000MissDebounce(t *testing.T) {
	var calls atomic.Int32
	now := time.Unix(1700000000, 0)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	mgr := NewCatalogManager(nil,
		WithCatalogClock(clock),
		WithCatalogFetchFunc(func(ctx context.Context, region string) (map[string]interface{}, error) {
			calls.Add(1)
			return sampleModelListPayload(), nil
		}),
	)
	defer mgr.Close()

	for i := 0; i < 1000; i++ {
		_, _, _, err := mgr.ResolveModel(context.Background(), fmt.Sprintf("nonexistent-model-%d", i))
		if err == nil {
			t.Fatalf("expected UnsupportedModelError at iter %d", i)
		}
		var unsup *UnsupportedModelError
		if !errors.As(err, &unsup) {
			t.Fatalf("expected *UnsupportedModelError, got %T: %v", err, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream fetch count = %d, want 1 across 1000 misses inside 60s window", got)
	}

	// Also verify ListForRegion inside 60s debounce does not hit upstream again.
	entries, _, err := mgr.ListForRegion(context.Background(), RegionCN)
	if err != nil || len(entries) == 0 {
		t.Fatalf("ListForRegion failed: len=%d err=%v", len(entries), err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream fetch count after ListForRegion = %d, want 1", got)
	}

	// Advancing >= 60s allows another fetch on miss.
	advance(61 * time.Second)
	_, _, _, err = mgr.ResolveModel(context.Background(), "still-missing")
	if err == nil {
		t.Fatal("expected error for still-missing")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream fetch count after 61s = %d, want 2", got)
	}
}

func TestCatalogManagerSingleflightAndClientCancelDoesNotAbortFetch(t *testing.T) {
	var calls atomic.Int32
	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})

	mgr := NewCatalogManager(nil,
		WithFetchTimeout(5*time.Second),
		WithCatalogFetchFunc(func(ctx context.Context, region string) (map[string]interface{}, error) {
			calls.Add(1)
			close(fetchStarted)
			select {
			case <-releaseFetch:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return sampleModelListPayload(), nil
		}),
	)
	defer mgr.Close()

	// Client 1 starts fetch, then immediately cancels its own ctx.
	c1Ctx, c1Cancel := context.WithCancel(context.Background())
	c1Done := make(chan error, 1)
	go func() {
		_, err := mgr.Resolve(c1Ctx, RegionCN, "qwen4-max")
		c1Done <- err
	}()

	<-fetchStarted

	// Launch 20 concurrent waiters that should all coalesce into the singleflight.
	const waiters = 20
	var wg sync.WaitGroup
	wg.Add(waiters)
	results := make([]error, waiters)
	for i := 0; i < waiters; i++ {
		go func(idx int) {
			defer wg.Done()
			_, err := mgr.Resolve(context.Background(), RegionCN, "qwen4-max")
			results[idx] = err
		}(i)
	}

	// Cancel client 1 before upstream finishes.
	c1Cancel()
	if err := <-c1Done; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled client got %v, want context.Canceled", err)
	}

	// Release the single background fetch; all 20 waiters must succeed with only 1 upstream call.
	close(releaseFetch)
	wg.Wait()

	for i, err := range results {
		if err != nil {
			t.Errorf("waiter %d failed: %v", i, err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestCatalogManagerStaleCachePreservedAndLastAttemptUpdatedOnFailure(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	shouldFail := false
	var calls atomic.Int32
	mgr := NewCatalogManager(nil,
		WithCatalogClock(clock),
		WithCatalogFetchFunc(func(ctx context.Context, region string) (map[string]interface{}, error) {
			calls.Add(1)
			if shouldFail {
				return nil, errors.New("upstream 503")
			}
			return sampleModelListPayload(), nil
		}),
	)
	defer mgr.Close()

	// Initial fetch succeeds.
	entries, _, err := mgr.ListForRegion(context.Background(), RegionCN)
	if err != nil || len(entries) != 4 {
		t.Fatalf("initial ListForRegion = (%d, %v)", len(entries), err)
	}

	// Advance past 60s, fail the next fetch: stale cache must be kept AND lastAttemptAt updated.
	advance(65 * time.Second)
	shouldFail = true
	entries, st, err := mgr.ListForRegion(context.Background(), RegionCN)
	if err == nil {
		t.Fatal("expected error from failed refresh")
	}
	if len(entries) != 4 {
		t.Fatalf("stale cache dropped! len = %d, want 4", len(entries))
	}
	if st.LastError == "" {
		t.Error("expected LastError to be recorded")
	}

	// Subsequent misses within 60s of the FAILED attempt must NOT hammer upstream.
	for i := 0; i < 10; i++ {
		_, _ = mgr.Resolve(context.Background(), RegionCN, "missing-model")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2 (debounce after failure)", got)
	}
}

func TestCatalogManagerDualRegionModelsPayloadAndByKeyLookup(t *testing.T) {
	mgr := NewCatalogManager(nil,
		WithCatalogFetchFunc(func(ctx context.Context, region string) (map[string]interface{}, error) {
			if region == RegionGlobal {
				return map[string]interface{}{
					"chat": []interface{}{
						map[string]interface{}{"key": "gpt54", "display_name": "GPT-5.4", "enable": true},
					},
				}, nil
			}
			return sampleModelListPayload(), nil
		}),
	)
	defer mgr.Close()

	// ModelsPayload only queries active regions and outputs lowercase + gl/ for global.
	payload := mgr.ModelsPayload(context.Background(), []string{RegionCN, RegionGlobal})
	data, _ := payload["data"].([]map[string]interface{})
	ids := map[string]bool{}
	for _, item := range data {
		ids[item["id"].(string)] = true
	}
	if !ids["qwen4-max"] || !ids["gl/gpt-5.4"] {
		t.Fatalf("unexpected model IDs in payload: %v", ids)
	}
	if ids["Qwen4-Max"] || ids["GPT-5.4"] {
		t.Errorf("external IDs must be lowercase: %v", ids)
	}

	// Resolve supports ByKey fallback (e.g. "qmodel_latest" in CN, "gl/gpt54" in Global).
	reg, entry, ext, err := mgr.ResolveModel(context.Background(), "GL/gpt54")
	if err != nil {
		t.Fatalf("ResolveModel by key failed: %v", err)
	}
	if reg != RegionGlobal || entry.Key != "gpt54" || ext != "gl/gpt54" {
		t.Errorf("unexpected resolution: reg=%s key=%s ext=%s", reg, entry.Key, ext)
	}

	// ClearRegion removes cached entries.
	mgr.ClearRegion(RegionGlobal)
	if st := mgr.Status(RegionGlobal); st.Count != 0 {
		t.Errorf("expected count 0 after ClearRegion, got %d", st.Count)
	}
}

func TestCatalogManagerForceRefreshAndBackgroundRefreshAndTwoAccountsFallback(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	// Server 1 fails with 500; Server 2 succeeds with catalog.
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/algo/api/v3/user/jobToken" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id": "u1", "name": "n1", "securityOauthToken": "s1", "refreshToken": "r1",
				"expireTime": float64(time.Now().Add(24 * time.Hour).UnixMilli()),
			})
			return
		}
		if r.URL.Path == "/algo/api/v3/user/status" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"userType": "pro"})
			return
		}
		w.WriteHeader(500)
	}))
	defer srv1.Close()

	var srv2CatalogHits atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/algo/api/v3/user/jobToken" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id": "u2", "name": "n2", "securityOauthToken": "s2", "refreshToken": "r2",
				"expireTime": float64(time.Now().Add(24 * time.Hour).UnixMilli()),
			})
			return
		}
		if r.URL.Path == "/algo/api/v3/user/status" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"userType": "pro"})
			return
		}
		srv2CatalogHits.Add(1)
		_ = json.NewEncoder(w).Encode(sampleModelListPayload())
	}))
	defer srv2.Close()

	c1 := NewClient("pat1", &RegionConfig{Name: RegionCN, AuthBase: srv1.URL, ChatBase: srv1.URL, OpenAPIBase: srv1.URL})
	c2 := NewClient("pat2", &RegionConfig{Name: RegionCN, AuthBase: srv2.URL, ChatBase: srv2.URL, OpenAPIBase: srv2.URL})
	c3 := NewClient("pat3", &RegionConfig{Name: RegionCN, AuthBase: srv2.URL, ChatBase: srv2.URL, OpenAPIBase: srv2.URL})

	fetcher := AccountFetcherFunc(func(region string) []*Client {
		if region == RegionCN {
			return []*Client{c1, c2, c3}
		}
		return nil
	})

	mgr := NewCatalogManager(fetcher, WithCatalogClock(clock))
	defer mgr.Close()

	// 1) First account bypasses anti-spam (0s), falls back from c1 to c2.
	cat, _, err := mgr.ForceRefreshRegion(context.Background(), RegionCN, true)
	if err != nil || cat == nil || len(cat.Ordered) != 4 {
		t.Fatalf("ForceRefreshRegion(bypass=true) failed: cat=%v err=%v", cat, err)
	}
	if got := srv2CatalogHits.Load(); got != 1 {
		t.Fatalf("srv2 hits = %d, want 1", got)
	}

	// 2) Manual refresh within 5s anti-spam does not hit upstream.
	advance(2 * time.Second)
	_, _, err = mgr.ForceRefreshRegion(context.Background(), RegionCN, false)
	if err != nil {
		t.Fatalf("unexpected error on throttled manual refresh: %v", err)
	}
	if got := srv2CatalogHits.Load(); got != 1 {
		t.Fatalf("expected 5s anti-spam to skip upstream, hits = %d", got)
	}

	// 3) Manual refresh after 5s succeeds.
	advance(4 * time.Second)
	_, _, err = mgr.ForceRefreshRegion(context.Background(), RegionCN, false)
	if err != nil {
		t.Fatalf("manual refresh after 5s failed: %v", err)
	}
	if got := srv2CatalogHits.Load(); got != 2 {
		t.Fatalf("expected hit after 5s, hits = %d", got)
	}

	// 4) BackgroundRefresh within 10m skips, after 10m runs.
	mgr.BackgroundRefresh(context.Background(), []string{RegionCN})
	if got := srv2CatalogHits.Load(); got != 2 {
		t.Fatalf("BackgroundRefresh within 10m should skip, hits = %d", got)
	}
	advance(11 * time.Minute)
	mgr.BackgroundRefresh(context.Background(), []string{RegionCN})
	if got := srv2CatalogHits.Load(); got != 3 {
		t.Fatalf("BackgroundRefresh after 10m should run, hits = %d", got)
	}
}

func TestCatalogManagerListForRegionWaitTimeoutDegradesToStaleCache(t *testing.T) {
	now := time.Unix(1700000000, 0)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	slow := false
	release := make(chan struct{})
	mgr := NewCatalogManager(nil,
		WithCatalogClock(clock),
		WithListWaitTimeout(30*time.Millisecond),
		WithFetchTimeout(500*time.Millisecond),
		WithCatalogFetchFunc(func(ctx context.Context, region string) (map[string]interface{}, error) {
			if slow {
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return sampleModelListPayload(), nil
		}),
	)
	defer func() {
		close(release)
		mgr.Close()
	}()

	entries, _, err := mgr.ListForRegion(context.Background(), RegionCN)
	if err != nil || len(entries) != 4 {
		t.Fatalf("initial fetch failed: %v", err)
	}

	advance(65 * time.Second)
	slow = true
	entries2, _, err2 := mgr.ListForRegion(context.Background(), RegionCN)
	if err2 != nil {
		t.Fatalf("wait timeout degradation should not error, got %v", err2)
	}
	if len(entries2) != 4 {
		t.Fatalf("expected stale 4 entries during slow refresh, got %d", len(entries2))
	}
}
