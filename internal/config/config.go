// Package config manages global v2 service configuration (data/config.json)
// with QODER_* environment overrides, validation, hot updates, and bcrypt
// admin password verification.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Pool scheduling strategies (D9).
const (
	PoolStrategyResetFirst   = "reset_first"
	PoolStrategyBalanced     = "balanced"
	PoolStrategyCreditsFirst = "credits_first"
)

// Reasoning mismatch handling modes (D21).
const (
	ReasoningMismatchStrict   = "strict"
	ReasoningMismatchSnapUp   = "snap_up"
	ReasoningMismatchSnapDown = "snap_down"
)

// Default and bounding constants for configuration fields.
const (
	DefaultHost               = "0.0.0.0"
	DefaultPort               = 10081
	DefaultAdminPassword      = "password"
	DefaultChatTimeoutSeconds = 120
	MaxChatTimeoutSeconds     = 3600
	DefaultIdleTimeoutSeconds = 300
	MaxIdleTimeoutSeconds     = 3600
	DefaultMaxConcurrency     = 1
	MaxMaxConcurrency         = 32

	DefaultPoolStrategy          = PoolStrategyResetFirst
	DefaultPoolSessionTTLMinutes = 180
	MinPoolSessionTTLMinutes     = 5
	MaxPoolSessionTTLMinutes     = 24 * 60
	DefaultPoolMaxRetry          = 2
	MaxPoolMaxRetry              = 5
	DefaultPoolCoolMaxMinutes    = 360
	MinPoolCoolMaxMinutes        = 5
	MaxPoolCoolMaxMinutes        = 48 * 60

	DefaultProbeIntervalMinutes = 60
	MinProbeIntervalMinutes     = 10
	MaxProbeIntervalMinutes     = 24 * 60
	DefaultCheckinTime          = "10:15"

	DefaultReasoningGuardEnabled  = true
	DefaultReasoningMismatchMode  = ReasoningMismatchSnapUp
	DefaultReasoningNoneFallback  = true
	DefaultCreditsEndpointEnabled = true

	DefaultLogRetentionDays = 90
	MaxLogRetentionDays     = 3650
	DefaultLogMaxEntries    = 2000
	MinLogMaxEntries        = 100
	MaxLogMaxEntries        = 50000
)

// ErrPasswordEnvManaged is returned when attempting to change the admin
// password while QODER_ADMIN_PASSWORD is set in the environment.
var ErrPasswordEnvManaged = errors.New("admin password is managed by QODER_ADMIN_PASSWORD")

// Config is the persisted global configuration in config.json.
type Config struct {
	Host              string `json:"host"`
	Port              int    `json:"port"`
	AdminPasswordHash string `json:"admin_password_hash"`
	CORSEnabled       bool   `json:"cors_enabled"`
	CORSOrigins       string `json:"cors_origins"`

	ChatTimeoutSeconds int `json:"chat_timeout_seconds"`
	IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
	MaxConcurrency     int `json:"max_concurrency"`

	PoolStrategy          string `json:"pool_strategy"`
	PoolSessionTTLMinutes int    `json:"pool_session_ttl_minutes"`
	PoolMaxRetry          int    `json:"pool_max_retry"`
	PoolCoolMaxMinutes    int    `json:"pool_cool_max_minutes"`

	ProbeIntervalMinutes int    `json:"probe_interval_minutes"`
	DefaultCheckinTime   string `json:"default_checkin_time"`

	ReasoningGuardEnabled  bool   `json:"reasoning_guard_enabled"`
	ReasoningMismatchMode  string `json:"reasoning_mismatch_mode"`
	ReasoningNoneFallback  bool   `json:"reasoning_none_fallback"`
	CreditsEndpointEnabled bool   `json:"credits_endpoint_enabled"`

	LogRetentionDays int `json:"log_retention_days"`
	LogMaxEntries    int `json:"log_max_entries"`
}

