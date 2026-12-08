package scheduler

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qoder2api/internal/config"
	"qoder2api/internal/pool"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

type fakeConfigProvider struct {
	mu  sync.RWMutex
	cfg config.Config
}

func (f *fakeConfigProvider) Get() config.Config {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.cfg
}

type fakeLogPruner struct {
	calls atomic.Int32
	panic atomic.Bool
	mu    sync.Mutex
	args  [][2]int
}

func (f *fakeLogPruner) PruneLogs(retentionDays, maxEntries int) (int64, error) {
	n := f.calls.Add(1)
	if f.panic.Load() && n == 1 {
		panic("boom in PruneLogs")
	}
	f.mu.Lock()
	f.args = append(f.args, [2]int{retentionDays, maxEntries})
	f.mu.Unlock()
	return 1, nil
}

type fakeCatalogRefresher struct {
	calls     atomic.Int32
	panicOnce atomic.Bool
	mu        sync.Mutex
	regions   [][]string
	ch        chan []string
}

func (f *fakeCatalogRefresher) BackgroundRefresh(_ context.Context, activeRegions []string) {
	n := f.calls.Add(1)
	if f.panicOnce.Load() && n == 1 {
		panic("boom in BackgroundRefresh")
	}
	cp := append([]string(nil), activeRegions...)
	f.mu.Lock()
	f.regions = append(f.regions, cp)
	f.mu.Unlock()
	if f.ch != nil {
		select {
		case f.ch <- cp:
		default:
		}
	}
}

type fakePoolScheduler struct {
	mu              sync.Mutex
	activeRegions   []string
	dueAccounts     []string
	dueIntervals    []time.Duration
	probed          []string
	probedManual    []bool
	probeCh         chan string
	checkinCalls    atomic.Int32
	cleanupCalls    atomic.Int32
	panicOnProbe    atomic.Bool
	panicOnCheckin  atomic.Bool
	panicOnCleanup  atomic.Bool
	probeCallsCount atomic.Int32
}

func (f *fakePoolScheduler) ActiveRegions() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.activeRegions...)
}

func (f *fakePoolScheduler) DueProbeAccounts(_ time.Time, interval time.Duration) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dueIntervals = append(f.dueIntervals, interval)
	return append([]string(nil), f.dueAccounts...)
}

func (f *fakePoolScheduler) ProbeAccount(_ context.Context, accountID string, manual bool) (pool.ProbeResult, error) {
	n := f.probeCallsCount.Add(1)
	if f.panicOnProbe.Load() && n == 1 {
		panic("boom in ProbeAccount")
	}
	f.mu.Lock()
	f.probed = append(f.probed, accountID)
	f.probedManual = append(f.probedManual, manual)
	f.mu.Unlock()
	if f.probeCh != nil {
		select {
		case f.probeCh <- accountID:
		default:
		}
	}
	return pool.ProbeResult{AccountID: accountID, OK: true}, nil
}

func (f *fakePoolScheduler) RunDueCheckins(_ context.Context, _ time.Time) {
	n := f.checkinCalls.Add(1)
	if f.panicOnCheckin.Load() && n == 1 {
		panic("boom in RunDueCheckins")
	}
}

func (f *fakePoolScheduler) CleanupExpiredCools(_ time.Time) int {
	n := f.cleanupCalls.Add(1)
	if f.panicOnCleanup.Load() && n == 1 {
		panic("boom in CleanupExpiredCools")
	}
	return 1
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", msg)
}

func newTestEnv(t *testing.T, now time.Time, poolOpts ...pool.Option) (*config.Manager, *store.Store, *pool.Manager) {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, "qoder2api.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	opts := append([]pool.Option{pool.WithClock(func() time.Time { return now })}, poolOpts...)
	pm := pool.New(cfg, st, opts...)
	t.Cleanup(pm.Close)
	return cfg, st, pm
}

