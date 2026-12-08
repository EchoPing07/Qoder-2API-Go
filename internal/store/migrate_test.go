package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"qoder2api/internal/config"
)

func TestResolveDataPaths(t *testing.T) {
	p1 := ResolveDataPaths("/srv/qoder", "")
	if p1.DataDir != "/srv/qoder" || p1.ConfigPath != filepath.Join("/srv/qoder", "config.json") || p1.DBPath != filepath.Join("/srv/qoder", "qoder2api.db") {
		t.Fatalf("unexpected QODER_DATA_DIR paths: %+v", p1)
	}
	if p1.allowCWDLegacyFallback {
		t.Fatal("allowCWDLegacyFallback must be false when QODER_DATA_DIR is set")
	}

	p2 := ResolveDataPaths("", "/app/data/data.json")
	if p2.DataDir != filepath.FromSlash("/app/data") || p2.LegacyJSONPath != "/app/data/data.json" {
		t.Fatalf("unexpected legacy QODER_DATA_PATH paths: %+v", p2)
	}

	p3 := ResolveDataPaths("", "")
	if p3.DataDir != "data" || !p3.allowCWDLegacyFallback {
		t.Fatalf("unexpected default paths: %+v", p3)
	}
}

func TestMigrateLegacyDataJSONLossless(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "data.json")

	legacy := legacyDataJSON{
		Host:               "127.0.0.1",
		Port:               18888,
		PAT:                "pat-legacy-bare",
		Password:           "my-plain-secret",
		ChatTimeoutSeconds: 180,
		IdleTimeoutSeconds: 240,
		LogRetentionDays:   45,
		LogMaxEntries:      3000,
		CORSEnabled:        true,
		CORSOrigins:        "https://ui.example.com",
		ActiveAccountID:    "acc-cn-1",
		CheckinTime:        "09:45",
		APIKeys: []legacyAPIKey{
			{ID: "key-1", Key: "sk-legacy-111111111111", Note: "Primary", CreatedAt: 1700000000},
			{ID: "key-2", Key: "sk-legacy-222222222222", Note: "Unused", CreatedAt: 1700000010},
		},
		Accounts: []legacyAccount{
			{
				ID:        "acc-cn-1",
				PAT:       "pat-cn-secret",
				Note:      "CN Pro",
				Region:    "",
				CreatedAt: 1700000001,
				Snapshot: &legacyAccountSnapshot{
					Remaining:     1500.5,
					Total:         2000,
					Plan:          "Pro",
					IsExceeded:    false,
					NextResetAtMs: 1702000000000,
					CheckedAt:     1700001000,
				},
				AutoCheckin:       true,
				CheckinTime:       "08:15",
				LastCheckinAt:     1700000900,
				LastCheckinStatus: "success",
				LastCheckinMsg:    "+5 credits",
			},
			{
				ID:        "acc-gl-1",
				PAT:       "pat-gl-secret",
				Note:      "GL Exhausted",
				Region:    "global",
				CreatedAt: 1700000002,
				Snapshot: &legacyAccountSnapshot{
					Remaining:  0,
					Total:      1000,
					Plan:       "Free",
					IsExceeded: true,
					CheckedAt:  1700001100,
					LastError:  "quota exhausted",
				},
			},
		},
		Logs: []legacyLogEntry{
			{
				ID: 1, KeyID: "key-1", KeyNote: "Primary", Model: "Qwen4-Max", Stream: true,
				AccountID: "acc-cn-1", AccountNote: "CN Pro", Region: "cn",
				PromptTokens: 100, CompletionTokens: 200, TotalTokens: 300, Credits: 0.4,
				DurationMs: 550, StatusCode: 200, CreatedAt: 1700002000,
			},
			{
				ID: 2, KeyID: "key-1", KeyNote: "Primary", Model: "Claude-Sonnet-4", Stream: false,
				AccountID: "acc-gl-1", AccountNote: "GL Exhausted", Region: "global",
				PromptTokens: 50, CompletionTokens: 80, TotalTokens: 130, Credits: 0.8,
				DurationMs: 420, StatusCode: 200, CreatedAt: 1700002100,
			},
		},
		Stats: &legacyStatsData{
			Total:            15,
			Success:          13,
			Failed:           2,
			PromptTokens:     5000,
			CompletionTokens: 3000,
			CachedTokens:     400,
			Credits:          6.5,
			BilledRequests:   12,
			ByModel: map[string]*legacyModelStat{
				"Qwen4-Max":       {Model: "Qwen4-Max", Total: 10, Success: 9, Failed: 1, Billed: 8, Credits: 3.5},
				"Claude-Sonnet-4": {Model: "Claude-Sonnet-4", Total: 5, Success: 4, Failed: 1, Billed: 4, Credits: 3.0},
			},
			ByAccount: map[string]*legacyStatsData{
				"acc-cn-1": {
					Total: 8, Success: 7, Failed: 1,
					PromptTokens: 3000, CompletionTokens: 2000, CachedTokens: 300,
					Credits: 2.5, BilledRequests: 6,
					Account: &legacyStatsAccount{
						Plan:               "PLAN_TIER_PRO",
						Tag:                "Pro",
						OrgName:            "Acme",
						UserQuota:          &legacyQuota{Total: 2000, Remaining: 1500.5},
						AddOnQuota:         &legacyQuota{Total: 500, Remaining: 500},
						OrgResourcePackage: &legacyOrgPkg{Cap: 1000, Remaining: 800, Available: true},
					},
					ByModel: map[string]*legacyModelStat{
						"Qwen4-Max": {Model: "Qwen4-Max", Total: 8, Success: 7, Failed: 1, Billed: 6, Credits: 2.5},
					},
				},
				"acc-gl-1": {
					Total: 5, Success: 4, Failed: 1,
					PromptTokens: 1500, CompletionTokens: 800, CachedTokens: 100,
					Credits: 3.0, BilledRequests: 4,
					ByModel: map[string]*legacyModelStat{
						"Claude-Sonnet-4": {Model: "Claude-Sonnet-4", Total: 5, Success: 4, Failed: 1, Billed: 4, Credits: 3.0},
					},
				},
			},
		},
	}

	raw, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	paths := ResolveDataPaths("", legacyPath)
	migrated, err := MigrateLegacyIfNeeded(paths)
	if err != nil {
		t.Fatalf("MigrateLegacyIfNeeded: %v", err)
	}
	if !migrated {
		t.Fatal("expected migrated=true")
	}

	// Verify data.json was renamed to data.json.bak.
	if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
		t.Fatalf("legacy data.json should be removed/renamed, stat err=%v", err)
	}
	if _, err := os.Stat(legacyPath + ".bak"); err != nil {
		t.Fatalf("data.json.bak missing: %v", err)
	}

	// Verify config.json and bcrypt password hash.
	cfgMgr, err := config.Load(paths.DataDir)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	cfg := cfgMgr.Get()
	if cfg.Host != "127.0.0.1" || cfg.Port != 18888 || !cfg.CORSEnabled || cfg.CORSOrigins != "https://ui.example.com" {
		t.Fatalf("migrated config mismatch: %+v", cfg)
	}
	if cfg.ChatTimeoutSeconds != 180 || cfg.IdleTimeoutSeconds != 240 || cfg.LogRetentionDays != 45 || cfg.LogMaxEntries != 3000 || cfg.DefaultCheckinTime != "09:45" {
		t.Fatalf("migrated config tuning mismatch: %+v", cfg)
	}
	if !cfgMgr.VerifyAdminPassword("my-plain-secret") {
		t.Fatal("migrated bcrypt password verification failed")
	}

	// Verify SQLite DB contents.
	st, err := Open(paths.DBPath)
	if err != nil {
		t.Fatalf("Open migrated DB: %v", err)
	}
	defer st.Close()

	accounts, err := st.ListAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 3 { // 2 explicit accounts + 1 bare PAT default account
		t.Fatalf("migrated accounts = %d, want 3", len(accounts))
	}

	cnAcc, err := st.GetAccount("acc-cn-1")
	if err != nil || cnAcc == nil {
		t.Fatalf("GetAccount acc-cn-1: %v", err)
	}
	if cnAcc.Region != RegionCN || cnAcc.Plan != "PLAN_TIER_PRO" || cnAcc.OrgName != "Acme" ||
		cnAcc.UserRemaining != 1500.5 || cnAcc.AddOnRemaining != 500 || !cnAcc.OrgAvailable || cnAcc.OrgRemaining != 800 ||
		!cnAcc.AutoCheckin || cnAcc.CheckinTime != "08:15" || cnAcc.LastCheckinStatus != "success" || !cnAcc.LastProbeOK {
		t.Fatalf("cn account migration mismatch: %+v", cnAcc)
	}

	glAcc, err := st.GetAccount("acc-gl-1")
	if err != nil || glAcc == nil {
		t.Fatalf("GetAccount acc-gl-1: %v", err)
	}
	if glAcc.Region != RegionGlobal || !glAcc.IsExceeded || glAcc.AutoDisabled != AutoDisabledQuota {
		t.Fatalf("gl account migration mismatch: %+v", glAcc)
	}

	bareAcc, err := st.GetAccountByPAT("pat-legacy-bare")
	if err != nil || bareAcc == nil || bareAcc.Note != "默认账号" || bareAcc.Region != RegionCN {
		t.Fatalf("bare PAT account migration mismatch: %+v err=%v", bareAcc, err)
	}

	// Verify API keys + backfilled usage.
	k1, err := st.GetAPIKey("key-1")
	if err != nil || k1 == nil {
		t.Fatal(err)
	}
	if k1.TotalRequests != 2 || k1.TotalTokens != 430 || k1.LastUsedAt != 1700002100 {
		t.Fatalf("key-1 usage backfill mismatch: %+v", k1)
	}

	// Verify migrated logs normalized model IDs to lowercase canonical form with gl/ for global.
	logRes, err := st.QueryLogs(LogFilter{})
	if err != nil || logRes.Total != 2 {
		t.Fatalf("migrated logs = %+v err=%v", logRes, err)
	}
	if logRes.Logs[0].Model != "gl/claude-sonnet-4" || logRes.Logs[1].Model != "qwen4-max" {
		t.Fatalf("migrated log model normalization mismatch: %+v", logRes.Logs)
	}

	// Verify lossless stats_summary totals (including unattributed historical remainder: 15 total - 8 cn - 5 gl = 2).
	allStats, err := st.GetStatsSummary("all")
	if err != nil {
		t.Fatal(err)
	}
	if allStats.TotalRequests != 15 || allStats.SuccessRequests != 13 || allStats.FailedRequests != 2 ||
		allStats.BilledRequests != 12 || allStats.Credits != 6.5 ||
		allStats.PromptTokens != 5000 || allStats.CompletionTokens != 3000 || allStats.CachedTokens != 400 {
		t.Fatalf("global stats mismatch after migration: %+v", allStats)
	}
	glStats, err := st.GetStatsSummary("acc-gl-1")
	if err != nil {
		t.Fatal(err)
	}
	if glStats.TotalRequests != 5 || len(glStats.ByModel) != 1 || glStats.ByModel[0].Model != "gl/claude-sonnet-4" {
		t.Fatalf("acc-gl-1 stats mismatch: %+v", glStats)
	}

	// Second run must be a no-op.
	migrated2, err := MigrateLegacyIfNeeded(paths)
	if err != nil || migrated2 {
		t.Fatalf("second migration call should be no-op: migrated=%v err=%v", migrated2, err)
	}
}

