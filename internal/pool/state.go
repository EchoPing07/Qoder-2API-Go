// Package pool implements Qoder-2API-Go's dual-region account pool,
// orthogonal 3D state machine (manual disabled, auto disabled, per-model
// cooldowns), sticky session routing with D16 concurrency overflow, passive
// credit deduction, account probing, and daily check-in scheduling.
package pool

import (
	"math"
	"strings"

	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

// AccountQuota holds an account's latest authoritative (and passively updated)
// credit balance and billing cycle reset metadata.
type AccountQuota struct {
	TotalRemaining float64 `json:"total_remaining"`
	TotalCap       float64 `json:"total_cap"`
	UserRemaining  float64 `json:"user_remaining"`
	UserTotal      float64 `json:"user_total"`
	AddOnTotal     float64 `json:"addon_total"`
	AddOnRemaining float64 `json:"addon_remaining"`
	OrgCap         float64 `json:"org_cap"`
	OrgRemaining   float64 `json:"org_remaining"`
	OrgAvailable   bool    `json:"org_available"`
	NextResetAtMs  int64   `json:"next_reset_at_ms"`
	IsExceeded     bool    `json:"is_exceeded"`
	Plan           string  `json:"plan"`
	UserTag        string  `json:"user_tag"`
	OrgName        string  `json:"org_name"`
	CheckedAt      int64   `json:"checked_at"`
}

// AccountState represents the in-memory runtime state of one pooled account.
//
// Orthogonal 3D availability (§6.1, D8):
//  1. Region match (account.Region == targetRegion)
//  2. Account-level availability: !ManualDisabled && AutoDisabled == ""
//  3. Model-level availability: (accountID, canonicalExternalModel) not cooling
type AccountState struct {
	ID        string
	PAT       string
	Note      string
	Region    string
	CreatedAt int64

	// Manual domain: only modified by explicit user action, never by probes.
	ManualDisabled   bool
	ManualDisabledAt int64

	// Auto domain: error-driven disablement & probe-driven recovery.
	AutoDisabled    string // "" | store.AutoDisabledQuota | store.AutoDisabledCredential
	AutoDisabledAt  int64
	AutoDisabledMsg string
	QuotaFailStreak int

	// Quota & probe domain.
	Quota        AccountQuota
	LastProbeOK  bool
	LastProbeMsg string

	// Daily check-in domain.
	AutoCheckin       bool
	CheckinTime       string
	LastCheckinAt     int64
	LastCheckinStatus string
	LastCheckinMsg    string

	// Observation counters (in-memory only, reset on restart).
	SuccessCount int64
	ErrorCount   int64
	LastUsedAt   int64
}

// Available reports whether the account is enabled at the account level
// (neither manually disabled nor auto-disabled). Model-level cooldowns are
// tracked separately in Manager.cools.
func (s *AccountState) Available() bool {
	return s != nil && !s.ManualDisabled && s.AutoDisabled == ""
}

// CoolView describes an active per-(account, model) cooldown for admin display.
type CoolView struct {
	Model   string `json:"model"`
	Code    string `json:"code"`
	Until   int64  `json:"until"`
	ResetAt int64  `json:"reset_at"`
	Reason  string `json:"reason"`
	Hits    int    `json:"hits"`
}

// AccountSnapshot is a safe, credential-free read-only view of an account for
// admin APIs and monitoring.
type AccountSnapshot struct {
	ID        string `json:"id"`
	Note      string `json:"note"`
	Region    string `json:"region"`
	CreatedAt int64  `json:"created_at"`

	ManualDisabled   bool   `json:"manual_disabled"`
	ManualDisabledAt int64  `json:"manual_disabled_at"`
	AutoDisabled     string `json:"auto_disabled"`
	AutoDisabledAt   int64  `json:"auto_disabled_at"`
	AutoDisabledMsg  string `json:"auto_disabled_msg"`
	QuotaFailStreak  int    `json:"quota_fail_streak"`
	Available        bool   `json:"available"`

	Plan           string  `json:"plan"`
	UserTag        string  `json:"user_tag"`
	OrgName        string  `json:"org_name"`
	TotalCap       float64 `json:"total_cap"`
	TotalRemaining float64 `json:"total_remaining"`
	UserTotal      float64 `json:"user_total"`
	UserRemaining  float64 `json:"user_remaining"`
	AddOnTotal     float64 `json:"addon_total"`
	AddOnRemaining float64 `json:"addon_remaining"`
	OrgCap         float64 `json:"org_cap"`
	OrgRemaining   float64 `json:"org_remaining"`
	OrgAvailable   bool    `json:"org_available"`
	NextResetAtMs  int64   `json:"next_reset_at_ms"`
	IsExceeded     bool    `json:"is_exceeded"`
	CheckedAt      int64   `json:"checked_at"`
	LastProbeOK    bool    `json:"last_probe_ok"`
	LastProbeMsg   string  `json:"last_probe_msg"`

	ModelCooldowns []CoolView `json:"model_cooldowns"`
	PartialBlocked bool       `json:"partial_blocked"`

	AutoCheckin       bool   `json:"auto_checkin"`
	CheckinTime       string `json:"checkin_time"`
	LastCheckinAt     int64  `json:"last_checkin_at"`
	LastCheckinStatus string `json:"last_checkin_status"`
	LastCheckinMsg    string `json:"last_checkin_msg"`

	BoundSessions int   `json:"bound_sessions"`
	Inflight      int64 `json:"inflight"`
	Capacity      int   `json:"capacity"`
	SuccessCount  int64 `json:"success_count"`
	ErrorCount    int64 `json:"error_count"`
	LastUsedAt    int64 `json:"last_used_at"`
}

// PoolStats summarizes the pool's runtime health and session affinity metrics.
type PoolStats struct {
	Strategy     string `json:"strategy"`
	SessionCount int    `json:"session_count"`
	MemberCount  int    `json:"member_count"`
	AvailableNow int    `json:"available_now"`
	CNCount      int    `json:"cn_count"`
	GlobalCount  int    `json:"global_count"`
	StickyHit    int64  `json:"sticky_hit_total"`
	StickyMiss   int64  `json:"sticky_miss_total"`
}

// CreditsSummary aggregates available credits across currently usable accounts
// (neither manually disabled nor auto-disabled and not quota-exceeded).
type CreditsSummary struct {
	TotalRemaining    float64 `json:"total_remaining"`
	TotalCap          float64 `json:"total_cap"`
	CNRemaining       float64 `json:"cn_remaining"`
	GlobalRemaining   float64 `json:"global_remaining"`
	AvailableAccounts int     `json:"available_accounts"`
	TotalAccounts     int     `json:"total_accounts"`
}

func accountStateFromStore(a store.Account) *AccountState {
	return &AccountState{
		ID:                a.ID,
		PAT:               a.PAT,
		Note:              a.Note,
		Region:            upstream.NormalizeRegion(a.Region),
		CreatedAt:         a.CreatedAt,
		ManualDisabled:    a.ManualDisabled,
		ManualDisabledAt:  a.ManualDisabledAt,
		AutoDisabled:      a.AutoDisabled,
		AutoDisabledAt:    a.AutoDisabledAt,
		AutoDisabledMsg:   a.AutoDisabledMsg,
		QuotaFailStreak:   a.QuotaFailStreak,
		LastProbeOK:       a.LastProbeOK,
		LastProbeMsg:      a.LastProbeMsg,
		AutoCheckin:       a.AutoCheckin,
		CheckinTime:       a.CheckinTime,
		LastCheckinAt:     a.LastCheckinAt,
		LastCheckinStatus: a.LastCheckinStatus,
		LastCheckinMsg:    a.LastCheckinMsg,
		Quota: AccountQuota{
			TotalRemaining: a.TotalRemaining,
			TotalCap:       a.TotalCap,
			UserRemaining:  a.UserRemaining,
			UserTotal:      a.UserTotal,
			AddOnTotal:     a.AddOnTotal,
			AddOnRemaining: a.AddOnRemaining,
			OrgCap:         a.OrgCap,
			OrgRemaining:   a.OrgRemaining,
			OrgAvailable:   a.OrgAvailable,
			NextResetAtMs:  a.NextResetAtMs,
			IsExceeded:     a.IsExceeded,
			Plan:           a.Plan,
			UserTag:        a.UserTag,
			OrgName:        a.OrgName,
			CheckedAt:      a.CheckedAt,
		},
	}
}

func (s *AccountState) toStoreAccount() *store.Account {
	return &store.Account{
		ID:                s.ID,
		PAT:               s.PAT,
		Note:              s.Note,
		Region:            s.Region,
		CreatedAt:         s.CreatedAt,
		ManualDisabled:    s.ManualDisabled,
		ManualDisabledAt:  s.ManualDisabledAt,
		AutoDisabled:      s.AutoDisabled,
		AutoDisabledAt:    s.AutoDisabledAt,
		AutoDisabledMsg:   s.AutoDisabledMsg,
		QuotaFailStreak:   s.QuotaFailStreak,
		Plan:              s.Quota.Plan,
		UserTag:           s.Quota.UserTag,
		OrgName:           s.Quota.OrgName,
		TotalCap:          s.Quota.TotalCap,
		TotalRemaining:    s.Quota.TotalRemaining,
		UserTotal:         s.Quota.UserTotal,
		UserRemaining:     s.Quota.UserRemaining,
		AddOnTotal:        s.Quota.AddOnTotal,
		AddOnRemaining:    s.Quota.AddOnRemaining,
		OrgCap:            s.Quota.OrgCap,
		OrgRemaining:      s.Quota.OrgRemaining,
		OrgAvailable:      s.Quota.OrgAvailable,
		NextResetAtMs:     s.Quota.NextResetAtMs,
		IsExceeded:        s.Quota.IsExceeded,
		CheckedAt:         s.Quota.CheckedAt,
		LastProbeOK:       s.LastProbeOK,
		LastProbeMsg:      s.LastProbeMsg,
		AutoCheckin:       s.AutoCheckin,
		CheckinTime:       s.CheckinTime,
		LastCheckinAt:     s.LastCheckinAt,
		LastCheckinStatus: s.LastCheckinStatus,
		LastCheckinMsg:    s.LastCheckinMsg,
	}
}

// quotaFromAccountStatus converts an upstream AccountStatus probe result into
// an AccountQuota, summing personal cycle, add-on, and available org pools.
func quotaFromAccountStatus(st *upstream.AccountStatus, checkedAt int64) AccountQuota {
	q := AccountQuota{
		CheckedAt: checkedAt,
	}
	if st == nil {
		return q
	}
	q.Plan = st.Plan
	if q.Plan == "" {
		q.Plan = st.UserType
	}
	q.UserTag = st.UserTag
	q.OrgName = st.OrgName
	q.IsExceeded = st.IsQuotaExceeded
	if upstream.PlausibleResetMs(st.NextResetAtMs) {
		q.NextResetAtMs = st.NextResetAtMs
	}

	var totalCap, totalRem float64
	if st.UserQuota != nil {
		q.UserTotal = math.Max(0, st.UserQuota.Total)
		q.UserRemaining = math.Max(0, st.UserQuota.Remaining)
		if st.UserQuota.Total > 0 || st.UserQuota.Remaining > 0 {
			totalCap += q.UserTotal
			totalRem += q.UserRemaining
		}
	}
	if st.AddOnQuota != nil {
		q.AddOnTotal = math.Max(0, st.AddOnQuota.Total)
		q.AddOnRemaining = math.Max(0, st.AddOnQuota.Remaining)
		if st.AddOnQuota.Total > 0 || st.AddOnQuota.Remaining > 0 {
			totalCap += q.AddOnTotal
			totalRem += q.AddOnRemaining
		}
	}
	if st.OrgResourcePackage != nil {
		q.OrgCap = math.Max(0, st.OrgResourcePackage.Cap)
		q.OrgRemaining = math.Max(0, st.OrgResourcePackage.Remaining)
		q.OrgAvailable = st.OrgResourcePackage.Available
		if st.OrgResourcePackage.Available && (st.OrgResourcePackage.Cap > 0 || st.OrgResourcePackage.Remaining > 0) {
			totalCap += q.OrgCap
			totalRem += q.OrgRemaining
		}
	}
	q.TotalCap = totalCap
	q.TotalRemaining = math.Max(0, totalRem)
	return q
}

func accountLabel(id, note, region string) string {
	norm := upstream.NormalizeRegion(region)
	if n := strings.TrimSpace(note); n != "" {
		return n + "(" + norm + ")"
	}
	if len(id) > 8 {
		return id[:8] + "(" + norm + ")"
	}
	if id != "" {
		return id + "(" + norm + ")"
	}
	return "pt-****(" + norm + ")"
}
