package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Pure-Go SQLite driver (CGO_ENABLED=0).
)

// Store wraps the SQLite database connection with single-writer serialization
// and monotonic sequence tracking for stale-write protection on account state.
type Store struct {
	db     *sql.DB
	acctMu sync.Mutex // Serializes seq check + DB mutation for accounts.

	seqMu   sync.Mutex
	seq     int64
	applied map[string]int64
}

// Open opens (or creates) the SQLite database at path with WAL mode,
// busy_timeout=5000, MaxOpenConns=1, and ensures the v2 schema exists.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, err
	}
	for _, pragma := range []string{
		`PRAGMA busy_timeout = 5000;`,
		`PRAGMA journal_mode = WAL;`,
		`PRAGMA synchronous = NORMAL;`,
		`PRAGMA foreign_keys = OFF;`,
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: %s: %w", pragma, err)
		}
	}

	s := &Store{
		db:      db,
		applied: make(map[string]int64),
	}
	if err := s.migrateSchema(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close checkpoints WAL if possible and closes the underlying database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`)
	return s.db.Close()
}

func (s *Store) migrateSchema() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS accounts (
	id                  TEXT PRIMARY KEY,
	pat                 TEXT NOT NULL UNIQUE,
	note                TEXT NOT NULL DEFAULT '',
	region              TEXT NOT NULL DEFAULT 'cn',
	created_at          INTEGER NOT NULL DEFAULT 0,

	manual_disabled     INTEGER NOT NULL DEFAULT 0,
	manual_disabled_at  INTEGER NOT NULL DEFAULT 0,
	auto_disabled       TEXT NOT NULL DEFAULT '',
	auto_disabled_at    INTEGER NOT NULL DEFAULT 0,
	auto_disabled_msg   TEXT NOT NULL DEFAULT '',
	quota_fail_streak   INTEGER NOT NULL DEFAULT 0,

	plan                TEXT NOT NULL DEFAULT '',
	user_tag            TEXT NOT NULL DEFAULT '',
	org_name            TEXT NOT NULL DEFAULT '',
	total_cap           REAL NOT NULL DEFAULT 0,
	total_remaining     REAL NOT NULL DEFAULT 0,
	user_total          REAL NOT NULL DEFAULT 0,
	user_remaining      REAL NOT NULL DEFAULT 0,
	addon_total         REAL NOT NULL DEFAULT 0,
	addon_remaining     REAL NOT NULL DEFAULT 0,
	org_cap             REAL NOT NULL DEFAULT 0,
	org_remaining       REAL NOT NULL DEFAULT 0,
	org_available       INTEGER NOT NULL DEFAULT 0,
	next_reset_at_ms    INTEGER NOT NULL DEFAULT 0,
	is_exceeded         INTEGER NOT NULL DEFAULT 0,
	checked_at          INTEGER NOT NULL DEFAULT 0,
	last_probe_ok       INTEGER NOT NULL DEFAULT 0,
	last_probe_msg      TEXT NOT NULL DEFAULT '',

	auto_checkin        INTEGER NOT NULL DEFAULT 0,
	checkin_time        TEXT NOT NULL DEFAULT '',
	last_checkin_at     INTEGER NOT NULL DEFAULT 0,
	last_checkin_status TEXT NOT NULL DEFAULT '',
	last_checkin_msg    TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS pool_cools (
	account_id TEXT NOT NULL,
	model      TEXT NOT NULL,
	until      INTEGER NOT NULL,
	reset_at   INTEGER NOT NULL DEFAULT 0,
	code       TEXT NOT NULL DEFAULT '',
	reason     TEXT NOT NULL DEFAULT '',
	hits       INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, model)
);
CREATE INDEX IF NOT EXISTS idx_pool_cools_until ON pool_cools(until);

CREATE TABLE IF NOT EXISTS api_keys (
	id             TEXT PRIMARY KEY,
	key            TEXT NOT NULL UNIQUE,
	note           TEXT NOT NULL DEFAULT '',
	created_at     INTEGER NOT NULL DEFAULT 0,
	total_requests INTEGER NOT NULL DEFAULT 0,
	total_tokens   INTEGER NOT NULL DEFAULT 0,
	last_used_at   INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS request_logs (
	id                INTEGER PRIMARY KEY AUTOINCREMENT,
	key_id            TEXT NOT NULL DEFAULT '',
	key_note          TEXT NOT NULL DEFAULT '',
	account_id        TEXT NOT NULL DEFAULT '',
	account_note      TEXT NOT NULL DEFAULT '',
	region            TEXT NOT NULL DEFAULT '',
	model             TEXT NOT NULL DEFAULT '',
	stream            INTEGER NOT NULL DEFAULT 0,
	prompt_tokens     INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	total_tokens      INTEGER NOT NULL DEFAULT 0,
	cached_tokens     INTEGER NOT NULL DEFAULT 0,
	credits           REAL NOT NULL DEFAULT 0,
	billable          INTEGER NOT NULL DEFAULT 1,
	duration_ms       INTEGER NOT NULL DEFAULT 0,
	status_code       INTEGER NOT NULL DEFAULT 0,
	error_msg         TEXT NOT NULL DEFAULT '',
	created_at        INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_logs_created_at ON request_logs(created_at);
CREATE INDEX IF NOT EXISTS idx_logs_account_model ON request_logs(account_id, model);
CREATE INDEX IF NOT EXISTS idx_logs_key_id ON request_logs(key_id);

CREATE TABLE IF NOT EXISTS stats_summary (
	account_id        TEXT NOT NULL DEFAULT '',
	model             TEXT NOT NULL DEFAULT '',
	total_requests    INTEGER NOT NULL DEFAULT 0,
	success_requests  INTEGER NOT NULL DEFAULT 0,
	failed_requests   INTEGER NOT NULL DEFAULT 0,
	billed_requests   INTEGER NOT NULL DEFAULT 0,
	prompt_tokens     INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	cached_tokens     INTEGER NOT NULL DEFAULT 0,
	credits           REAL NOT NULL DEFAULT 0,
	updated_at        INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, model)
);
`)
	return err
}

