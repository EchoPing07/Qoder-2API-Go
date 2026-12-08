package pool

import (
	"hash/fnv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qoder2api/internal/config"
)

const defaultRouterMaxSize = 10000

// cstLocation is UTC+8 (Beijing Time), used for reset_first calendar day bucketing.
var cstLocation = time.FixedZone("CST", 8*3600)

// CandidateInfo is an immutable snapshot of an eligible account passed from
// Manager into Router so Router never calls back into Manager (preventing lock
// order inversion).
type CandidateInfo struct {
	AccountID      string
	TotalRemaining float64
	UserRemaining  float64
	NextResetAtMs  int64
	CheckedAt      int64
	Inflight       int64
	Capacity       int64
}

// RouterResolveResult holds the account picked by Router and sticky/overflow flags.
type RouterResolveResult struct {
	AccountID  string
	StickyHit  bool
	Overflowed bool
}

type bindEntry struct {
	AccountID  string
	LastActive time.Time
}

// Router maintains in-memory sticky bindings keyed by sessionKey+"\x00"+externalModel
// (lowercased canonical external model ID including "gl/" prefix for global).
//
// Lock ordering invariant (§6.4): Router NEVER calls back into Manager.
type Router struct {
	mu      sync.RWMutex
	entries map[string]bindEntry
	maxSize int
	ttlFn   func() time.Duration
	nowFn   func() time.Time

	hit  atomic.Int64
	miss atomic.Int64
	rr   atomic.Int64
}

// NewRouter constructs a sticky session Router. maxSize <= 0 defaults to 10000.
func NewRouter(maxSize int, ttlFn func() time.Duration) *Router {
	if maxSize <= 0 {
		maxSize = defaultRouterMaxSize
	}
	return &Router{
		entries: make(map[string]bindEntry, 64),
		maxSize: maxSize,
		ttlFn:   ttlFn,
		nowFn:   time.Now,
	}
}

func bindKey(sessionKey, externalModel string) string {
	if sessionKey == "" {
		return ""
	}
	return sessionKey + "\x00" + strings.ToLower(strings.TrimSpace(externalModel))
}

func entryModel(ek string) string {
	if i := strings.LastIndexByte(ek, 0); i >= 0 {
		return ek[i+1:]
	}
	return ""
}

func (r *Router) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

// Resolve picks an account using the balanced strategy.
func (r *Router) Resolve(sessionKey, externalModel string, avail []string) (string, bool) {
	if len(avail) == 0 {
		return "", false
	}
	cands := make([]CandidateInfo, len(avail))
	for i, id := range avail {
		cands[i] = CandidateInfo{AccountID: id, Capacity: 1}
	}
	res := r.ResolveWithStrategy(sessionKey, externalModel, cands, config.PoolStrategyBalanced)
	return res.AccountID, res.StickyHit
}

