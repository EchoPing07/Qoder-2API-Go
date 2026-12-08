package pool

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qoder2api/internal/config"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

const (
	defaultQuotaFirstCool = 60 * time.Second
	defaultBusyCool       = 15 * time.Second
	defaultModelRateCool  = 60 * time.Second
	persistQueueSize      = 512
)

// Sentinel errors returned by Manager operations.
var (
	ErrNoAccount         = store.ErrAccountNotFound
	ErrProbeTooFrequent  = errors.New("探测过于频繁，请稍后再试")
	ErrCheckinInProgress = errors.New("该账号正在签到中，请稍候")
)

// Option configures optional Manager hooks (primarily for unit tests).
type Option func(*Manager)

// WithClock overrides time.Now inside Manager and Router.
func WithClock(now func() time.Time) Option {
	return func(m *Manager) {
		if now != nil {
			m.nowFn = now
		}
	}
}

// WithProbeFunc overrides upstream account status probing.
func WithProbeFunc(fn func(ctx context.Context, client *upstream.Client) (*upstream.AccountStatus, error)) Option {
	return func(m *Manager) {
		m.probeFn = fn
	}
}

// WithCheckinFunc overrides upstream daily check-in execution.
func WithCheckinFunc(fn func(ctx context.Context, client *upstream.Client) (upstream.CheckinResult, error)) Option {
	return func(m *Manager) {
		m.checkinFn = fn
	}
}

// WithRouterMaxSize overrides the sticky session table capacity (default 10000).
func WithRouterMaxSize(n int) Option {
	return func(m *Manager) {
		if n > 0 {
			m.routerMaxSize = n
		}
	}
}

// ResolveResult is the outcome of Manager.Resolve.
type ResolveResult struct {
	AccountID   string
	Client      *upstream.Client
	AccountNote string
	StickyHit   bool
	Overflowed  bool
}

type persistOp struct {
	seq     int64
	account *store.Account
	cool    *store.PoolCool
	delCool bool
}

// Manager coordinates Qoder's dual-region account pool, orthogonal 3D state,
// sticky session routing with D16 concurrency overflow, passive credit
// deduction, asynchronous SQLite persistence, probing, and daily check-in.
//
// Lock ordering invariant (§6.4):
//
//	cfg.Get() -> Manager.mu -> Router.mu (never reversed; Router never calls Manager).
//	Network calls and synchronous SQLite writes are NEVER executed while holding Manager.mu.
type Manager struct {
	cfg *config.Manager
	st  *store.Store

	mu       sync.RWMutex
	accounts map[string]*AccountState
	clients  map[string]*upstream.Client
	members  []string
	cools    map[string]map[string]store.PoolCool
	router   *Router

	inflights sync.Map // accountID -> *atomic.Int64

	persistMu     sync.RWMutex
	persistClosed bool
	persistCh     chan persistOp
	persistDone   chan struct{}
	persistOnce   sync.Once
	closeOnce     sync.Once

	ctx    context.Context
	cancel context.CancelFunc

	probeLimit     sync.Map // accountID -> time.Time
	checkinMu      sync.Mutex
	checkinRunning map[string]bool

	nowFn         func() time.Time
	probeFn       func(ctx context.Context, client *upstream.Client) (*upstream.AccountStatus, error)
	checkinFn     func(ctx context.Context, client *upstream.Client) (upstream.CheckinResult, error)
	routerMaxSize int
}

// New constructs a Manager, loads accounts and non-expired cooldowns from st,
// and starts the buffered async persistence worker.
func New(cfg *config.Manager, st *store.Store, opts ...Option) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:            cfg,
		st:             st,
		accounts:       make(map[string]*AccountState, 8),
		clients:        make(map[string]*upstream.Client, 8),
		cools:          make(map[string]map[string]store.PoolCool, 8),
		persistCh:      make(chan persistOp, persistQueueSize),
		persistDone:    make(chan struct{}),
		ctx:            ctx,
		cancel:         cancel,
		checkinRunning: make(map[string]bool),
		nowFn:          time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	m.router = NewRouter(m.routerMaxSize, func() time.Duration {
		if m.cfg == nil {
			return time.Duration(config.DefaultPoolSessionTTLMinutes) * time.Minute
		}
		return time.Duration(m.cfg.Get().PoolSessionTTLMinutes) * time.Minute
	})
	m.router.nowFn = m.nowFn

	m.Load()
	m.startPersister()
	return m
}