func TestMigrationRollbackOnFailure(t *testing.T) {
	// Case 1: corrupt data.json
	dir1 := t.TempDir()
	legacy1 := filepath.Join(dir1, "data.json")
	if err := os.WriteFile(legacy1, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths1 := ResolveDataPaths("", legacy1)
	if migrated, err := MigrateLegacyIfNeeded(paths1); err == nil || migrated {
		t.Fatalf("corrupt data.json should fail migration, migrated=%v err=%v", migrated, err)
	}
	if fileExists(paths1.ConfigPath) || fileExists(paths1.DBPath) || fileExists(legacy1+".bak") {
		t.Fatal("no target or backup files should exist after corrupt JSON error")
	}

	// Case 2: mid-commit failure (place a directory at DBPath so os.Rename(tmpDB, DBPath) fails).
	dir2 := t.TempDir()
	legacy2 := filepath.Join(dir2, "data.json")
	raw, _ := json.Marshal(legacyDataJSON{Host: "127.0.0.1", Port: 10081, PAT: "pat-1"})
	if err := os.WriteFile(legacy2, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	paths2 := ResolveDataPaths("", legacy2)
	if err := os.MkdirAll(paths2.DBPath, 0o700); err != nil {
		t.Fatal(err)
	}

	if migrated, err := MigrateLegacyIfNeeded(paths2); err == nil || migrated {
		t.Fatalf("expected commit-stage failure, migrated=%v err=%v", migrated, err)
	}
	if fileExists(paths2.ConfigPath) {
		t.Fatal("config.json should have been rolled back on DB install failure")
	}
	if fileExists(legacy2 + ".bak") {
		t.Fatal("data.json.bak should not exist after rollback")
	}
	if !fileExists(legacy2) {
		t.Fatal("original data.json must remain intact after rollback")
	}
}
