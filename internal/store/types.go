// Package store provides pure-Go SQLite persistence (modernc.org/sqlite)
// and lossless one-time migration from legacy data.json.
package store

import (
	"errors"
	"strings"
)

// Canonical account regions.
const (
	RegionCN     = "cn"
	RegionGlobal = "global"
)

// AutoDisabled reasons for accounts.
const (
	AutoDisabledQuota      = "quota"
	AutoDisabledCredential = "credential"
)

// Sentinel errors returned by Store operations.
var (
	ErrDuplicateAccount = errors.New("account PAT already exists")
	ErrAccountNotFound  = errors.New("account not found")
	ErrDuplicateKey     = errors.New("api key already exists")
	ErrKeyNotFound      = errors.New("api key not found")
)

// NormalizeRegion canonicalizes a region string to "cn" or "global".
// Accepts legacy aliases ("intl", "international") as "global"; everything else maps to "cn".
func NormalizeRegion(region string) string {
	switch strings.ToLower(strings.TrimSpace(region)) {
	case "global", "intl", "international":
		return RegionGlobal
	default:
		return RegionCN
	}
}

// Account represents one Qoder account in the accounts table, combining
// identity, orthogonal pool state, authoritative quota snapshot, and check-in state.
type Account struct {
	ID        string `json:"id"`
	PAT       string `json:"pat"`
	Note      string `json:"note"`
	Region    string `json:"region"`
	CreatedAt int64  `json:"created_at"`

	ManualDisabled   bool   `json:"manual_disabled"`
	ManualDisabledAt int64  `json:"manual_disabled_at"`
	AutoDisabled     string `json:"auto_disabled"`
	AutoDisabledAt   int64  `json:"auto_disabled_at"`
	AutoDisabledMsg  string `json:"auto_disabled_msg"`
	QuotaFailStreak  int    `json:"quota_fail_streak"`

	Plan          string  `json:"plan"`
	UserTag       string  `json:"user_tag"`
	OrgName       string  `json:"org_name"`
	TotalCap      float64 `json:"total_cap"`
	TotalRemaining float64 `json:"total_remaining"`
	UserTotal     float64 `json:"user_total"`
	UserRemaining float64 `json:"user_remaining"`
	AddOnTotal    float64 `json:"addon_total"`
	AddOnRemaining float64 `json:"addon_remaining"`
	OrgCap        float64 `json:"org_cap"`
	OrgRemaining  float64 `json:"org_remaining"`
	OrgAvailable  bool    `json:"org_available"`
	NextResetAtMs int64   `json:"next_reset_at_ms"`
	IsExceeded    bool    `json:"is_exceeded"`
	CheckedAt     int64   `json:"checked_at"`
	LastProbeOK   bool    `json:"last_probe_ok"`
	LastProbeMsg  string  `json:"last_probe_msg"`

	AutoCheckin       bool   `json:"auto_checkin"`
	CheckinTime       string `json:"checkin_time"`
	LastCheckinAt     int64  `json:"last_checkin_at"`
	LastCheckinStatus string `json:"last_checkin_status"`
	LastCheckinMsg    string `json:"last_checkin_msg"`
}

// PoolCool represents a per-(account_id, model) cooldown row in pool_cools.
type PoolCool struct {
	AccountID string `json:"account_id"`
	Model     string `json:"model"`
	Until     int64  `json:"until"`
	ResetAt   int64  `json:"reset_at"`
	Code      string `json:"code"`
	Reason    string `json:"reason"`
	Hits      int    `json:"hits"`
}

// APIKey represents a client Bearer API key in api_keys.
type APIKey struct {
	ID            string `json:"id"`
	Key           string `json:"key"`
	Note          string `json:"note"`
	CreatedAt     int64  `json:"created_at"`
	TotalRequests int64  `json:"total_requests"`
	TotalTokens   int64  `json:"total_tokens"`
	LastUsedAt    int64  `json:"last_used_at"`
}

// RequestLog represents a single request audit entry in request_logs (metadata only).
type RequestLog struct {
	ID               int64   `json:"id"`
	KeyID            string  `json:"key_id"`
	KeyNote          string  `json:"key_note"`
	AccountID        string  `json:"account_id"`
	AccountNote      string  `json:"account_note"`
	Region           string  `json:"region"`
	Model            string  `json:"model"`
	Stream           bool    `json:"stream"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	CachedTokens     int     `json:"cached_tokens"`
	Credits          float64 `json:"credits"`
	Billable         bool    `json:"billable"`
	DurationMs       int64   `json:"duration_ms"`
	StatusCode       int     `json:"status_code"`
	ErrorMsg         string  `json:"error_msg"`
	CreatedAt        int64   `json:"created_at"`
}

// LogFilter specifies query filters and pagination for QueryLogs.
// For Status: >0 matches exact status_code, <0 matches errors (status_code>=400 or error_msg!=''), 0 disables.
type LogFilter struct {
	Model     string
	KeyID     string
	AccountID string
	Region    string
	Status    int
	Page      int
	PageSize  int
}

// LogQueryResult holds paginated request log results (newest first).
type LogQueryResult struct {
	Logs     []RequestLog `json:"logs"`
	Total    int          `json:"total"`
	Page     int          `json:"page"`
	PageSize int          `json:"page_size"`
}

// StatDelta increments stats_summary for one completed request.
type StatDelta struct {
	AccountID        string
	Model            string
	Success          bool
	Billed           bool
	PromptTokens     int64
	CompletionTokens int64
	CachedTokens     int64
	Credits          float64
	UpdatedAt        int64
}

// ModelStatRow is an aggregated per-model row returned by GetStatsSummary.
type ModelStatRow struct {
	Model           string  `json:"model"`
	TotalRequests   int64   `json:"total_requests"`
	SuccessRequests int64   `json:"success_requests"`
	FailedRequests  int64   `json:"failed_requests"`
	SuccessRate     float64 `json:"success_rate"`
	BilledRequests  int64   `json:"billed_requests"`
	Credits         float64 `json:"credits"`
	AvgCredits      float64 `json:"avg_credits"`
	PromptTokens    int64   `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	CachedTokens    int64   `json:"cached_tokens"`
}

// HourStatRow is an hourly bucket computed from request_logs.
type HourStatRow struct {
	Hour            string  `json:"hour"`
	Label           string  `json:"label"`
	TotalRequests   int64   `json:"total_requests"`
	SuccessRequests int64   `json:"success_requests"`
	FailedRequests  int64   `json:"failed_requests"`
	BilledRequests  int64   `json:"billed_requests"`
	TotalTokens     int64   `json:"total_tokens"`
	Credits         float64 `json:"credits"`
}

// StatsSummary holds aggregated counters from stats_summary.
type StatsSummary struct {
	AccountID        string         `json:"account_id"`
	TotalRequests    int64          `json:"total_requests"`
	SuccessRequests  int64          `json:"success_requests"`
	FailedRequests   int64          `json:"failed_requests"`
	SuccessRate      float64        `json:"success_rate"`
	BilledRequests   int64          `json:"billed_requests"`
	PromptTokens     int64          `json:"prompt_tokens"`
	CompletionTokens int64          `json:"completion_tokens"`
	CachedTokens     int64          `json:"cached_tokens"`
	Credits          float64        `json:"credits"`
	AvgCredits       float64        `json:"avg_credits"`
	ByModel          []ModelStatRow `json:"by_model"`
}

// DataPaths holds resolved locations for v2 data files and legacy migration source.
type DataPaths struct {
	DataDir                 string
	ConfigPath              string
	DBPath                  string
	LegacyJSONPath          string
	allowCWDLegacyFallback  bool
}