// ResolveWithStrategy selects an account from candidates according to session
// affinity, D16 concurrency overflow, and strategy (reset_first / balanced / credits_first).
//
// D16 Concurrency Overflow:
//   - If the sticky-bound account is in candidates and Inflight < Capacity, reuse it (StickyHit=true, Overflowed=false).
//   - If Inflight >= Capacity AND another candidate in candidates has Inflight < Capacity,
//     overflow THIS request to an idle candidate (StickyHit=false, Overflowed=true) WITHOUT
//     modifying the existing sticky binding.
//   - If all candidates are saturated, stay on the sticky account (StickyHit=true, Overflowed=false).
func (r *Router) ResolveWithStrategy(sessionKey, externalModel string, candidates []CandidateInfo, strategy string) RouterResolveResult {
	if len(candidates) == 0 {
		return RouterResolveResult{}
	}
	normModel := strings.ToLower(strings.TrimSpace(externalModel))
	candMap := make(map[string]CandidateInfo, len(candidates))
	for _, c := range candidates {
		candMap[c.AccountID] = c
	}
	k := bindKey(sessionKey, normModel)
	now := r.now()

	if k == "" {
		modelByID, totalByID := r.activeCounts(normModel, now)
		picked := r.selectCandidate("", candidates, strategy, modelByID, totalByID, now)
		return RouterResolveResult{AccountID: picked}
	}

	// Fast path under RLock.
	r.mu.RLock()
	e, ok := r.entries[k]
	var fastRes *RouterResolveResult
	var needTouch bool
	if ok && r.freshAt(e, now) {
		if cand, in := candMap[e.AccountID]; in {
			if !isSaturated(cand) {
				needTouch = r.shouldTouchAt(e.LastActive, now)
				fastRes = &RouterResolveResult{AccountID: e.AccountID, StickyHit: true}
			} else if idle := idleOtherCandidates(candidates, e.AccountID); len(idle) > 0 {
				modelByID, totalByID := r.activeCountsLocked(normModel, now)
				picked := r.selectCandidate(k, idle, strategy, modelByID, totalByID, now)
				fastRes = &RouterResolveResult{AccountID: picked, Overflowed: true}
			} else {
				needTouch = r.shouldTouchAt(e.LastActive, now)
				fastRes = &RouterResolveResult{AccountID: e.AccountID, StickyHit: true}
			}
		}
	}
	r.mu.RUnlock()

	if fastRes != nil {
		if fastRes.StickyHit {
			if needTouch {
				r.touch(k, now)
			}
			r.hit.Add(1)
		}
		return *fastRes
	}

	// Slow path under Lock.
	r.mu.Lock()
	defer r.mu.Unlock()

	now = r.now()
	if e, ok := r.entries[k]; ok && r.freshAt(e, now) {
		if cand, in := candMap[e.AccountID]; in {
			if !isSaturated(cand) {
				if r.shouldTouchAt(e.LastActive, now) {
					r.entries[k] = bindEntry{AccountID: e.AccountID, LastActive: now}
				}
				r.hit.Add(1)
				return RouterResolveResult{AccountID: e.AccountID, StickyHit: true}
			}
			if idle := idleOtherCandidates(candidates, e.AccountID); len(idle) > 0 {
				modelByID, totalByID := r.activeCountsLocked(normModel, now)
				picked := r.selectCandidate(k, idle, strategy, modelByID, totalByID, now)
				return RouterResolveResult{AccountID: picked, Overflowed: true}
			}
			if r.shouldTouchAt(e.LastActive, now) {
				r.entries[k] = bindEntry{AccountID: e.AccountID, LastActive: now}
			}
			r.hit.Add(1)
			return RouterResolveResult{AccountID: e.AccountID, StickyHit: true}
		}
	}

	// Missing, expired, or bound account unavailable: remove stale binding & prune expired entries.
	delete(r.entries, k)
	modelByID := make(map[string]int, len(candidates))
	totalByID := make(map[string]int, len(candidates))
	for ek, ev := range r.entries {
		if !r.freshAt(ev, now) {
			delete(r.entries, ek)
			continue
		}
		totalByID[ev.AccountID]++
		if entryModel(ek) == normModel {
			modelByID[ev.AccountID]++
		}
	}

	picked := r.selectCandidate(k, candidates, strategy, modelByID, totalByID, now)
	r.entries[k] = bindEntry{AccountID: picked, LastActive: now}
	r.miss.Add(1)
	r.evictLocked()
	return RouterResolveResult{AccountID: picked}
}

func isSaturated(c CandidateInfo) bool {
	return c.Capacity > 0 && c.Inflight >= c.Capacity
}

func idleOtherCandidates(candidates []CandidateInfo, excludeID string) []CandidateInfo {
	var idle []CandidateInfo
	for _, c := range candidates {
		if c.AccountID == excludeID || isSaturated(c) {
			continue
		}
		idle = append(idle, c)
	}
	return idle
}

