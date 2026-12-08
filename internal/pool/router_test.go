package pool

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"qoder2api/internal/config"
)

func newTestRouter(ttl time.Duration) *Router {
	return NewRouter(0, func() time.Duration { return ttl })
}

func TestRouterIdleFirstSpreadAndStickyReuse(t *testing.T) {
	r := newTestRouter(3 * time.Hour)
	avail := []string{"acc1", "acc2", "acc3", "acc4"}
	used := map[string]string{}
	for _, sess := range []string{"s1", "s2", "s3", "s4"} {
		uid, hit := r.Resolve(sess, "qwen4-max", avail)
		if hit {
			t.Errorf("%s first resolve should not be sticky hit", sess)
		}
		if prev, ok := used[uid]; ok {
			t.Errorf("%s collided with %s on %s", sess, prev, uid)
		}
		used[uid] = sess
	}
	for i := 0; i < 4; i++ {
		uid, hit := r.Resolve("s1", "Qwen4-Max", avail) // case-insensitive canonicalization
		if !hit || uid != usedRev(used, "s1") {
			t.Fatalf("expected sticky hit for s1, got uid=%q hit=%v", uid, hit)
		}
	}
	if hit, miss := r.Stats(); hit != 4 || miss != 4 {
		t.Errorf("stats = (%d, %d), want (4, 4)", hit, miss)
	}
}

func usedRev(m map[string]string, target string) string {
	for k, v := range m {
		if v == target {
			return k
		}
	}
	return ""
}

func TestRouterModelIsolationAndGLPrefix(t *testing.T) {
	r := newTestRouter(3 * time.Hour)
	r.Bind("s1", "qwen4-max", "cn-acc")
	r.Bind("s1", "gl/qwen4-max", "gl-acc")

	if got, ok := r.BoundAccount("s1", "QWEN4-MAX"); !ok || got != "cn-acc" {
		t.Errorf("cn binding mismatch: got (%q, %v)", got, ok)
	}
	if got, ok := r.BoundAccount("s1", "GL/Qwen4-Max"); !ok || got != "gl-acc" {
		t.Errorf("gl binding mismatch: got (%q, %v)", got, ok)
	}

	r.UnbindIf("s1", "qwen4-max", "cn-acc")
	if _, ok := r.BoundAccount("s1", "qwen4-max"); ok {
		t.Error("cn binding should be removed")
	}
	if got, ok := r.BoundAccount("s1", "gl/qwen4-max"); !ok || got != "gl-acc" {
		t.Errorf("gl binding should remain intact, got (%q, %v)", got, ok)
	}
}

func TestRouterTTLSlidingAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	r := NewRouter(0, func() time.Duration { return 10 * time.Minute })
	r.nowFn = func() time.Time { return now }

	r.Bind("s1", "qwen4-max", "acc1")
	now = now.Add(30 * time.Second) // <= 1m threshold: throttled, should not bump LastActive
	res := r.ResolveWithStrategy("s1", "qwen4-max", []CandidateInfo{{AccountID: "acc1", Capacity: 1}}, config.PoolStrategyBalanced)
	if !res.StickyHit || res.AccountID != "acc1" {
		t.Fatalf("expected sticky hit, got %+v", res)
	}
	r.mu.RLock()
	last := r.entries[bindKey("s1", "qwen4-max")].LastActive
	r.mu.RUnlock()
	if !last.Equal(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("expected throttled LastActive unchanged, got %v", last)
	}

	// Advance > 1m: should slide LastActive forward
	now = now.Add(2 * time.Minute)
	r.ResolveWithStrategy("s1", "qwen4-max", []CandidateInfo{{AccountID: "acc1", Capacity: 1}}, config.PoolStrategyBalanced)
	r.mu.RLock()
	last2 := r.entries[bindKey("s1", "qwen4-max")].LastActive
	r.mu.RUnlock()
	if !last2.Equal(now) {
		t.Errorf("expected LastActive renewed to %v, got %v", now, last2)
	}

	// Advance past TTL: expires and triggers re-allocation
	now = now.Add(11 * time.Minute)
	res2 := r.ResolveWithStrategy("s1", "qwen4-max", []CandidateInfo{{AccountID: "acc1", Capacity: 1}}, config.PoolStrategyBalanced)
	if res2.StickyHit {
		t.Error("expired binding should not count as sticky hit")
	}
}