func (m *Manager) now() time.Time {
	if m != nil && m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// Enabled reports whether the pool manager is initialized.
func (m *Manager) Enabled() bool {
	return m != nil
}

// Strategy returns the hot-reloaded pool scheduling strategy.
func (m *Manager) Strategy() string {
	if m == nil || m.cfg == nil {
		return config.DefaultPoolStrategy
	}
	return m.cfg.Get().PoolStrategy
}

// MaxRetry returns the configured account failover retry budget (0..5).
func (m *Manager) MaxRetry() int {
	if m == nil || m.cfg == nil {
		return 0
	}
	n := m.cfg.Get().PoolMaxRetry
	if n < 0 {
		return 0
	}
	if n > config.MaxPoolMaxRetry {
		return config.MaxPoolMaxRetry
	}
	return n
}

// Load reloads accounts and active model cooldowns from Store.
func (m *Manager) Load() {
	var maxConc int
	if m.cfg != nil {
		maxConc = m.cfg.Get().MaxConcurrency
	} else {
		maxConc = config.DefaultMaxConcurrency
	}
	nowUnix := m.now().Unix()

	accounts, err := m.st.ListAccounts()
	if err != nil {
		slog.Error("pool: load accounts failed", "error", err)
	}
	cools, err := m.st.LoadPoolCools(nowUnix)
	if err != nil {
		slog.Error("pool: load cooldowns failed", "error", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	oldObs := make(map[string]AccountState, len(m.accounts))
	for id, st := range m.accounts {
		if st != nil {
			oldObs[id] = *st
		}
	}
	oldClients := m.clients

	m.accounts = make(map[string]*AccountState, len(accounts))
	m.clients = make(map[string]*upstream.Client, len(accounts))
	m.members = make([]string, 0, len(accounts))
	for _, a := range accounts {
		st := accountStateFromStore(a)
		prev, hasPrev := oldObs[a.ID]
		if hasPrev {
			st.SuccessCount = prev.SuccessCount
			st.ErrorCount = prev.ErrorCount
			st.LastUsedAt = prev.LastUsedAt
		}
		var client *upstream.Client
		if prevClient, ok := oldClients[a.ID]; ok && prevClient != nil && hasPrev && prev.PAT == st.PAT && prev.Region == st.Region {
			client = prevClient
			client.SetLabel(accountLabel(st.ID, st.Note, st.Region))
		} else {
			client = m.newClientForAccount(st, maxConc)
		}
		m.accounts[st.ID] = st
		m.clients[st.ID] = client
		m.members = append(m.members, st.ID)
	}

	m.cools = make(map[string]map[string]store.PoolCool, len(cools))
	for _, c := range cools {
		if m.accounts[c.AccountID] == nil {
			continue
		}
		normModel := strings.ToLower(strings.TrimSpace(c.Model))
		if normModel == "" {
			continue
		}
		c.Model = normModel
		if m.cools[c.AccountID] == nil {
			m.cools[c.AccountID] = make(map[string]store.PoolCool, 2)
		}
		m.cools[c.AccountID][normModel] = c
	}
}

func (m *Manager) newClientForAccount(st *AccountState, maxConc int) *upstream.Client {
	opts := []upstream.ClientOption{
		upstream.WithAccountID(st.ID),
		upstream.WithLabel(accountLabel(st.ID, st.Note, st.Region)),
	}
	if maxConc >= 1 && maxConc <= config.MaxMaxConcurrency {
		opts = append(opts, upstream.WithMaxConcurrency(maxConc))
	}
	return upstream.NewClient(st.PAT, upstream.RegionByName(st.Region), opts...)
}

// Members returns an ordered copy of all account IDs in the pool.
func (m *Manager) Members() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, len(m.members))
	copy(out, m.members)
	return out
}

// ActiveRegions returns the canonical regions ("cn", "global") that currently
// have at least one configured account in the pool.
func (m *Manager) ActiveRegions() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var hasCN, hasGlobal bool
	for _, id := range m.members {
		st := m.accounts[id]
		if st == nil {
			continue
		}
		if st.Region == upstream.RegionGlobal {
			hasGlobal = true
		} else {
			hasCN = true
		}
	}
	var out []string
	if hasCN {
		out = append(out, upstream.RegionCN)
	}
	if hasGlobal {
		out = append(out, upstream.RegionGlobal)
	}
	return out
}

// HasRegionAccounts reports whether at least one account is configured for region.
func (m *Manager) HasRegionAccounts(region string) bool {
	target := upstream.NormalizeRegion(region)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, id := range m.members {
		if st := m.accounts[id]; st != nil && st.Region == target {
			return true
		}
	}
	return false
}

// HasAvailableRegionAccounts reports whether at least one account in region is
// currently account-level available (!ManualDisabled && AutoDisabled == "").
func (m *Manager) HasAvailableRegionAccounts(region string) bool {
	target := upstream.NormalizeRegion(region)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, id := range m.members {
		if st := m.accounts[id]; st != nil && st.Region == target && st.Available() {
			return true
		}
	}
	return false
}

