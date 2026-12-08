package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestLoadDefaultsAndFirstRun(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Load(dir)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	cfg := mgr.Get()
	if cfg.Host != DefaultHost || cfg.Port != DefaultPort {
		t.Fatalf("host/port = %s:%d, want %s:%d", cfg.Host, cfg.Port, DefaultHost, DefaultPort)
	}
	if cfg.ChatTimeoutSeconds != DefaultChatTimeoutSeconds || cfg.IdleTimeoutSeconds != DefaultIdleTimeoutSeconds {
		t.Fatalf("timeouts = %d/%d, want %d/%d", cfg.ChatTimeoutSeconds, cfg.IdleTimeoutSeconds, DefaultChatTimeoutSeconds, DefaultIdleTimeoutSeconds)
	}
	if cfg.MaxConcurrency != DefaultMaxConcurrency {
		t.Fatalf("max_concurrency = %d, want %d", cfg.MaxConcurrency, DefaultMaxConcurrency)
	}
	if cfg.PoolStrategy != PoolStrategyResetFirst {
		t.Fatalf("pool_strategy = %q, want %q", cfg.PoolStrategy, PoolStrategyResetFirst)
	}
	if cfg.PoolSessionTTLMinutes != DefaultPoolSessionTTLMinutes || cfg.PoolMaxRetry != DefaultPoolMaxRetry || cfg.PoolCoolMaxMinutes != DefaultPoolCoolMaxMinutes {
		t.Fatalf("pool settings mismatch: %+v", cfg)
	}
	if cfg.ProbeIntervalMinutes != DefaultProbeIntervalMinutes || cfg.DefaultCheckinTime != DefaultCheckinTime {
		t.Fatalf("background settings mismatch: probe=%d checkin=%q", cfg.ProbeIntervalMinutes, cfg.DefaultCheckinTime)
	}
	if !cfg.ReasoningGuardEnabled || cfg.ReasoningMismatchMode != ReasoningMismatchSnapUp || !cfg.ReasoningNoneFallback || !cfg.CreditsEndpointEnabled {
		t.Fatalf("reasoning/credits defaults mismatch: guard=%v mode=%q none_fallback=%v credits=%v",
			cfg.ReasoningGuardEnabled, cfg.ReasoningMismatchMode, cfg.ReasoningNoneFallback, cfg.CreditsEndpointEnabled)
	}
	if cfg.LogRetentionDays != DefaultLogRetentionDays || cfg.LogMaxEntries != DefaultLogMaxEntries {
		t.Fatalf("log limits = %d/%d, want %d/%d", cfg.LogRetentionDays, cfg.LogMaxEntries, DefaultLogRetentionDays, DefaultLogMaxEntries)
	}

	if !mgr.VerifyAdminPassword(DefaultAdminPassword) {
		t.Fatal("default password should verify")
	}
	if mgr.VerifyAdminPassword("wrong") {
		t.Fatal("wrong password should not verify")
	}

	if _, err := os.Stat(filepath.Join(dir, "config.json")); err != nil {
		t.Fatalf("config.json not persisted: %v", err)
	}
}