// ── Monotonic Sequence Guard ──

// NextSeq returns a strictly increasing sequence number for ordering account
// state writes. Safe to call concurrently without blocking on SQLite I/O.
func (s *Store) NextSeq() int64 {
	s.seqMu.Lock()
	s.seq++
	v := s.seq
	s.seqMu.Unlock()
	return v
}

// MarkApplied advances the applied sequence number for accountID if seq is newer.
func (s *Store) MarkApplied(accountID string, seq int64) {
	s.seqMu.Lock()
	if seq > s.applied[accountID] {
		s.applied[accountID] = seq
	}
	s.seqMu.Unlock()
}

// AppliedSeq returns the highest sequence number applied for accountID.
func (s *Store) AppliedSeq(accountID string) int64 {
	s.seqMu.Lock()
	v := s.applied[accountID]
	s.seqMu.Unlock()
	return v
}

func (s *Store) claimLatestSeqLocked(accountID string, seq int64) bool {
	s.seqMu.Lock()
	defer s.seqMu.Unlock()
	if seq < s.applied[accountID] {
		return false
	}
	s.applied[accountID] = seq
	return true
}

func (s *Store) advanceSeqLocked(accountID string) int64 {
	s.seqMu.Lock()
	s.seq++
	v := s.seq
	if v > s.applied[accountID] {
		s.applied[accountID] = v
	}
	s.seqMu.Unlock()
	return v
}

// ── Accounts ──

const accountCols = `id, pat, note, region, created_at,
	manual_disabled, manual_disabled_at, auto_disabled, auto_disabled_at, auto_disabled_msg, quota_fail_streak,
	plan, user_tag, org_name, total_cap, total_remaining, user_total, user_remaining, addon_total, addon_remaining,
	org_cap, org_remaining, org_available, next_reset_at_ms, is_exceeded, checked_at, last_probe_ok, last_probe_msg,
	auto_checkin, checkin_time, last_checkin_at, last_checkin_status, last_checkin_msg`

func scanAccount(row interface{ Scan(...any) error }) (Account, error) {
	var a Account
	var manual, orgAvail, exceeded, probeOK, autoCheckin int
	err := row.Scan(
		&a.ID, &a.PAT, &a.Note, &a.Region, &a.CreatedAt,
		&manual, &a.ManualDisabledAt, &a.AutoDisabled, &a.AutoDisabledAt, &a.AutoDisabledMsg, &a.QuotaFailStreak,
		&a.Plan, &a.UserTag, &a.OrgName, &a.TotalCap, &a.TotalRemaining, &a.UserTotal, &a.UserRemaining,
		&a.AddOnTotal, &a.AddOnRemaining, &a.OrgCap, &a.OrgRemaining, &orgAvail,
		&a.NextResetAtMs, &exceeded, &a.CheckedAt, &probeOK, &a.LastProbeMsg,
		&autoCheckin, &a.CheckinTime, &a.LastCheckinAt, &a.LastCheckinStatus, &a.LastCheckinMsg,
	)
	if err != nil {
		return Account{}, err
	}
	a.ManualDisabled = manual != 0
	a.OrgAvailable = orgAvail != 0
	a.IsExceeded = exceeded != 0
	a.LastProbeOK = probeOK != 0
	a.AutoCheckin = autoCheckin != 0
	return a, nil
}