// ClientsForRegion returns available upstream Clients belonging strictly to region.
// Matches upstream.AccountFetcherFunc so CatalogManager can fetch catalogs per region.
func (m *Manager) ClientsForRegion(region string) []*upstream.Client {
	target := upstream.NormalizeRegion(region)
	m.mu.RLock()
	defer m.mu.RUnlock()

	var primary, secondary []*upstream.Client
	for _, id := range m.members {
		st := m.accounts[id]
		if st == nil || st.Region != target || !st.Available() {
			continue
		}
		c := m.clients[id]
		if c == nil {
			continue
		}
		if !st.Quota.IsExceeded {
			primary = append(primary, c)
		} else {
			secondary = append(secondary, c)
		}
	}
	if len(secondary) == 0 {
		return primary
	}
	out := make([]*upstream.Client, 0, len(primary)+len(secondary))
	out = append(out, primary...)
	out = append(out, secondary...)
	return out
}

// AvailableClients implements upstream.AccountFetcher by delegating to ClientsForRegion.
func (m *Manager) AvailableClients(region string) []*upstream.Client {
	return m.ClientsForRegion(region)
}

// ClientForAccount returns the upstream Client for accountID if present.
func (m *Manager) ClientForAccount(accountID string) (*upstream.Client, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.clients[accountID]
	return c, ok && c != nil
}

// Available returns the IDs of all accounts eligible for (region, externalModel) at now.
func (m *Manager) Available(region, externalModel string) []string {
	target := upstream.NormalizeRegion(region)
	normModel := strings.ToLower(strings.TrimSpace(externalModel))
	nowUnix := m.now().Unix()

	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.members))
	for _, id := range m.members {
		if m.usableLocked(id, target, normModel, nowUnix) {
			out = append(out, id)
		}
	}
	return out
}

func (m *Manager) usableLocked(id, targetRegion, normModel string, nowUnix int64) bool {
	st := m.accounts[id]
	if st == nil || st.Region != targetRegion || !st.Available() {
		return false
	}
	if normModel != "" {
		if c, ok := m.cools[id][normModel]; ok && c.Until > nowUnix {
			return false
		}
	}
	return true
}

func (m *Manager) inflightCounter(accountID string) *atomic.Int64 {
	if v, ok := m.inflights.Load(accountID); ok {
		return v.(*atomic.Int64)
	}
	c := &atomic.Int64{}
	actual, _ := m.inflights.LoadOrStore(accountID, c)
	return actual.(*atomic.Int64)
}

// AcquireInflight increments the in-flight request count for accountID.
func (m *Manager) AcquireInflight(accountID string) {
	if m == nil || accountID == "" {
		return
	}
	m.inflightCounter(accountID).Add(1)
}

// ReleaseInflight decrements the in-flight request count for accountID, clamped at 0.
func (m *Manager) ReleaseInflight(accountID string) {
	if m == nil || accountID == "" {
		return
	}
	v, ok := m.inflights.Load(accountID)
	if !ok {
		return
	}
	c := v.(*atomic.Int64)
	for {
		cur := c.Load()
		if cur <= 0 {
			return
		}
		if c.CompareAndSwap(cur, cur-1) {
			return
		}
	}
}

// Inflight returns the current in-flight request count for accountID.
func (m *Manager) Inflight(accountID string) int64 {
	if m == nil || accountID == "" {
		return 0
	}
	v, ok := m.inflights.Load(accountID)
	if !ok {
		return 0
	}
	return v.(*atomic.Int64).Load()
}