func (r *Router) activeCounts(normModel string, now time.Time) (modelByID, totalByID map[string]int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.activeCountsLocked(normModel, now)
}

func (r *Router) activeCountsLocked(normModel string, now time.Time) (modelByID, totalByID map[string]int) {
	modelByID = make(map[string]int, 8)
	totalByID = make(map[string]int, 8)
	for ek, ev := range r.entries {
		if !r.freshAt(ev, now) {
			continue
		}
		totalByID[ev.AccountID]++
		if entryModel(ek) == normModel {
			modelByID[ev.AccountID]++
		}
	}
	return modelByID, totalByID
}

func (r *Router) selectCandidate(k string, candidates []CandidateInfo, strategy string, modelByID, totalByID map[string]int, now time.Time) string {
	switch strategy {
	case config.PoolStrategyBalanced:
		return r.pickBalanced(k, candidates, modelByID, totalByID)
	case config.PoolStrategyCreditsFirst:
		return r.pickCreditsFirst(k, candidates, modelByID, totalByID)
	default: // config.PoolStrategyResetFirst
		return r.pickResetFirst(k, candidates, modelByID, totalByID, now.UnixMilli())
	}
}

// pickResetFirst implements the reset_first strategy (§6.3, D9):
//   - Tier 1: ONLY candidates with UserRemaining > 0 && NextResetAtMs > nowMs,
//     bucketed by earliest CST (UTC+8) calendar reset day.
//     Exhausted-monthly Pro accounts (UserRemaining <= 0) with add-on credits
//     are deliberately excluded from Tier 1.
//   - Tier 2: Falls back to all candidates when Tier 1 is empty.
//   - Tie-break within bucket: min Inflight -> min (account, model) bindings -> min total bindings -> hash/rr.
func (r *Router) pickResetFirst(k string, candidates []CandidateInfo, modelByID, totalByID map[string]int, nowMs int64) string {
	var minDay string
	for _, c := range candidates {
		if c.UserRemaining <= 0 || c.NextResetAtMs <= nowMs {
			continue
		}
		day := time.UnixMilli(c.NextResetAtMs).In(cstLocation).Format("2006-01-02")
		if minDay == "" || day < minDay {
			minDay = day
		}
	}

	var bucket []CandidateInfo
	if minDay != "" {
		bucket = make([]CandidateInfo, 0, len(candidates))
		for _, c := range candidates {
			if c.UserRemaining > 0 && c.NextResetAtMs > nowMs &&
				time.UnixMilli(c.NextResetAtMs).In(cstLocation).Format("2006-01-02") == minDay {
				bucket = append(bucket, c)
			}
		}
	} else {
		bucket = candidates
	}
	return r.pickBalanced(k, bucket, modelByID, totalByID)
}

func (r *Router) pickBalanced(k string, candidates []CandidateInfo, modelByID, totalByID map[string]int) string {
	pool := filterMinInflight(candidates)
	return r.pickByBindingsAndHash(k, pool, modelByID, totalByID)
}

// pickCreditsFirst implements the credits_first strategy (§6.3):
//   - Filter by min Inflight first.
//   - Tier order: known positive (CheckedAt>0 && TotalRemaining>0) > unprobed (CheckedAt==0) > known zero.
//   - Within known-positive tier: keep candidates within <= 1.0 credits of top balance.
//   - Tie-break: min (account, model) bindings -> min total bindings -> hash/rr.
func (r *Router) pickCreditsFirst(k string, candidates []CandidateInfo, modelByID, totalByID map[string]int) string {
	pool := filterMinInflight(candidates)

	tierOf := func(c CandidateInfo) int {
		if c.CheckedAt > 0 && c.TotalRemaining > 0 {
			return 2
		}
		if c.CheckedAt == 0 {
			return 1
		}
		return 0
	}

	bestTier := -1
	for _, c := range pool {
		if t := tierOf(c); t > bestTier {
			bestTier = t
		}
	}
	tiered := make([]CandidateInfo, 0, len(pool))
	for _, c := range pool {
		if tierOf(c) == bestTier {
			tiered = append(tiered, c)
		}
	}

	if bestTier == 2 && len(tiered) > 1 {
		maxCred := tiered[0].TotalRemaining
		for _, c := range tiered[1:] {
			if c.TotalRemaining > maxCred {
				maxCred = c.TotalRemaining
			}
		}
		top := make([]CandidateInfo, 0, len(tiered))
		for _, c := range tiered {
			if maxCred-c.TotalRemaining <= 1.0+1e-9 {
				top = append(top, c)
			}
		}
		tiered = top
	}
	return r.pickByBindingsAndHash(k, tiered, modelByID, totalByID)
}