// ListAccounts returns all accounts ordered by created_at ascending, then id.
func (s *Store) ListAccounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT ` + accountCols + ` FROM accounts ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAccount fetches one account by ID. Returns (nil, nil) if not found.
func (s *Store) GetAccount(id string) (*Account, error) {
	row := s.db.QueryRow(`SELECT `+accountCols+` FROM accounts WHERE id=?`, id)
	a, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// GetAccountByPAT fetches one account by PAT. Returns (nil, nil) if not found.
func (s *Store) GetAccountByPAT(pat string) (*Account, error) {
	row := s.db.QueryRow(`SELECT `+accountCols+` FROM accounts WHERE pat=?`, pat)
	a, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// CreateAccount inserts a new account. It generates ID and CreatedAt when unset,
// normalizes Region to "cn"/"global", and returns ErrDuplicateAccount if PAT already exists.
func (s *Store) CreateAccount(acc *Account) error {
	if acc == nil {
		return fmt.Errorf("account cannot be nil")
	}
	acc.PAT = strings.TrimSpace(acc.PAT)
	if acc.PAT == "" {
		return fmt.Errorf("account PAT cannot be empty")
	}
	if acc.ID == "" {
		id, err := GenerateID()
		if err != nil {
			return err
		}
		acc.ID = id
	}
	acc.Region = NormalizeRegion(acc.Region)
	if acc.CreatedAt == 0 {
		acc.CreatedAt = time.Now().Unix()
	}

	s.acctMu.Lock()
	defer s.acctMu.Unlock()

	if existing, err := s.GetAccountByPAT(acc.PAT); err != nil {
		return err
	} else if existing != nil {
		return ErrDuplicateAccount
	}

	err := insertAccountExec(s.db, acc)
	if err != nil && isUniqueConstraintErr(err) {
		return ErrDuplicateAccount
	}
	return err
}

func insertAccountExec(exec interface {
	Exec(query string, args ...any) (sql.Result, error)
}, a *Account) error {
	_, err := exec.Exec(`INSERT INTO accounts (
		id, pat, note, region, created_at,
		manual_disabled, manual_disabled_at, auto_disabled, auto_disabled_at, auto_disabled_msg, quota_fail_streak,
		plan, user_tag, org_name, total_cap, total_remaining, user_total, user_remaining, addon_total, addon_remaining,
		org_cap, org_remaining, org_available, next_reset_at_ms, is_exceeded, checked_at, last_probe_ok, last_probe_msg,
		auto_checkin, checkin_time, last_checkin_at, last_checkin_status, last_checkin_msg
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.PAT, a.Note, NormalizeRegion(a.Region), a.CreatedAt,
		boolToInt(a.ManualDisabled), a.ManualDisabledAt, a.AutoDisabled, a.AutoDisabledAt, a.AutoDisabledMsg, a.QuotaFailStreak,
		a.Plan, a.UserTag, a.OrgName, a.TotalCap, a.TotalRemaining, a.UserTotal, a.UserRemaining, a.AddOnTotal, a.AddOnRemaining,
		a.OrgCap, a.OrgRemaining, boolToInt(a.OrgAvailable), a.NextResetAtMs, boolToInt(a.IsExceeded), a.CheckedAt, boolToInt(a.LastProbeOK), a.LastProbeMsg,
		boolToInt(a.AutoCheckin), a.CheckinTime, a.LastCheckinAt, a.LastCheckinStatus, a.LastCheckinMsg,
	)
	return err
}

// UpdateAccountNote updates an account's display note.
func (s *Store) UpdateAccountNote(id, note string) error {
	res, err := s.db.Exec(`UPDATE accounts SET note=? WHERE id=?`, note, id)
	if err != nil {
		return err
	}
	return requireAffected(res, ErrAccountNotFound)
}

// UpdateAccountCheckinSetting updates an account's auto_checkin flag and checkin_time.
func (s *Store) UpdateAccountCheckinSetting(id string, autoCheckin bool, checkinTime string) error {
	res, err := s.db.Exec(`UPDATE accounts SET auto_checkin=?, checkin_time=? WHERE id=?`,
		boolToInt(autoCheckin), strings.TrimSpace(checkinTime), id)
	if err != nil {
		return err
	}
	return requireAffected(res, ErrAccountNotFound)
}

// RecordAccountCheckin updates an account's latest check-in status, message, and timestamp.
func (s *Store) RecordAccountCheckin(id, status, msg string, at int64) error {
	if at == 0 {
		at = time.Now().Unix()
	}
	res, err := s.db.Exec(`UPDATE accounts SET last_checkin_at=?, last_checkin_status=?, last_checkin_msg=? WHERE id=?`,
		at, status, msg, id)
	if err != nil {
		return err
	}
	return requireAffected(res, ErrAccountNotFound)
}

// SaveAccountState synchronously updates an account's pool state and quota snapshot
// and advances the account's applied sequence number to prevent older async writes
// from overwriting it.
func (s *Store) SaveAccountState(acc *Account) error {
	if acc == nil {
		return fmt.Errorf("account cannot be nil")
	}
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	s.advanceSeqLocked(acc.ID)
	return s.updateAccountStateLocked(acc)
}

// SaveAccountStateIfLatest updates an account's pool state and quota snapshot only
// if seq is not older than the latest applied sequence for acc.ID.
// Returns (false, nil) when a newer synchronous write has already superseded seq.
func (s *Store) SaveAccountStateIfLatest(acc *Account, seq int64) (bool, error) {
	if acc == nil {
		return false, fmt.Errorf("account cannot be nil")
	}
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	if !s.claimLatestSeqLocked(acc.ID, seq) {
		return false, nil
	}
	if err := s.updateAccountStateLocked(acc); err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Store) updateAccountStateLocked(a *Account) error {
	res, err := s.db.Exec(`UPDATE accounts SET
		manual_disabled=?, manual_disabled_at=?,
		auto_disabled=?, auto_disabled_at=?, auto_disabled_msg=?, quota_fail_streak=?,
		plan=?, user_tag=?, org_name=?,
		total_cap=?, total_remaining=?,
		user_total=?, user_remaining=?,
		addon_total=?, addon_remaining=?,
		org_cap=?, org_remaining=?, org_available=?,
		next_reset_at_ms=?, is_exceeded=?, checked_at=?,
		last_probe_ok=?, last_probe_msg=?
		WHERE id=?`,
		boolToInt(a.ManualDisabled), a.ManualDisabledAt,
		a.AutoDisabled, a.AutoDisabledAt, a.AutoDisabledMsg, a.QuotaFailStreak,
		a.Plan, a.UserTag, a.OrgName,
		a.TotalCap, a.TotalRemaining,
		a.UserTotal, a.UserRemaining,
		a.AddOnTotal, a.AddOnRemaining,
		a.OrgCap, a.OrgRemaining, boolToInt(a.OrgAvailable),
		a.NextResetAtMs, boolToInt(a.IsExceeded), a.CheckedAt,
		boolToInt(a.LastProbeOK), a.LastProbeMsg,
		a.ID,
	)
	if err != nil {
		return err
	}
	return requireAffected(res, ErrAccountNotFound)
}

// SetManualDisabled synchronously updates manual_disabled. When enabling (disabled=false),
// it also clears auto_disabled, auto_disabled_at, auto_disabled_msg, and quota_fail_streak
// per D8/§6.1, and advances the account's applied seq so stale async writes are dropped.
func (s *Store) SetManualDisabled(id string, disabled bool, at int64) error {
	if at == 0 {
		at = time.Now().Unix()
	}
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	s.advanceSeqLocked(id)

	var (
		res sql.Result
		err error
	)
	if disabled {
		res, err = s.db.Exec(`UPDATE accounts SET manual_disabled=1, manual_disabled_at=? WHERE id=?`, at, id)
	} else {
		res, err = s.db.Exec(`UPDATE accounts SET
			manual_disabled=0, manual_disabled_at=?,
			auto_disabled='', auto_disabled_at=0, auto_disabled_msg='', quota_fail_streak=0
			WHERE id=?`, at, id)
	}
	if err != nil {
		return err
	}
	return requireAffected(res, ErrAccountNotFound)
}

// DeleteAccount deletes an account, its pool_cools, and its stats_summary partition
// inside a transaction, advancing its applied seq to prevent stale writes.
func (s *Store) DeleteAccount(id string) error {
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	s.advanceSeqLocked(id)
	return s.deleteAccountLocked(id)
}

// DeleteAccountIfLatest deletes an account only if seq is not older than the
// latest applied sequence for id.
func (s *Store) DeleteAccountIfLatest(id string, seq int64) (bool, error) {
	s.acctMu.Lock()
	defer s.acctMu.Unlock()
	if !s.claimLatestSeqLocked(id, seq) {
		return false, nil
	}
	if err := s.deleteAccountLocked(id); err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *Store) deleteAccountLocked(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	res, err := tx.Exec(`DELETE FROM accounts WHERE id=?`, id)
	if err != nil {
		return err
	}
	if err := requireAffected(res, ErrAccountNotFound); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM pool_cools WHERE account_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM stats_summary WHERE account_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// ── Pool Cools ──

// LoadPoolCools returns all non-expired cooldowns (until > now).
func (s *Store) LoadPoolCools(now int64) ([]PoolCool, error) {
	rows, err := s.db.Query(`SELECT account_id, model, until, reset_at, code, reason, hits
		FROM pool_cools WHERE until > ? ORDER BY account_id, model`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PoolCool
	for rows.Next() {
		var c PoolCool
		if err := rows.Scan(&c.AccountID, &c.Model, &c.Until, &c.ResetAt, &c.Code, &c.Reason, &c.Hits); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SavePoolCool inserts or updates a (account_id, model) cooldown, canonicalizing model to lowercase.
func (s *Store) SavePoolCool(c *PoolCool) error {
	if c == nil {
		return fmt.Errorf("pool cool cannot be nil")
	}
	model := strings.ToLower(strings.TrimSpace(c.Model))
	_, err := s.db.Exec(`INSERT INTO pool_cools (account_id, model, until, reset_at, code, reason, hits)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(account_id, model) DO UPDATE SET
			until=excluded.until, reset_at=excluded.reset_at, code=excluded.code,
			reason=excluded.reason, hits=excluded.hits`,
		c.AccountID, model, c.Until, c.ResetAt, c.Code, c.Reason, c.Hits)
	return err
}

// DeletePoolCool removes a specific (account_id, model) cooldown (idempotent).
func (s *Store) DeletePoolCool(accountID, model string) error {
	_, err := s.db.Exec(`DELETE FROM pool_cools WHERE account_id=? AND model=?`,
		accountID, strings.ToLower(strings.TrimSpace(model)))
	return err
}

// CleanupPoolCools deletes expired cooldowns (until <= now) and returns the count removed.
func (s *Store) CleanupPoolCools(now int64) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM pool_cools WHERE until <= ?`, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ── API Keys ──

const apiKeyCols = `id, key, note, created_at, total_requests, total_tokens, last_used_at`

func scanAPIKey(row interface{ Scan(...any) error }) (APIKey, error) {
	var k APIKey
	err := row.Scan(&k.ID, &k.Key, &k.Note, &k.CreatedAt, &k.TotalRequests, &k.TotalTokens, &k.LastUsedAt)
	return k, err
}

// ListAPIKeys returns all API keys ordered by created_at descending.
func (s *Store) ListAPIKeys() ([]APIKey, error) {
	rows, err := s.db.Query(`SELECT ` + apiKeyCols + ` FROM api_keys ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// CreateAPIKey inserts a new API key, generating ID/Key/CreatedAt when empty.
// Returns ErrDuplicateKey if an identical key already exists.
func (s *Store) CreateAPIKey(k *APIKey) error {
	if k == nil {
		return fmt.Errorf("api key cannot be nil")
	}
	if k.ID == "" {
		id, err := GenerateID()
		if err != nil {
			return err
		}
		k.ID = id
	}
	k.Key = strings.TrimSpace(k.Key)
	if k.Key == "" {
		gen, err := GenerateAPIKey()
		if err != nil {
			return err
		}
		k.Key = gen
	}
	if k.CreatedAt == 0 {
		k.CreatedAt = time.Now().Unix()
	}

	_, err := s.db.Exec(`INSERT INTO api_keys (id, key, note, created_at, total_requests, total_tokens, last_used_at)
		VALUES (?,?,?,?,?,?,?)`,
		k.ID, k.Key, k.Note, k.CreatedAt, k.TotalRequests, k.TotalTokens, k.LastUsedAt)
	if err != nil && isUniqueConstraintErr(err) {
		return ErrDuplicateKey
	}
	return err
}

// GetAPIKey fetches an API key by ID. Returns (nil, nil) if not found.
func (s *Store) GetAPIKey(id string) (*APIKey, error) {
	row := s.db.QueryRow(`SELECT `+apiKeyCols+` FROM api_keys WHERE id=?`, id)
	k, err := scanAPIKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// GetAPIKeyByKey fetches an API key by its secret key string. Returns (nil, nil) if not found.
func (s *Store) GetAPIKeyByKey(key string) (*APIKey, error) {
	row := s.db.QueryRow(`SELECT `+apiKeyCols+` FROM api_keys WHERE key=?`, key)
	k, err := scanAPIKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// UpdateAPIKeyNote updates an API key's note.
func (s *Store) UpdateAPIKeyNote(id, note string) error {
	res, err := s.db.Exec(`UPDATE api_keys SET note=? WHERE id=?`, note, id)
	if err != nil {
		return err
	}
	return requireAffected(res, ErrKeyNotFound)
}

// DeleteAPIKey deletes an API key by ID.
func (s *Store) DeleteAPIKey(id string) error {
	res, err := s.db.Exec(`DELETE FROM api_keys WHERE id=?`, id)
	if err != nil {
		return err
	}
	return requireAffected(res, ErrKeyNotFound)
}

// IncrementAPIKeyUsage increments request count, token count, and last_used_at.
func (s *Store) IncrementAPIKeyUsage(id string, tokens int64, usedAt int64) error {
	if usedAt == 0 {
		usedAt = time.Now().Unix()
	}
	_, err := s.db.Exec(`UPDATE api_keys
		SET total_requests = total_requests + 1,
		    total_tokens = total_tokens + ?,
		    last_used_at = CASE WHEN ? > last_used_at THEN ? ELSE last_used_at END
		WHERE id = ?`,
		tokens, usedAt, usedAt, id)
	return err
}

// ── Request Logs ──

// InsertLog appends a metadata-only request log entry and assigns l.ID.
// Model is normalized to lowercase per D20.
func (s *Store) InsertLog(l *RequestLog) error {
	if l == nil {
		return fmt.Errorf("request log cannot be nil")
	}
	l.Model = strings.ToLower(strings.TrimSpace(l.Model))
	if l.CreatedAt == 0 {
		l.CreatedAt = time.Now().Unix()
	}
	res, err := s.db.Exec(`INSERT INTO request_logs (
		key_id, key_note, account_id, account_note, region, model, stream,
		prompt_tokens, completion_tokens, total_tokens, cached_tokens,
		credits, billable, duration_ms, status_code, error_msg, created_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.KeyID, l.KeyNote, l.AccountID, l.AccountNote, l.Region, l.Model, boolToInt(l.Stream),
		l.PromptTokens, l.CompletionTokens, l.TotalTokens, l.CachedTokens,
		l.Credits, boolToInt(l.Billable), l.DurationMs, l.StatusCode, l.ErrorMsg, l.CreatedAt,
	)
	if err != nil {
		return err
	}
	l.ID, _ = res.LastInsertId()
	return nil
}

// QueryLogs returns a paginated page of request logs (newest first) matching f.
func (s *Store) QueryLogs(f LogFilter) (*LogQueryResult, error) {
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize < 1 || f.PageSize > 100 {
		f.PageSize = 20
	}

	where := " WHERE 1=1"
	var args []any
	if m := strings.ToLower(strings.TrimSpace(f.Model)); m != "" {
		where += " AND LOWER(model) LIKE ?"
		args = append(args, "%"+m+"%")
	}
	if f.KeyID != "" {
		where += " AND key_id=?"
		args = append(args, f.KeyID)
	}
	if f.AccountID != "" {
		where += " AND account_id=?"
		args = append(args, f.AccountID)
	}
	if f.Region != "" {
		where += " AND region=?"
		args = append(args, f.Region)
	}
	if f.Status > 0 {
		where += " AND status_code=?"
		args = append(args, f.Status)
	} else if f.Status < 0 {
		where += " AND (status_code>=400 OR error_msg!='')"
	}

	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM request_logs`+where, args...).Scan(&total); err != nil {
		return nil, err
	}

	q := `SELECT id, key_id, key_note, account_id, account_note, region, model, stream,
		prompt_tokens, completion_tokens, total_tokens, cached_tokens,
		credits, billable, duration_ms, status_code, error_msg, created_at
		FROM request_logs` + where + ` ORDER BY id DESC LIMIT ? OFFSET ?`
	qArgs := append(append([]any(nil), args...), f.PageSize, (f.Page-1)*f.PageSize)

	rows, err := s.db.Query(q, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	entries := []RequestLog{}
	for rows.Next() {
		var l RequestLog
		var stream, billable int
		if err := rows.Scan(
			&l.ID, &l.KeyID, &l.KeyNote, &l.AccountID, &l.AccountNote, &l.Region, &l.Model, &stream,
			&l.PromptTokens, &l.CompletionTokens, &l.TotalTokens, &l.CachedTokens,
			&l.Credits, &billable, &l.DurationMs, &l.StatusCode, &l.ErrorMsg, &l.CreatedAt,
		); err != nil {
			return nil, err
		}
		l.Stream = stream != 0
		l.Billable = billable != 0
		entries = append(entries, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &LogQueryResult{
		Logs:     entries,
		Total:    total,
		Page:     f.Page,
		PageSize: f.PageSize,
	}, nil
}

// PruneLogs removes logs older than retentionDays (when > 0) and trims excess
// oldest rows beyond maxEntries (when > 0), returning total rows deleted.
func (s *Store) PruneLogs(retentionDays, maxEntries int) (int64, error) {
	return s.pruneLogsAt(retentionDays, maxEntries, time.Now())
}

func (s *Store) pruneLogsAt(retentionDays, maxEntries int, now time.Time) (int64, error) {
	var deleted int64
	if retentionDays > 0 {
		cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour).Unix()
		res, err := s.db.Exec(`DELETE FROM request_logs WHERE created_at < ?`, cutoff)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		deleted += n
	}
	if maxEntries > 0 {
		var count int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM request_logs`).Scan(&count); err != nil {
			return deleted, err
		}
		if count > maxEntries {
			excess := count - maxEntries
			res, err := s.db.Exec(`DELETE FROM request_logs WHERE id IN (
				SELECT id FROM request_logs ORDER BY id ASC LIMIT ?
			)`, excess)
			if err != nil {
				return deleted, err
			}
			n, _ := res.RowsAffected()
			deleted += n
		}
	}
	return deleted, nil
}

// ── Stats Summary ──

// RecordRequestStat atomically increments stats_summary for (account_id, lower(model)).
func (s *Store) RecordRequestStat(d StatDelta) error {
	model := strings.ToLower(strings.TrimSpace(d.Model))
	now := d.UpdatedAt
	if now == 0 {
		now = time.Now().Unix()
	}
	var succ, fail, billed int64
	if d.Success {
		succ = 1
	} else {
		fail = 1
	}
	credits := d.Credits
	if d.Billed {
		billed = 1
	} else {
		credits = 0
	}

	_, err := s.db.Exec(`INSERT INTO stats_summary (
		account_id, model, total_requests, success_requests, failed_requests,
		billed_requests, prompt_tokens, completion_tokens, cached_tokens, credits, updated_at
	) VALUES (?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(account_id, model) DO UPDATE SET
		total_requests    = stats_summary.total_requests + 1,
		success_requests  = stats_summary.success_requests + excluded.success_requests,
		failed_requests   = stats_summary.failed_requests + excluded.failed_requests,
		billed_requests   = stats_summary.billed_requests + excluded.billed_requests,
		prompt_tokens     = stats_summary.prompt_tokens + excluded.prompt_tokens,
		completion_tokens = stats_summary.completion_tokens + excluded.completion_tokens,
		cached_tokens     = stats_summary.cached_tokens + excluded.cached_tokens,
		credits           = stats_summary.credits + excluded.credits,
		updated_at        = CASE WHEN excluded.updated_at > stats_summary.updated_at THEN excluded.updated_at ELSE stats_summary.updated_at END`,
		d.AccountID, model, succ, fail, billed, d.PromptTokens, d.CompletionTokens, d.CachedTokens, credits, now)
	return err
}

// GetStatsSummary returns cumulative stats from stats_summary.
// An empty accountID or "all" aggregates across all accounts; a specific accountID
// returns that account's partition.
func (s *Store) GetStatsSummary(accountID string) (*StatsSummary, error) {
	scope := accountID
	if scope == "" {
		scope = "all"
	}
	out := &StatsSummary{
		AccountID: scope,
		ByModel:   []ModelStatRow{},
	}

	where := ""
	var args []any
	if accountID != "" && accountID != "all" {
		where = " WHERE account_id=?"
		args = []any{accountID}
	}

	err := s.db.QueryRow(`SELECT
		COALESCE(SUM(total_requests),0),
		COALESCE(SUM(success_requests),0),
		COALESCE(SUM(failed_requests),0),
		COALESCE(SUM(billed_requests),0),
		COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(cached_tokens),0),
		COALESCE(SUM(credits),0)
		FROM stats_summary`+where, args...).
		Scan(&out.TotalRequests, &out.SuccessRequests, &out.FailedRequests, &out.BilledRequests,
			&out.PromptTokens, &out.CompletionTokens, &out.CachedTokens, &out.Credits)
	if err != nil {
		return nil, err
	}
	if out.TotalRequests > 0 {
		out.SuccessRate = float64(out.SuccessRequests) / float64(out.TotalRequests)
	}
	if out.BilledRequests > 0 {
		out.AvgCredits = out.Credits / float64(out.BilledRequests)
	}

	modelWhere := " WHERE model != ''"
	if len(args) > 0 {
		modelWhere = " WHERE account_id=? AND model != ''"
	}
	rows, err := s.db.Query(`SELECT model,
		COALESCE(SUM(total_requests),0),
		COALESCE(SUM(success_requests),0),
		COALESCE(SUM(failed_requests),0),
		COALESCE(SUM(billed_requests),0),
		COALESCE(SUM(credits),0),
		COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0),
		COALESCE(SUM(cached_tokens),0)
		FROM stats_summary`+modelWhere+` GROUP BY model`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var r ModelStatRow
		if err := rows.Scan(&r.Model, &r.TotalRequests, &r.SuccessRequests, &r.FailedRequests,
			&r.BilledRequests, &r.Credits, &r.PromptTokens, &r.CompletionTokens, &r.CachedTokens); err != nil {
			return nil, err
		}
		if r.TotalRequests > 0 {
			r.SuccessRate = float64(r.SuccessRequests) / float64(r.TotalRequests)
		}
		if r.BilledRequests > 0 {
			r.AvgCredits = r.Credits / float64(r.BilledRequests)
		}
		out.ByModel = append(out.ByModel, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out.ByModel, func(i, j int) bool {
		if out.ByModel[i].TotalRequests != out.ByModel[j].TotalRequests {
			return out.ByModel[i].TotalRequests > out.ByModel[j].TotalRequests
		}
		return out.ByModel[i].Model < out.ByModel[j].Model
	})
	return out, nil
}

// GetHourlyStats aggregates recent hourly buckets from request_logs (default 24 hours).
func (s *Store) GetHourlyStats(accountID string, hours int, now time.Time) ([]HourStatRow, error) {
	if hours <= 0 {
		hours = 24
	}
	if now.IsZero() {
		now = time.Now()
	}
	start := now.Add(-time.Duration(hours-1) * time.Hour).Truncate(time.Hour)
	since := start.Unix()

	where := " WHERE created_at >= ?"
	args := []any{since}
	if accountID != "" && accountID != "all" {
		where += " AND account_id=?"
		args = append(args, accountID)
	}

	rows, err := s.db.Query(`SELECT
		strftime('%Y-%m-%dT%H', created_at, 'unixepoch', 'localtime') AS hr,
		COUNT(*),
		COALESCE(SUM(CASE WHEN status_code>=200 AND status_code<400 AND error_msg='' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status_code>=400 OR error_msg!='' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN billable=1 AND credits>0 THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN total_tokens>0 THEN total_tokens ELSE prompt_tokens+completion_tokens END),0),
		COALESCE(SUM(CASE WHEN billable=1 THEN credits ELSE 0 END),0)
		FROM request_logs`+where+` GROUP BY hr ORDER BY hr ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byHour := make(map[string]HourStatRow, hours)
	for rows.Next() {
		var r HourStatRow
		if err := rows.Scan(&r.Hour, &r.TotalRequests, &r.SuccessRequests, &r.FailedRequests, &r.BilledRequests, &r.TotalTokens, &r.Credits); err != nil {
			return nil, err
		}
		byHour[r.Hour] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]HourStatRow, 0, hours)
	for i := 0; i < hours; i++ {
		ts := start.Add(time.Duration(i) * time.Hour)
		key := ts.Format("2006-01-02T15")
		row := HourStatRow{Hour: key, Label: ts.Format("15:04")}
		if existing, ok := byHour[key]; ok {
			row.TotalRequests = existing.TotalRequests
			row.SuccessRequests = existing.SuccessRequests
			row.FailedRequests = existing.FailedRequests
			row.BilledRequests = existing.BilledRequests
			row.TotalTokens = existing.TotalTokens
			row.Credits = existing.Credits
		}
		out = append(out, row)
	}
	return out, nil
}

// GetCycleCredits returns billable credits consumed by accountID (or all accounts) since cycleStartMs.
func (s *Store) GetCycleCredits(accountID string, cycleStartMs int64) (float64, error) {
	sinceSec := cycleStartMs / 1000
	where := " WHERE billable=1 AND created_at >= ?"
	args := []any{sinceSec}
	if accountID != "" && accountID != "all" {
		where += " AND account_id=?"
		args = append(args, accountID)
	}
	var credits float64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(credits),0) FROM request_logs`+where, args...).Scan(&credits)
	return credits, err
}

// DeleteAccountStats removes a deleted account's partition from stats_summary.
func (s *Store) DeleteAccountStats(accountID string) error {
	_, err := s.db.Exec(`DELETE FROM stats_summary WHERE account_id=?`, accountID)
	return err
}

// ── Helpers ──

// GenerateAPIKey returns a random "sk-" prefixed key (32 hex chars).
func GenerateAPIKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "sk-" + hex.EncodeToString(b), nil
}

// GenerateID returns a 16-char random hex ID.
func GenerateID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func requireAffected(res sql.Result, notFoundErr error) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return notFoundErr
	}
	return nil
}

func isUniqueConstraintErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