// Resolve selects an eligible account in target region for (sessionKey, externalModel),
// excluding any account in tried, respecting strict region isolation, sticky
// affinity, D16 concurrency overflow, and the configured scheduling strategy.
func (m *Manager) Resolve(region, sessionKey, externalModel string, tried map[string]bool) (ResolveResult, bool) {
	targetRegion := upstream.NormalizeRegion(region)
	normModel := strings.ToLower(strings.TrimSpace(externalModel))

	var strategy string
	var cfgMaxConc int
	if m.cfg != nil {
		cfg := m.cfg.Get()
		strategy = cfg.PoolStrategy
		cfgMaxConc = cfg.MaxConcurrency
	} else {
		strategy = config.DefaultPoolStrategy
		cfgMaxConc = config.DefaultMaxConcurrency
	}
	nowUnix := m.now().Unix()

	m.mu.RLock()
	cands := make([]CandidateInfo, 0, len(m.members))
	clientsByID := make(map[string]*upstream.Client, len(m.members))
	notesByID := make(map[string]string, len(m.members))
	for _, id := range m.members {
		if tried[id] || !m.usableLocked(id, targetRegion, normModel, nowUnix) {
			continue
		}
		st := m.accounts[id]
		client := m.clients[id]
		capVal := int64(cfgMaxConc)
		if client != nil && client.Capacity() > 0 {
			capVal = int64(client.Capacity())
			if cfgMaxConc > 0 && int64(cfgMaxConc) < capVal {
				capVal = int64(cfgMaxConc)
			}
		}
		if capVal <= 0 {
			capVal = 1
		}
		cands = append(cands, CandidateInfo{
			AccountID:      id,
			TotalRemaining: st.Quota.TotalRemaining,
			UserRemaining:  st.Quota.UserRemaining,
			NextResetAtMs:  st.Quota.NextResetAtMs,
			CheckedAt:      st.Quota.CheckedAt,
			Inflight:       m.Inflight(id),
			Capacity:       capVal,
		})
		clientsByID[id] = client
		notesByID[id] = st.Note
	}
	m.mu.RUnlock()

	if len(cands) == 0 {
		return ResolveResult{}, false
	}

	rr := m.router.ResolveWithStrategy(sessionKey, normModel, cands, strategy)
	if rr.AccountID == "" {
		return ResolveResult{}, false
	}
	return ResolveResult{
		AccountID:   rr.AccountID,
		Client:      clientsByID[rr.AccountID],
		AccountNote: notesByID[rr.AccountID],
		StickyHit:   rr.StickyHit,
		Overflowed:  rr.Overflowed,
	}, true
}

// NoteSuccess records a successful request for accountID, resets QuotaFailStreak,
// clears any active cooldown on (accountID, externalModel), conditionally binds
// the session (skipping overwrite when overflowed so the original sticky binding
// is preserved per D16), and passively deducts billable credits in memory.
func (m *Manager) NoteSuccess(accountID, sessionKey, externalModel string, overflowed bool, credits float64, billable bool) {
	normModel := strings.ToLower(strings.TrimSpace(externalModel))
	nowUnix := m.now().Unix()

	m.mu.Lock()
	st := m.accounts[accountID]
	var (
		hadCool     bool
		persistAcct *store.Account
		acctSeq     int64
	)
	if st != nil {
		st.SuccessCount++
		st.LastUsedAt = nowUnix
		st.QuotaFailStreak = 0
		if billable && credits > 0 {
			st.Quota.TotalRemaining = math.Max(0, st.Quota.TotalRemaining-credits)
			if st.Quota.UserRemaining > 0 {
				st.Quota.UserRemaining = math.Max(0, st.Quota.UserRemaining-credits)
			}
		}
		if st.AutoDisabled != "" {
			persistAcct = st.toStoreAccount()
			acctSeq = m.st.NextSeq()
		}
	}
	if normModel != "" {
		if set, ok := m.cools[accountID]; ok {
			if _, ok := set[normModel]; ok {
				delete(set, normModel)
				hadCool = true
			}
			if len(set) == 0 {
				delete(m.cools, accountID)
			}
		}
	}
	m.mu.Unlock()

	if hadCool {
		m.enqueuePersist(persistOp{
			delCool: true,
			cool:    &store.PoolCool{AccountID: accountID, Model: normModel},
		})
	}
	if persistAcct != nil {
		m.enqueuePersist(persistOp{
			seq:     acctSeq,
			account: persistAcct,
		})
	}

	if sessionKey != "" && normModel != "" && accountID != "" {
		if overflowed {
			m.router.BindIfAbsent(sessionKey, normModel, accountID)
		} else {
			m.router.Bind(sessionKey, normModel, accountID)
		}
	}
}

