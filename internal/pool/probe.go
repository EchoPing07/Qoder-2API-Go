package pool

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

const manualProbeMinInterval = 30 * time.Second

// ProbeResult describes the outcome of probing one account's session and quota.
type ProbeResult struct {
	AccountID string       `json:"account_id"`
	OK        bool         `json:"ok"`
	Disabled  bool         `json:"disabled"`
	Reason    string       `json:"reason"`
	Msg       string       `json:"msg"`
	Skipped   bool         `json:"skipped"`
	Quota     AccountQuota `json:"quota"`
}

// ProbeAccount probes a single account's session and quota outside Manager.mu.
//
// Invariants (§9, §10.1):
//   - If manual=true, enforces a 30s per-account rate limit (ErrProbeTooFrequent).
//   - Never probes or clears ManualDisabled accounts.
//   - Calls client.ProbeAccountStatus(ctx) outside Manager.mu.
//   - Updates AccountQuota and persists asynchronously with monotonic seq.
//   - Auto-recovers AutoDisabled="quota" if !IsExceeded && TotalRemaining > 0.
//   - Auto-recovers AutoDisabled="credential" on probe success (and sets "quota" if IsExceeded).
//   - Sets AutoDisabled="quota" and drops all session bindings if IsExceeded.
//   - On credential errors (401/403), sets AutoDisabled="credential" and drops all bindings.
//   - On network/timeout/5xx errors, NEVER modifies AutoDisabled or ManualDisabled.
func (m *Manager) ProbeAccount(ctx context.Context, accountID string, manual bool) (ProbeResult, error) {
	res := ProbeResult{AccountID: accountID}
	now := m.now()

	m.mu.RLock()
	st, exists := m.accounts[accountID]
	client := m.clients[accountID]
	var (
		manualDisabled bool
		prevAuto       string
		prevQuota      AccountQuota
	)
	if exists && st != nil {
		manualDisabled = st.ManualDisabled
		prevAuto = st.AutoDisabled
		prevQuota = st.Quota
	}
	m.mu.RUnlock()

	if !exists || st == nil {
		res.Msg = "账号不存在"
		return res, ErrNoAccount
	}
	if manualDisabled {
		res.Skipped = true
		res.Disabled = true
		res.Reason = "manual"
		res.Msg = "已手动禁用，探测不会自动恢复"
		res.Quota = prevQuota
		return res, nil
	}

	if manual {
		if prev, ok := m.probeLimit.Load(accountID); ok {
			if pt, ok := prev.(time.Time); ok && now.Sub(pt) < manualProbeMinInterval {
				return res, ErrProbeTooFrequent
			}
		}
		m.probeLimit.Store(accountID, now)
	}

	if client == nil && m.probeFn == nil {
		res.Disabled = prevAuto != ""
		res.Reason = prevAuto
		res.Msg = "上游客户端未初始化"
		res.Quota = prevQuota
		return res, nil
	}

	probeCall := m.probeFn
	if probeCall == nil {
		probeCall = func(c context.Context, cl *upstream.Client) (*upstream.AccountStatus, error) {
			return cl.ProbeAccountStatus(c)
		}
	}

	status, err := probeCall(ctx, client)
	nowUnix := m.now().Unix()

	if err != nil {
		classified := upstream.ClassifyChatError(err)
		if classified.Kind == upstream.ErrKindCredential {
			msg := truncRunes(nonEmpty(classified.Message, err.Error()), 200)
			var persistAcct *store.Account
			var seq int64

			m.mu.Lock()
			if cur := m.accounts[accountID]; cur != nil {
				if cur.AutoDisabled != store.AutoDisabledCredential {
					cur.AutoDisabled = store.AutoDisabledCredential
					cur.AutoDisabledAt = nowUnix
				}
				cur.AutoDisabledMsg = truncRunes(nonEmpty(classified.Message, "凭证已失效且刷新失败（探测确认）"), 200)
				cur.LastProbeOK = false
				cur.LastProbeMsg = msg
				persistAcct = cur.toStoreAccount()
				seq = m.st.NextSeq()
			}
			m.mu.Unlock()

			if persistAcct != nil {
				m.enqueuePersist(persistOp{seq: seq, account: persistAcct})
			}
			m.router.DropAccount(accountID)

			res.OK = false
			res.Disabled = true
			res.Reason = store.AutoDisabledCredential
			res.Msg = msg
			res.Quota = prevQuota
			return res, nil
		}

		// Transient/network/5xx error: record probe message only, NEVER disable.
		msg := truncRunes("probe failed: "+err.Error(), 200)
		var persistAcct *store.Account
		var seq int64
		var curDisabled bool
		var curReason string

		m.mu.Lock()
		if cur := m.accounts[accountID]; cur != nil {
			cur.LastProbeOK = false
			cur.LastProbeMsg = msg
			curReason = cur.AutoDisabled
			curDisabled = cur.ManualDisabled || cur.AutoDisabled != ""
			persistAcct = cur.toStoreAccount()
			seq = m.st.NextSeq()
		}
		m.mu.Unlock()

		if persistAcct != nil {
			m.enqueuePersist(persistOp{seq: seq, account: persistAcct})
		}

		res.OK = false
		res.Disabled = curDisabled
		res.Reason = curReason
		res.Msg = msg
		res.Quota = prevQuota
		return res, nil
	}

	q := quotaFromAccountStatus(status, nowUnix)
	var (
		persistAcct  *store.Account
		seq          int64
		dropSessions bool
		recoveredWas string
		curDisabled  bool
		curReason    string
		okFlag       bool
		msg          string
	)

	if q.IsExceeded {
		okFlag = false
		msg = "quota exceeded"
	} else {
		okFlag = true
		msg = fmt.Sprintf("credit=%.2f", q.TotalRemaining)
	}

	m.mu.Lock()
	if cur := m.accounts[accountID]; cur != nil {
		cur.Quota = q
		cur.LastProbeOK = okFlag
		cur.LastProbeMsg = msg

		if q.IsExceeded {
			if cur.AutoDisabled != store.AutoDisabledQuota {
				cur.AutoDisabled = store.AutoDisabledQuota
				cur.AutoDisabledAt = nowUnix
			}
			cur.AutoDisabledMsg = "额度已用尽（探测确认）"
			dropSessions = true
		} else {
			switch cur.AutoDisabled {
			case store.AutoDisabledQuota:
				if q.TotalRemaining > 0 {
					recoveredWas = cur.AutoDisabled
					cur.AutoDisabled = ""
					cur.AutoDisabledAt = 0
					cur.AutoDisabledMsg = ""
					cur.QuotaFailStreak = 0
				}
			case store.AutoDisabledCredential:
				recoveredWas = cur.AutoDisabled
				cur.AutoDisabled = ""
				cur.AutoDisabledAt = 0
				cur.AutoDisabledMsg = ""
				cur.QuotaFailStreak = 0
			default:
				if q.TotalRemaining > 0 {
					cur.QuotaFailStreak = 0
				}
			}
		}

		curReason = cur.AutoDisabled
		if cur.ManualDisabled && curReason == "" {
			curReason = "manual"
		}
		curDisabled = cur.ManualDisabled || cur.AutoDisabled != ""
		persistAcct = cur.toStoreAccount()
		seq = m.st.NextSeq()
	}
	m.mu.Unlock()

	if persistAcct != nil {
		m.enqueuePersist(persistOp{seq: seq, account: persistAcct})
	}
	if dropSessions {
		m.router.DropAccount(accountID)
	}
	if recoveredWas != "" {
		slog.Info("pool: probe auto-recovered account", "account_id", accountID, "was", recoveredWas, "total_remaining", q.TotalRemaining)
	}

	res.OK = okFlag
	res.Disabled = curDisabled
	res.Reason = curReason
	res.Msg = msg
	res.Quota = q
	return res, nil
}

// ProbeAll probes all pool accounts (skipping ManualDisabled accounts inside ProbeAccount).
func (m *Manager) ProbeAll(ctx context.Context, manual bool) []ProbeResult {
	members := m.Members()
	out := make([]ProbeResult, 0, len(members))
	for _, id := range members {
		if ctx.Err() != nil {
			break
		}
		res, err := m.ProbeAccount(ctx, id, manual)
		if err != nil {
			res.Msg = err.Error()
		}
		out = append(out, res)
	}
	return out
}

// DueProbeAccounts returns IDs of non-manually-disabled accounts whose
// CheckedAt is 0 or older than interval at now.
func (m *Manager) DueProbeAccounts(now time.Time, interval time.Duration) []string {
	nowUnix := now.Unix()
	intervalSec := int64(interval.Seconds())
	m.mu.RLock()
	defer m.mu.RUnlock()
	var due []string
	for _, id := range m.members {
		st := m.accounts[id]
		if st == nil || st.ManualDisabled {
			continue
		}
		if st.Quota.CheckedAt == 0 || (intervalSec > 0 && nowUnix-st.Quota.CheckedAt >= intervalSec) {
			due = append(due, id)
		}
	}
	return due
}