func TestRouterEvictOldest10Percent(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	r := NewRouter(10, func() time.Duration { return 3 * time.Hour })
	r.nowFn = func() time.Time { return now }

	for i := 0; i < 10; i++ {
		now = now.Add(time.Second)
		r.Bind(fmt.Sprintf("s%d", i), "qwen4-max", "acc1")
	}
	now = now.Add(time.Second)
	r.Bind("s-new", "qwen4-max", "acc1") // 11th entry triggers eviction of 1 + 10/10 = 2 oldest (s0, s1)

	if _, ok := r.BoundAccount("s0", "qwen4-max"); ok {
		t.Error("oldest s0 should be evicted")
	}
	if _, ok := r.BoundAccount("s1", "qwen4-max"); ok {
		t.Error("second oldest s1 should be evicted")
	}
	if _, ok := r.BoundAccount("s-new", "qwen4-max"); !ok {
		t.Error("new entry should be retained")
	}
	if got := r.Count(); got != 9 {
		t.Errorf("count after evict = %d, want 9", got)
	}
}

func TestRouterStrategyResetFirstProAddOnExcludedAndCSTBucketing(t *testing.T) {
	r := newTestRouter(3 * time.Hour)
	// Fix "now" at 2026-12-08 15:30 UTC == 2026-12-08 23:30 CST (UTC+8).
	// Boundary test:
	//   - 2026-12-08 16:30 UTC == 2026-12-09 00:30 CST (CST day 2026-12-09)
	//   - 2026-12-08 15:50 UTC == 2026-12-08 23:50 CST (CST day 2026-12-08, earlier!)
	now := time.Date(2026, 12, 8, 15, 30, 0, 0, time.UTC)
	r.nowFn = func() time.Time { return now }

	sameCSTDay := time.Date(2026, 12, 8, 15, 50, 0, 0, time.UTC).UnixMilli()
	nextCSTDay := time.Date(2026, 12, 8, 16, 30, 0, 0, time.UTC).UnixMilli()
	laterCSTDay := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()

	// Critical §11.3 invariant:
	// Pro account with exhausted monthly UserRemaining=0 and AddOnRemaining>0 (so TotalRemaining=2124)
	// resets EARLIER (sameCSTDay), MUST NOT enter Tier 1!
	cands := []CandidateInfo{
		{AccountID: "pro-exhausted-addon", TotalRemaining: 2124, UserRemaining: 0, NextResetAtMs: sameCSTDay, CheckedAt: 100, Capacity: 1},
		{AccountID: "unprobed", TotalRemaining: 0, UserRemaining: 0, NextResetAtMs: 0, CheckedAt: 0, Capacity: 1},
		{AccountID: "day2-a", TotalRemaining: 100, UserRemaining: 100, NextResetAtMs: nextCSTDay, CheckedAt: 100, Capacity: 1},
		{AccountID: "day2-b", TotalRemaining: 100, UserRemaining: 100, NextResetAtMs: nextCSTDay + 3600*1000, CheckedAt: 100, Capacity: 1},
		{AccountID: "day3", TotalRemaining: 500, UserRemaining: 500, NextResetAtMs: laterCSTDay, CheckedAt: 100, Capacity: 1},
	}

	// s1 & s2 must split across day2-a and day2-b (earliest CST day among UserRemaining > 0),
	// NEVER picking pro-exhausted-addon or day3.
	res1 := r.ResolveWithStrategy("s1", "qwen4-max", cands, config.PoolStrategyResetFirst)
	res2 := r.ResolveWithStrategy("s2", "qwen4-max", cands, config.PoolStrategyResetFirst)
	if (res1.AccountID != "day2-a" && res1.AccountID != "day2-b") ||
		(res2.AccountID != "day2-a" && res2.AccountID != "day2-b") ||
		res1.AccountID == res2.AccountID {
		t.Fatalf("expected s1,s2 in earliest Tier 1 CST bucket [day2-a, day2-b], got %q, %q", res1.AccountID, res2.AccountID)
	}

	// When all Tier 1 accounts are unavailable, Tier 2 falls back to all candidates (including pro-exhausted-addon & unprobed).
	tier2Only := cands[:2]
	res3 := r.ResolveWithStrategy("s3", "qwen4-max", tier2Only, config.PoolStrategyResetFirst)
	if res3.AccountID != "pro-exhausted-addon" && res3.AccountID != "unprobed" {
		t.Fatalf("expected Tier 2 fallback, got %q", res3.AccountID)
	}
}

