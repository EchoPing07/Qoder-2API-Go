package pool

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

func TestProbeAccountAutoRecoveryAndOrthogonalManualDisabled(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m, _, _ := newTestPool(t,
		accountSeed{ID: "acc-quota", PAT: "pat-q", Region: upstream.RegionCN},
		accountSeed{ID: "acc-cred", PAT: "pat-c", Region: upstream.RegionCN},
		accountSeed{ID: "acc-manual", PAT: "pat-m", Region: upstream.RegionCN},
	)
	m.nowFn = func() time.Time { return now }

	// Seed initial auto/manual states.
	m.NoteError("acc-quota", "s1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindQuotaExhausted, Message: "q1"})
	m.NoteError("acc-quota", "s1", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindQuotaExhausted, Message: "q2"})
	m.NoteError("acc-cred", "s2", "qwen4-max", upstream.ClassifiedError{Kind: upstream.ErrKindCredential, Message: "401"})
	if err := m.SetManualDisabled("acc-manual", true); err != nil {
		t.Fatal(err)
	}

	var probeCalls atomic.Int32
	m.probeFn = func(_ context.Context, cl *upstream.Client) (*upstream.AccountStatus, error) {
		probeCalls.Add(1)
		switch cl.ID() {
		case "acc-quota":
			return &upstream.AccountStatus{
				Plan:            "pro",
				UserTag:         "Pro",
				NextResetAtMs:   now.Add(24 * time.Hour).UnixMilli(),
				IsQuotaExceeded: false,
				UserQuota:       &upstream.Quota{Total: 2000, Remaining: 0},
				AddOnQuota:      &upstream.Quota{Total: 500, Remaining: 300},
				OrgResourcePackage: &upstream.OrgResourcePackage{
					Cap:       1000,
					Remaining: 800,
					Available: false, // must NOT count toward TotalRemaining when Available==false
				},
			}, nil
		case "acc-cred":
			return &upstream.AccountStatus{
				Plan:            "free",
				IsQuotaExceeded: false,
				UserQuota:       &upstream.Quota{Total: 100, Remaining: 0},
			}, nil
		default:
			return nil, errors.New("unexpected probe call")
		}
	}

	// 1. ManualDisabled account must be skipped without calling upstream or altering ManualDisabled.
	resManual, err := m.ProbeAccount(context.Background(), "acc-manual", false)
	if err != nil || !resManual.Skipped || !resManual.Disabled {
		t.Fatalf("manual disabled should be skipped, got %+v err=%v", resManual, err)
	}
	if probeCalls.Load() != 0 {
		t.Errorf("manual disabled must not hit upstream, calls=%d", probeCalls.Load())
	}

	// 2. AutoDisabled="quota" recovers when !IsExceeded && TotalRemaining > 0.
	resQ, err := m.ProbeAccount(context.Background(), "acc-quota", false)
	if err != nil || !resQ.OK || resQ.Disabled {
		t.Fatalf("acc-quota should auto-recover, got %+v err=%v", resQ, err)
	}
	snapQ, _ := m.AccountSnapshotOf("acc-quota")
	if !snapQ.Available || snapQ.AutoDisabled != "" || snapQ.QuotaFailStreak != 0 {
		t.Errorf("acc-quota state not cleared: %+v", snapQ)
	}
	if snapQ.TotalRemaining != 300 || snapQ.UserRemaining != 0 || snapQ.AddOnRemaining != 300 {
		t.Errorf("quota aggregation mismatch (unavailable org must be excluded): %+v", snapQ)
	}

	// 3. AutoDisabled="credential" recovers on probe success.
	resC, err := m.ProbeAccount(context.Background(), "acc-cred", false)
	if err != nil || !resC.OK || resC.Disabled {
		t.Fatalf("acc-cred should recover on probe success, got %+v err=%v", resC, err)
	}
	snapC, _ := m.AccountSnapshotOf("acc-cred")
	if !snapC.Available || snapC.AutoDisabled != "" {
		t.Errorf("acc-cred should be available after probe success: %+v", snapC)
	}

	// 4. ManualDisabled remains disabled after ProbeAll.
	_ = m.ProbeAll(context.Background(), false)
	snapM, _ := m.AccountSnapshotOf("acc-manual")
	if !snapM.ManualDisabled || snapM.Available {
		t.Errorf("ProbeAll must NEVER clear ManualDisabled: %+v", snapM)
	}
}