// Defaults returns a Config populated with v2 defaults.
func Defaults() Config {
	return Config{
		Host:                  DefaultHost,
		Port:                  DefaultPort,
		ChatTimeoutSeconds:    DefaultChatTimeoutSeconds,
		IdleTimeoutSeconds:    DefaultIdleTimeoutSeconds,
		MaxConcurrency:        DefaultMaxConcurrency,
		PoolStrategy:          DefaultPoolStrategy,
		PoolSessionTTLMinutes: DefaultPoolSessionTTLMinutes,
		PoolMaxRetry:          DefaultPoolMaxRetry,
		PoolCoolMaxMinutes:    DefaultPoolCoolMaxMinutes,
		ProbeIntervalMinutes:  DefaultProbeIntervalMinutes,
		DefaultCheckinTime:    DefaultCheckinTime,
		ReasoningGuardEnabled:  DefaultReasoningGuardEnabled,
		ReasoningMismatchMode:  DefaultReasoningMismatchMode,
		ReasoningNoneFallback:  DefaultReasoningNoneFallback,
		CreditsEndpointEnabled: DefaultCreditsEndpointEnabled,
		LogRetentionDays:       DefaultLogRetentionDays,
		LogMaxEntries:         DefaultLogMaxEntries,
	}
}

// Normalize fills missing values with defaults and clamps out-of-range numbers.
// Boolean fields are preserved as-is so explicit false values are never lost.
func (c *Config) Normalize() {
	d := Defaults()
	c.Host = strings.TrimSpace(c.Host)
	if c.Host == "" {
		c.Host = d.Host
	}
	if c.Port < 1 || c.Port > 65535 {
		c.Port = d.Port
	}
	c.CORSOrigins = strings.TrimSpace(c.CORSOrigins)

	c.ChatTimeoutSeconds = clampIntOrDefault(c.ChatTimeoutSeconds, d.ChatTimeoutSeconds, 1, MaxChatTimeoutSeconds)
	c.IdleTimeoutSeconds = clampIntOrDefault(c.IdleTimeoutSeconds, d.IdleTimeoutSeconds, 1, MaxIdleTimeoutSeconds)
	c.MaxConcurrency = clampIntOrDefault(c.MaxConcurrency, d.MaxConcurrency, 1, MaxMaxConcurrency)

	if !ValidPoolStrategy(c.PoolStrategy) {
		c.PoolStrategy = d.PoolStrategy
	}
	c.PoolSessionTTLMinutes = clampIntOrDefault(c.PoolSessionTTLMinutes, d.PoolSessionTTLMinutes, MinPoolSessionTTLMinutes, MaxPoolSessionTTLMinutes)
	if c.PoolMaxRetry < 0 {
		c.PoolMaxRetry = 0
	} else if c.PoolMaxRetry > MaxPoolMaxRetry {
		c.PoolMaxRetry = MaxPoolMaxRetry
	}
	c.PoolCoolMaxMinutes = clampIntOrDefault(c.PoolCoolMaxMinutes, d.PoolCoolMaxMinutes, MinPoolCoolMaxMinutes, MaxPoolCoolMaxMinutes)

	c.ProbeIntervalMinutes = clampIntOrDefault(c.ProbeIntervalMinutes, d.ProbeIntervalMinutes, MinProbeIntervalMinutes, MaxProbeIntervalMinutes)
	c.DefaultCheckinTime = strings.TrimSpace(c.DefaultCheckinTime)
	if err := ValidateCheckinTime(c.DefaultCheckinTime); err != nil {
		c.DefaultCheckinTime = d.DefaultCheckinTime
	}

	if !ValidReasoningMismatchMode(c.ReasoningMismatchMode) {
		c.ReasoningMismatchMode = d.ReasoningMismatchMode
	}

	c.LogRetentionDays = clampIntOrDefault(c.LogRetentionDays, d.LogRetentionDays, 1, MaxLogRetentionDays)
	c.LogMaxEntries = clampIntOrDefault(c.LogMaxEntries, d.LogMaxEntries, MinLogMaxEntries, MaxLogMaxEntries)
}