func TestStartStopIdempotencyAndNilDeps(t *testing.T) {
	// Nil dependencies should not panic on Start/Stop.
	sNil := New(nil, nil, nil, nil)
	sNil.Stop() // Stop before Start
	sNil.Start()
	sNil.Start() // Idempotent Start
	sNil.Stop()
	sNil.Stop() // Idempotent Stop

	// Real scheduler start -> duplicate start -> stop -> duplicate stop -> restart -> stop.
	fp := &fakePoolScheduler{activeRegions: []string{upstream.RegionCN}}
	fc := &fakeCatalogRefresher{ch: make(chan []string, 8)}
	s := New(nil, nil, nil, nil,
		WithCatalogRefreshInterval(20*time.Millisecond),
		WithProbeTickInterval(20*time.Millisecond),
		WithCheckinTickInterval(20*time.Millisecond),
		WithMaintenanceInterval(20*time.Millisecond),
	)
	s.pool = fp
	s.catalog = fc

	s.Start()
	s.Start() // idempotent: should not launch duplicate startup refresh
	waitUntil(t, time.Second, func() bool { return fc.calls.Load() >= 2 }, "catalog ticks")

	s.Stop()
	s.Stop()

	countAfterStop := fc.calls.Load()
	time.Sleep(50 * time.Millisecond)
	if got := fc.calls.Load(); got != countAfterStop {
		t.Fatalf("catalog kept ticking after Stop: before=%d after=%d", countAfterStop, got)
	}

	// Restart after Stop should also work cleanly without WaitGroup reuse panic.
	s.Start()
	waitUntil(t, time.Second, func() bool { return fc.calls.Load() > countAfterStop }, "catalog tick after restart")
	s.Stop()
}

func TestCatalogRefreshStartupAndPeriodicForActiveRegions(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.Local)
	cfg, st, pm := newTestEnv(t, now)

	// Add one CN and one Global account so ActiveRegions returns ["cn", "global"].
	if _, err := pm.AddAccount(context.Background(), "pat-cn-1", "cn1", upstream.RegionCN); err != nil {
		t.Fatalf("AddAccount cn: %v", err)
	}
	if _, err := pm.AddAccount(context.Background(), "pat-gl-1", "gl1", upstream.RegionGlobal); err != nil {
		t.Fatalf("AddAccount gl: %v", err)
	}

	var mu sync.Mutex
	fetches := map[string]int{}
	var totalFetches atomic.Int32

	var clockMu sync.Mutex
	curTime := now
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	cat := upstream.NewCatalogManager(
		upstream.AccountFetcherFunc(func(region string) []*upstream.Client { return nil }),
		upstream.WithCatalogClock(clock),
		upstream.WithBackgroundInterval(5*time.Minute),
		upstream.WithCatalogFetchFunc(func(_ context.Context, region string) (map[string]interface{}, error) {
			mu.Lock()
			fetches[region]++
			mu.Unlock()
			totalFetches.Add(1)
			return map[string]interface{}{
				"models": []map[string]interface{}{
					{
						"key":          "qmodel_latest",
						"display_name": "Qwen4-Max",
						"enable":       true,
					},
				},
			}, nil
		}),
	)

	s := New(cfg, st, cat, pm,
		WithClock(clock),
		WithCatalogRefreshInterval(20*time.Millisecond),
		WithProbeTickInterval(time.Hour),
		WithCheckinTickInterval(time.Hour),
		WithMaintenanceInterval(time.Hour),
	)
	s.Start()
	defer s.Stop()

	// Startup refresh should fetch both regions immediately (1 each).
	waitUntil(t, time.Second, func() bool { return totalFetches.Load() >= 2 }, "startup catalog fetch")

	mu.Lock()
	cn1, gl1 := fetches[upstream.RegionCN], fetches[upstream.RegionGlobal]
	mu.Unlock()
	if cn1 != 1 || gl1 != 1 {
		t.Fatalf("expected 1 startup fetch per active region, got cn=%d global=%d", cn1, gl1)
	}

	// Advance clock past backgroundInterval (5m) so the next periodic tick fetches again.
	clockMu.Lock()
	curTime = curTime.Add(6 * time.Minute)
	clockMu.Unlock()

	waitUntil(t, time.Second, func() bool { return totalFetches.Load() >= 4 }, "periodic catalog fetch")

	mu.Lock()
	cn2, gl2 := fetches[upstream.RegionCN], fetches[upstream.RegionGlobal]
	mu.Unlock()
	if cn2 < 2 || gl2 < 2 {
		t.Fatalf("expected >=2 fetches per active region after periodic tick, got cn=%d global=%d", cn2, gl2)
	}
}

