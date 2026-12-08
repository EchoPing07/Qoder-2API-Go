package pool

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"qoder2api/internal/config"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

type accountSeed struct {
	ID             string
	PAT            string
	Note           string
	Region         string
	AutoCheckin    bool
	CheckinTime    string
	UserRemaining  float64
	AddOnRemaining float64
	TotalRemaining float64
	NextResetAtMs  int64
	CheckedAt      int64
}

func newTestPool(t *testing.T, seeds ...accountSeed) (*Manager, *store.Store, *config.Manager) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.PoolStrategy = config.PoolStrategyResetFirst
		c.PoolSessionTTLMinutes = 180
		c.PoolMaxRetry = 2
		c.PoolCoolMaxMinutes = 360
		c.MaxConcurrency = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, s := range seeds {
		acc := store.Account{
			ID:             s.ID,
			PAT:            s.PAT,
			Note:           s.Note,
			Region:         s.Region,
			UserRemaining:  s.UserRemaining,
			AddOnRemaining: s.AddOnRemaining,
			TotalRemaining: s.TotalRemaining,
			NextResetAtMs:  s.NextResetAtMs,
			CheckedAt:      s.CheckedAt,
			AutoCheckin:    s.AutoCheckin,
			CheckinTime:    s.CheckinTime,
		}
		if err := st.CreateAccount(&acc); err != nil {
			t.Fatal(err)
		}
	}

	m := New(cfg, st)
	t.Cleanup(func() { m.Close() })
	return m, st, cfg
}

func TestStrictRegionIsolationNeverFallsBackCrossRegion(t *testing.T) {
	m, _, _ := newTestPool(t,
		accountSeed{ID: "cn-1", PAT: "pat-cn-1", Note: "CN1", Region: upstream.RegionCN},
		accountSeed{ID: "gl-1", PAT: "pat-gl-1", Note: "GL1", Region: upstream.RegionGlobal},
	)

	// CN model must only resolve to CN account.
	res, ok := m.Resolve(upstream.RegionCN, "s1", "qwen4-max", nil)
	if !ok || res.AccountID != "cn-1" {
		t.Fatalf("expected cn-1, got (%+v, %v)", res, ok)
	}
	// Global model must only resolve to Global account.
	resG, ok := m.Resolve(upstream.RegionGlobal, "s1", "gl/qwen4-max", nil)
	if !ok || resG.AccountID != "gl-1" {
		t.Fatalf("expected gl-1, got (%+v, %v)", resG, ok)
	}

	// Disable GL account: Global request MUST fail (never fall back to CN!).
	if err := m.SetManualDisabled("gl-1", true); err != nil {
		t.Fatal(err)
	}
	if resFail, ok := m.Resolve(upstream.RegionGlobal, "s1", "gl/qwen4-max", nil); ok {
		t.Fatalf("must NEVER cross-region fall back to CN, got %+v", resFail)
	}

	// ClientsForRegion / ActiveRegions / HasRegionAccounts
	if cls := m.ClientsForRegion(upstream.RegionCN); len(cls) != 1 || cls[0].ID() != "cn-1" {
		t.Errorf("ClientsForRegion(cn) mismatch: %v", cls)
	}
	if cls := m.ClientsForRegion(upstream.RegionGlobal); len(cls) != 0 {
		t.Errorf("disabled global account should not appear in ClientsForRegion, got %d", len(cls))
	}
	if !m.HasRegionAccounts(upstream.RegionCN) || !m.HasRegionAccounts(upstream.RegionGlobal) {
		t.Error("HasRegionAccounts should be true for both configured regions")
	}
	if regions := m.ActiveRegions(); len(regions) != 2 || regions[0] != "cn" || regions[1] != "global" {
		t.Errorf("ActiveRegions = %v, want [cn global]", regions)
	}
}