// NoteError records an upstream error using classified.EffectivePenaltyKind()
// so mid-stream errors still penalize and unbind sessions even though the stream
// cannot be retried (§5, §6.1, D11).
func (m *Manager) NoteError(accountID, sessionKey, externalModel string, classified upstream.ClassifiedError) {
	normModel := strings.ToLower(strings.TrimSpace(externalModel))
	kind := classified.EffectivePenaltyKind()

	if !kind.Punishes() {
		m.mu.Lock()
		if st := m.accounts[accountID]; st != nil {
			st.ErrorCount++
			st.LastUsedAt = m.now().Unix()
		}
		m.mu.Unlock()
		return
	}

	var coolMax time.Duration
	if m.cfg != nil {
		coolMax = time.Duration(m.cfg.Get().PoolCoolMaxMinutes) * time.Minute
	} else {
		coolMax = time.Duration(config.DefaultPoolCoolMaxMinutes) * time.Minute
	}

	now := m.now()
	nowUnix := now.Unix()

	m.mu.Lock()
	st := m.accounts[accountID]
	if st == nil {
		m.mu.Unlock()
		return
	}
	st.ErrorCount++
	st.LastUsedAt = nowUnix

	var (
		persistCool *store.PoolCool
		persistAcct *store.Account
		acctSeq     int64
		disabledNow string
		dropModel   string
	)

	switch kind {
	case upstream.ErrKindCredential:
		if st.AutoDisabled == "" {
			st.AutoDisabled = store.AutoDisabledCredential
			st.AutoDisabledAt = nowUnix
			st.AutoDisabledMsg = truncRunes(nonEmpty(classified.Message, "凭证已失效且刷新失败"), 200)
			disabledNow = store.AutoDisabledCredential
		}

	case upstream.ErrKindQuotaExhausted:
		st.QuotaFailStreak++
		if st.QuotaFailStreak >= 2 {
			if st.AutoDisabled != store.AutoDisabledQuota {
				st.AutoDisabled = store.AutoDisabledQuota
				st.AutoDisabledAt = nowUnix
				st.AutoDisabledMsg = truncRunes(nonEmpty(classified.Message, "额度已耗尽"), 200)
			}
			disabledNow = store.AutoDisabledQuota
		} else if st.QuotaFailStreak == 1 && st.AutoDisabled == "" && normModel != "" {
			dur := defaultQuotaFirstCool
			if coolMax > 0 && dur > coolMax {
				dur = coolMax
			}
			until := now.Add(dur).Unix()
			row := m.upsertCoolLocked(accountID, normModel, until, 0, "402", nonEmpty(classified.Message, "额度不足短冷却"), nowUnix)
			persistCool = &row
			dropModel = normModel
		}

	case upstream.ErrKindBusy:
		if normModel != "" {
			dur := classified.RetryAfter
			if dur <= 0 {
				dur = defaultBusyCool
			}
			if coolMax > 0 && dur > coolMax {
				dur = coolMax
			}
			until := now.Add(dur).Unix()
			var resetAt int64
			if classified.RetryAfter > 0 {
				resetAt = now.Add(classified.RetryAfter).Unix()
			}
			row := m.upsertCoolLocked(accountID, normModel, until, resetAt, "10605", nonEmpty(classified.Message, "上游并发繁忙 (10605)"), nowUnix)
			persistCool = &row
			dropModel = normModel
		}

	case upstream.ErrKindModelRate:
		if normModel != "" {
			dur := classified.RetryAfter
			if dur <= 0 {
				dur = defaultModelRateCool
			}
			if coolMax > 0 && dur > coolMax {
				dur = coolMax
			}
			until := now.Add(dur).Unix()
			var resetAt int64
			if classified.RetryAfter > 0 {
				resetAt = now.Add(classified.RetryAfter).Unix()
			}
			row := m.upsertCoolLocked(accountID, normModel, until, resetAt, "429", nonEmpty(classified.Message, "模型请求限流 (429)"), nowUnix)
			persistCool = &row
			dropModel = normModel
		}
	}

	persistAcct = st.toStoreAccount()
	acctSeq = m.st.NextSeq()
	m.mu.Unlock()

	if persistCool != nil {
		m.enqueuePersist(persistOp{cool: persistCool})
	}
	if persistAcct != nil {
		m.enqueuePersist(persistOp{seq: acctSeq, account: persistAcct})
	}
	if disabledNow != "" {
		m.router.DropAccount(accountID)
	} else if dropModel != "" {
		if sessionKey != "" {
			m.router.UnbindIf(sessionKey, dropModel, accountID)
		}
		m.router.DropAccountModel(accountID, dropModel)
	}
}

func (m *Manager) upsertCoolLocked(accountID, normModel string, until, resetAt int64, code, reason string, nowUnix int64) store.PoolCool {
	set := m.cools[accountID]
	if set == nil {
		set = make(map[string]store.PoolCool, 2)
		m.cools[accountID] = set
	}
	hits := 1
	if prev, ok := set[normModel]; ok && prev.Until > nowUnix {
		hits = prev.Hits
	}
	row := store.PoolCool{
		AccountID: accountID,
		Model:     normModel,
		Until:     until,
		ResetAt:   resetAt,
		Code:      code,
		Reason:    truncRunes(reason, 200),
		Hits:      hits,
	}
	set[normModel] = row
	return row
}

