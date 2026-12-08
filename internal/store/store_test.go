package store

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "qoder2api.db"))
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestOpenPragmasAndSchema(t *testing.T) {
	s := openTestStore(t)

	var journalMode string
	if err := s.db.QueryRow(`PRAGMA journal_mode;`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", journalMode)
	}

	var busyTimeout int
	if err := s.db.QueryRow(`PRAGMA busy_timeout;`).Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", busyTimeout)
	}
}

func TestAccountsCRUDAndManualDisableSemantics(t *testing.T) {
	s := openTestStore(t)

	cnAcc := &Account{
		PAT:         "pat-cn-1",
		Note:        "Main CN",
		Region:      "",
		AutoCheckin: true,
		CheckinTime: "09:30",
	}
	if err := s.CreateAccount(cnAcc); err != nil {
		t.Fatalf("CreateAccount cn: %v", err)
	}
	if cnAcc.ID == "" || cnAcc.Region != RegionCN || cnAcc.CreatedAt == 0 {
		t.Fatalf("unexpected created cn account: %+v", cnAcc)
	}

	glAcc := &Account{
		PAT:    "pat-gl-1",
		Note:   "Global",
		Region: "intl",
	}
	if err := s.CreateAccount(glAcc); err != nil {
		t.Fatalf("CreateAccount gl: %v", err)
	}
	if glAcc.Region != RegionGlobal {
		t.Fatalf("Region = %q, want global", glAcc.Region)
	}

	if err := s.CreateAccount(&Account{PAT: "pat-cn-1"}); !errors.Is(err, ErrDuplicateAccount) {
		t.Fatalf("expected ErrDuplicateAccount, got %v", err)
	}

	list, err := s.ListAccounts()
	if err != nil || len(list) != 2 {
		t.Fatalf("ListAccounts = %d, err=%v", len(list), err)
	}

	if err := s.UpdateAccountNote(cnAcc.ID, "Renamed CN"); err != nil {
		t.Fatalf("UpdateAccountNote: %v", err)
	}
	if err := s.UpdateAccountCheckinSetting(cnAcc.ID, false, "11:00"); err != nil {
		t.Fatalf("UpdateAccountCheckinSetting: %v", err)
	}
	if err := s.RecordAccountCheckin(cnAcc.ID, "success", "+10 credits", 1700000100); err != nil {
		t.Fatalf("RecordAccountCheckin: %v", err)
	}

	// Simulate auto-disabled state + quota snapshot, then verify SetManualDisabled(false) clears auto state.
	cnAcc.AutoDisabled = AutoDisabledQuota
	cnAcc.AutoDisabledAt = 1700000200
	cnAcc.AutoDisabledMsg = "quota exceeded"
	cnAcc.QuotaFailStreak = 2
	cnAcc.TotalCap = 2000
	cnAcc.TotalRemaining = 500
	cnAcc.UserTotal = 2000
	cnAcc.UserRemaining = 0
	cnAcc.AddOnTotal = 1000
	cnAcc.AddOnRemaining = 500
	cnAcc.OrgAvailable = true
	cnAcc.OrgCap = 500
	cnAcc.OrgRemaining = 250
	cnAcc.LastProbeOK = true
	cnAcc.LastProbeMsg = "ok"
	if err := s.SaveAccountState(cnAcc); err != nil {
		t.Fatalf("SaveAccountState: %v", err)
	}

	if err := s.SetManualDisabled(cnAcc.ID, true, 1700000300); err != nil {
		t.Fatalf("SetManualDisabled(true): %v", err)
	}
	got, err := s.GetAccount(cnAcc.ID)
	if err != nil || got == nil {
		t.Fatalf("GetAccount: %v", err)
	}
	if !got.ManualDisabled || got.AutoDisabled != AutoDisabledQuota || got.QuotaFailStreak != 2 {
		t.Fatalf("manual disable should preserve auto state until re-enabled: %+v", got)
	}

	if err := s.SetManualDisabled(cnAcc.ID, false, 1700000400); err != nil {
		t.Fatalf("SetManualDisabled(false): %v", err)
	}
	got, err = s.GetAccount(cnAcc.ID)
	if err != nil || got == nil {
		t.Fatalf("GetAccount after enable: %v", err)
	}
	if got.ManualDisabled || got.AutoDisabled != "" || got.AutoDisabledAt != 0 || got.AutoDisabledMsg != "" || got.QuotaFailStreak != 0 {
		t.Fatalf("SetManualDisabled(false) must clear auto_disabled fields: %+v", got)
	}
	if got.Note != "Renamed CN" || got.CheckinTime != "11:00" || got.LastCheckinStatus != "success" || !got.OrgAvailable {
		t.Fatalf("persisted metadata mismatch: %+v", got)
	}

	// Add a cool & stat row for cnAcc, then delete cnAcc and verify cascade cleanup.
	if err := s.SavePoolCool(&PoolCool{AccountID: cnAcc.ID, Model: "qwen4-max", Until: time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordRequestStat(StatDelta{AccountID: cnAcc.ID, Model: "qwen4-max", Success: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(cnAcc.ID); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}
	if gone, err := s.GetAccountByPAT("pat-cn-1"); err != nil || gone != nil {
		t.Fatalf("deleted account still present: %+v err=%v", gone, err)
	}
	if cools, err := s.LoadPoolCools(0); err != nil || len(cools) != 0 {
		t.Fatalf("account pool_cools not cleaned up: %+v err=%v", cools, err)
	}
	if st, err := s.GetStatsSummary(cnAcc.ID); err != nil || st.TotalRequests != 0 {
		t.Fatalf("account stats_summary not cleaned up: %+v err=%v", st, err)
	}
}

func TestSeqGuardAndConcurrencySafety(t *testing.T) {
	s := openTestStore(t)
	acc := &Account{ID: "acc-seq", PAT: "pat-seq", Region: RegionCN}
	if err := s.CreateAccount(acc); err != nil {
		t.Fatal(err)
	}

	// Stale seq must be dropped after synchronous SetManualDisabled.
	staleSeq := s.NextSeq()
	if err := s.SetManualDisabled(acc.ID, true, 1700000500); err != nil {
		t.Fatal(err)
	}
	staleCopy := *acc
	staleCopy.ManualDisabled = false
	staleCopy.AutoDisabled = AutoDisabledCredential
	applied, err := s.SaveAccountStateIfLatest(&staleCopy, staleSeq)
	if err != nil {
		t.Fatalf("SaveAccountStateIfLatest: %v", err)
	}
	if applied {
		t.Fatal("stale seq should not have been applied")
	}
	got, _ := s.GetAccount(acc.ID)
	if !got.ManualDisabled || got.AutoDisabled != "" {
		t.Fatalf("stale write overwrote manual disable: %+v", got)
	}

	// Newer seq must succeed.
	freshSeq := s.NextSeq()
	freshCopy := *got
	freshCopy.TotalRemaining = 1234.5
	applied, err = s.SaveAccountStateIfLatest(&freshCopy, freshSeq)
	if err != nil || !applied {
		t.Fatalf("fresh seq should apply: applied=%v err=%v", applied, err)
	}

	// Concurrent storm: async writers with monotonic seqs vs synchronous manual disable + delete.
	acc2 := &Account{ID: "acc-race", PAT: "pat-race", Region: RegionCN}
	if err := s.CreateAccount(acc2); err != nil {
		t.Fatal(err)
	}

	preDeleteSeq := s.NextSeq()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				seq := s.NextSeq()
				cp := *acc
				cp.TotalRemaining = float64(worker*100 + j)
				_, err := s.SaveAccountStateIfLatest(&cp, seq)
				if err != nil {
					t.Errorf("concurrent SaveAccountStateIfLatest: %v", err)
				}
				_, _ = s.ListAccounts()
			}
		}(i)
	}
	wg.Wait()

	// Delete acc2, then attempt preDeleteSeq write: must not resurrect acc2.
	if err := s.DeleteAccount(acc2.ID); err != nil {
		t.Fatal(err)
	}
	applied, err = s.SaveAccountStateIfLatest(acc2, preDeleteSeq)
	if err != nil || applied {
		t.Fatalf("deleted account resurrected or errored: applied=%v err=%v", applied, err)
	}
	if g, err := s.GetAccount(acc2.ID); err != nil || g != nil {
		t.Fatalf("acc2 should remain deleted: %+v err=%v", g, err)
	}
}