func TestManagerD16OverflowEndToEndPreservesOriginalBinding(t *testing.T) {
	m, _, _ := newTestPool(t,
		accountSeed{ID: "acc-1", PAT: "pat-1", Region: upstream.RegionCN},
		accountSeed{ID: "acc-2", PAT: "pat-2", Region: upstream.RegionCN},
	)

	// First request binds s1 -> selected account.
	r1, ok := m.Resolve(upstream.RegionCN, "s1", "qwen4-max", nil)
	if !ok || r1.StickyHit || r1.Overflowed {
		t.Fatalf("unexpected initial resolve: %+v ok=%v", r1, ok)
	}
	primary := r1.AccountID
	m.NoteSuccess(primary, "s1", "qwen4-max", r1.Overflowed, 0, false)

	// Simulate primary in-flight == Capacity (1).
	m.AcquireInflight(primary)
	defer m.ReleaseInflight(primary)

	// Concurrent request on same session overflows to the idle account.
	r2, ok := m.Resolve(upstream.RegionCN, "s1", "qwen4-max", nil)
	if !ok || !r2.Overflowed || r2.StickyHit || r2.AccountID == primary {
		t.Fatalf("expected overflow to secondary account, got %+v ok=%v", r2, ok)
	}
	// Overflowed NoteSuccess MUST NOT overwrite original sticky binding!
	m.NoteSuccess(r2.AccountID, "s1", "qwen4-max", r2.Overflowed, 0, false)
	if bound, ok := m.router.BoundAccount("s1", "qwen4-max"); !ok || bound != primary {
		t.Errorf("original binding overwritten: got (%q, %v), want %q", bound, ok, primary)
	}
}

func TestManagerPassiveCreditsDeduction(t *testing.T) {
	m, _, _ := newTestPool(t,
		accountSeed{
			ID: "acc-1", PAT: "pat-1", Region: upstream.RegionCN,
			UserRemaining: 10, AddOnRemaining: 50, TotalRemaining: 60, CheckedAt: 100,
		},
	)

	// Non-billable does not deduct.
	m.NoteSuccess("acc-1", "s1", "qwen4-max", false, 5, false)
	snap, _ := m.AccountSnapshotOf("acc-1")
	if snap.TotalRemaining != 60 || snap.UserRemaining != 10 {
		t.Fatalf("non-billable should not deduct: total=%v user=%v", snap.TotalRemaining, snap.UserRemaining)
	}

	// Billable deducts both TotalRemaining and UserRemaining (>0).
	m.NoteSuccess("acc-1", "s1", "qwen4-max", false, 6.5, true)
	snap, _ = m.AccountSnapshotOf("acc-1")
	if snap.TotalRemaining != 53.5 || snap.UserRemaining != 3.5 {
		t.Fatalf("expected total=53.5 user=3.5, got total=%v user=%v", snap.TotalRemaining, snap.UserRemaining)
	}

	// Overshoot clamps UserRemaining at 0 while deducting TotalRemaining.
	m.NoteSuccess("acc-1", "s1", "qwen4-max", false, 10, true)
	snap, _ = m.AccountSnapshotOf("acc-1")
	if snap.TotalRemaining != 43.5 || snap.UserRemaining != 0 {
		t.Fatalf("expected total=43.5 user=0, got total=%v user=%v", snap.TotalRemaining, snap.UserRemaining)
	}

	// Clamps TotalRemaining at 0.
	m.NoteSuccess("acc-1", "s1", "qwen4-max", false, 100, true)
	snap, _ = m.AccountSnapshotOf("acc-1")
	if snap.TotalRemaining != 0 || snap.UserRemaining != 0 {
		t.Fatalf("expected 0/0, got total=%v user=%v", snap.TotalRemaining, snap.UserRemaining)
	}
}