// AddAccount persists a new account in st and registers it in the runtime pool.
func (m *Manager) AddAccount(_ context.Context, pat, note, region string) (AccountSnapshot, error) {
	pat = strings.TrimSpace(pat)
	if pat == "" {
		return AccountSnapshot{}, errors.New("PAT 不能为空")
	}
	normRegion := upstream.NormalizeRegion(region)
	maxConc := config.DefaultMaxConcurrency
	if m.cfg != nil {
		maxConc = m.cfg.Get().MaxConcurrency
	}
	nowUnix := m.now().Unix()

	acc := store.Account{
		PAT:       pat,
		Note:      strings.TrimSpace(note),
		Region:    normRegion,
		CreatedAt: nowUnix,
	}
	if err := m.st.CreateAccount(&acc); err != nil {
		return AccountSnapshot{}, err
	}

	st := accountStateFromStore(acc)
	client := m.newClientForAccount(st, maxConc)

	m.mu.Lock()
	m.accounts[st.ID] = st
	m.clients[st.ID] = client
	m.members = append(m.members, st.ID)
	m.mu.Unlock()

	snap, _ := m.AccountSnapshotOf(st.ID)
	return snap, nil
}

// DeleteAccount removes an account from memory, drops its session bindings,
// and synchronously deletes its records from SQLite (advancing seq).
func (m *Manager) DeleteAccount(accountID string) error {
	m.mu.Lock()
	if m.accounts[accountID] == nil {
		m.mu.Unlock()
		return ErrNoAccount
	}
	delete(m.accounts, accountID)
	delete(m.clients, accountID)
	delete(m.cools, accountID)
	keep := m.members[:0]
	for _, id := range m.members {
		if id != accountID {
			keep = append(keep, id)
		}
	}
	m.members = keep
	m.mu.Unlock()

	m.router.DropAccount(accountID)
	m.inflights.Delete(accountID)
	m.probeLimit.Delete(accountID)
	return m.st.DeleteAccount(accountID)
}

// UpdateNote updates an account's display note in SQLite and memory without
// resetting its upstream Client session or pool state.
func (m *Manager) UpdateNote(accountID, note string) error {
	if err := m.st.UpdateAccountNote(accountID, note); err != nil {
		return err
	}
	m.mu.Lock()
	if st := m.accounts[accountID]; st != nil {
		st.Note = note
		if c := m.clients[accountID]; c != nil {
			c.SetLabel(accountLabel(st.ID, st.Note, st.Region))
		}
	}
	m.mu.Unlock()
	return nil
}

// SetManualDisabled toggles ManualDisabled synchronously in memory and SQLite.
// Re-enabling (disabled=false) clears AutoDisabled and QuotaFailStreak per D8/§6.1.
func (m *Manager) SetManualDisabled(accountID string, disabled bool) error {
	nowUnix := m.now().Unix()

	m.mu.Lock()
	st := m.accounts[accountID]
	if st == nil {
		m.mu.Unlock()
		return ErrNoAccount
	}
	st.ManualDisabled = disabled
	st.ManualDisabledAt = nowUnix
	if !disabled {
		st.AutoDisabled = ""
		st.AutoDisabledAt = 0
		st.AutoDisabledMsg = ""
		st.QuotaFailStreak = 0
	}
	m.mu.Unlock()

	if err := m.st.SetManualDisabled(accountID, disabled, nowUnix); err != nil {
		return err
	}
	if disabled {
		m.router.DropAccount(accountID)
	}
	return nil
}

// ClearCool manually clears an (accountID, externalModel) cooldown.
func (m *Manager) ClearCool(accountID, externalModel string) error {
	normModel := strings.ToLower(strings.TrimSpace(externalModel))
	m.mu.Lock()
	if m.accounts[accountID] == nil {
		m.mu.Unlock()
		return ErrNoAccount
	}
	if set, ok := m.cools[accountID]; ok {
		delete(set, normModel)
		if len(set) == 0 {
			delete(m.cools, accountID)
		}
	}
	m.mu.Unlock()
	return m.st.DeletePoolCool(accountID, normModel)
}

// CleanupExpiredCools removes expired cooldowns from memory and SQLite.
func (m *Manager) CleanupExpiredCools(now time.Time) int {
	nowUnix := now.Unix()
	removed := 0
	m.mu.Lock()
	for id, set := range m.cools {
		for model, c := range set {
			if c.Until <= nowUnix {
				delete(set, model)
				removed++
			}
		}
		if len(set) == 0 {
			delete(m.cools, id)
		}
	}
	m.mu.Unlock()
	_, _ = m.st.CleanupPoolCools(nowUnix)
	return removed
}

// Bind explicitly binds (sessionKey, externalModel) to accountID.
func (m *Manager) Bind(sessionKey, externalModel, accountID string) {
	m.router.Bind(sessionKey, externalModel, accountID)
}

// UnbindIf removes a session binding only if it points to accountID.
func (m *Manager) UnbindIf(sessionKey, externalModel, accountID string) {
	m.router.UnbindIf(sessionKey, externalModel, accountID)
}

// ResetSessions clears all sticky session bindings.
func (m *Manager) ResetSessions() {
	m.router.Reset()
}