func filterMinInflight(candidates []CandidateInfo) []CandidateInfo {
	if len(candidates) <= 1 {
		return candidates
	}
	minInf := candidates[0].Inflight
	for _, c := range candidates[1:] {
		if c.Inflight < minInf {
			minInf = c.Inflight
		}
	}
	out := make([]CandidateInfo, 0, len(candidates))
	for _, c := range candidates {
		if c.Inflight == minInf {
			out = append(out, c)
		}
	}
	return out
}

func filterMinInt(candidates []CandidateInfo, score func(CandidateInfo) int) []CandidateInfo {
	if len(candidates) <= 1 {
		return candidates
	}
	minVal := score(candidates[0])
	for _, c := range candidates[1:] {
		if v := score(c); v < minVal {
			minVal = v
		}
	}
	out := make([]CandidateInfo, 0, len(candidates))
	for _, c := range candidates {
		if score(c) == minVal {
			out = append(out, c)
		}
	}
	return out
}

func (r *Router) pickByBindingsAndHash(k string, candidates []CandidateInfo, modelByID, totalByID map[string]int) string {
	pick := filterMinInt(candidates, func(c CandidateInfo) int { return modelByID[c.AccountID] })
	pick = filterMinInt(pick, func(c CandidateInfo) int { return totalByID[c.AccountID] })
	if k == "" {
		idx := int(uint64(r.rr.Add(1)-1) % uint64(len(pick)))
		return pick[idx].AccountID
	}
	return pick[hashIndex(k, len(pick))].AccountID
}

// Bind explicitly binds (sessionKey, externalModel) to accountID.
func (r *Router) Bind(sessionKey, externalModel, accountID string) {
	k := bindKey(sessionKey, externalModel)
	if k == "" || accountID == "" {
		return
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[k] = bindEntry{AccountID: accountID, LastActive: now}
	r.evictLocked()
}

// BindIfAbsent binds (sessionKey, externalModel) to accountID ONLY if no fresh
// binding currently exists (used by D16 concurrency overflow so overflowed
// requests do not overwrite the original sticky account binding).
func (r *Router) BindIfAbsent(sessionKey, externalModel, accountID string) {
	k := bindKey(sessionKey, externalModel)
	if k == "" || accountID == "" {
		return
	}
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if e, ok := r.entries[k]; ok && r.freshAt(e, now) {
		return
	}
	r.entries[k] = bindEntry{AccountID: accountID, LastActive: now}
	r.evictLocked()
}

// UnbindIf removes the binding for (sessionKey, externalModel) only if it is
// currently bound to accountID.
func (r *Router) UnbindIf(sessionKey, externalModel, accountID string) {
	k := bindKey(sessionKey, externalModel)
	if k == "" {
		return
	}
	r.mu.Lock()
	if e, ok := r.entries[k]; ok && e.AccountID == accountID {
		delete(r.entries, k)
	}
	r.mu.Unlock()
}

// BoundAccount returns the currently bound accountID if present and unexpired.
func (r *Router) BoundAccount(sessionKey, externalModel string) (string, bool) {
	k := bindKey(sessionKey, externalModel)
	if k == "" {
		return "", false
	}
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.entries[k]
	if !ok || !r.freshAt(e, now) {
		return "", false
	}
	return e.AccountID, true
}

// Count returns the number of active (unexpired) bindings.
func (r *Router) Count() int {
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, v := range r.entries {
		if r.freshAt(v, now) {
			n++
		}
	}
	return n
}

// CountByAccount returns active binding counts per accountID.
func (r *Router) CountByAccount() map[string]int {
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]int, 8)
	for _, v := range r.entries {
		if r.freshAt(v, now) {
			out[v.AccountID]++
		}
	}
	return out
}

