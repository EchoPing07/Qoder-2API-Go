package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

var (
	refreshMarginMs      = int64(2 * 3600 * 1000) // 2 hours
	accountTTL           = float64(3600)          // 1 hour
	accountStatusTimeout = 5 * time.Second
	unknownExpiryTTL     = 30 * time.Minute
	quotaBearerTTLMargin = 5 * time.Minute
	errNoUserID          = errors.New("no user id available for user/status")
)

// ClientOption configures a per-account upstream Client.
type ClientOption func(*Client)

// WithAccountID sets the account ID associated with this client for logging/tracing.
func WithAccountID(id string) ClientOption {
	return func(c *Client) {
		c.id.Store(id)
	}
}

// WithLabel sets the human-facing account label for log lines.
func WithLabel(label string) ClientOption {
	return func(c *Client) {
		if label != "" {
			c.label.Store(label)
		}
	}
}

// WithMaxConcurrency overrides the per-account upstream chat concurrency limit.
func WithMaxConcurrency(n int) ClientOption {
	return func(c *Client) {
		if n >= 1 && n <= 32 {
			c.chatSlots = make(chan struct{}, n)
		}
	}
}

// Client manages a single Qoder account's COSY session, OpenAPI token,
// subscription status cache, daily check-in, and concurrency admission gate.
type Client struct {
	Region *RegionConfig
	pat    string

	id    atomic.Value // string
	label atomic.Value // string

	machineID    string
	machineToken string
	machineType  string

	mu            sync.Mutex
	refreshMu     sync.Mutex
	sess          *SessionContext
	identity      *AuthIdentity
	refreshToken  string
	securityOauth string
	expireTimeMs  int64
	refreshedAtMs int64
	bootstrapped  atomic.Bool

	accountMu sync.Mutex
	account   *AccountStatus
	accountTs float64

	openAPIMu      sync.Mutex
	openAPIToken   string
	openAPIRefresh string
	openAPIExpMs   int64

	chatSlots chan struct{}
	inFlight  atomic.Int32
}

// NewClient creates a new upstream Client for the given PAT and region.
func NewClient(pat string, region *RegionConfig, opts ...ClientOption) *Client {
	if region == nil {
		region = CN
	}
	machineID := uuid.New().String()
	rawToken := uuid.New().String() + uuid.New().String()
	if len(rawToken) > 50 {
		rawToken = rawToken[:50]
	}
	machineType := uuid.New().String()
	if len(machineType) > 18 {
		machineType = machineType[:18]
	}
	c := &Client{
		Region:       region,
		pat:          pat,
		machineID:    machineID,
		machineToken: rawToken,
		machineType:  machineType,
		chatSlots:    make(chan struct{}, maxUpstreamConcurrency()),
	}
	c.id.Store("")
	c.label.Store("pt-****(" + region.Name + ")")
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

func maxUpstreamConcurrency() int {
	if v := os.Getenv("QODER_MAX_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 32 {
			return n
		}
		log.Printf("[upstream] WARN invalid QODER_MAX_CONCURRENCY=%q; using 1", v)
	}
	return 1
}

// ID returns the account ID assigned to this client.
func (c *Client) ID() string {
	if c == nil {
		return ""
	}
	s, _ := c.id.Load().(string)
	return s
}

// SetID updates the account ID assigned to this client.
func (c *Client) SetID(id string) {
	if c != nil {
		c.id.Store(id)
	}
}

// SetLabel updates the human-facing account label used in log lines.
func (c *Client) SetLabel(label string) {
	if c == nil || label == "" {
		return
	}
	c.label.Store(label)
}

// Label returns the account label for logging.
func (c *Client) Label() string {
	if c == nil {
		return ""
	}
	if s, _ := c.label.Load().(string); s != "" {
		return s
	}
	return "pt-****(" + c.RegionName() + ")"
}

// RegionConfig returns the client's RegionConfig.
func (c *Client) RegionConfig() *RegionConfig {
	if c == nil || c.Region == nil {
		return CN
	}
	return c.Region
}

// RegionName returns the normalized region name ("cn" or "global").
func (c *Client) RegionName() string {
	return NormalizeRegion(c.RegionConfig().Name)
}

// InFlight returns the number of chat requests currently holding a slot.
func (c *Client) InFlight() int {
	if c == nil {
		return 0
	}
	return int(c.inFlight.Load())
}

// Capacity returns the per-account upstream concurrency limit.
func (c *Client) Capacity() int {
	if c == nil {
		return 0
	}
	return cap(c.chatSlots)
}