func clampIntOrDefault(v, def, minVal, maxVal int) int {
	if v <= 0 {
		return def
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

// Validate performs strict validation of all configuration fields (used by admin updates).
func (c Config) Validate() error {
	if strings.TrimSpace(c.Host) == "" {
		return fmt.Errorf("host cannot be empty")
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	if c.CORSEnabled {
		origins := strings.TrimSpace(c.CORSOrigins)
		if origins == "" {
			return fmt.Errorf("cors_origins cannot be empty when cors_enabled is true")
		}
		if err := ValidateCORSOrigins(origins); err != nil {
			return err
		}
	}
	if err := ValidateTimeoutSeconds(c.ChatTimeoutSeconds, MaxChatTimeoutSeconds); err != nil {
		return fmt.Errorf("chat_timeout_seconds: %w", err)
	}
	if err := ValidateTimeoutSeconds(c.IdleTimeoutSeconds, MaxIdleTimeoutSeconds); err != nil {
		return fmt.Errorf("idle_timeout_seconds: %w", err)
	}
	if err := ValidateMaxConcurrency(c.MaxConcurrency); err != nil {
		return err
	}
	if !ValidPoolStrategy(c.PoolStrategy) {
		return fmt.Errorf("invalid pool_strategy %q", c.PoolStrategy)
	}
	if err := ValidatePoolSessionTTLMinutes(c.PoolSessionTTLMinutes); err != nil {
		return err
	}
	if err := ValidatePoolMaxRetry(c.PoolMaxRetry); err != nil {
		return err
	}
	if err := ValidatePoolCoolMaxMinutes(c.PoolCoolMaxMinutes); err != nil {
		return err
	}
	if err := ValidateProbeIntervalMinutes(c.ProbeIntervalMinutes); err != nil {
		return err
	}
	if err := ValidateCheckinTime(c.DefaultCheckinTime); err != nil {
		return err
	}
	if !ValidReasoningMismatchMode(c.ReasoningMismatchMode) {
		return fmt.Errorf("invalid reasoning_mismatch_mode %q", c.ReasoningMismatchMode)
	}
	if err := ValidateLogRetentionDays(c.LogRetentionDays); err != nil {
		return err
	}
	if err := ValidateLogMaxEntries(c.LogMaxEntries); err != nil {
		return err
	}
	return nil
}

// ListenAddr returns host:port for http.Server.
func (c Config) ListenAddr() string {
	return c.Host + ":" + strconv.Itoa(c.Port)
}

// EffectiveCORS returns the usable CORS origin spec when CORS is enabled, or "".
func (c Config) EffectiveCORS() string {
	if !c.CORSEnabled {
		return ""
	}
	return UsableCORSSpec(c.CORSOrigins)
}

// ValidPoolStrategy reports whether s is a supported pool strategy.
func ValidPoolStrategy(s string) bool {
	switch s {
	case PoolStrategyResetFirst, PoolStrategyBalanced, PoolStrategyCreditsFirst:
		return true
	default:
		return false
	}
}

// ValidReasoningMismatchMode reports whether s is a supported reasoning mismatch mode.
func ValidReasoningMismatchMode(s string) bool {
	switch s {
	case ReasoningMismatchStrict, ReasoningMismatchSnapUp, ReasoningMismatchSnapDown:
		return true
	default:
		return false
	}
}

// ValidateCheckinTime checks that s is a zero-padded "HH:MM" wall-clock time.
func ValidateCheckinTime(s string) error {
	s = strings.TrimSpace(s)
	if len(s) != 5 || s[2] != ':' {
		return fmt.Errorf("签到时间格式应为 HH:MM")
	}
	if _, err := time.Parse("15:04", s); err != nil {
		return fmt.Errorf("签到时间格式应为 HH:MM")
	}
	return nil
}

// ValidateCORSOrigins checks that each comma-separated origin is "*" or a
// scheme://host[:port] origin without path, query, or fragment.
func ValidateCORSOrigins(spec string) error {
	for _, part := range strings.Split(spec, ",") {
		origin := strings.TrimSpace(part)
		if origin == "" || origin == "*" {
			continue
		}
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
			strings.Contains(u.Host, "*") ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			(u.Path != "" && u.Path != "/") {
			return fmt.Errorf("来源 %q 需为完整 Origin（http(s)://host[:port]）或 *", origin)
		}
	}
	return nil
}

// UsableCORSSpec returns trimmed spec if it defines at least one valid origin, else "".
func UsableCORSSpec(spec string) string {
	spec = strings.TrimSpace(spec)
	if spec == "" || ValidateCORSOrigins(spec) != nil {
		return ""
	}
	for _, part := range strings.Split(spec, ",") {
		if strings.TrimSpace(part) != "" {
			return spec
		}
	}
	return ""
}

// ValidateTimeoutSeconds checks that n is within 1..max.
func ValidateTimeoutSeconds(n, max int) error {
	if n < 1 || n > max {
		return fmt.Errorf("超时需在 1-%d 秒之间", max)
	}
	return nil
}

// ValidateMaxConcurrency checks that n is within 1..MaxMaxConcurrency.
func ValidateMaxConcurrency(n int) error {
	if n < 1 || n > MaxMaxConcurrency {
		return fmt.Errorf("单号最大并发需在 1-%d 之间", MaxMaxConcurrency)
	}
	return nil
}

// ValidatePoolSessionTTLMinutes checks that n is within MinPoolSessionTTLMinutes..MaxPoolSessionTTLMinutes.
func ValidatePoolSessionTTLMinutes(n int) error {
	if n < MinPoolSessionTTLMinutes || n > MaxPoolSessionTTLMinutes {
		return fmt.Errorf("会话粘性 TTL 需在 %d-%d 分钟之间", MinPoolSessionTTLMinutes, MaxPoolSessionTTLMinutes)
	}
	return nil
}

// ValidatePoolMaxRetry checks that n is within 0..MaxPoolMaxRetry.
func ValidatePoolMaxRetry(n int) error {
	if n < 0 || n > MaxPoolMaxRetry {
		return fmt.Errorf("换号重试上限需在 0-%d 之间", MaxPoolMaxRetry)
	}
	return nil
}

// ValidatePoolCoolMaxMinutes checks that n is within MinPoolCoolMaxMinutes..MaxPoolCoolMaxMinutes.
func ValidatePoolCoolMaxMinutes(n int) error {
	if n < MinPoolCoolMaxMinutes || n > MaxPoolCoolMaxMinutes {
		return fmt.Errorf("冷却截断上限需在 %d-%d 分钟之间", MinPoolCoolMaxMinutes, MaxPoolCoolMaxMinutes)
	}
	return nil
}

// ValidateProbeIntervalMinutes checks that n is within MinProbeIntervalMinutes..MaxProbeIntervalMinutes.
func ValidateProbeIntervalMinutes(n int) error {
	if n < MinProbeIntervalMinutes || n > MaxProbeIntervalMinutes {
		return fmt.Errorf("探测间隔需在 %d-%d 分钟之间", MinProbeIntervalMinutes, MaxProbeIntervalMinutes)
	}
	return nil
}

// ValidateLogRetentionDays checks that n is within 1..MaxLogRetentionDays.
func ValidateLogRetentionDays(n int) error {
	if n < 1 || n > MaxLogRetentionDays {
		return fmt.Errorf("日志保留天数需在 1-%d 之间", MaxLogRetentionDays)
	}
	return nil
}

// ValidateLogMaxEntries checks that n is within MinLogMaxEntries..MaxLogMaxEntries.
func ValidateLogMaxEntries(n int) error {
	if n < MinLogMaxEntries || n > MaxLogMaxEntries {
		return fmt.Errorf("日志条数上限需在 %d-%d 之间", MinLogMaxEntries, MaxLogMaxEntries)
	}
	return nil
}

// HashPassword hashes a plaintext password with bcrypt.DefaultCost.
func HashPassword(pw string) (string, error) {
	if pw == "" {
		return "", fmt.Errorf("密码不能为空")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

// SaveConfigFile atomically writes cfg to path (write temp -> sync -> rename).
func SaveConfigFile(path string, cfg Config) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// Manager provides thread-safe access and atomic hot-reload persistence for Config.
type Manager struct {
	mu      sync.RWMutex
	path    string
	cfg     Config
	envSets map[string]bool
}

// Load reads config.json from dataDir (creating defaults on first run) and
// applies QODER_* environment overrides. Env-managed fields are locked against
// runtime panel updates.
func Load(dataDir string) (*Manager, error) {
	m := &Manager{
		path:    filepath.Join(dataDir, "config.json"),
		envSets: map[string]bool{},
	}
	cfg := Defaults()
	fileExists := true
	if raw, err := os.ReadFile(m.path); err == nil {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return nil, fmt.Errorf("config: parse %s: %w", m.path, err)
		}
	} else if os.IsNotExist(err) {
		fileExists = false
	} else {
		return nil, err
	}
	cfg.Normalize()

	m.applyEnvOverrides(&cfg)
	cfg.Normalize()

	if pw := os.Getenv("QODER_ADMIN_PASSWORD"); pw != "" {
		m.envSets["admin_password_hash"] = true
		if cfg.AdminPasswordHash == "" || bcrypt.CompareHashAndPassword([]byte(cfg.AdminPasswordHash), []byte(pw)) != nil {
			hash, err := HashPassword(pw)
			if err != nil {
				return nil, fmt.Errorf("config: hash admin password: %w", err)
			}
			cfg.AdminPasswordHash = hash
		}
	}
	if cfg.AdminPasswordHash == "" {
		hash, err := HashPassword(DefaultAdminPassword)
		if err != nil {
			return nil, fmt.Errorf("config: hash default password: %w", err)
		}
		cfg.AdminPasswordHash = hash
		if !fileExists {
			slog.Warn("首次启动：未设置管理密码，已使用默认密码（请尽快在管理后台修改）")
		}
	}

	m.cfg = cfg
	if err := SaveConfigFile(m.path, m.cfg); err != nil {
		return nil, err
	}
	return m, nil
}

func (m *Manager) applyEnvOverrides(cfg *Config) {
	envStr := func(name, field string, dst *string) {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			*dst = v
			m.envSets[field] = true
		}
	}
	envBool := func(name, field string, dst *bool) {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			if b, err := strconv.ParseBool(v); err == nil {
				*dst = b
				m.envSets[field] = true
			} else {
				slog.Warn("invalid boolean env var ignored", "env", name, "value", v)
			}
		}
	}
	envIntRange := func(name, field string, minVal, maxVal int, dst *int) {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < minVal || n > maxVal {
				slog.Warn("invalid integer env var ignored", "env", name, "value", v, "min", minVal, "max", maxVal)
				return
			}
			*dst = n
			m.envSets[field] = true
		}
	}

	envStr("QODER_HOST", "host", &cfg.Host)
	envIntRange("QODER_PORT", "port", 1, 65535, &cfg.Port)

	if v := os.Getenv("QODER_CORS_ORIGINS"); v != "" {
		if usable := UsableCORSSpec(v); usable != "" {
			cfg.CORSEnabled = true
			cfg.CORSOrigins = usable
			m.envSets["cors_enabled"] = true
			m.envSets["cors_origins"] = true
		} else {
			slog.Warn("QODER_CORS_ORIGINS defines no usable origin; using persisted setting", "value", v)
		}
	}

	envIntRange("QODER_CHAT_TIMEOUT_SECONDS", "chat_timeout_seconds", 1, MaxChatTimeoutSeconds, &cfg.ChatTimeoutSeconds)
	envIntRange("QODER_IDLE_TIMEOUT_SECONDS", "idle_timeout_seconds", 1, MaxIdleTimeoutSeconds, &cfg.IdleTimeoutSeconds)
	envIntRange("QODER_MAX_CONCURRENCY", "max_concurrency", 1, MaxMaxConcurrency, &cfg.MaxConcurrency)

	if v := strings.TrimSpace(os.Getenv("QODER_POOL_STRATEGY")); v != "" {
		if ValidPoolStrategy(v) {
			cfg.PoolStrategy = v
			m.envSets["pool_strategy"] = true
		} else {
			slog.Warn("invalid QODER_POOL_STRATEGY ignored", "value", v)
		}
	}
	envIntRange("QODER_POOL_SESSION_TTL_MINUTES", "pool_session_ttl_minutes", MinPoolSessionTTLMinutes, MaxPoolSessionTTLMinutes, &cfg.PoolSessionTTLMinutes)
	envIntRange("QODER_POOL_MAX_RETRY", "pool_max_retry", 0, MaxPoolMaxRetry, &cfg.PoolMaxRetry)
	envIntRange("QODER_POOL_COOL_MAX_MINUTES", "pool_cool_max_minutes", MinPoolCoolMaxMinutes, MaxPoolCoolMaxMinutes, &cfg.PoolCoolMaxMinutes)

	envIntRange("QODER_PROBE_INTERVAL_MINUTES", "probe_interval_minutes", MinProbeIntervalMinutes, MaxProbeIntervalMinutes, &cfg.ProbeIntervalMinutes)
	if v := strings.TrimSpace(os.Getenv("QODER_DEFAULT_CHECKIN_TIME")); v != "" {
		if err := ValidateCheckinTime(v); err == nil {
			cfg.DefaultCheckinTime = v
			m.envSets["default_checkin_time"] = true
		} else {
			slog.Warn("invalid QODER_DEFAULT_CHECKIN_TIME ignored", "value", v)
		}
	}

	envBool("QODER_REASONING_GUARD_ENABLED", "reasoning_guard_enabled", &cfg.ReasoningGuardEnabled)
	if v := strings.TrimSpace(os.Getenv("QODER_REASONING_MISMATCH_MODE")); v != "" {
		if ValidReasoningMismatchMode(v) {
			cfg.ReasoningMismatchMode = v
			m.envSets["reasoning_mismatch_mode"] = true
		} else {
			slog.Warn("invalid QODER_REASONING_MISMATCH_MODE ignored", "value", v)
		}
	}
	envBool("QODER_REASONING_NONE_FALLBACK", "reasoning_none_fallback", &cfg.ReasoningNoneFallback)
	envBool("QODER_CREDITS_ENDPOINT_ENABLED", "credits_endpoint_enabled", &cfg.CreditsEndpointEnabled)

	envIntRange("QODER_LOG_RETENTION_DAYS", "log_retention_days", 1, MaxLogRetentionDays, &cfg.LogRetentionDays)
	envIntRange("QODER_LOG_MAX_ENTRIES", "log_max_entries", MinLogMaxEntries, MaxLogMaxEntries, &cfg.LogMaxEntries)
}

// Path returns the config.json file path.
func (m *Manager) Path() string {
	return m.path
}

// Get returns a thread-safe value copy of the current configuration.
func (m *Manager) Get() Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg
}