func TestCatalogRefreshSkipsWhenNoActiveRegions(t *testing.T) {
	fp := &fakePoolScheduler{activeRegions: nil}
	fc := &fakeCatalogRefresher{}
	s := New(nil, nil, nil, nil,
		WithCatalogRefreshInterval(10*time.Millisecond),
	)
	s.pool = fp
	s.catalog = fc

	s.Start()
	time.Sleep(40 * time.Millisecond)
	s.Stop()

	if fc.calls.Load() != 0 {
		t.Fatalf("expected 0 BackgroundRefresh calls when no active regions, got %d", fc.calls.Load())
	}
}

func TestProbeDynamicIntervalAndLiveConfigReload(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.Local)
	var probedMu sync.Mutex
	var probedOrder []string

	cfg, st, pm := newTestEnv(t, now,
		pool.WithProbeFunc(func(_ context.Context, cl *upstream.Client) (*upstream.AccountStatus, error) {
			probedMu.Lock()
			probedOrder = append(probedOrder, cl.ID())
			probedMu.Unlock()
			return &upstream.AccountStatus{
				Plan:      "Pro",
				UserQuota: &upstream.Quota{Total: 200, Remaining: 100},
			}, nil
		}),
	)

	// Default probe_interval_minutes = 60.
	accRecent, err := pm.AddAccount(context.Background(), "pat-recent", "recent", upstream.RegionCN)
	if err != nil {
		t.Fatalf("AddAccount recent: %v", err)
	}
	accOld, err := pm.AddAccount(context.Background(), "pat-old", "old", upstream.RegionCN)
	if err != nil {
		t.Fatalf("AddAccount old: %v", err)
	}

	// Set CheckedAt directly in store and reload pool:
	// accRecent checked 30m ago (not due at 60m, due at 10m)
	// accOld checked 70m ago (due immediately at 60m)
	a1, _ := st.GetAccount(accRecent.ID)
	a1.CheckedAt = now.Add(-30 * time.Minute).Unix()
	if err := st.SaveAccountState(a1); err != nil {
		t.Fatalf("SaveAccountState recent: %v", err)
	}
	a2, _ := st.GetAccount(accOld.ID)
	a2.CheckedAt = now.Add(-70 * time.Minute).Unix()
	if err := st.SaveAccountState(a2); err != nil {
		t.Fatalf("SaveAccountState old: %v", err)
	}
	pm.Load()

	s := New(cfg, st, nil, pm,
		WithClock(func() time.Time { return now }),
		WithProbeTickInterval(15*time.Millisecond),
		WithProbeStagger(0),
		WithCheckinTickInterval(time.Hour),
		WithMaintenanceInterval(time.Hour),
	)
	s.Start()
	defer s.Stop()

	// At 60m interval, only accOld should be probed.
	waitUntil(t, time.Second, func() bool {
		probedMu.Lock()
		defer probedMu.Unlock()
		return len(probedOrder) >= 1
	}, "initial due probe for old account")

	time.Sleep(40 * time.Millisecond)
	probedMu.Lock()
	if len(probedOrder) != 1 || probedOrder[0] != accOld.ID {
		probedMu.Unlock()
		t.Fatalf("expected only %s probed at 60m interval, got %v", accOld.ID, probedOrder)
	}
	probedMu.Unlock()

	// Live-update ProbeIntervalMinutes to 10 without restarting scheduler.
	if err := cfg.Update(func(c *config.Config) error {
		c.ProbeIntervalMinutes = 10
		return nil
	}); err != nil {
		t.Fatalf("cfg.Update: %v", err)
	}

	// Now accRecent (30m old >= 10m) becomes due and must be probed on the next tick.
	waitUntil(t, time.Second, func() bool {
		probedMu.Lock()
		defer probedMu.Unlock()
		for _, id := range probedOrder {
			if id == accRecent.ID {
				return true
			}
		}
		return false
	}, "live config reload probe for recent account")
}