// SessionCount returns the number of active sticky session bindings.
func (m *Manager) SessionCount() int {
	return m.router.Count()
}

// StickyStats returns cumulative sticky hit and miss counts.
func (m *Manager) StickyStats() (hit, miss int64) {
	return m.router.Stats()
}

// ListAccounts returns credential-free snapshots of all pool accounts.
// Enforces lock ordering: cfg.Get() & Router reads happen BEFORE Manager.mu.
func (m *Manager) ListAccounts() []AccountSnapshot {
	var cfgMaxConc int
	if m.cfg != nil {
		cfgMaxConc = m.cfg.Get().MaxConcurrency
	} else {
		cfgMaxConc = config.DefaultMaxConcurrency
	}
	boundByID := m.router.CountByAccount()
	nowUnix := m.now().Unix()

	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]AccountSnapshot, 0, len(m.members))
	for _, id := range m.members {
		st := m.accounts[id]
		if st == nil {
			continue
		}
		out = append(out, m.buildSnapshotLocked(st, boundByID[id], cfgMaxConc, nowUnix))
	}
	return out
}

// AccountSnapshotOf returns a credential-free snapshot for a single account.
func (m *Manager) AccountSnapshotOf(accountID string) (AccountSnapshot, bool) {
	var cfgMaxConc int
	if m.cfg != nil {
		cfgMaxConc = m.cfg.Get().MaxConcurrency
	} else {
		cfgMaxConc = config.DefaultMaxConcurrency
	}
	boundByID := m.router.CountByAccount()
	nowUnix := m.now().Unix()

	m.mu.RLock()
	defer m.mu.RUnlock()
	st := m.accounts[accountID]
	if st == nil {
		return AccountSnapshot{}, false
	}
	return m.buildSnapshotLocked(st, boundByID[accountID], cfgMaxConc, nowUnix), true
}

func (m *Manager) buildSnapshotLocked(st *AccountState, boundCount, cfgMaxConc int, nowUnix int64) AccountSnapshot {
	cools := make([]CoolView, 0, len(m.cools[st.ID]))
	for _, c := range m.cools[st.ID] {
		if c.Until <= nowUnix {
			continue
		}
		cools = append(cools, CoolView{
			Model:   c.Model,
			Code:    c.Code,
			Until:   c.Until,
			ResetAt: c.ResetAt,
			Reason:  c.Reason,
			Hits:    c.Hits,
		})
	}
	sort.Slice(cools, func(i, j int) bool { return cools[i].Model < cools[j].Model })

	capVal := cfgMaxConc
	if c := m.clients[st.ID]; c != nil && c.Capacity() > 0 {
		capVal = c.Capacity()
		if cfgMaxConc > 0 && cfgMaxConc < capVal {
			capVal = cfgMaxConc
		}
	}
	avail := st.Available()
	return AccountSnapshot{
		ID:                st.ID,
		Note:              st.Note,
		Region:            st.Region,
		CreatedAt:         st.CreatedAt,
		ManualDisabled:    st.ManualDisabled,
		ManualDisabledAt:  st.ManualDisabledAt,
		AutoDisabled:      st.AutoDisabled,
		AutoDisabledAt:    st.AutoDisabledAt,
		AutoDisabledMsg:   st.AutoDisabledMsg,
		QuotaFailStreak:   st.QuotaFailStreak,
		Available:         avail,
		Plan:              st.Quota.Plan,
		UserTag:           st.Quota.UserTag,
		OrgName:           st.Quota.OrgName,
		TotalCap:          st.Quota.TotalCap,
		TotalRemaining:    st.Quota.TotalRemaining,
		UserTotal:         st.Quota.UserTotal,
		UserRemaining:     st.Quota.UserRemaining,
		AddOnTotal:        st.Quota.AddOnTotal,
		AddOnRemaining:    st.Quota.AddOnRemaining,
		OrgCap:            st.Quota.OrgCap,
		OrgRemaining:      st.Quota.OrgRemaining,
		OrgAvailable:      st.Quota.OrgAvailable,
		NextResetAtMs:     st.Quota.NextResetAtMs,
		IsExceeded:        st.Quota.IsExceeded,
		CheckedAt:         st.Quota.CheckedAt,
		LastProbeOK:       st.LastProbeOK,
		LastProbeMsg:      st.LastProbeMsg,
		ModelCooldowns:    cools,
		PartialBlocked:    len(cools) > 0 && avail,
		AutoCheckin:       st.AutoCheckin,
		CheckinTime:       st.CheckinTime,
		LastCheckinAt:     st.LastCheckinAt,
		LastCheckinStatus: st.LastCheckinStatus,
		LastCheckinMsg:    st.LastCheckinMsg,
		BoundSessions:     boundCount,
		Inflight:          m.Inflight(st.ID),
		Capacity:          capVal,
		SuccessCount:      st.SuccessCount,
		ErrorCount:        st.ErrorCount,
		LastUsedAt:        st.LastUsedAt,
	}
}