// CountByAccountModel returns active binding counts per accountID for externalModel.
func (r *Router) CountByAccountModel(externalModel string) map[string]int {
	normModel := strings.ToLower(strings.TrimSpace(externalModel))
	now := r.now()
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]int, 8)
	for k, v := range r.entries {
		if r.freshAt(v, now) && entryModel(k) == normModel {
			out[v.AccountID]++
		}
	}
	return out
}

// Reset clears all session bindings.
func (r *Router) Reset() {
	r.mu.Lock()
	r.entries = make(map[string]bindEntry, 64)
	r.mu.Unlock()
}

// DropAccount removes all bindings pointing to accountID.
func (r *Router) DropAccount(accountID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for k, v := range r.entries {
		if v.AccountID == accountID {
			delete(r.entries, k)
			n++
		}
	}
	return n
}

// DropAccountModel removes all bindings for (accountID, externalModel).
func (r *Router) DropAccountModel(accountID, externalModel string) int {
	suffix := "\x00" + strings.ToLower(strings.TrimSpace(externalModel))
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for k, v := range r.entries {
		if v.AccountID == accountID && strings.HasSuffix(k, suffix) {
			delete(r.entries, k)
			n++
		}
	}
	return n
}

// Stats returns cumulative sticky hit and miss counters.
func (r *Router) Stats() (hit, miss int64) {
	return r.hit.Load(), r.miss.Load()
}

func (r *Router) freshAt(e bindEntry, now time.Time) bool {
	if r.ttlFn == nil {
		return true
	}
	ttl := r.ttlFn()
	if ttl <= 0 {
		return true
	}
	return now.Sub(e.LastActive) <= ttl
}

func (r *Router) touchThreshold() time.Duration {
	if r.ttlFn != nil {
		if ttl := r.ttlFn(); ttl > 0 && ttl < 4*time.Minute {
			return ttl / 4
		}
	}
	return time.Minute
}

func (r *Router) shouldTouchAt(lastActive, now time.Time) bool {
	return now.Sub(lastActive) > r.touchThreshold()
}

func (r *Router) touch(k string, now time.Time) {
	r.mu.Lock()
	if e, ok := r.entries[k]; ok {
		e.LastActive = now
		r.entries[k] = e
	}
	r.mu.Unlock()
}

// evictLocked evicts the oldest 10% of entries when len(entries) > maxSize.
func (r *Router) evictLocked() {
	if len(r.entries) <= r.maxSize {
		return
	}
	dropCount := r.maxSize / 10
	if dropCount < 1 {
		dropCount = 1
	}
	target := len(r.entries) - r.maxSize + dropCount
	type kv struct {
		k string
		t time.Time
	}
	all := make([]kv, 0, len(r.entries))
	for k, v := range r.entries {
		all = append(all, kv{k, v.LastActive})
	}
	for i := 0; i < target && i < len(all); i++ {
		minIdx := i
		for j := i + 1; j < len(all); j++ {
			if all[j].t.Before(all[minIdx].t) {
				minIdx = j
			}
		}
		all[i], all[minIdx] = all[minIdx], all[i]
		delete(r.entries, all[i].k)
	}
}

func hashIndex(key string, n int) int {
	if n <= 1 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32() % uint32(n))
}