// IsEnvManaged reports whether the given JSON field name is pinned by an env var.
func (m *Manager) IsEnvManaged(field string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.envSets[field]
}

// EnvManaged returns a copy of the map of env-pinned JSON field names.
func (m *Manager) EnvManaged() map[string]bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]bool, len(m.envSets))
	for k, v := range m.envSets {
		out[k] = v
	}
	return out
}

// Update mutates a copy of the config under write lock, restores env-pinned
// fields, validates and normalizes, and persists atomically to disk. If fn or
// validation or persistence fails, the previous config is preserved.
func (m *Manager) Update(fn func(*Config) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	nc := m.cfg
	if err := fn(&nc); err != nil {
		return err
	}
	m.restoreEnvPinnedLocked(&nc)
	if err := nc.Validate(); err != nil {
		return err
	}
	nc.Normalize()
	if err := SaveConfigFile(m.path, nc); err != nil {
		return err
	}
	m.cfg = nc
	return nil
}

func (m *Manager) restoreEnvPinnedLocked(nc *Config) {
	if m.envSets["host"] {
		nc.Host = m.cfg.Host
	}
	if m.envSets["port"] {
		nc.Port = m.cfg.Port
	}
	if m.envSets["admin_password_hash"] {
		nc.AdminPasswordHash = m.cfg.AdminPasswordHash
	}
	if m.envSets["cors_enabled"] {
		nc.CORSEnabled = m.cfg.CORSEnabled
	}
	if m.envSets["cors_origins"] {
		nc.CORSOrigins = m.cfg.CORSOrigins
	}
	if m.envSets["chat_timeout_seconds"] {
		nc.ChatTimeoutSeconds = m.cfg.ChatTimeoutSeconds
	}
	if m.envSets["idle_timeout_seconds"] {
		nc.IdleTimeoutSeconds = m.cfg.IdleTimeoutSeconds
	}
	if m.envSets["max_concurrency"] {
		nc.MaxConcurrency = m.cfg.MaxConcurrency
	}
	if m.envSets["pool_strategy"] {
		nc.PoolStrategy = m.cfg.PoolStrategy
	}
	if m.envSets["pool_session_ttl_minutes"] {
		nc.PoolSessionTTLMinutes = m.cfg.PoolSessionTTLMinutes
	}
	if m.envSets["pool_max_retry"] {
		nc.PoolMaxRetry = m.cfg.PoolMaxRetry
	}
	if m.envSets["pool_cool_max_minutes"] {
		nc.PoolCoolMaxMinutes = m.cfg.PoolCoolMaxMinutes
	}
	if m.envSets["probe_interval_minutes"] {
		nc.ProbeIntervalMinutes = m.cfg.ProbeIntervalMinutes
	}
	if m.envSets["default_checkin_time"] {
		nc.DefaultCheckinTime = m.cfg.DefaultCheckinTime
	}
	if m.envSets["reasoning_guard_enabled"] {
		nc.ReasoningGuardEnabled = m.cfg.ReasoningGuardEnabled
	}
	if m.envSets["reasoning_mismatch_mode"] {
		nc.ReasoningMismatchMode = m.cfg.ReasoningMismatchMode
	}
	if m.envSets["reasoning_none_fallback"] {
		nc.ReasoningNoneFallback = m.cfg.ReasoningNoneFallback
	}
	if m.envSets["credits_endpoint_enabled"] {
		nc.CreditsEndpointEnabled = m.cfg.CreditsEndpointEnabled
	}
	if m.envSets["log_retention_days"] {
		nc.LogRetentionDays = m.cfg.LogRetentionDays
	}
	if m.envSets["log_max_entries"] {
		nc.LogMaxEntries = m.cfg.LogMaxEntries
	}
}