func TestRouterStrategyCreditsFirst(t *testing.T) {
	r := newTestRouter(3 * time.Hour)

	cands := []CandidateInfo{
		{AccountID: "zero", TotalRemaining: 0, CheckedAt: 100, Capacity: 1},
		{AccountID: "unknown", TotalRemaining: 0, CheckedAt: 0, Capacity: 1},
		{AccountID: "low", TotalRemaining: 20, CheckedAt: 100, Capacity: 1},
		{AccountID: "high", TotalRemaining: 100, CheckedAt: 100, Capacity: 1},
	}
	if res := r.ResolveWithStrategy("s1", "qwen4-max", cands, config.PoolStrategyCreditsFirst); res.AccountID != "high" {
		t.Errorf("expected highest positive balance 'high', got %q", res.AccountID)
	}
	if res := r.ResolveWithStrategy("s2", "qwen4-max", cands[:2], config.PoolStrategyCreditsFirst); res.AccountID != "unknown" {
		t.Errorf("expected unprobed 'unknown' over known zero, got %q", res.AccountID)
	}

	// Within 1.0 tolerance should spread across tied top accounts.
	r2 := newTestRouter(3 * time.Hour)
	tied := []CandidateInfo{
		{AccountID: "a", TotalRemaining: 100.5, CheckedAt: 100, Capacity: 1},
		{AccountID: "b", TotalRemaining: 100.0, CheckedAt: 100, Capacity: 1},
	}
	u1 := r2.ResolveWithStrategy("x1", "qwen4-max", tied, config.PoolStrategyCreditsFirst).AccountID
	u2 := r2.ResolveWithStrategy("x2", "qwen4-max", tied, config.PoolStrategyCreditsFirst).AccountID
	if u1 == u2 {
		t.Errorf("expected spread within <=1.0 tolerance, both picked %q", u1)
	}
}

func TestRouterD16ConcurrencyOverflowAndAllSaturated(t *testing.T) {
	r := newTestRouter(3 * time.Hour)
	r.Bind("s1", "qwen4-max", "acc1")

	// 1. Sticky account idle (Inflight < Capacity): reuse sticky, Overflowed=false.
	candsIdle := []CandidateInfo{
		{AccountID: "acc1", Inflight: 0, Capacity: 1},
		{AccountID: "acc2", Inflight: 0, Capacity: 1},
	}
	res := r.ResolveWithStrategy("s1", "qwen4-max", candsIdle, config.PoolStrategyBalanced)
	if res.AccountID != "acc1" || !res.StickyHit || res.Overflowed {
		t.Fatalf("expected sticky reuse on acc1, got %+v", res)
	}

	// 2. Sticky account saturated (Inflight >= Capacity) & acc2 idle: overflow to acc2, preserve binding to acc1!
	candsOverflow := []CandidateInfo{
		{AccountID: "acc1", Inflight: 1, Capacity: 1},
		{AccountID: "acc2", Inflight: 0, Capacity: 1},
	}
	res2 := r.ResolveWithStrategy("s1", "qwen4-max", candsOverflow, config.PoolStrategyBalanced)
	if res2.AccountID != "acc2" || res2.StickyHit || !res2.Overflowed {
		t.Fatalf("expected overflow to acc2 (StickyHit=false, Overflowed=true), got %+v", res2)
	}
	if bound, ok := r.BoundAccount("s1", "qwen4-max"); !ok || bound != "acc1" {
		t.Errorf("overflow must NOT overwrite sticky binding: got (%q, %v), want acc1", bound, ok)
	}
	// BindIfAbsent must also preserve acc1.
	r.BindIfAbsent("s1", "qwen4-max", "acc2")
	if bound, ok := r.BoundAccount("s1", "qwen4-max"); !ok || bound != "acc1" {
		t.Errorf("BindIfAbsent must NOT overwrite existing valid binding: got (%q, %v)", bound, ok)
	}

	// 3. All candidates saturated: stay on sticky account acc1!
	candsAllBusy := []CandidateInfo{
		{AccountID: "acc1", Inflight: 1, Capacity: 1},
		{AccountID: "acc2", Inflight: 1, Capacity: 1},
	}
	res3 := r.ResolveWithStrategy("s1", "qwen4-max", candsAllBusy, config.PoolStrategyBalanced)
	if res3.AccountID != "acc1" || !res3.StickyHit || res3.Overflowed {
		t.Fatalf("all saturated must stay on sticky acc1, got %+v", res3)
	}
}

func TestRouterConcurrentSameKey(t *testing.T) {
	r := newTestRouter(3 * time.Hour)
	cands := []CandidateInfo{
		{AccountID: "acc1", Capacity: 10},
		{AccountID: "acc2", Capacity: 10},
		{AccountID: "acc3", Capacity: 10},
	}
	const n = 32
	var wg sync.WaitGroup
	results := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = r.ResolveWithStrategy("same-session", "qwen4-max", cands, config.PoolStrategyBalanced).AccountID
		}(i)
	}
	wg.Wait()
	for i, id := range results {
		if id != results[0] {
			t.Fatalf("concurrent initial resolve diverged at %d: %q vs %q", i, id, results[0])
		}
	}
	if r.Count() != 1 {
		t.Errorf("expected 1 binding, got %d", r.Count())
	}
}