func TestNoteErrorAllKindsAndMidStreamPenalties(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m, _, _ := newTestPool(t,
		accountSeed{ID: "acc-1", PAT: "pat-1", Region: upstream.RegionCN},
		accountSeed{ID: "acc-2", PAT: "pat-2", Region: upstream.RegionCN},
		accountSeed{ID: "acc-gl", PAT: "pat-gl", Region: upstream.RegionGlobal},
	)
	m.nowFn = func() time.Time { return now }
	m.router.nowFn = m.nowFn

	// 1. Non-punishing errors (BadParams, Server, Transport) never disable or cool.
	for _, kind := range []upstream.ChatErrKind{upstream.ErrKindBadParams, upstream.ErrKindServer, upstream.ErrKindTransport} {
		m.Bind("s-keep", "qwen4-max", "acc-1")
		for i := 0; i < 3; i++ {
			m.NoteError("acc-1", "s-keep", "qwen4-max", upstream.ClassifiedError{Kind: kind, Message: "err"})
		}
		if avail := m.Available(upstream.RegionCN, "qwen4-max"); len(avail) != 2 {
			t.Errorf("%v should not punish account/model, avail=%v", kind, avail)
		}
		if _, ok := m.router.BoundAccount("s-keep", "qwen4-max"); !ok {
			t.Errorf("%v should not unbind session", kind)
		}
	}

	// 2. ErrKindBusy (10605): default 15s model cool + unbinds (session, model) only.
	m.Bind("s-busy", "qwen4-max", "acc-1")
	m.Bind("s-busy", "glm-5.4", "acc-1")
	m.NoteError("acc-1", "s-busy", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindBusy, Message: "10605 busy"})
	if _, ok := m.router.BoundAccount("s-busy", "qwen4-max"); ok {
		t.Error("busy should unbind (session, qwen4-max)")
	}
	if _, ok := m.router.BoundAccount("s-busy", "glm-5.4"); !ok {
		t.Error("busy on qwen4-max must not unbind glm-5.4")
	}
	if avail := m.Available(upstream.RegionCN, "qwen4-max"); len(avail) != 1 || avail[0] != "acc-2" {
		t.Errorf("acc-1 should be cooled on qwen4-max, avail=%v", avail)
	}
	if avail := m.Available(upstream.RegionCN, "glm-5.4"); len(avail) != 2 {
		t.Errorf("acc-1 should still be available on glm-5.4, avail=%v", avail)
	}
	now = now.Add(16 * time.Second)
	if avail := m.Available(upstream.RegionCN, "qwen4-max"); len(avail) != 2 {
		t.Errorf("expected 15s busy cool to expire after 16s, avail=%v", avail)
	}

	// 3. Mid-stream ErrKindStreamReported wrapping ErrKindModelRate (429):
	// RetryAfter capped by PoolCoolMaxMinutes (360m) + unbinds (session, model).
	m.Bind("s-rate", "gl/qwen4-max", "acc-gl")
	m.NoteError("acc-gl", "s-rate", "GL/Qwen4-Max", upstream.ClassifiedError{
		Kind:       upstream.ErrKindStreamReported,
		InnerKind:  upstream.ErrKindModelRate,
		RetryAfter: 1000 * time.Hour,
		Message:    "429 rate limit",
	})
	if _, ok := m.router.BoundAccount("s-rate", "gl/qwen4-max"); ok {
		t.Error("mid-stream model rate should still unbind (session, gl/qwen4-max)")
	}
	snapGL, _ := m.AccountSnapshotOf("acc-gl")
	if len(snapGL.ModelCooldowns) != 1 || snapGL.ModelCooldowns[0].Model != "gl/qwen4-max" {
		t.Fatalf("expected gl/qwen4-max cooldown, got %+v", snapGL.ModelCooldowns)
	}
	if snapGL.ModelCooldowns[0].Until > now.Add(361*time.Minute).Unix() {
		t.Errorf("expected RetryAfter capped to PoolCoolMaxMinutes (360m), got until=%d", snapGL.ModelCooldowns[0].Until)
	}
	// ClearCool removes it.
	if err := m.ClearCool("acc-gl", "GL/Qwen4-Max"); err != nil {
		t.Fatal(err)
	}
	if avail := m.Available(upstream.RegionGlobal, "gl/qwen4-max"); len(avail) != 1 {
		t.Errorf("expected acc-gl available after ClearCool, avail=%v", avail)
	}

	// 4. ErrKindQuotaExhausted: streak==1 -> 60s model cool + unbind (session, model);
	//    NoteSuccess resets streak; streak>=2 -> AutoDisabled="quota" + drop ALL sessions.
	m.Bind("s-q1", "qwen4-max", "acc-1")
	m.Bind("s-q2", "glm-5.4", "acc-1")
	m.NoteError("acc-1", "s-q1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindQuotaExhausted, Message: "quota 1"})
	snap1, _ := m.AccountSnapshotOf("acc-1")
	if !snap1.Available || snap1.QuotaFailStreak != 1 {
		t.Fatalf("streak 1 should stay available with streak=1, got %+v", snap1)
	}
	if _, ok := m.router.BoundAccount("s-q1", "qwen4-max"); ok {
		t.Error("streak 1 should unbind (s-q1, qwen4-max)")
	}
	if _, ok := m.router.BoundAccount("s-q2", "glm-5.4"); !ok {
		t.Error("streak 1 should not drop other models")
	}
	// Success resets streak.
	m.NoteSuccess("acc-1", "s-q2", "glm-5.4", false, 0, false)
	snap1, _ = m.AccountSnapshotOf("acc-1")
	if snap1.QuotaFailStreak != 0 {
		t.Errorf("NoteSuccess must reset QuotaFailStreak, got %d", snap1.QuotaFailStreak)
	}
	// Two consecutive quota errors disable account and drop all sessions.
	m.Bind("s-q1", "qwen4-max", "acc-1")
	m.Bind("s-q2", "glm-5.4", "acc-1")
	m.NoteError("acc-1", "s-q1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindQuotaExhausted, Message: "quota 1"})
	m.NoteError("acc-1", "s-q1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindQuotaExhausted, Message: "quota 2"})
	snap1, _ = m.AccountSnapshotOf("acc-1")
	if snap1.Available || snap1.AutoDisabled != store.AutoDisabledQuota {
		t.Fatalf("streak 2 should auto-disable quota, got %+v", snap1)
	}
	if m.router.CountByAccount()["acc-1"] != 0 {
		t.Error("auto-disable must drop ALL sessions for acc-1")
	}

	// 5. ErrKindCredential: immediate AutoDisabled="credential" + drop ALL sessions.
	m.Bind("s-c1", "qwen4-max", "acc-2")
	m.Bind("s-c2", "glm-5.4", "acc-2")
	m.NoteError("acc-2", "s-c1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindCredential, Message: "401"})
	snap2, _ := m.AccountSnapshotOf("acc-2")
	if snap2.Available || snap2.AutoDisabled != store.AutoDisabledCredential {
		t.Fatalf("credential error must immediately disable, got %+v", snap2)
	}
	if m.router.CountByAccount()["acc-2"] != 0 {
		t.Error("credential disable must drop ALL sessions for acc-2")
	}
}

func TestManualDisabledOrthogonalityAndRestartPersistence(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}

	m := New(cfg, st)
	a1, err := m.AddAccount(context.Background(), "pat-1", "n1", upstream.RegionCN)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := m.AddAccount(context.Background(), "pat-2", "n2", upstream.RegionGlobal)
	if err != nil {
		t.Fatal(err)
	}

	// Auto-disable a1 via credential, then manually disable & re-enable -> clears AutoDisabled & streak.
	m.NoteError(a1.ID, "s1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindCredential, Message: "401"})
	if err := m.SetManualDisabled(a1.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetManualDisabled(a1.ID, false); err != nil {
		t.Fatal(err)
	}
	snap1, _ := m.AccountSnapshotOf(a1.ID)
	if snap1.ManualDisabled || snap1.AutoDisabled != "" || snap1.QuotaFailStreak != 0 || !snap1.Available {
		t.Fatalf("manual re-enable must clear AutoDisabled & QuotaFailStreak, got %+v", snap1)
	}

	// Leave a2 auto-disabled via credential and a1 manually disabled, close cleanly, reopen.
	if err := m.SetManualDisabled(a1.ID, true); err != nil {
		t.Fatal(err)
	}
	m.NoteError(a2.ID, "s2", "gl/qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindCredential, Message: "401"})
	m.Close() // drains async persistCh cleanly

	m2 := New(cfg, st)
	defer m2.Close()
	s1, ok1 := m2.AccountSnapshotOf(a1.ID)
	s2, ok2 := m2.AccountSnapshotOf(a2.ID)
	if !ok1 || !s1.ManualDisabled || s1.Available {
		t.Errorf("ManualDisabled did not persist across restart: %+v", s1)
	}
	if !ok2 || s2.AutoDisabled != store.AutoDisabledCredential || s2.Available {
		t.Errorf("AutoDisabled did not persist across restart: %+v", s2)
	}
}

func TestSeqStaleWriteGuardNeverOverwritesManualToggleOrDelete(t *testing.T) {
	m, st, _ := newTestPool(t,
		accountSeed{ID: "acc-1", PAT: "pat-1", Region: upstream.RegionCN},
		accountSeed{ID: "acc-2", PAT: "pat-2", Region: upstream.RegionCN},
	)

	// Case 1: Enqueue an older async snapshot with ManualDisabled=false,
	// then synchronously call SetManualDisabled(true) BEFORE the worker runs it.
	olderSeq := st.NextSeq()
	olderCopy := &store.Account{
		ID:             "acc-1",
		PAT:            "pat-1",
		Region:         upstream.RegionCN,
		ManualDisabled: false,
		AutoDisabled:   store.AutoDisabledCredential,
	}
	if err := m.SetManualDisabled("acc-1", true); err != nil {
		t.Fatal(err)
	}
	// Now enqueue the stale write from before SetManualDisabled.
	m.enqueuePersist(persistOp{seq: olderSeq, account: olderCopy})

	// Case 2: Enqueue an older async snapshot for acc-2, then DeleteAccount("acc-2").
	olderSeq2 := st.NextSeq()
	olderCopy2 := &store.Account{
		ID:           "acc-2",
		PAT:          "pat-2",
		Region:       upstream.RegionCN,
		AutoDisabled: store.AutoDisabledQuota,
	}
	if err := m.DeleteAccount("acc-2"); err != nil {
		t.Fatal(err)
	}
	m.enqueuePersist(persistOp{seq: olderSeq2, account: olderCopy2})

	// Drain worker via Close().
	m.Close()

	dbAcc1, err := st.GetAccount("acc-1")
	if err != nil || dbAcc1 == nil {
		t.Fatalf("acc-1 missing: %v", err)
	}
	if !dbAcc1.ManualDisabled {
		t.Errorf("stale async write overwrote ManualDisabled=true!")
	}
	if dbAcc1.AutoDisabled != "" {
		t.Errorf("stale async write overwrote AutoDisabled='', got %q", dbAcc1.AutoDisabled)
	}

	dbAcc2, err := st.GetAccount("acc-2")
	if err != nil {
		t.Fatal(err)
	}
	if dbAcc2 != nil {
		t.Errorf("stale async write resurrected deleted acc-2: %+v", dbAcc2)
	}
}

func TestUpdateNoteResetSessionsAndCleanupExpiredCools(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m, _, _ := newTestPool(t,
		accountSeed{ID: "acc-1", PAT: "pat-1", Note: "old", Region: upstream.RegionCN},
	)
	m.nowFn = func() time.Time { return now }

	if err := m.UpdateNote("acc-1", "renamed"); err != nil {
		t.Fatal(err)
	}
	snap, _ := m.AccountSnapshotOf("acc-1")
	if snap.Note != "renamed" {
		t.Errorf("note = %q, want renamed", snap.Note)
	}
	c, ok := m.ClientForAccount("acc-1")
	if !ok || c.Label() != "renamed(cn)" {
		t.Errorf("client label = %q, want renamed(cn)", c.Label())
	}

	m.NoteError("acc-1", "s1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindBusy})
	m.router.Bind("s1", "glm-5.4", "acc-1")
	if m.SessionCount() != 1 {
		t.Fatalf("SessionCount = %d, want 1", m.SessionCount())
	}
	m.ResetSessions()
	if m.SessionCount() != 0 {
		t.Errorf("SessionCount after ResetSessions = %d, want 0", m.SessionCount())
	}

	if removed := m.CleanupExpiredCools(now.Add(20 * time.Second)); removed != 1 {
		t.Errorf("CleanupExpiredCools removed = %d, want 1", removed)
	}
}

func TestCreditsSummaryOnlyCountsAvailableNonExceededAccounts(t *testing.T) {
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}

	accs := []store.Account{
		{ID: "cn-ok-1", PAT: "p1", Region: "cn", TotalCap: 2000, TotalRemaining: 1200.1},
		{ID: "cn-ok-2", PAT: "p2", Region: "cn", TotalCap: 1000, TotalRemaining: 300.2},
		{ID: "gl-ok", PAT: "p3", Region: "global", TotalCap: 1500, TotalRemaining: 500.05},
		{ID: "cn-manual-disabled", PAT: "p4", Region: "cn", TotalCap: 1000, TotalRemaining: 999, ManualDisabled: true},
		{ID: "cn-auto-cred", PAT: "p5", Region: "cn", TotalCap: 1000, TotalRemaining: 888, AutoDisabled: store.AutoDisabledCredential},
		{ID: "cn-auto-quota", PAT: "p6", Region: "cn", TotalCap: 1000, TotalRemaining: 777, AutoDisabled: store.AutoDisabledQuota},
		{ID: "gl-exceeded", PAT: "p7", Region: "global", TotalCap: 1000, TotalRemaining: 666, IsExceeded: true},
	}
	for i := range accs {
		if err := st.CreateAccount(&accs[i]); err != nil {
			t.Fatal(err)
		}
	}

	m := New(cfg, st, WithClock(func() time.Time { return now }))
	t.Cleanup(m.Close)

	// Per-model cooldown is temporary and should NOT exclude the account's available credits.
	m.NoteError("cn-ok-1", "s1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindBusy})

	sum := m.CreditsSummary()
	if sum.TotalAccounts != 7 || sum.AvailableAccounts != 3 {
		t.Fatalf("accounts = %d/%d, want 3/7", sum.AvailableAccounts, sum.TotalAccounts)
	}
	if sum.TotalRemaining != 2000.35 {
		t.Fatalf("TotalRemaining = %v, want 2000.35", sum.TotalRemaining)
	}
	if sum.TotalCap != 4500 {
		t.Fatalf("TotalCap = %v, want 4500", sum.TotalCap)
	}
	if sum.CNRemaining != 1500.3 || sum.GlobalRemaining != 500.05 {
		t.Fatalf("region split = cn:%v global:%v, want 1500.3 / 500.05", sum.CNRemaining, sum.GlobalRemaining)
	}

	// Passive credit deduction on NoteSuccess should immediately reduce CreditsSummary.
	m.NoteSuccess("cn-ok-1", "s1", "qwen4-max", false, 0.35, true)
	after := m.CreditsSummary()
	if after.TotalRemaining != 2000 {
		t.Fatalf("TotalRemaining after deduction = %v, want 2000", after.TotalRemaining)
	}
}