// VerifyAdminPassword verifies pw against the stored bcrypt hash.
func (m *Manager) VerifyAdminPassword(pw string) bool {
	m.mu.RLock()
	hash := m.cfg.AdminPasswordHash
	m.mu.RUnlock()
	if hash == "" || pw == "" {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// UpdateAdminPassword hashes newPassword and persists it unless managed by env.
func (m *Manager) UpdateAdminPassword(newPassword string) error {
	if newPassword == "" {
		return fmt.Errorf("新密码不能为空")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.envSets["admin_password_hash"] {
		return ErrPasswordEnvManaged
	}
	hash, err := HashPassword(newPassword)
	if err != nil {
		return err
	}
	nc := m.cfg
	nc.AdminPasswordHash = hash
	if err := SaveConfigFile(m.path, nc); err != nil {
		return err
	}
	m.cfg = nc
	return nil
}

// SetAdminPasswordHash stores a pre-computed bcrypt hash unless managed by env.
func (m *Manager) SetAdminPasswordHash(hash string) error {
	if _, err := bcrypt.Cost([]byte(hash)); err != nil {
		return fmt.Errorf("invalid bcrypt hash: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.envSets["admin_password_hash"] {
		return ErrPasswordEnvManaged
	}
	nc := m.cfg
	nc.AdminPasswordHash = hash
	if err := SaveConfigFile(m.path, nc); err != nil {
		return err
	}
	m.cfg = nc
	return nil
}