func TestProbeNetworkErrorNeverDisablesAndIsExceededDisables(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m, _, _ := newTestPool(t,
		accountSeed{ID: "acc-1", PAT: "pat-1", Region: upstream.RegionCN, TotalRemaining: 250, CheckedAt: 100},
	)
	m.nowFn = func() time.Time { return now }

	// Network timeout: must NOT disable and must preserve existing quota snapshot.
	m.probeFn = func(_ context.Context, _ *upstream.Client) (*upstream.AccountStatus, error) {
		return nil, context.DeadlineExceeded
	}
	resNet, err := m.ProbeAccount(context.Background(), "acc-1", false)
	if err != nil || resNet.OK || resNet.Disabled {
		t.Fatalf("network error should not disable healthy account, got %+v err=%v", resNet, err)
	}
	snap, _ := m.AccountSnapshotOf("acc-1")
	if !snap.Available || snap.AutoDisabled != "" || snap.TotalRemaining != 250 {
		t.Errorf("network error mutated availability or wiped quota: %+v", snap)
	}

	// IsExceeded == true: sets AutoDisabled="quota" and unbinds all sessions.
	m.Bind("s1", "qwen4-max", "acc-1")
	m.probeFn = func(_ context.Context, _ *upstream.Client) (*upstream.AccountStatus, error) {
		return &upstream.AccountStatus{
			IsQuotaExceeded: true,
			UserQuota:       &upstream.Quota{Total: 100, Remaining: 0},
		}, nil
	}
	resEx, err := m.ProbeAccount(context.Background(), "acc-1", false)
	if err != nil || resEx.OK || !resEx.Disabled || resEx.Reason != store.AutoDisabledQuota {
		t.Fatalf("expected IsExceeded -> quota disable, got %+v err=%v", resEx, err)
	}
	if m.SessionCount() != 0 {
		t.Errorf("IsExceeded probe must unbind all sessions, got %d", m.SessionCount())
	}

	// If IsExceeded becomes false but TotalRemaining == 0, AutoDisabled="quota" stays disabled.
	m.probeFn = func(_ context.Context, _ *upstream.Client) (*upstream.AccountStatus, error) {
		return &upstream.AccountStatus{
			IsQuotaExceeded: false,
			UserQuota:       &upstream.Quota{Total: 100, Remaining: 0},
		}, nil
	}
	_, _ = m.ProbeAccount(context.Background(), "acc-1", false)
	snap, _ = m.AccountSnapshotOf("acc-1")
	if snap.AutoDisabled != store.AutoDisabledQuota {
		t.Errorf("quota should not recover while TotalRemaining == 0, got %q", snap.AutoDisabled)
	}

	// AuthError during probe sets AutoDisabled="credential".
	if err := m.SetManualDisabled("acc-1", false); err != nil {
		t.Fatal(err)
	}
	m.probeFn = func(_ context.Context, _ *upstream.Client) (*upstream.AccountStatus, error) {
		return nil, &upstream.AuthError{StatusCode: 401, Detail: "invalid token"}
	}
	resAuth, err := m.ProbeAccount(context.Background(), "acc-1", false)
	if err != nil || resAuth.Reason != store.AutoDisabledCredential {
		t.Fatalf("expected credential disable on 401, got %+v err=%v", resAuth, err)
	}
}

func TestProbeManualRateLimit30Seconds(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m, _, _ := newTestPool(t, accountSeed{ID: "acc-1", PAT: "pat-1", Region: upstream.RegionCN})
	m.nowFn = func() time.Time { return now }
	m.probeFn = func(_ context.Context, _ *upstream.Client) (*upstream.AccountStatus, error) {
		return &upstream.AccountStatus{UserQuota: &upstream.Quota{Total: 100, Remaining: 50}}, nil
	}

	if _, err := m.ProbeAccount(context.Background(), "acc-1", true); err != nil {
		t.Fatalf("first manual probe failed: %v", err)
	}
	now = now.Add(15 * time.Second)
	if _, err := m.ProbeAccount(context.Background(), "acc-1", true); !errors.Is(err, ErrProbeTooFrequent) {
		t.Errorf("expected ErrProbeTooFrequent at +15s, got %v", err)
	}
	// Non-manual probe bypasses manual anti-spam limit.
	if res, err := m.ProbeAccount(context.Background(), "acc-1", false); err != nil || !res.OK {
		t.Errorf("background probe should not be blocked by manual rate limit: %+v err=%v", res, err)
	}
	now = now.Add(20 * time.Second) // +35s total
	if res, err := m.ProbeAccount(context.Background(), "acc-1", true); err != nil || !res.OK {
		t.Errorf("manual probe after 30s should succeed: %+v err=%v", res, err)
	}
}

