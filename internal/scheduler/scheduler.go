// Package scheduler coordinates background maintenance loops for Qoder-2API-Go:
// dynamic model catalog refresh, staggered account quota probing, daily
// automatic check-in, and expired cooldown / request log cleanup.
package scheduler

import (
	"context"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"qoder2api/internal/config"
	"qoder2api/internal/pool"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

const (
	defaultCatalogRefreshInterval = 10 * time.Minute
	defaultCatalogStartupDelay    = 0
	defaultProbeTickInterval      = 1 * time.Minute
	defaultProbeStagger           = 1500 * time.Millisecond
	defaultProbeTimeout           = 60 * time.Second
	defaultCheckinTickInterval    = 1 * time.Minute
	defaultMaintenanceInterval    = 10 * time.Minute
)

type configProvider interface {
	Get() config.Config
}

type logPruner interface {
	PruneLogs(retentionDays, maxEntries int) (int64, error)
}

type catalogRefresher interface {
	BackgroundRefresh(ctx context.Context, activeRegions []string)
}

type poolScheduler interface {
	ActiveRegions() []string
	DueProbeAccounts(now time.Time, interval time.Duration) []string
	ProbeAccount(ctx context.Context, accountID string, manual bool) (pool.ProbeResult, error)
	RunDueCheckins(ctx context.Context, now time.Time)
	CleanupExpiredCools(now time.Time) int
}

// Option configures optional Scheduler intervals, timeouts, and clock hooks.
type Option func(*Scheduler)

// WithClock overrides time.Now inside Scheduler (intended for unit tests).
func WithClock(now func() time.Time) Option {
	return func(s *Scheduler) {
		if now != nil {
			s.nowFn = now
		}
	}
}

// WithCatalogRefreshInterval sets the periodic model catalog refresh interval (default 10m).
func WithCatalogRefreshInterval(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.catalogRefreshInterval = d
		}
	}
}

// WithCatalogStartupDelay sets the delay before the initial startup catalog refresh (default 0).
func WithCatalogStartupDelay(d time.Duration) Option {
	return func(s *Scheduler) {
		if d >= 0 {
			s.catalogStartupDelay = d
		}
	}
}

// WithProbeTickInterval sets how often the probe loop checks for due accounts (default 1m).
func WithProbeTickInterval(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.probeTickInterval = d
		}
	}
}

// WithProbeStagger sets the delay between sequential account probes in one tick (default 1.5s).
func WithProbeStagger(d time.Duration) Option {
	return func(s *Scheduler) {
		if d >= 0 {
			s.probeStagger = d
		}
	}
}

// WithProbeTimeout sets the per-account probe timeout (default 60s).
func WithProbeTimeout(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.probeTimeout = d
		}
	}
}

// WithCheckinTickInterval sets how often the daily check-in loop runs (default 1m).
func WithCheckinTickInterval(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.checkinTickInterval = d
		}
	}
}

// WithMaintenanceInterval sets how often cooldown cleanup and log pruning run (default 10m).
func WithMaintenanceInterval(d time.Duration) Option {
	return func(s *Scheduler) {
		if d > 0 {
			s.maintenanceInterval = d
		}
	}
}

// Scheduler runs Qoder-2API-Go's coordinated background workers and guarantees
// clean goroutine shutdown via Stop() before pool/store teardown.
type Scheduler struct {
	cfg     configProvider
	st      logPruner
	catalog catalogRefresher
	pool    poolScheduler

	catalogRefreshInterval time.Duration
	catalogStartupDelay    time.Duration
	probeTickInterval      time.Duration
	probeStagger           time.Duration
	probeTimeout           time.Duration
	checkinTickInterval    time.Duration
	maintenanceInterval    time.Duration

	nowFn func() time.Time

	mu       sync.Mutex
	running  bool
	cancel   context.CancelFunc
	done     chan struct{}
	stopping chan struct{}
	wg       sync.WaitGroup
}

// New constructs a Scheduler with concrete dependencies and optional hooks.
// Call Start() to begin background execution and Stop() to shut down cleanly.
func New(
	cfg *config.Manager,
	st *store.Store,
	catalog *upstream.CatalogManager,
	p *pool.Manager,
	opts ...Option,
) *Scheduler {
	s := &Scheduler{
		catalogRefreshInterval: defaultCatalogRefreshInterval,
		catalogStartupDelay:    defaultCatalogStartupDelay,
		probeTickInterval:      defaultProbeTickInterval,
		probeStagger:           defaultProbeStagger,
		probeTimeout:           defaultProbeTimeout,
		checkinTickInterval:    defaultCheckinTickInterval,
		maintenanceInterval:    defaultMaintenanceInterval,
		nowFn:                  time.Now,
	}
	if cfg != nil {
		s.cfg = cfg
	}
	if st != nil {
		s.st = st
	}
	if catalog != nil {
		s.catalog = catalog
	}
	if p != nil {
		s.pool = p
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Start launches the scheduler background goroutines. It is idempotent while
// running and waits for any in-progress Stop() before starting a fresh cycle.
func (s *Scheduler) Start() {
	for {
		s.mu.Lock()
		if s.running {
			s.mu.Unlock()
			return
		}
		if s.stopping != nil {
			stopping := s.stopping
			s.mu.Unlock()
			<-stopping
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		s.done = make(chan struct{})
		s.running = true
		s.startWorkersLocked(ctx)
		s.mu.Unlock()
		return
	}
}

// Stop cancels all background workers and blocks until every goroutine has
// exited. Calling Stop before Start or calling Stop multiple times is safe.
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.running {
		stopping := s.stopping
		s.mu.Unlock()
		if stopping != nil {
			<-stopping
		}
		return
	}
	cancel := s.cancel
	done := s.done
	s.cancel = nil
	s.running = false
	s.stopping = done
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.wg.Wait()

	s.mu.Lock()
	if s.stopping == done {
		s.stopping = nil
	}
	s.mu.Unlock()
	close(done)
}

func (s *Scheduler) startWorkersLocked(ctx context.Context) {
	if s.catalog != nil && s.pool != nil {
		s.wg.Add(1)
		go s.runCatalogLoop(ctx)
	}
	if s.pool != nil {
		s.wg.Add(1)
		go s.runProbeLoop(ctx)

		s.wg.Add(1)
		go s.runCheckinLoop(ctx)
	}
	if s.pool != nil || s.st != nil {
		s.wg.Add(1)
		go s.runMaintenanceLoop(ctx)
	}
}

func (s *Scheduler) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *Scheduler) runCatalogLoop(ctx context.Context) {
	defer s.wg.Done()

	if s.catalogStartupDelay > 0 {
		if !sleepContext(ctx, s.catalogStartupDelay) {
			return
		}
	}
	s.safely("catalog", func() { s.runCatalogTick(ctx) })

	ticker := time.NewTicker(s.catalogRefreshInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.safely("catalog", func() { s.runCatalogTick(ctx) })
		}
	}
}

