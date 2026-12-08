package pool

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strings"
	"sync"
	"time"

	"qoder2api/internal/config"
	"qoder2api/internal/upstream"
)

const checkinErrorRetryCooldown = 30 * time.Minute

// ManualCheckin triggers an immediate daily check-in for accountID, guarded by
// a per-account single-flight lock so concurrent manual/scheduled runs cannot
// run the same account simultaneously.
func (m *Manager) ManualCheckin(ctx context.Context, accountID string) (upstream.CheckinResult, error) {
	if !m.tryAcquireCheckin(accountID) {
		return upstream.CheckinResult{}, ErrCheckinInProgress
	}
	defer m.releaseCheckin(accountID)

	return m.runCheckinAt(ctx, accountID, m.now())
}

// UpdateCheckinSetting updates an account's auto_checkin flag and optional HH:MM
// checkin_time in SQLite and in memory.
func (m *Manager) UpdateCheckinSetting(accountID string, autoCheckin bool, checkinTime string) error {
	trimmed := strings.TrimSpace(checkinTime)
	if trimmed != "" {
		if err := config.ValidateCheckinTime(trimmed); err != nil {
			return err
		}
	}
	if err := m.st.UpdateAccountCheckinSetting(accountID, autoCheckin, trimmed); err != nil {
		return err
	}
	m.mu.Lock()
	if st := m.accounts[accountID]; st != nil {
		st.AutoCheckin = autoCheckin
		st.CheckinTime = trimmed
	}
	m.mu.Unlock()
	return nil
}

// RunDueCheckins finds all accounts whose daily check-in slot has passed at now
// and runs their check-ins concurrently (one goroutine per due account, guarded
// by the per-account single-flight lock).
func (m *Manager) RunDueCheckins(ctx context.Context, now time.Time) {
	defaultTime := config.DefaultCheckinTime
	if m.cfg != nil {
		if t := strings.TrimSpace(m.cfg.Get().DefaultCheckinTime); t != "" {
			defaultTime = t
		}
	}

	type dueTarget struct {
		id string
	}
	var targets []dueTarget

	m.mu.RLock()
	for _, id := range m.members {
		st := m.accounts[id]
		if st == nil {
			continue
		}
		configured := strings.TrimSpace(st.CheckinTime)
		if configured == "" {
			configured = defaultTime
		}
		if checkinDue(st, configured, now) {
			targets = append(targets, dueTarget{id: id})
		}
	}
	m.mu.RUnlock()

	if len(targets) == 0 {
		return
	}

	var wg sync.WaitGroup
	for _, target := range targets {
		if ctx.Err() != nil {
			break
		}
		if !m.tryAcquireCheckin(target.id) {
			continue
		}
		wg.Add(1)
		accountID := target.id
		go func() {
			defer wg.Done()
			defer m.releaseCheckin(accountID)

			runCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			res, err := m.runCheckinAt(runCtx, accountID, now)
			if err != nil {
				slog.Warn("pool: scheduled checkin failed", "account_id", accountID, "error", err)
				return
			}
			slog.Info("pool: scheduled checkin completed", "account_id", accountID, "status", res.Status, "msg", res.Message)
		}()
	}
	wg.Wait()
}

func (m *Manager) runCheckinAt(ctx context.Context, accountID string, at time.Time) (upstream.CheckinResult, error) {
	m.mu.RLock()
	st := m.accounts[accountID]
	client := m.clients[accountID]
	m.mu.RUnlock()

	if st == nil {
		return upstream.CheckinResult{}, fmt.Errorf("%w: %s", ErrNoAccount, accountID)
	}
	if client == nil && m.checkinFn == nil {
		err := errors.New("无法创建账号会话")
		m.recordCheckinOutcome(accountID, "error", err.Error(), at.Unix())
		return upstream.CheckinResult{}, err
	}

	call := m.checkinFn
	if call == nil {
		call = func(c context.Context, cl *upstream.Client) (upstream.CheckinResult, error) {
			return cl.Checkin(c)
		}
	}

	res, err := call(ctx, client)
	nowUnix := at.Unix()
	if err != nil {
		m.recordCheckinOutcome(accountID, "error", err.Error(), nowUnix)
		return upstream.CheckinResult{}, err
	}
	m.recordCheckinOutcome(accountID, res.Status, res.Message, nowUnix)
	return res, nil
}

func (m *Manager) recordCheckinOutcome(accountID, status, msg string, at int64) {
	msg = truncRunes(msg, 200)
	if err := m.st.RecordAccountCheckin(accountID, status, msg, at); err != nil {
		slog.Warn("pool: record checkin failed", "account_id", accountID, "error", err)
	}
	m.mu.Lock()
	if st := m.accounts[accountID]; st != nil {
		st.LastCheckinAt = at
		st.LastCheckinStatus = status
		st.LastCheckinMsg = msg
	}
	m.mu.Unlock()
}

func (m *Manager) tryAcquireCheckin(accountID string) bool {
	m.checkinMu.Lock()
	defer m.checkinMu.Unlock()
	if m.checkinRunning[accountID] {
		return false
	}
	m.checkinRunning[accountID] = true
	return true
}

func (m *Manager) releaseCheckin(accountID string) {
	m.checkinMu.Lock()
	delete(m.checkinRunning, accountID)
	m.checkinMu.Unlock()
}

// checkinDue reports whether st is due for its daily automatic check-in at now.
// Accounts with status "success", "already", or "skipped" today are NOT re-run;
// a previous "error" today is retried after checkinErrorRetryCooldown (30m).
func checkinDue(st *AccountState, configuredTime string, now time.Time) bool {
	if st == nil || !st.AutoCheckin || strings.TrimSpace(st.PAT) == "" {
		return false
	}
	due, ok := checkinSlot(configuredTime, st.ID, now)
	if !ok || now.Before(due) {
		return false
	}
	if st.LastCheckinAt > 0 {
		last := time.Unix(st.LastCheckinAt, 0).In(now.Location())
		sameDay := last.Year() == now.Year() && last.YearDay() == now.YearDay()
		if sameDay {
			if st.LastCheckinStatus != "error" {
				return false
			}
			if now.Sub(last) < checkinErrorRetryCooldown {
				return false
			}
		}
	}
	return true
}

// checkinSlot resolves a configured "HH:MM" into today's instant in now's location
// with deterministic FNV-1a sub-minute jitter [0..59] seconds per accountID.
func checkinSlot(value, accountID string, now time.Time) (time.Time, bool) {
	parsed, err := time.Parse("15:04", strings.TrimSpace(value))
	if err != nil {
		return time.Time{}, false
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(accountID))
	jitterSec := int(h.Sum32() % 60)
	return time.Date(now.Year(), now.Month(), now.Day(),
		parsed.Hour(), parsed.Minute(), jitterSec, 0, now.Location()), true
}