// EnsureFreshSession proactively bootstraps or rotates the COSY session before expiry.
func (c *Client) EnsureFreshSession(ctx context.Context) error {
	if c.bootstrapped.Load() && !c.needsRefresh() {
		return nil
	}
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	if !c.bootstrapped.Load() {
		return c.bootstrapSession(ctx)
	}
	if !c.needsRefresh() {
		return nil
	}
	return c.doRenew(ctx, false)
}

// ForceRefresh forces a COSY session renewal (falling back to PAT exchange).
func (c *Client) ForceRefresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()
	if !c.bootstrapped.Load() {
		return c.bootstrapSession(ctx)
	}
	return c.doRenew(ctx, true)
}

func (c *Client) bootstrapSession(ctx context.Context) error {
	jt, err := ExchangeJobToken(ctx, c.pat, c.machineID, c.machineToken, c.machineType, c.Region)
	if err != nil {
		return err
	}
	id, _ := jt["id"].(string)
	userType := c.resolveAccountStatus(ctx, id)
	name, _ := jt["name"].(string)
	log.Printf("[upstream] session for %s (%s) [%s] exp=%v userType=%s", name, id, c.RegionName(), jt["expireTime"], userType)
	c.applyJobToken(jt, userType)
	c.bootstrapped.Store(true)
	return nil
}

func (c *Client) resolveAccountStatus(ctx context.Context, userID string) string {
	lookupCtx, cancel := context.WithTimeout(ctx, accountStatusTimeout)
	defer cancel()
	st, err := c.fetchAccountStatus(lookupCtx, userID, false)
	if err == nil && st != nil && st.UserType != "" {
		return st.UserType
	}
	if err != nil && !errors.Is(err, errNoUserID) {
		log.Printf("[upstream] WARN user/status failed (%v); reusing last known tier", err)
	}
	if cached := c.AccountStatus(); cached != nil && cached.UserType != "" {
		return cached.UserType
	}
	return ""
}

func (c *Client) fetchAccountStatus(ctx context.Context, userID string, force bool) (*AccountStatus, error) {
	if !force {
		now := float64(time.Now().Unix())
		c.accountMu.Lock()
		if cached := c.account; cached != nil && now-c.accountTs < accountTTL {
			c.accountMu.Unlock()
			return cloneAccountStatus(cached), nil
		}
		c.accountMu.Unlock()
	}

	if userID == "" {
		return nil, errNoUserID
	}
	raw, err := FetchUserStatus(ctx, userID, c.machineID, c.machineToken, c.machineType, c.Region)
	if err != nil {
		return nil, err
	}
	st, ok := ParseAccountStatus(raw)
	if !ok {
		return nil, fmt.Errorf("user/status response shape unexpected")
	}
	c.accountMu.Lock()
	if previous := c.account; previous != nil && previous.UserQuota != nil {
		st.NextResetAtMs = previous.NextResetAtMs
		st.IsQuotaExceeded = previous.IsQuotaExceeded
		st.TotalUsagePercentage = previous.TotalUsagePercentage
		st.UserQuota = previous.UserQuota
		st.AddOnQuota = previous.AddOnQuota
		st.OrgResourcePackage = previous.OrgResourcePackage
	}
	c.account = cloneAccountStatus(&st)
	c.accountTs = float64(time.Now().Unix())
	c.accountMu.Unlock()
	return &st, nil
}

// ProbeAccountStatus fetches fresh identity metadata (/user/status) and
// authoritative quota (/api/v2/quota/usage). It returns the updated snapshot
// or an error so callers (such as pool/probe) can distinguish credential,
// quota, and transient network failures.
func (c *Client) ProbeAccountStatus(ctx context.Context) (*AccountStatus, error) {
	if err := c.EnsureFreshSession(ctx); err != nil {
		return c.AccountStatus(), err
	}
	userID := ""
	if ident := c.currentIdentity(); ident != nil {
		userID = ident.Aid
	}
	st, err := c.fetchAccountStatus(ctx, userID, true)
	if err != nil && !errors.Is(err, errNoUserID) {
		log.Printf("[upstream] WARN user/status refresh failed: %v", err)
		st = c.AccountStatus()
	}

	quotaBearer, err := c.quotaBearer(ctx)
	if err != nil {
		return st, err
	}
	quota, err := FetchQuotaUsage(ctx, quotaBearer, c.Region)
	if err != nil {
		var authErr *AuthError
		if errors.As(err, &authErr) {
			if c.RegionConfig().NeedsOpenAPIToken {
				c.invalidateOpenAPIBearer()
			} else {
				if rerr := c.ForceRefresh(ctx); rerr != nil {
					return st, rerr
				}
			}
			quotaBearer, berr := c.quotaBearer(ctx)
			if berr != nil {
				return st, berr
			}
			quota, err = FetchQuotaUsage(ctx, quotaBearer, c.Region)
		}
		if err != nil {
			return st, err
		}
	}

	if st == nil {
		st = &AccountStatus{}
	} else {
		st = cloneAccountStatus(st)
	}
	if quota.UserType != "" {
		st.UserType = quota.UserType
	}
	if !PlausibleResetMs(st.NextResetAtMs) {
		st.NextResetAtMs = 0
	}
	if st.NextResetAtMs == 0 && PlausibleResetMs(quota.ExpiresAtMs) {
		st.NextResetAtMs = quota.ExpiresAtMs
	}
	st.IsQuotaExceeded = quota.IsQuotaExceeded
	st.TotalUsagePercentage = quota.TotalUsagePercentage
	st.UserQuota = quota.UserQuota
	st.AddOnQuota = quota.AddOnQuota
	st.OrgResourcePackage = quota.OrgResourcePackage

	c.accountMu.Lock()
	c.account = cloneAccountStatus(st)
	c.accountMu.Unlock()
	return cloneAccountStatus(st), nil
}