func TestPoolCoolsCRUD(t *testing.T) {
	s := openTestStore(t)
	now := int64(1700001000)

	if err := s.SavePoolCool(&PoolCool{
		AccountID: "a1", Model: "GL/Qwen4-Max", Until: now + 60, ResetAt: now + 120, Code: "429", Reason: "rate", Hits: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SavePoolCool(&PoolCool{
		AccountID: "a1", Model: "glm-5.4", Until: now - 10, Code: "10605", Reason: "busy", Hits: 1,
	}); err != nil {
		t.Fatal(err)
	}

	active, err := s.LoadPoolCools(now)
	if err != nil || len(active) != 1 {
		t.Fatalf("LoadPoolCools = %+v, err=%v", active, err)
	}
	if active[0].Model != "gl/qwen4-max" {
		t.Fatalf("Model = %q, want gl/qwen4-max", active[0].Model)
	}

	// Upsert same (a1, gl/qwen4-max)
	if err := s.SavePoolCool(&PoolCool{
		AccountID: "a1", Model: "gl/qwen4-max", Until: now + 300, Hits: 2, Code: "429",
	}); err != nil {
		t.Fatal(err)
	}
	active, _ = s.LoadPoolCools(now)
	if len(active) != 1 || active[0].Hits != 2 || active[0].Until != now+300 {
		t.Fatalf("upsert failed: %+v", active)
	}

	removed, err := s.CleanupPoolCools(now)
	if err != nil || removed != 1 {
		t.Fatalf("CleanupPoolCools = %d, err=%v", removed, err)
	}
	if err := s.DeletePoolCool("a1", "GL/Qwen4-Max"); err != nil {
		t.Fatal(err)
	}
	active, _ = s.LoadPoolCools(now)
	if len(active) != 0 {
		t.Fatalf("expected 0 cools after delete, got %+v", active)
	}
}

func TestAPIKeysCRUD(t *testing.T) {
	s := openTestStore(t)

	k1 := &APIKey{Note: "client A"}
	if err := s.CreateAPIKey(k1); err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if k1.ID == "" || len(k1.Key) < 10 {
		t.Fatalf("unexpected generated key: %+v", k1)
	}
	if err := s.CreateAPIKey(&APIKey{Key: k1.Key}); !errors.Is(err, ErrDuplicateKey) {
		t.Fatalf("expected ErrDuplicateKey, got %v", err)
	}

	if err := s.IncrementAPIKeyUsage(k1.ID, 150, 1700002000); err != nil {
		t.Fatal(err)
	}
	if err := s.IncrementAPIKeyUsage(k1.ID, 50, 1700002100); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAPIKeyNote(k1.ID, "client A renamed"); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetAPIKeyByKey(k1.Key)
	if err != nil || got == nil {
		t.Fatalf("GetAPIKeyByKey: %v", err)
	}
	if got.TotalRequests != 2 || got.TotalTokens != 200 || got.LastUsedAt != 1700002100 || got.Note != "client A renamed" {
		t.Fatalf("unexpected key state: %+v", got)
	}

	if err := s.DeleteAPIKey(k1.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAPIKey(k1.ID); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("expected ErrKeyNotFound, got %v", err)
	}
}

func TestRequestLogsQueryAndPruning(t *testing.T) {
	s := openTestStore(t)
	now := time.Unix(1700005000, 0)

	entries := []RequestLog{
		{KeyID: "k1", AccountID: "a1", Region: "cn", Model: "Qwen4-Max", StatusCode: 200, Billable: true, Credits: 0.4, CreatedAt: now.Add(-100 * 24 * time.Hour).Unix()},
		{KeyID: "k1", AccountID: "a1", Region: "cn", Model: "glm-5.4", StatusCode: 502, ErrorMsg: "bad gw", Billable: false, CreatedAt: now.Add(-2 * time.Hour).Unix()},
		{KeyID: "k2", AccountID: "a2", Region: "global", Model: "GL/Claude-Sonnet", Stream: true, PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30, CachedTokens: 5, Credits: 1.2, Billable: true, StatusCode: 200, CreatedAt: now.Add(-1 * time.Hour).Unix()},
		{KeyID: "k2", AccountID: "a2", Region: "global", Model: "gl/claude-sonnet", StatusCode: 429, ErrorMsg: "rate limit", Billable: false, CreatedAt: now.Unix()},
	}
	for i := range entries {
		if err := s.InsertLog(&entries[i]); err != nil {
			t.Fatalf("InsertLog %d: %v", i, err)
		}
	}

	// Filter by model substring (case-insensitive) & verify lowercase normalization + newest-first order.
	res, err := s.QueryLogs(LogFilter{Model: "CLAUDE", Page: 1, PageSize: 10})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 2 || len(res.Logs) != 2 {
		t.Fatalf("claude query = %+v", res)
	}
	if res.Logs[0].StatusCode != 429 || res.Logs[1].Model != "gl/claude-sonnet" || !res.Logs[1].Stream || !res.Logs[1].Billable {
		t.Fatalf("unexpected log rows: %+v", res.Logs)
	}

	// Filter errors only (Status < 0).
	errs, err := s.QueryLogs(LogFilter{Status: -1})
	if err != nil || errs.Total != 2 {
		t.Fatalf("error filter = %+v err=%v", errs, err)
	}

	// Prune by retention (90 days drops 100d old row) + max entries (2 keeps newest 2).
	deleted, err := s.pruneLogsAt(90, 2, now)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != 2 {
		t.Fatalf("deleted = %d, want 2", deleted)
	}
	rem, err := s.QueryLogs(LogFilter{})
	if err != nil || rem.Total != 2 {
		t.Fatalf("remaining = %+v err=%v", rem, err)
	}
	if rem.Logs[0].StatusCode != 429 || rem.Logs[1].StatusCode != 200 {
		t.Fatalf("wrong rows retained: %+v", rem.Logs)
	}
}

func TestStatsSummaryAndHourly(t *testing.T) {
	s := openTestStore(t)
	now := time.Date(2026, 12, 8, 15, 30, 0, 0, time.Local)

	deltas := []StatDelta{
		{AccountID: "a1", Model: "Qwen4-Max", Success: true, Billed: true, PromptTokens: 100, CompletionTokens: 50, CachedTokens: 20, Credits: 0.4, UpdatedAt: now.Unix()},
		{AccountID: "a1", Model: "qwen4-max", Success: false, Billed: false, PromptTokens: 10, Credits: 99.0, UpdatedAt: now.Unix()}, // non-billable must ignore credits
		{AccountID: "a2", Model: "GL/Gpt-5", Success: true, Billed: true, PromptTokens: 200, CompletionTokens: 100, Credits: 1.6, UpdatedAt: now.Unix()},
	}
	for _, d := range deltas {
		if err := s.RecordRequestStat(d); err != nil {
			t.Fatal(err)
		}
	}

	all, err := s.GetStatsSummary("all")
	if err != nil {
		t.Fatal(err)
	}
	if all.TotalRequests != 3 || all.SuccessRequests != 2 || all.FailedRequests != 1 || all.BilledRequests != 2 {
		t.Fatalf("all counts mismatch: %+v", all)
	}
	if all.PromptTokens != 310 || all.CompletionTokens != 150 || all.CachedTokens != 20 || all.Credits != 2.0 {
		t.Fatalf("all tokens/credits mismatch: %+v", all)
	}
	if len(all.ByModel) != 2 || all.ByModel[0].Model != "qwen4-max" || all.ByModel[1].Model != "gl/gpt-5" {
		t.Fatalf("ByModel mismatch: %+v", all.ByModel)
	}

	a2, err := s.GetStatsSummary("a2")
	if err != nil {
		t.Fatal(err)
	}
	if a2.TotalRequests != 1 || a2.Credits != 1.6 || len(a2.ByModel) != 1 || a2.ByModel[0].Model != "gl/gpt-5" {
		t.Fatalf("a2 stats mismatch: %+v", a2)
	}

	// Hourly & cycle credits from request_logs
	if err := s.InsertLog(&RequestLog{AccountID: "a1", Model: "qwen4-max", StatusCode: 200, Credits: 0.4, Billable: true, CreatedAt: now.Add(-2 * time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := s.InsertLog(&RequestLog{AccountID: "a1", Model: "qwen4-max", StatusCode: 200, Credits: 0.6, Billable: false, CreatedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	hourly, err := s.GetHourlyStats("a1", 24, now)
	if err != nil || len(hourly) != 24 {
		t.Fatalf("GetHourlyStats len=%d err=%v", len(hourly), err)
	}
	cc, err := s.GetCycleCredits("a1", now.Add(-3*time.Hour).UnixMilli())
	if err != nil || cc != 0.4 {
		t.Fatalf("GetCycleCredits = %v, err=%v, want 0.4", cc, err)
	}
}
