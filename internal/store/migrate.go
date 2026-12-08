package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"qoder2api/internal/config"
)

// ResolveDefaultDataPaths resolves v2 data paths from QODER_DATA_DIR and QODER_DATA_PATH.
func ResolveDefaultDataPaths() DataPaths {
	return ResolveDataPaths(os.Getenv("QODER_DATA_DIR"), os.Getenv("QODER_DATA_PATH"))
}

// ResolveDataPaths resolves data directory, config.json, qoder2api.db, and legacy data.json
// paths according to §3.1:
//   - QODER_DATA_DIR specifies the directory directly.
//   - Legacy QODER_DATA_PATH pointing to a .json file derives DataDir = filepath.Dir(path)
//     and sets LegacyJSONPath = path.
//   - When neither is set, defaults to "data/" and checks both "data/data.json" and "./data.json".
func ResolveDataPaths(envDataDir, envDataPath string) DataPaths {
	envDataDir = strings.TrimSpace(envDataDir)
	envDataPath = strings.TrimSpace(envDataPath)

	var dataDir string
	var legacyPath string
	var allowCWDFallback bool

	switch {
	case envDataDir != "":
		dataDir = envDataDir
		if envDataPath != "" && strings.HasSuffix(strings.ToLower(envDataPath), ".json") {
			legacyPath = envDataPath
		} else {
			legacyPath = filepath.Join(dataDir, "data.json")
		}
	case envDataPath != "":
		if strings.HasSuffix(strings.ToLower(envDataPath), ".json") {
			dataDir = filepath.Dir(envDataPath)
			legacyPath = envDataPath
		} else {
			dataDir = envDataPath
			legacyPath = filepath.Join(dataDir, "data.json")
		}
	default:
		dataDir = "data"
		legacyPath = filepath.Join(dataDir, "data.json")
		allowCWDFallback = true
	}

	return DataPaths{
		DataDir:                dataDir,
		ConfigPath:             filepath.Join(dataDir, "config.json"),
		DBPath:                 filepath.Join(dataDir, "qoder2api.db"),
		LegacyJSONPath:         legacyPath,
		allowCWDLegacyFallback: allowCWDFallback,
	}
}

// Legacy data.json schema mirrors d:\Coding\Qoder-2API-Go\store\store.go, stats\stats.go, logs\logs.go.
type legacyDataJSON struct {
	Host               string            `json:"host"`
	Port               int               `json:"port"`
	PAT                string            `json:"pat"`
	Password           string            `json:"password"`
	APIKeys            []legacyAPIKey    `json:"api_keys"`
	Stats              *legacyStatsData  `json:"stats"`
	Logs               []legacyLogEntry  `json:"logs"`
	LogRetentionDays   int               `json:"log_retention_days"`
	LogMaxEntries      int               `json:"log_max_entries"`
	ChatTimeoutSeconds int               `json:"chat_timeout_seconds"`
	IdleTimeoutSeconds int               `json:"idle_timeout_seconds"`
	CORSEnabled        bool              `json:"cors_enabled"`
	CORSOrigins        string            `json:"cors_origins"`
	Accounts           []legacyAccount   `json:"accounts"`
	ActiveAccountID    string            `json:"active_account_id"`
	CheckinTime        string            `json:"checkin_time"`
}

type legacyAPIKey struct {
	ID        string `json:"id"`
	Key       string `json:"key"`
	Note      string `json:"note"`
	CreatedAt int64  `json:"created_at"`
}

type legacyAccount struct {
	ID                string                 `json:"id"`
	PAT               string                 `json:"pat"`
	Note              string                 `json:"note"`
	Region            string                 `json:"region"`
	CreatedAt         int64                  `json:"created_at"`
	Snapshot          *legacyAccountSnapshot `json:"snapshot"`
	AutoCheckin       bool                   `json:"auto_checkin"`
	CheckinTime       string                 `json:"checkin_time"`
	LastCheckinAt     int64                  `json:"last_checkin_at"`
	LastCheckinStatus string                 `json:"last_checkin_status"`
	LastCheckinMsg    string                 `json:"last_checkin_msg"`
}