// EnsureAccountStatus refreshes account status and quota, returning the best known snapshot.
func (c *Client) EnsureAccountStatus(ctx context.Context) *AccountStatus {
	st, err := c.ProbeAccountStatus(ctx)
	if err != nil {
		log.Printf("[upstream] WARN probe account status failed: %v", err)
	}
	return st
}

// AccountStatus returns a clone of the cached subscription state without network I/O.
func (c *Client) AccountStatus() *AccountStatus {
	if c == nil {
		return nil
	}
	c.accountMu.Lock()
	defer c.accountMu.Unlock()
	return cloneAccountStatus(c.account)
}

func cloneAccountStatus(st *AccountStatus) *AccountStatus {
	if st == nil {
		return nil
	}
	cp := *st
	if st.UserQuota != nil {
		q := *st.UserQuota
		cp.UserQuota = &q
	}
	if st.AddOnQuota != nil {
		q := *st.AddOnQuota
		cp.AddOnQuota = &q
	}
	if st.OrgResourcePackage != nil {
		q := *st.OrgResourcePackage
		cp.OrgResourcePackage = &q
	}
	return &cp
}

func (c *Client) applyJobToken(jt map[string]interface{}, userType string) {
	name, _ := jt["name"].(string)
	id, _ := jt["id"].(string)
	if userType == "" {
		userType, _ = jt["userType"].(string)
	}
	if userType == "" {
		userType = "personal_standard"
	}
	securityOauth, _ := jt["securityOauthToken"].(string)
	refreshToken, _ := jt["refreshToken"].(string)

	identity := AuthIdentity{
		Name:               name,
		Aid:                id,
		UID:                id,
		UserType:           userType,
		SecurityOauthToken: securityOauth,
		RefreshToken:       refreshToken,
	}
	sess := NewSession(identity, c.machineID, c.machineToken, c.machineType)

	c.mu.Lock()
	c.sess = sess
	c.identity = &identity
	c.refreshToken = refreshToken
	c.securityOauth = securityOauth
	c.expireTimeMs = toInt64(jt["expireTime"])
	c.refreshedAtMs = time.Now().UnixMilli()
	c.mu.Unlock()
}

func toInt64(v interface{}) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case string:
		val, _ := strconv.ParseInt(n, 10, 64)
		return val
	case json.Number:
		val, _ := n.Int64()
		return val
	default:
		return 0
	}
}

func (c *Client) needsRefresh() bool {
	nowMs := time.Now().UnixMilli()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sess == nil {
		return true
	}
	if c.expireTimeMs == 0 {
		return nowMs-c.refreshedAtMs > unknownExpiryTTL.Milliseconds()
	}
	return nowMs > c.expireTimeMs-refreshMarginMs
}

func (c *Client) currentSess() *SessionContext {
	c.mu.Lock()
	sess := c.sess
	c.mu.Unlock()
	return sess
}

func (c *Client) currentIdentity() *AuthIdentity {
	c.mu.Lock()
	id := c.identity
	c.mu.Unlock()
	return id
}

func (c *Client) currentSecurityOauth() string {
	c.mu.Lock()
	token := c.securityOauth
	c.mu.Unlock()
	return token
}

func (c *Client) quotaBearer(ctx context.Context) (string, error) {
	if !c.RegionConfig().NeedsOpenAPIToken {
		return c.currentSecurityOauth(), nil
	}
	return c.openAPIBearer(ctx)
}