// PoolStats returns aggregate pool health and session affinity counters.
// Enforces lock ordering: cfg.Get() & Router reads happen BEFORE Manager.mu.
func (m *Manager) PoolStats() PoolStats {
	strategy := m.Strategy()
	sessCount := m.router.Count()
	hit, miss := m.router.Stats()

	m.mu.RLock()
	memberCount := len(m.members)
	availableNow := 0
	cnCount := 0
	globalCount := 0
	for _, id := range m.members {
		st := m.accounts[id]
		if st == nil {
			continue
		}
		if st.Available() {
			availableNow++
		}
		if st.Region == upstream.RegionGlobal {
			globalCount++
		} else {
			cnCount++
		}
	}
	m.mu.RUnlock()

	return PoolStats{
		Strategy:     strategy,
		SessionCount: sessCount,
		MemberCount:  memberCount,
		AvailableNow: availableNow,
		CNCount:      cnCount,
		GlobalCount:  globalCount,
		StickyHit:    hit,
		StickyMiss:   miss,
	}
}

// CreditsSummary aggregates remaining credits across all currently usable accounts
// (st.Available() && !st.Quota.IsExceeded) without triggering upstream probes.
func (m *Manager) CreditsSummary() CreditsSummary {
	if m == nil {
		return CreditsSummary{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	var sum CreditsSummary
	for _, id := range m.members {
		st := m.accounts[id]
		if st == nil {
			continue
		}
		sum.TotalAccounts++
		if !st.Available() || st.Quota.IsExceeded {
			continue
		}
		sum.AvailableAccounts++
		rem := math.Max(0, st.Quota.TotalRemaining)
		capVal := math.Max(0, st.Quota.TotalCap)
		sum.TotalRemaining += rem
		sum.TotalCap += capVal
		if st.Region == upstream.RegionGlobal {
			sum.GlobalRemaining += rem
		} else {
			sum.CNRemaining += rem
		}
	}
	sum.TotalRemaining = roundCredits(sum.TotalRemaining)
	sum.TotalCap = roundCredits(sum.TotalCap)
	sum.CNRemaining = roundCredits(sum.CNRemaining)
	sum.GlobalRemaining = roundCredits(sum.GlobalRemaining)
	return sum
}

func roundCredits(v float64) float64 {
	r := math.Round(v*100) / 100
	if r == 0 {
		return 0
	}
	return r
}

// ── Async Persistence ──

func (m *Manager) enqueuePersist(op persistOp) {
	if m == nil {
		return
	}
	m.persistMu.RLock()
	defer m.persistMu.RUnlock()
	if m.persistClosed {
		return
	}
	select {
	case m.persistCh <- op:
	default:
		if op.account != nil && (op.account.AutoDisabled != "" || op.account.ManualDisabled) {
			slog.Error("pool: persist queue full, dropping critical account state",
				"account_id", op.account.ID, "auto_disabled", op.account.AutoDisabled)
		} else {
			slog.Warn("pool: persist queue full, dropping op")
		}
	}
}

func (m *Manager) startPersister() {
	m.persistOnce.Do(func() {
		go func() {
			defer close(m.persistDone)
			for op := range m.persistCh {
				if op.account != nil {
					if _, err := m.st.SaveAccountStateIfLatest(op.account, op.seq); err != nil {
						slog.Error("pool: persist account state failed", "account_id", op.account.ID, "error", err)
					}
				}
				if op.cool != nil {
					if op.delCool {
						if err := m.st.DeletePoolCool(op.cool.AccountID, op.cool.Model); err != nil {
							slog.Error("pool: delete cooldown failed", "account_id", op.cool.AccountID, "model", op.cool.Model, "error", err)
						}
					} else {
						m.mu.RLock()
						exists := m.accounts[op.cool.AccountID] != nil
						m.mu.RUnlock()
						if exists {
							if err := m.st.SavePoolCool(op.cool); err != nil {
								slog.Error("pool: persist cooldown failed", "account_id", op.cool.AccountID, "model", op.cool.Model, "error", err)
							}
						}
					}
				}
			}
		}()
	})
}

// Close stops background tasks and drains all buffered async persistence writes
// before returning. Safe to call multiple times.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.closeOnce.Do(func() {
		if m.cancel != nil {
			m.cancel()
		}
		m.persistMu.Lock()
		m.persistClosed = true
		close(m.persistCh)
		m.persistMu.Unlock()
		<-m.persistDone
	})
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}

func nonEmpty(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}