type legacyAccountSnapshot struct {
	Remaining     float64 `json:"remaining"`
	Total         float64 `json:"total"`
	Plan          string  `json:"plan"`
	IsExceeded    bool    `json:"is_exceeded"`
	NextResetAtMs int64   `json:"next_reset_at_ms"`
	CheckedAt     int64   `json:"checked_at"`
	CooldownUntil int64   `json:"cooldown_until"`
	LastError     string  `json:"last_error"`
}

type legacyLogEntry struct {
	ID               int64   `json:"id"`
	KeyID            string  `json:"key_id"`
	KeyNote          string  `json:"key_note"`
	Model            string  `json:"model"`
	Stream           bool    `json:"stream"`
	AccountID        string  `json:"account_id"`
	AccountNote      string  `json:"account_note"`
	Region           string  `json:"region"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	Credits          float64 `json:"credits"`
	DurationMs       int64   `json:"duration_ms"`
	StatusCode       int     `json:"status_code"`
	ErrorMsg         string  `json:"error_msg"`
	CreatedAt        int64   `json:"created_at"`
}

type legacyStatsData struct {
	Total            int64                       `json:"total"`
	Success          int64                       `json:"success"`
	Failed           int64                       `json:"failed"`
	PromptTokens     int64                       `json:"prompt_tokens"`
	CompletionTokens int64                       `json:"completion_tokens"`
	CachedTokens     int64                       `json:"cached_tokens"`
	Credits          float64                     `json:"credits"`
	BilledRequests   int64                       `json:"billed_requests"`
	Account          *legacyStatsAccount         `json:"account"`
	ByModel          map[string]*legacyModelStat `json:"by_model"`
	ByAccount        map[string]*legacyStatsData `json:"by_account"`
}

type legacyStatsAccount struct {
	Plan               string        `json:"plan"`
	Tag                string        `json:"tag"`
	OrgName            string        `json:"org_name"`
	IsQuotaExceeded    bool          `json:"is_quota_exceeded"`
	UserQuota          *legacyQuota  `json:"user_quota"`
	AddOnQuota         *legacyQuota  `json:"add_on_quota"`
	OrgResourcePackage *legacyOrgPkg `json:"org_resource_package"`
}

type legacyQuota struct {
	Total     float64 `json:"total"`
	Remaining float64 `json:"remaining"`
}

type legacyOrgPkg struct {
	Cap       float64 `json:"cap"`
	Remaining float64 `json:"remaining"`
	Available bool    `json:"available"`
}

type legacyModelStat struct {
	Model   string  `json:"model"`
	Total   int64   `json:"total"`
	Success int64   `json:"success"`
	Failed  int64   `json:"failed"`
	Billed  int64   `json:"billed"`
	Credits float64 `json:"credits"`
}

// MigrateLegacyIfNeeded performs a one-time atomic migration from legacy data.json
// to config.json + qoder2api.db when neither target exists yet (§3.4).
// On success, the legacy file is renamed to <legacy>.bak. On any failure, all
// staged or partially created target files are removed so no partial state remains.
func MigrateLegacyIfNeeded(paths DataPaths) (bool, error) {
	if fileExists(paths.ConfigPath) || fileExists(paths.DBPath) {
		return false, nil
	}
	legacyPath := findLegacySource(paths)
	if legacyPath == "" {
		return false, nil
	}

	raw, err := os.ReadFile(legacyPath)
	if err != nil {
		return false, fmt.Errorf("migrate: read %s: %w", legacyPath, err)
	}
	var legacy legacyDataJSON
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return false, fmt.Errorf("migrate: parse %s: %w", legacyPath, err)
	}

	cfg, err := buildMigratedConfig(&legacy)
	if err != nil {
		return false, fmt.Errorf("migrate: config: %w", err)
	}
	accounts, err := buildMigratedAccounts(&legacy)
	if err != nil {
		return false, fmt.Errorf("migrate: accounts: %w", err)
	}
	logs := buildMigratedLogs(&legacy)
	keys, err := buildMigratedAPIKeys(&legacy, logs)
	if err != nil {
		return false, fmt.Errorf("migrate: api keys: %w", err)
	}
	statRows := buildMigratedStats(&legacy, accounts)

	if err := os.MkdirAll(paths.DataDir, 0o700); err != nil {
		return false, fmt.Errorf("migrate: mkdir %s: %w", paths.DataDir, err)
	}

	tmpCfg := paths.ConfigPath + ".migrate.tmp"
	tmpDB := paths.DBPath + ".migrate.tmp"
	cleanupTmp := func() {
		_ = os.Remove(tmpCfg)
		_ = os.Remove(tmpCfg + ".tmp")
		removeDBFiles(tmpDB)
	}
	defer cleanupTmp()

	if err := config.SaveConfigFile(tmpCfg, cfg); err != nil {
		return false, fmt.Errorf("migrate: stage config: %w", err)
	}
	if err := writeMigratedDB(tmpDB, accounts, keys, logs, statRows); err != nil {
		return false, fmt.Errorf("migrate: stage db: %w", err)
	}

	if err := os.Rename(tmpCfg, paths.ConfigPath); err != nil {
		return false, fmt.Errorf("migrate: install config.json: %w", err)
	}
	if err := os.Rename(tmpDB, paths.DBPath); err != nil {
		_ = os.Remove(paths.ConfigPath)
		return false, fmt.Errorf("migrate: install qoder2api.db: %w", err)
	}
	bakPath := legacyPath + ".bak"
	if err := os.Rename(legacyPath, bakPath); err != nil {
		_ = os.Remove(paths.ConfigPath)
		removeDBFiles(paths.DBPath)
		return false, fmt.Errorf("migrate: backup %s -> %s: %w", legacyPath, bakPath, err)
	}

	slog.Info("legacy data.json migrated successfully",
		"source", legacyPath,
		"backup", bakPath,
		"accounts", len(accounts),
		"api_keys", len(keys),
		"logs", len(logs),
	)
	return true, nil
}

func findLegacySource(paths DataPaths) string {
	if paths.LegacyJSONPath != "" && fileExists(paths.LegacyJSONPath) {
		return paths.LegacyJSONPath
	}
	if paths.allowCWDLegacyFallback && fileExists("data.json") {
		return "data.json"
	}
	return ""
}

func buildMigratedConfig(legacy *legacyDataJSON) (config.Config, error) {
	cfg := config.Defaults()
	if strings.TrimSpace(legacy.Host) != "" {
		cfg.Host = strings.TrimSpace(legacy.Host)
	}
	if legacy.Port > 0 {
		cfg.Port = legacy.Port
	}
	cfg.CORSEnabled = legacy.CORSEnabled
	cfg.CORSOrigins = strings.TrimSpace(legacy.CORSOrigins)
	if legacy.ChatTimeoutSeconds > 0 {
		cfg.ChatTimeoutSeconds = legacy.ChatTimeoutSeconds
	}
	if legacy.IdleTimeoutSeconds > 0 {
		cfg.IdleTimeoutSeconds = legacy.IdleTimeoutSeconds
	}
	if legacy.LogRetentionDays > 0 {
		cfg.LogRetentionDays = legacy.LogRetentionDays
	}
	if legacy.LogMaxEntries > 0 {
		cfg.LogMaxEntries = legacy.LogMaxEntries
	}
	if strings.TrimSpace(legacy.CheckinTime) != "" {
		cfg.DefaultCheckinTime = strings.TrimSpace(legacy.CheckinTime)
	}

	pw := legacy.Password
	if pw == "" {
		pw = config.DefaultAdminPassword
	}
	hash, err := config.HashPassword(pw)
	if err != nil {
		return config.Config{}, err
	}
	cfg.AdminPasswordHash = hash
	cfg.Normalize()
	return cfg, nil
}

func buildMigratedAccounts(legacy *legacyDataJSON) ([]Account, error) {
	seenPAT := make(map[string]bool)
	var out []Account

	for _, la := range legacy.Accounts {
		pat := strings.TrimSpace(la.PAT)
		if pat == "" || seenPAT[pat] {
			continue
		}
		seenPAT[pat] = true
		id := strings.TrimSpace(la.ID)
		if id == "" {
			gen, err := GenerateID()
			if err != nil {
				return nil, err
			}
			id = gen
		}
		createdAt := la.CreatedAt
		if createdAt == 0 {
			createdAt = time.Now().Unix()
		}
		acc := Account{
			ID:                id,
			PAT:               pat,
			Note:              la.Note,
			Region:            NormalizeRegion(la.Region),
			CreatedAt:         createdAt,
			AutoCheckin:       la.AutoCheckin,
			CheckinTime:       strings.TrimSpace(la.CheckinTime),
			LastCheckinAt:     la.LastCheckinAt,
			LastCheckinStatus: la.LastCheckinStatus,
			LastCheckinMsg:    la.LastCheckinMsg,
		}
		applyLegacySnapshot(&acc, la.Snapshot)
		if legacy.Stats != nil {
			if part := legacy.Stats.ByAccount[id]; part != nil && part.Account != nil {
				applyLegacyStatsAccount(&acc, part.Account)
			} else if id == legacy.ActiveAccountID && legacy.Stats.Account != nil {
				applyLegacyStatsAccount(&acc, legacy.Stats.Account)
			}
		}
		out = append(out, acc)
	}

	if barePAT := strings.TrimSpace(legacy.PAT); barePAT != "" && !seenPAT[barePAT] {
		id, err := GenerateID()
		if err != nil {
			return nil, err
		}
		acc := Account{
			ID:        id,
			PAT:       barePAT,
			Note:      "默认账号",
			Region:    RegionCN,
			CreatedAt: time.Now().Unix(),
		}
		if legacy.Stats != nil && legacy.Stats.Account != nil {
			applyLegacyStatsAccount(&acc, legacy.Stats.Account)
		}
		out = append(out, acc)
	}
	return out, nil
}

func applyLegacySnapshot(acc *Account, snap *legacyAccountSnapshot) {
	if snap == nil {
		return
	}
	acc.UserTag = snap.Plan
	acc.TotalCap = snap.Total
	acc.TotalRemaining = snap.Remaining
	acc.NextResetAtMs = snap.NextResetAtMs
	acc.IsExceeded = snap.IsExceeded
	acc.CheckedAt = snap.CheckedAt
	acc.LastProbeMsg = snap.LastError
	if snap.CheckedAt > 0 && snap.LastError == "" {
		acc.LastProbeOK = true
	}
	if snap.IsExceeded {
		acc.AutoDisabled = AutoDisabledQuota
		acc.AutoDisabledAt = snap.CheckedAt
		acc.AutoDisabledMsg = snap.LastError
	}
}

func applyLegacyStatsAccount(acc *Account, sa *legacyStatsAccount) {
	if sa == nil {
		return
	}
	if sa.Plan != "" {
		acc.Plan = sa.Plan
	}
	if sa.Tag != "" {
		acc.UserTag = sa.Tag
	}
	if sa.OrgName != "" {
		acc.OrgName = sa.OrgName
	}
	if sa.IsQuotaExceeded {
		acc.IsExceeded = true
	}
	if sa.UserQuota != nil {
		acc.UserTotal = sa.UserQuota.Total
		acc.UserRemaining = sa.UserQuota.Remaining
	}
	if sa.AddOnQuota != nil {
		acc.AddOnTotal = sa.AddOnQuota.Total
		acc.AddOnRemaining = sa.AddOnQuota.Remaining
	}
	if sa.OrgResourcePackage != nil {
		acc.OrgCap = sa.OrgResourcePackage.Cap
		acc.OrgRemaining = sa.OrgResourcePackage.Remaining
		acc.OrgAvailable = sa.OrgResourcePackage.Available
	}
}

func buildMigratedLogs(legacy *legacyDataJSON) []RequestLog {
	out := make([]RequestLog, 0, len(legacy.Logs))
	for _, l := range legacy.Logs {
		region := ""
		if strings.TrimSpace(l.Region) != "" {
			region = NormalizeRegion(l.Region)
		}
		model := canonicalLegacyModel(l.Model, region)
		out = append(out, RequestLog{
			KeyID:            l.KeyID,
			KeyNote:          l.KeyNote,
			AccountID:        l.AccountID,
			AccountNote:      l.AccountNote,
			Region:           region,
			Model:            model,
			Stream:           l.Stream,
			PromptTokens:     l.PromptTokens,
			CompletionTokens: l.CompletionTokens,
			TotalTokens:      l.TotalTokens,
			Credits:          l.Credits,
			Billable:         true,
			DurationMs:       l.DurationMs,
			StatusCode:       l.StatusCode,
			ErrorMsg:         l.ErrorMsg,
			CreatedAt:        l.CreatedAt,
		})
	}
	return out
}

func buildMigratedAPIKeys(legacy *legacyDataJSON, logs []RequestLog) ([]APIKey, error) {
	type keyAgg struct {
		reqs   int64
		tokens int64
		lastAt int64
	}
	aggByID := make(map[string]keyAgg)
	for _, l := range logs {
		if l.KeyID == "" {
			continue
		}
		a := aggByID[l.KeyID]
		a.reqs++
		a.tokens += int64(l.TotalTokens)
		if l.CreatedAt > a.lastAt {
			a.lastAt = l.CreatedAt
		}
		aggByID[l.KeyID] = a
	}

	seenKey := make(map[string]bool)
	var out []APIKey
	for _, lk := range legacy.APIKeys {
		keyVal := strings.TrimSpace(lk.Key)
		if keyVal == "" || seenKey[keyVal] {
			continue
		}
		seenKey[keyVal] = true
		id := strings.TrimSpace(lk.ID)
		if id == "" {
			gen, err := GenerateID()
			if err != nil {
				return nil, err
			}
			id = gen
		}
		agg := aggByID[id]
		out = append(out, APIKey{
			ID:            id,
			Key:           keyVal,
			Note:          lk.Note,
			CreatedAt:     lk.CreatedAt,
			TotalRequests: agg.reqs,
			TotalTokens:   agg.tokens,
			LastUsedAt:    agg.lastAt,
		})
	}
	return out, nil
}

type migratedStatRow struct {
	accountID        string
	model            string
	total            int64
	success          int64
	failed           int64
	billed           int64
	promptTokens     int64
	completionTokens int64
	cachedTokens     int64
	credits          float64
}

func buildMigratedStats(legacy *legacyDataJSON, accounts []Account) []migratedStatRow {
	if legacy.Stats == nil {
		return nil
	}
	accRegion := make(map[string]string, len(accounts))
	for _, a := range accounts {
		accRegion[a.ID] = a.Region
	}

	var rows []migratedStatRow
	type modelTotals struct {
		total, succ, fail, billed int64
		credits                   float64
	}
	attributedByModel := make(map[string]modelTotals)
	var sumTotal, sumSucc, sumFail, sumBilled, sumPrompt, sumComp, sumCached int64
	var sumCredits float64

	addPart := func(accountID, region string, part *legacyStatsData) {
		if part == nil {
			return
		}
		var partModelTotal, partModelSucc, partModelFail, partModelBilled int64
		var partModelCredits float64
		for k, ms := range part.ByModel {
			if ms == nil {
				continue
			}
			rawModel := ms.Model
			if rawModel == "" {
				rawModel = k
			}
			bare := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(rawModel), "gl/"))
			canon := canonicalLegacyModel(rawModel, region)

			rows = append(rows, migratedStatRow{
				accountID: accountID,
				model:     canon,
				total:     ms.Total,
				success:   ms.Success,
				failed:    ms.Failed,
				billed:    ms.Billed,
				credits:   ms.Credits,
			})
			partModelTotal += ms.Total
			partModelSucc += ms.Success
			partModelFail += ms.Failed
			partModelBilled += ms.Billed
			partModelCredits += ms.Credits

			ab := attributedByModel[bare]
			ab.total += ms.Total
			ab.succ += ms.Success
			ab.fail += ms.Failed
			ab.billed += ms.Billed
			ab.credits += ms.Credits
			attributedByModel[bare] = ab
		}

		remTotal := nonNegInt64(part.Total - partModelTotal)
		remSucc := nonNegInt64(part.Success - partModelSucc)
		remFail := nonNegInt64(part.Failed - partModelFail)
		remBilled := nonNegInt64(part.BilledRequests - partModelBilled)
		remCredits := nonNegFloat64(part.Credits - partModelCredits)

		if remTotal > 0 || remSucc > 0 || remFail > 0 || remBilled > 0 || remCredits > 0 ||
			part.PromptTokens > 0 || part.CompletionTokens > 0 || part.CachedTokens > 0 {
			rows = append(rows, migratedStatRow{
				accountID:        accountID,
				model:            "",
				total:            remTotal,
				success:          remSucc,
				failed:           remFail,
				billed:           remBilled,
				promptTokens:     part.PromptTokens,
				completionTokens: part.CompletionTokens,
				cachedTokens:     part.CachedTokens,
				credits:          remCredits,
			})
		}

		sumTotal += partModelTotal + remTotal
		sumSucc += partModelSucc + remSucc
		sumFail += partModelFail + remFail
		sumBilled += partModelBilled + remBilled
		sumCredits += partModelCredits + remCredits
		sumPrompt += part.PromptTokens
		sumComp += part.CompletionTokens
		sumCached += part.CachedTokens
	}

	for accID, part := range legacy.Stats.ByAccount {
		addPart(accID, accRegion[accID], part)
	}

	// Unattributed global model remainders (e.g. legacy single-PAT or forgotten accounts).
	var globalRemModelTotal, globalRemModelSucc, globalRemModelFail, globalRemModelBilled int64
	var globalRemModelCredits float64
	for k, ms := range legacy.Stats.ByModel {
		if ms == nil {
			continue
		}
		rawModel := ms.Model
		if rawModel == "" {
			rawModel = k
		}
		bare := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(rawModel), "gl/"))
		ab := attributedByModel[bare]
		remT := nonNegInt64(ms.Total - ab.total)
		remS := nonNegInt64(ms.Success - ab.succ)
		remF := nonNegInt64(ms.Failed - ab.fail)
		remB := nonNegInt64(ms.Billed - ab.billed)
		remC := nonNegFloat64(ms.Credits - ab.credits)
		if remT > 0 || remS > 0 || remF > 0 || remB > 0 || remC > 0 {
			rows = append(rows, migratedStatRow{
				accountID: "",
				model:     strings.ToLower(strings.TrimSpace(rawModel)),
				total:     remT,
				success:   remS,
				failed:    remF,
				billed:    remB,
				credits:   remC,
			})
			globalRemModelTotal += remT
			globalRemModelSucc += remS
			globalRemModelFail += remF
			globalRemModelBilled += remB
			globalRemModelCredits += remC
		}
	}

	remTotal := nonNegInt64(legacy.Stats.Total - sumTotal - globalRemModelTotal)
	remSucc := nonNegInt64(legacy.Stats.Success - sumSucc - globalRemModelSucc)
	remFail := nonNegInt64(legacy.Stats.Failed - sumFail - globalRemModelFail)
	remBilled := nonNegInt64(legacy.Stats.BilledRequests - sumBilled - globalRemModelBilled)
	remCredits := nonNegFloat64(legacy.Stats.Credits - sumCredits - globalRemModelCredits)
	remPrompt := nonNegInt64(legacy.Stats.PromptTokens - sumPrompt)
	remComp := nonNegInt64(legacy.Stats.CompletionTokens - sumComp)
	remCached := nonNegInt64(legacy.Stats.CachedTokens - sumCached)

	if remTotal > 0 || remSucc > 0 || remFail > 0 || remBilled > 0 || remCredits > 0 ||
		remPrompt > 0 || remComp > 0 || remCached > 0 {
		rows = append(rows, migratedStatRow{
			accountID:        "",
			model:            "",
			total:            remTotal,
			success:          remSucc,
			failed:           remFail,
			billed:           remBilled,
			promptTokens:     remPrompt,
			completionTokens: remComp,
			cachedTokens:     remCached,
			credits:          remCredits,
		})
	}
	return rows
}

func canonicalLegacyModel(rawModel, region string) string {
	m := strings.ToLower(strings.TrimSpace(rawModel))
	if m == "" {
		return ""
	}
	if region == RegionGlobal && !strings.HasPrefix(m, "gl/") {
		return "gl/" + m
	}
	return m
}

func writeMigratedDB(dbPath string, accounts []Account, keys []APIKey, logs []RequestLog, statRows []migratedStatRow) error {
	s, err := Open(dbPath)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = s.Close()
		}
	}()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for i := range accounts {
		a := accounts[i]
		if err := insertAccountExec(tx, &a); err != nil {
			return err
		}
	}

	for _, k := range keys {
		if _, err := tx.Exec(`INSERT INTO api_keys (id, key, note, created_at, total_requests, total_tokens, last_used_at)
			VALUES (?,?,?,?,?,?,?)`,
			k.ID, k.Key, k.Note, k.CreatedAt, k.TotalRequests, k.TotalTokens, k.LastUsedAt); err != nil {
			return err
		}
	}

	if err := insertMigratedLogs(tx, logs); err != nil {
		return err
	}

	now := time.Now().Unix()
	for _, r := range statRows {
		if _, err := tx.Exec(`INSERT INTO stats_summary (
			account_id, model, total_requests, success_requests, failed_requests,
			billed_requests, prompt_tokens, completion_tokens, cached_tokens, credits, updated_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(account_id, model) DO UPDATE SET
			total_requests    = stats_summary.total_requests + excluded.total_requests,
			success_requests  = stats_summary.success_requests + excluded.success_requests,
			failed_requests   = stats_summary.failed_requests + excluded.failed_requests,
			billed_requests   = stats_summary.billed_requests + excluded.billed_requests,
			prompt_tokens     = stats_summary.prompt_tokens + excluded.prompt_tokens,
			completion_tokens = stats_summary.completion_tokens + excluded.completion_tokens,
			cached_tokens     = stats_summary.cached_tokens + excluded.cached_tokens,
			credits           = stats_summary.credits + excluded.credits`,
			r.accountID, r.model, r.total, r.success, r.failed, r.billed,
			r.promptTokens, r.completionTokens, r.cachedTokens, r.credits, now); err != nil {
			return err
		}
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	closed = true
	return s.Close()
}

func insertMigratedLogs(tx *sql.Tx, logs []RequestLog) error {
	stmt, err := tx.Prepare(`INSERT INTO request_logs (
		key_id, key_note, account_id, account_note, region, model, stream,
		prompt_tokens, completion_tokens, total_tokens, cached_tokens,
		credits, billable, duration_ms, status_code, error_msg, created_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, l := range logs {
		if _, err := stmt.Exec(
			l.KeyID, l.KeyNote, l.AccountID, l.AccountNote, l.Region, l.Model, boolToInt(l.Stream),
			l.PromptTokens, l.CompletionTokens, l.TotalTokens, l.CachedTokens,
			l.Credits, boolToInt(l.Billable), l.DurationMs, l.StatusCode, l.ErrorMsg, l.CreatedAt,
		); err != nil {
			return err
		}
	}
	return nil
}

func removeDBFiles(dbPath string) {
	_ = os.Remove(dbPath)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func nonNegInt64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func nonNegFloat64(v float64) float64 {
	if v < 1e-12 {
		return 0
	}
	return v
}