func TestProbeStaggerStopsPromptlyOnCancel(t *testing.T) {
	fp := &fakePoolScheduler{
		dueAccounts: []string{"a1", "a2", "a3"},
		probeCh:     make(chan string, 4),
	}
	fc := &fakeConfigProvider{cfg: config.Defaults()}

	s := New(nil, nil, nil, nil,
		WithProbeTickInterval(10*time.Millisecond),
		WithProbeStagger(5*time.Second),
	)
	s.cfg = fc
	s.pool = fp

	s.Start()
	// Wait until first account is probed and scheduler enters the 5s stagger sleep.
	select {
	case id := <-fp.probeCh:
		if id != "a1" {
			t.Fatalf("expected first probe to be a1, got %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first probe")
	}

	startStop := time.Now()
	s.Stop()
	elapsed := time.Since(startStop)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("Stop() took too long (%v) during probe stagger", elapsed)
	}

	fp.mu.Lock()
	probed := append([]string(nil), fp.probed...)
	manual := append([]bool(nil), fp.probedManual...)
	fp.mu.Unlock()

	if len(probed) != 1 || probed[0] != "a1" || manual[0] {
		t.Fatalf("expected only [a1] with manual=false, got probed=%v manual=%v", probed, manual)
	}
}

func TestClampProbeIntervalMinutes(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{
		{0, config.DefaultProbeIntervalMinutes},
		{-10, config.DefaultProbeIntervalMinutes},
		{1, config.MinProbeIntervalMinutes},
		{9, config.MinProbeIntervalMinutes},
		{10, 10},
		{60, 60},
		{1440, 1440},
		{5000, config.MaxProbeIntervalMinutes},
	}
	for _, tc := range cases {
		if got := clampProbeIntervalMinutes(tc.in); got != tc.want {
			t.Errorf("clampProbeIntervalMinutes(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestCheckinAndMaintenanceTicks(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 20, 0, 0, time.Local)
	var checkinCount atomic.Int32

	cfg, st, pm := newTestEnv(t, now,
		pool.WithCheckinFunc(func(_ context.Context, _ *upstream.Client) (upstream.CheckinResult, error) {
			checkinCount.Add(1)
			return upstream.CheckinResult{Status: "success", Message: "ok"}, nil
		}),
	)
	if err := cfg.Update(func(c *config.Config) error {
		c.LogRetentionDays = 7
		c.LogMaxEntries = 100
		return nil
	}); err != nil {
		t.Fatalf("cfg.Update: %v", err)
	}

	acc, err := pm.AddAccount(context.Background(), "pat-checkin", "checkin", upstream.RegionCN)
	if err != nil {
		t.Fatalf("AddAccount: %v", err)
	}
	if err := pm.UpdateCheckinSetting(acc.ID, true, "10:15"); err != nil {
		t.Fatalf("UpdateCheckinSetting: %v", err)
	}

	// Seed one expired cooldown and one active cooldown.
	pm.NoteError(acc.ID, "", "qwen4-max", upstream.ClassifiedError{
		Kind:       upstream.ErrKindModelRate,
		RetryAfter: 10 * time.Second,
	})
	// Save an already-expired cooldown directly and reload pool.
	if err := st.SavePoolCool(&store.PoolCool{
		AccountID: acc.ID,
		Model:     "expired-model",
		Until:     now.Add(-time.Minute).Unix(),
		Code:      "429",
		Reason:    "rate",
		Hits:      1,
	}); err != nil {
		t.Fatalf("SavePoolCool expired: %v", err)
	}
	pm.Load()

	// Seed 105 logs + 2 stale logs older than 7 days so PruneLogs must trim.
	for i := 0; i < 105; i++ {
		if err := st.InsertLog(&store.RequestLog{
			AccountID:  acc.ID,
			Region:     upstream.RegionCN,
			Model:      "qwen4-max",
			StatusCode: 200,
			CreatedAt:  now.Unix(),
		}); err != nil {
			t.Fatalf("InsertLog %d: %v", i, err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := st.InsertLog(&store.RequestLog{
			AccountID:  acc.ID,
			Region:     upstream.RegionCN,
			Model:      "qwen4-max",
			StatusCode: 200,
			CreatedAt:  now.Add(-10 * 24 * time.Hour).Unix(),
		}); err != nil {
			t.Fatalf("InsertLog old %d: %v", i, err)
		}
	}

	s := New(cfg, st, nil, pm,
		WithClock(func() time.Time { return now }),
		WithProbeTickInterval(time.Hour),
		WithCheckinTickInterval(15*time.Millisecond),
		WithMaintenanceInterval(15*time.Millisecond),
	)
	s.Start()
	defer s.Stop()

	// Checkin should run once and record "success".
	waitUntil(t, time.Second, func() bool { return checkinCount.Load() >= 1 }, "scheduled checkin")
	waitUntil(t, time.Second, func() bool {
		a, err := st.GetAccount(acc.ID)
		return err == nil && a.LastCheckinStatus == "success"
	}, "checkin persisted")

	// Maintenance should remove expired cooldown while preserving unexpired one,
	// and prune request_logs down to LogMaxEntries (100).
	waitUntil(t, time.Second, func() bool {
		cools, err := st.LoadPoolCools(0)
		if err != nil {
			return false
		}
		for _, c := range cools {
			if c.Model == "expired-model" {
				return false
			}
		}
		logs, err := st.QueryLogs(store.LogFilter{Page: 1, PageSize: 10})
		return err == nil && logs.Total == 100 && len(cools) == 1 && cools[0].Model == "qwen4-max"
	}, "maintenance cleanup and log pruning")
}

func TestPanicRecoveryKeepsLoopsAlive(t *testing.T) {
	fc := &fakeCatalogRefresher{}
	fc.panicOnce.Store(true)

	fp := &fakePoolScheduler{
		activeRegions: []string{upstream.RegionCN},
		dueAccounts:   []string{"a1"},
	}
	fp.panicOnProbe.Store(true)
	fp.panicOnCheckin.Store(true)
	fp.panicOnCleanup.Store(true)

	fl := &fakeLogPruner{}
	fl.panic.Store(true)

	cfg := &fakeConfigProvider{cfg: config.Defaults()}

	s := New(nil, nil, nil, nil,
		WithCatalogRefreshInterval(10*time.Millisecond),
		WithProbeTickInterval(10*time.Millisecond),
		WithProbeStagger(0),
		WithCheckinTickInterval(10*time.Millisecond),
		WithMaintenanceInterval(10*time.Millisecond),
	)
	s.cfg = cfg
	s.st = fl
	s.catalog = fc
	s.pool = fp

	s.Start()
	defer s.Stop()

	waitUntil(t, 2*time.Second, func() bool {
		return fc.calls.Load() >= 2 &&
			fp.probeCallsCount.Load() >= 2 &&
			fp.checkinCalls.Load() >= 2 &&
			fp.cleanupCalls.Load() >= 2 &&
			fl.calls.Load() >= 2
	}, "all four scheduler loops to recover from panics and keep ticking")
}