func (s *Scheduler) runCatalogTick(ctx context.Context) {
	if ctx.Err() != nil || s.catalog == nil || s.pool == nil {
		return
	}
	regions := s.pool.ActiveRegions()
	if len(regions) == 0 {
		return
	}
	s.catalog.BackgroundRefresh(ctx, regions)
}

func (s *Scheduler) runProbeLoop(ctx context.Context) {
	defer s.wg.Done()

	ticker := time.NewTicker(s.probeTickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.safely("probe", func() { s.runProbeTick(ctx) })
		}
	}
}

func (s *Scheduler) runProbeTick(ctx context.Context) {
	if ctx.Err() != nil || s.pool == nil {
		return
	}
	intervalMin := s.probeIntervalMinutes()
	due := s.pool.DueProbeAccounts(s.now(), time.Duration(intervalMin)*time.Minute)
	for i, id := range due {
		if ctx.Err() != nil {
			return
		}
		if i > 0 && s.probeStagger > 0 {
			if !sleepContext(ctx, s.probeStagger) {
				return
			}
		}

		probeCtx := ctx
		var cancel context.CancelFunc
		if s.probeTimeout > 0 {
			probeCtx, cancel = context.WithTimeout(ctx, s.probeTimeout)
		}
		res, err := s.pool.ProbeAccount(probeCtx, id, false)
		if cancel != nil {
			cancel()
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("scheduler: account probe failed", "account_id", id, "error", err)
			continue
		}
		if !res.OK && !res.Skipped {
			slog.Info("scheduler: account probe completed",
				"account_id", id,
				"ok", res.OK,
				"disabled", res.Disabled,
				"reason", res.Reason,
				"msg", res.Msg,
			)
		}
	}
}

func (s *Scheduler) probeIntervalMinutes() int {
	if s.cfg == nil {
		return config.DefaultProbeIntervalMinutes
	}
	return clampProbeIntervalMinutes(s.cfg.Get().ProbeIntervalMinutes)
}

func clampProbeIntervalMinutes(n int) int {
	if n <= 0 {
		return config.DefaultProbeIntervalMinutes
	}
	if n < config.MinProbeIntervalMinutes {
		return config.MinProbeIntervalMinutes
	}
	if n > config.MaxProbeIntervalMinutes {
		return config.MaxProbeIntervalMinutes
	}
	return n
}

func (s *Scheduler) runCheckinLoop(ctx context.Context) {
	defer s.wg.Done()

	ticker := time.NewTicker(s.checkinTickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.safely("checkin", func() { s.runCheckinTick(ctx) })
		}
	}
}

func (s *Scheduler) runCheckinTick(ctx context.Context) {
	if ctx.Err() != nil || s.pool == nil {
		return
	}
	s.pool.RunDueCheckins(ctx, s.now())
}

func (s *Scheduler) runMaintenanceLoop(ctx context.Context) {
	defer s.wg.Done()

	ticker := time.NewTicker(s.maintenanceInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.safely("maintenance", func() { s.runMaintenanceTick(ctx) })
		}
	}
}

func (s *Scheduler) runMaintenanceTick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if s.pool != nil {
		if removed := s.pool.CleanupExpiredCools(s.now()); removed > 0 {
			slog.Debug("scheduler: cleaned expired pool cooldowns", "removed", removed)
		}
	}
	if s.st != nil {
		retentionDays := config.DefaultLogRetentionDays
		maxEntries := config.DefaultLogMaxEntries
		if s.cfg != nil {
			c := s.cfg.Get()
			retentionDays = c.LogRetentionDays
			maxEntries = c.LogMaxEntries
		}
		deleted, err := s.st.PruneLogs(retentionDays, maxEntries)
		if err != nil {
			slog.Warn("scheduler: prune logs failed", "error", err)
		} else if deleted > 0 {
			slog.Debug("scheduler: pruned request logs", "deleted", deleted)
		}
	}
}

func (s *Scheduler) safely(job string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("scheduler: job panicked",
				"job", job,
				"panic", r,
				"stack", string(debug.Stack()),
			)
		}
	}()
	fn()
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