func (c *Client) openAPIBearer(ctx context.Context) (string, error) {
	c.openAPIMu.Lock()
	defer c.openAPIMu.Unlock()
	if c.openAPIToken != "" && (c.openAPIExpMs == 0 || time.Now().UnixMilli() < c.openAPIExpMs-quotaBearerTTLMargin.Milliseconds()) {
		return c.openAPIToken, nil
	}
	var tok *OpenAPIToken
	var err error
	if c.openAPIRefresh != "" {
		tok, err = RefreshOpenAPIToken(ctx, c.openAPIRefresh, c.Region)
		if err != nil {
			log.Printf("[upstream] openapi token refresh failed (%v); re-exchanging PAT", err)
			tok = nil
		}
	}
	if tok == nil {
		tok, err = ExchangeOpenAPIToken(ctx, c.pat, c.Region)
		if err != nil {
			return "", err
		}
	}
	c.openAPIToken = tok.Token
	c.openAPIRefresh = tok.RefreshToken
	c.openAPIExpMs = tok.ExpiresAtMs
	return c.openAPIToken, nil
}

func (c *Client) invalidateOpenAPIBearer() {
	c.openAPIMu.Lock()
	c.openAPIToken = ""
	c.openAPIExpMs = 0
	c.openAPIMu.Unlock()
}

func (c *Client) doRenew(ctx context.Context, force bool) error {
	c.mu.Lock()
	rt := c.refreshToken
	sot := c.securityOauth
	c.mu.Unlock()

	jt, err := RefreshJobToken(ctx, c.pat, rt, sot, c.machineID, c.machineToken, c.machineType, c.Region)
	if err != nil {
		if !force {
			return err
		}
		jt, err = ExchangeJobToken(ctx, c.pat, c.machineID, c.machineToken, c.machineType, c.Region)
		if err != nil {
			return err
		}
	}
	id, _ := jt["id"].(string)
	c.applyJobToken(jt, c.resolveAccountStatus(ctx, id))
	return nil
}

// FetchRawCatalog fetches the raw model/list JSON for this client's region.
// It retries once after ForceRefresh if the gateway rejects the session with an AuthError.
func (c *Client) FetchRawCatalog(ctx context.Context) (map[string]interface{}, error) {
	if err := c.EnsureFreshSession(ctx); err != nil {
		return nil, err
	}
	raw, err := FetchModelCatalog(ctx, c.currentSess(), c.Region)
	if err == nil {
		return raw, nil
	}
	var authErr *AuthError
	if errors.As(err, &authErr) {
		if rerr := c.ForceRefresh(ctx); rerr != nil {
			return nil, err
		}
		return FetchModelCatalog(ctx, c.currentSess(), c.Region)
	}
	return nil, err
}

// OpenStream opens an SSE stream with single-shot ForceRefresh retry on AuthError
// before any content line is produced. BusyError (10605) is returned immediately
// so the pool can apply model-level cooldown and failover.
func (c *Client) OpenStream(ctx context.Context, urlStr string, jsonBody []byte, extraHeaders map[string]string, callback StreamCallback) error {
	for attempt := 1; ; attempt++ {
		sess := c.currentSess()
		if sess == nil {
			return errors.New("session not bootstrapped")
		}
		produced := false
		err := OpenStreamLines(ctx, sess, urlStr, jsonBody, extraHeaders, func(line string) error {
			produced = true
			return callback(line)
		})
		if err == nil {
			return nil
		}
		var authErr *AuthError
		if errors.As(err, &authErr) {
			if produced || attempt >= 2 {
				return err
			}
			if refreshErr := c.ForceRefresh(ctx); refreshErr != nil {
				return err
			}
			continue
		}
		return err
	}
}

// Checkin performs the daily credit-claim for this account.
func (c *Client) Checkin(ctx context.Context) (CheckinResult, error) {
	if err := c.EnsureFreshSession(ctx); err != nil {
		return CheckinResult{}, fmt.Errorf("qoder check-in: session: %w", err)
	}
	risk := ReadRiskIdentity(ctx)
	bearer, err := c.openAPIBearer(ctx)
	if err != nil {
		return CheckinResult{}, fmt.Errorf("qoder check-in: bearer: %w", err)
	}
	result, err := CheckinWithBearer(ctx, c.currentSess(), c.Region, bearer, risk)
	if err == nil {
		return result, nil
	}
	var httpErr *CheckinHTTPError
	if errors.As(err, &httpErr) && httpErr.Code == 401 {
		if refreshErr := c.ForceRefresh(ctx); refreshErr != nil {
			return CheckinResult{}, fmt.Errorf("qoder check-in: refresh failed: %w", refreshErr)
		}
		c.invalidateOpenAPIBearer()
		retryBearer, berr := c.openAPIBearer(ctx)
		if berr != nil {
			return CheckinResult{}, fmt.Errorf("qoder check-in: bearer: %w", berr)
		}
		return CheckinWithBearer(ctx, c.currentSess(), c.Region, retryBearer, risk)
	}
	return CheckinResult{}, err
}