func TestReasoningExplicitFalsePreservedOnReload(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	err = mgr.Update(func(c *Config) error {
		c.ReasoningGuardEnabled = false
		c.ReasoningMismatchMode = ReasoningMismatchStrict
		c.ReasoningNoneFallback = false
		c.CreditsEndpointEnabled = false
		c.PoolMaxRetry = 0
		return nil
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}

	mgr2, err := Load(dir)
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	cfg := mgr2.Get()
	if cfg.ReasoningGuardEnabled {
		t.Fatal("ReasoningGuardEnabled should stay false after reload")
	}
	if cfg.ReasoningNoneFallback {
		t.Fatal("ReasoningNoneFallback should stay false after reload")
	}
	if cfg.CreditsEndpointEnabled {
		t.Fatal("CreditsEndpointEnabled should stay false after reload")
	}
	if cfg.ReasoningMismatchMode != ReasoningMismatchStrict {
		t.Fatalf("ReasoningMismatchMode = %q, want strict", cfg.ReasoningMismatchMode)
	}
	if cfg.PoolMaxRetry != 0 {
		t.Fatalf("PoolMaxRetry = %d, want 0", cfg.PoolMaxRetry)
	}
}

func TestPartialJSONPreservesReasoningDefaults(t *testing.T) {
	dir := t.TempDir()
	partial := map[string]any{
		"host": "127.0.0.1",
		"port": 19000,
	}
	raw, _ := json.Marshal(partial)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	mgr, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg := mgr.Get()
	if !cfg.ReasoningGuardEnabled || !cfg.ReasoningNoneFallback || !cfg.CreditsEndpointEnabled || cfg.ReasoningMismatchMode != ReasoningMismatchSnapUp {
		t.Fatalf("partial JSON should inherit reasoning/credits defaults, got %+v", cfg)
	}
}

func TestPasswordUpdateAndVerify(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if err := mgr.UpdateAdminPassword(""); err == nil {
		t.Fatal("empty password should fail")
	}
	if err := mgr.UpdateAdminPassword("s3cr3t-pass!"); err != nil {
		t.Fatalf("UpdateAdminPassword: %v", err)
	}
	if mgr.VerifyAdminPassword(DefaultAdminPassword) {
		t.Fatal("old password should no longer verify")
	}
	if !mgr.VerifyAdminPassword("s3cr3t-pass!") {
		t.Fatal("new password should verify")
	}

	// Reload from disk and verify hash persisted.
	mgr2, err := Load(dir)
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !mgr2.VerifyAdminPassword("s3cr3t-pass!") {
		t.Fatal("new password should verify after reload")
	}
	if err := mgr2.SetAdminPasswordHash("not-a-bcrypt-hash"); err == nil {
		t.Fatal("invalid bcrypt hash should fail")
	}
}

func TestEnvOverridesAndPinning(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("QODER_HOST", "127.0.0.1")
	t.Setenv("QODER_PORT", "18080")
	t.Setenv("QODER_ADMIN_PASSWORD", "env-pass-99")
	t.Setenv("QODER_CORS_ORIGINS", "https://example.com, http://localhost:3000")
	t.Setenv("QODER_CHAT_TIMEOUT_SECONDS", "90")
	t.Setenv("QODER_IDLE_TIMEOUT_SECONDS", "240")
	t.Setenv("QODER_MAX_CONCURRENCY", "4")
	t.Setenv("QODER_POOL_STRATEGY", "credits_first")
	t.Setenv("QODER_POOL_SESSION_TTL_MINUTES", "60")
	t.Setenv("QODER_POOL_MAX_RETRY", "4")
	t.Setenv("QODER_POOL_COOL_MAX_MINUTES", "120")
	t.Setenv("QODER_PROBE_INTERVAL_MINUTES", "30")
	t.Setenv("QODER_DEFAULT_CHECKIN_TIME", "08:30")
	t.Setenv("QODER_REASONING_GUARD_ENABLED", "false")
	t.Setenv("QODER_REASONING_MISMATCH_MODE", "snap_down")
	t.Setenv("QODER_REASONING_NONE_FALLBACK", "false")
	t.Setenv("QODER_CREDITS_ENDPOINT_ENABLED", "false")
	t.Setenv("QODER_LOG_RETENTION_DAYS", "30")
	t.Setenv("QODER_LOG_MAX_ENTRIES", "5000")

	mgr, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg := mgr.Get()
	if cfg.Host != "127.0.0.1" || cfg.Port != 18080 {
		t.Fatalf("host/port = %s:%d", cfg.Host, cfg.Port)
	}
	if !cfg.CORSEnabled || cfg.EffectiveCORS() != "https://example.com, http://localhost:3000" {
		t.Fatalf("cors = %v %q", cfg.CORSEnabled, cfg.CORSOrigins)
	}
	if cfg.MaxConcurrency != 4 || cfg.PoolStrategy != PoolStrategyCreditsFirst || cfg.PoolMaxRetry != 4 {
		t.Fatalf("pool/concurrency mismatch: %+v", cfg)
	}
	if cfg.ProbeIntervalMinutes != 30 || cfg.DefaultCheckinTime != "08:30" {
		t.Fatalf("probe/checkin mismatch: %+v", cfg)
	}
	if cfg.ReasoningGuardEnabled || cfg.ReasoningMismatchMode != ReasoningMismatchSnapDown || cfg.ReasoningNoneFallback || cfg.CreditsEndpointEnabled {
		t.Fatalf("reasoning/credits env mismatch: %+v", cfg)
	}
	if !mgr.VerifyAdminPassword("env-pass-99") {
		t.Fatal("env admin password should verify")
	}

	// Updating password must fail when QODER_ADMIN_PASSWORD is set.
	if err := mgr.UpdateAdminPassword("other"); !errors.Is(err, ErrPasswordEnvManaged) {
		t.Fatalf("expected ErrPasswordEnvManaged, got %v", err)
	}

	// Update must preserve env-pinned fields.
	if err := mgr.Update(func(c *Config) error {
		c.Port = 9999
		c.PoolStrategy = PoolStrategyBalanced
		c.ReasoningMismatchMode = ReasoningMismatchStrict
		c.CreditsEndpointEnabled = true
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	after := mgr.Get()
	if after.Port != 18080 || after.PoolStrategy != PoolStrategyCreditsFirst || after.ReasoningMismatchMode != ReasoningMismatchSnapDown || after.CreditsEndpointEnabled {
		t.Fatalf("env-pinned fields were overwritten: %+v", after)
	}
	if !mgr.IsEnvManaged("port") || !mgr.IsEnvManaged("admin_password_hash") || !mgr.IsEnvManaged("credits_endpoint_enabled") {
		t.Fatal("IsEnvManaged should report true for env-pinned fields")
	}
}

func TestValidationAndUpdateRollback(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	badUpdates := []struct {
		name string
		fn   func(*Config) error
	}{
		{"empty_host", func(c *Config) error { c.Host = ""; return nil }},
		{"bad_port", func(c *Config) error { c.Port = 70000; return nil }},
		{"bad_pool_strategy", func(c *Config) error { c.PoolStrategy = "random"; return nil }},
		{"bad_probe_low", func(c *Config) error { c.ProbeIntervalMinutes = 9; return nil }},
		{"bad_probe_high", func(c *Config) error { c.ProbeIntervalMinutes = 1441; return nil }},
		{"bad_max_retry", func(c *Config) error { c.PoolMaxRetry = 6; return nil }},
		{"bad_session_ttl", func(c *Config) error { c.PoolSessionTTLMinutes = 4; return nil }},
		{"bad_cool_max", func(c *Config) error { c.PoolCoolMaxMinutes = 4; return nil }},
		{"bad_checkin_time", func(c *Config) error { c.DefaultCheckinTime = "9:05"; return nil }},
		{"bad_reasoning_mode", func(c *Config) error { c.ReasoningMismatchMode = "auto"; return nil }},
		{"cors_enabled_empty", func(c *Config) error { c.CORSEnabled = true; c.CORSOrigins = ""; return nil }},
		{"cors_bad_origin", func(c *Config) error { c.CORSEnabled = true; c.CORSOrigins = "https://a.com/path"; return nil }},
		{"bad_log_entries", func(c *Config) error { c.LogMaxEntries = 50001; return nil }},
		{"bad_concurrency", func(c *Config) error { c.MaxConcurrency = 33; return nil }},
	}

	for _, tc := range badUpdates {
		if err := mgr.Update(tc.fn); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}

	// Config should remain valid defaults.
	if cfg := mgr.Get(); cfg.Port != DefaultPort || cfg.PoolStrategy != PoolStrategyResetFirst {
		t.Fatalf("config mutated after failed updates: %+v", cfg)
	}
}

func TestNormalizeClamping(t *testing.T) {
	c := Config{
		Host:                  "",
		Port:                  0,
		ChatTimeoutSeconds:    99999,
		IdleTimeoutSeconds:    -1,
		MaxConcurrency:        99,
		PoolStrategy:          "bogus",
		PoolSessionTTLMinutes: 1,
		PoolMaxRetry:          10,
		PoolCoolMaxMinutes:    99999,
		ProbeIntervalMinutes:  2,
		DefaultCheckinTime:    "bad",
		ReasoningMismatchMode: "bogus",
		LogRetentionDays:      99999,
		LogMaxEntries:         999999,
	}
	c.Normalize()
	if err := c.Validate(); err != nil {
		t.Fatalf("normalized config failed validation: %v", err)
	}
	if c.ChatTimeoutSeconds != MaxChatTimeoutSeconds || c.PoolMaxRetry != MaxPoolMaxRetry || c.ProbeIntervalMinutes != MinProbeIntervalMinutes {
		t.Fatalf("unexpected clamping result: %+v", c)
	}
}

func TestConcurrentGetAndUpdate(t *testing.T) {
	dir := t.TempDir()
	mgr, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_ = mgr.Update(func(c *Config) error {
					c.PoolMaxRetry = (i + j) % (MaxPoolMaxRetry + 1)
					return nil
				})
				cfg := mgr.Get()
				if cfg.PoolMaxRetry < 0 || cfg.PoolMaxRetry > MaxPoolMaxRetry {
					t.Errorf("invalid PoolMaxRetry observed: %d", cfg.PoolMaxRetry)
				}
			}
		}(i)
	}
	wg.Wait()
}