func TestCheckinDedupJitterRetryAndSingleFlight(t *testing.T) {
	m, _, _ := newTestPool(t,
		accountSeed{ID: "acc-auto", PAT: "pat-1", Region: upstream.RegionCN, AutoCheckin: true, CheckinTime: "10:15"},
		accountSeed{ID: "acc-off", PAT: "pat-2", Region: upstream.RegionCN, AutoCheckin: false, CheckinTime: "10:15"},
	)

	var calls atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)
	m.checkinFn = func(_ context.Context, cl *upstream.Client) (upstream.CheckinResult, error) {
		calls.Add(1)
		if shouldFail.Load() {
			return upstream.CheckinResult{}, errors.New("temporary checkin error")
		}
		return upstream.CheckinResult{Status: "success", Message: "签到成功 +10 积分", RewardCredits: 10}, nil
	}

	day1Base := time.Date(2026, 12, 8, 10, 14, 59, 0, cstLocation)
	// Before slot: must not run.
	m.RunDueCheckins(context.Background(), day1Base)
	if calls.Load() != 0 {
		t.Fatalf("before 10:15 should not run, calls=%d", calls.Load())
	}

	// Deterministic sub-minute jitter check: exact slot time triggers it, 1s before does not.
	slot, ok := checkinSlot("10:15", "acc-auto", day1Base)
	if !ok {
		t.Fatal("checkinSlot invalid")
	}
	m.RunDueCheckins(context.Background(), slot.Add(-time.Second))
	if calls.Load() != 0 {
		t.Fatalf("1s before jittered slot should not run, calls=%d", calls.Load())
	}

	// At slot: runs and fails -> recorded as "error".
	m.RunDueCheckins(context.Background(), slot)
	if calls.Load() != 1 {
		t.Fatalf("expected 1 checkin call at slot, got %d", calls.Load())
	}
	snap, _ := m.AccountSnapshotOf("acc-auto")
	if snap.LastCheckinStatus != "error" {
		t.Errorf("expected error status, got %q", snap.LastCheckinStatus)
	}

	// +20m (<30m error retry cooldown): skipped.
	shouldFail.Store(false)
	m.RunDueCheckins(context.Background(), slot.Add(20*time.Minute))
	if calls.Load() != 1 {
		t.Fatalf("within 30m error cooldown must not retry, calls=%d", calls.Load())
	}

	// +31m (>=30m error retry cooldown): retried and succeeds!
	m.RunDueCheckins(context.Background(), slot.Add(31*time.Minute))
	if calls.Load() != 2 {
		t.Fatalf("after 30m error cooldown should retry, calls=%d", calls.Load())
	}
	snap, _ = m.AccountSnapshotOf("acc-auto")
	if snap.LastCheckinStatus != "success" {
		t.Errorf("expected success status, got %q", snap.LastCheckinStatus)
	}

	// Same day after success: skipped.
	m.RunDueCheckins(context.Background(), slot.Add(2*time.Hour))
	if calls.Load() != 2 {
		t.Fatalf("same-day already-ok must not re-run, calls=%d", calls.Load())
	}

	// Next day after slot: runs again.
	nextDaySlot := slot.Add(24 * time.Hour)
	m.RunDueCheckins(context.Background(), nextDaySlot)
	if calls.Load() != 3 {
		t.Fatalf("next day should run again, calls=%d", calls.Load())
	}

	// Per-account single-flight mutex blocks concurrent ManualCheckin on same account.
	started := make(chan struct{})
	release := make(chan struct{})
	m.checkinFn = func(_ context.Context, _ *upstream.Client) (upstream.CheckinResult, error) {
		close(started)
		<-release
		return upstream.CheckinResult{Status: "already", Message: "今日已签到"}, nil
	}
	errCh := make(chan error, 1)
	go func() {
		_, err := m.ManualCheckin(context.Background(), "acc-auto")
		errCh <- err
	}()
	<-started
	if _, err := m.ManualCheckin(context.Background(), "acc-auto"); !errors.Is(err, ErrCheckinInProgress) {
		t.Errorf("concurrent ManualCheckin expected ErrCheckinInProgress, got %v", err)
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Errorf("first ManualCheckin failed: %v", err)
	}
}
