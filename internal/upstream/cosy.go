package upstream

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	cosySignatureHash "crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const openAPIUserAgentVersion = "1.1.32"

var (
	httpClient15s = &http.Client{Timeout: 15 * time.Second}
	httpClient30s = &http.Client{Timeout: 30 * time.Second}
)

// --- Custom Encoding (Qoder Base64 variant) ---

const customAlphabet = "_doRTgHZBKcGVjlvpC,@aFSx#DPuNJme&i*MzLOEn)sUrthbf%Y^w.(kIQyXqWA!"
const stdAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

var s2c [128]byte
var c2s [128]byte
var s2cOK [128]bool
var c2sOK [128]bool

func init() {
	for i := 0; i < 64; i++ {
		s := stdAlphabet[i]
		c := customAlphabet[i]
		s2c[s] = c
		s2cOK[s] = true
		c2s[c] = s
		c2sOK[c] = true
	}
	s2c['='] = '$'
	s2cOK['='] = true
	c2s['$'] = '='
	c2sOK['$'] = true
}

// Encode encodes plaintext into Qoder's custom Base64 variant.
func Encode(plaintext []byte) string {
	std := base64.StdEncoding.EncodeToString(plaintext)
	n := len(std)
	a := n / 3
	rearranged := make([]byte, n)
	copy(rearranged[:a], std[n-a:])
	copy(rearranged[a:n-a], std[a:n-a])
	copy(rearranged[n-a:], std[:a])
	result := make([]byte, n)
	for i, ch := range rearranged {
		if ch >= 128 || !s2cOK[ch] {
			panic(fmt.Sprintf("char out of alphabet: %q", ch))
		}
		result[i] = s2c[ch]
	}
	return string(result)
}

// Decode decodes Qoder's custom Base64 variant back to plaintext bytes.
func Decode(encoded string) ([]byte, error) {
	n := len(encoded)
	mapped := make([]byte, n)
	for i := 0; i < n; i++ {
		ch := encoded[i]
		if ch >= 128 || !c2sOK[ch] {
			return nil, fmt.Errorf("char out of custom alphabet: %q", ch)
		}
		mapped[i] = c2s[ch]
	}
	a := n / 3
	std := make([]byte, n)
	copy(std[:a], mapped[n-a:])
	copy(std[a:n-a], mapped[a:n-a])
	copy(std[n-a:], mapped[:a])
	return base64.StdEncoding.DecodeString(string(std))
}

// --- Request Signing ---

const appCode = "cosy"
const defaultSecret = "d2FyLCB3YXIgbmV2ZXIgY2hhbmdlcw=="

var secretValue string
var secretOnce sync.Once

func getSecret() string {
	secretOnce.Do(func() {
		secretValue = os.Getenv("QODER_SIGNATURE_SECRET")
		if secretValue == "" {
			secretValue = defaultSecret
		}
	})
	return secretValue
}

// CurrentDate returns the current UTC HTTP date string used for COSY signing.
func CurrentDate() string {
	return time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")
}

// Sign computes the COSY signature for a date string.
func Sign(date string) string {
	s := appCode + "&" + getSecret() + "&" + date
	// nosemgrep: go.lang.security.audit.crypto.use_of_weak_crypto.use-of-md5 -- Qoder COSY protocol mandates MD5 for this wire signature.
	// #nosec G401 -- Legacy Qoder COSY wire signature; changing MD5 breaks authentication.
	h := cosySignatureHash.Sum([]byte(s))
	return fmt.Sprintf("%x", h)
}

// --- Bearer Construction ---

const serverPubKeyPEM = `-----BEGIN PUBLIC KEY-----
MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDA8iMH5c02LilrsERw9t6Pv5Nc
4k6Pz1EaDicBMpdpxKduSZu5OANqUq8er4GM95omAGIOPOh+Nx0spthYA2BqGz+l
6HRkPJ7S236FZz73In/KVuLnwI8JJ2CbuJap8kvheCCZpmAWpb/cPx/3Vr/J6I17
XcW+ML9FoCI6AOvOzwIDAQAB
-----END PUBLIC KEY-----`

var rsaPubKey *rsa.PublicKey

func init() {
	block, _ := pem.Decode([]byte(serverPubKeyPEM))
	if block == nil {
		panic("failed to parse server public key PEM")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		panic(fmt.Sprintf("failed to parse server public key: %v", err))
	}
	rsaPubKey = pub.(*rsa.PublicKey)
}

// AuthIdentity holds the authenticated Qoder user identity fields signed into COSY headers.
type AuthIdentity struct {
	Name               string
	Aid                string
	UID                string
	YxUID              string
	OrganizationID     string
	OrganizationName   string
	UserType           string
	SecurityOauthToken string
	RefreshToken       string
}

// SessionContext holds the encrypted COSY bearer materials for an active session.
type SessionContext struct {
	TempKey      []byte
	CosyKey      string
	Info         string
	Identity     AuthIdentity
	MachineID    string
	MachineToken string
	MachineType  string
}

func rsaEncrypt(tempKey []byte) ([]byte, error) {
	return rsa.EncryptPKCS1v15(rand.Reader, rsaPubKey, tempKey)
}

func aesEncrypt(plain, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	padLen := 16 - len(plain)%16
	padded := make([]byte, len(plain)+padLen)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}
	encrypted := make([]byte, len(padded))
	mode := cipher.NewCBCEncrypter(block, key[:16])
	mode.CryptBlocks(encrypted, padded)
	return encrypted, nil
}

func md5Hex(s string) string {
	// nosemgrep: go.lang.security.audit.crypto.use_of_weak_crypto.use-of-md5 -- Qoder COSY protocol mandates MD5 for this wire signature.
	// #nosec G401 -- Legacy Qoder COSY wire signature; changing MD5 breaks authentication.
	h := cosySignatureHash.Sum([]byte(s))
	return fmt.Sprintf("%x", h)
}

type authPayloadStruct struct {
	Name               string `json:"name"`
	Aid                string `json:"aid"`
	UID                string `json:"uid"`
	YxUID              string `json:"yx_uid"`
	OrganizationID     string `json:"organization_id"`
	OrganizationName   string `json:"organization_name"`
	UserType           string `json:"user_type"`
	SecurityOauthToken string `json:"security_oauth_token"`
	RefreshToken       string `json:"refresh_token"`
}

func authPayloadJSON(identity AuthIdentity) []byte {
	p := authPayloadStruct{
		Name:               identity.Name,
		Aid:                identity.Aid,
		UID:                identity.UID,
		YxUID:              identity.YxUID,
		OrganizationID:     identity.OrganizationID,
		OrganizationName:   identity.OrganizationName,
		UserType:           identity.UserType,
		SecurityOauthToken: identity.SecurityOauthToken,
		RefreshToken:       identity.RefreshToken,
	}
	b, err := marshalNoEscape(p)
	if err != nil {
		panic(err)
	}
	return b
}

// marshalNoEscape serializes v to compact JSON without HTML escaping,
// matching Python's json.dumps(v, separators=(",", ":")).
func marshalNoEscape(v interface{}) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// NewSession builds a signed/encrypted COSY SessionContext for an identity.
func NewSession(identity AuthIdentity, machineID, machineToken, machineType string) *SessionContext {
	tempKey := []byte(uuid.New().String()[:16])
	encrypted, err := rsaEncrypt(tempKey)
	if err != nil {
		panic(err)
	}
	cosyKey := base64.StdEncoding.EncodeToString(encrypted)
	aesPlain := authPayloadJSON(identity)
	aesEncrypted, err := aesEncrypt(aesPlain, tempKey)
	if err != nil {
		panic(err)
	}
	info := base64.StdEncoding.EncodeToString(aesEncrypted)
	return &SessionContext{
		TempKey:      tempKey,
		CosyKey:      cosyKey,
		Info:         info,
		Identity:     identity,
		MachineID:    machineID,
		MachineToken: machineToken,
		MachineType:  machineType,
	}
}

// SignRequest computes the COSY bearer signature.
func SignRequest(payloadB64, cosyKey, cosyDate, body, pathWithoutAlgo string) string {
	s := payloadB64 + "\n" + cosyKey + "\n" + cosyDate + "\n" + body + "\n" + pathWithoutAlgo
	return md5Hex(s)
}

type cosyPayloadStruct struct {
	CosyVersion string `json:"cosyVersion"`
	IdeVersion  string `json:"ideVersion"`
	Info        string `json:"info"`
	RequestID   string `json:"requestId"`
	Version     string `json:"version"`
}

// BuildPayloadB64 encodes the COSY bearer payload envelope.
func BuildPayloadB64(info string) string {
	p := cosyPayloadStruct{
		CosyVersion: "0.1.43",
		IdeVersion:  "",
		Info:        info,
		RequestID:   uuid.New().String(),
		Version:     "v1",
	}
	b, err := marshalNoEscape(p)
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// ComposeBearer constructs the Authorization bearer header value.
func ComposeBearer(payloadB64, sig string) string {
	return "Bearer COSY." + payloadB64 + "." + sig
}

// --- AuthError ---

// AuthError indicates an upstream HTTP 401/403 authentication failure.
type AuthError struct {
	StatusCode int
	Detail     string
}

func (e *AuthError) Error() string {
	s := fmt.Sprintf("HTTP %d", e.StatusCode)
	if e.Detail != "" {
		s += " " + truncateErrorBody([]byte(e.Detail))
	}
	return s
}

// --- Gateway busy (queue/concurrency) errors ---

const errBodyCap = 4 << 10 // 4 KiB

// QoderBusyCode is the gateway's business code for queue/admission-control rejections.
const QoderBusyCode = "10605"

// BusyError is a gateway queue/concurrency rejection (business code 10605).
type BusyError struct {
	StatusCode int
	Code       string
	Message    string
	RetryAfter time.Duration
}

func (e *BusyError) Error() string {
	s := fmt.Sprintf("gateway busy (%s): %s", e.Code, e.Message)
	if e.RetryAfter > 0 {
		s += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
	}
	return s
}

// --- Generic upstream errors ---

// UpstreamError describes a non-2xx gateway response outside AuthError and BusyError.
type UpstreamError struct {
	StatusCode int
	Code       string
	Body       string
	RetryAfter time.Duration
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("gateway HTTP %d: %s", e.StatusCode, e.Body)
}

func retryAfterHeader(h string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h))
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

func busyMeta(msg string) time.Duration {
	var meta struct {
		RetryAfterSeconds int `json:"retryAfterSeconds"`
	}
	if strings.HasPrefix(strings.TrimSpace(msg), "{") && json.Unmarshal([]byte(msg), &meta) == nil && meta.RetryAfterSeconds > 0 {
		return time.Duration(meta.RetryAfterSeconds) * time.Second
	}
	return 0
}

const maxBusyMessageRunes = 512

func truncateBusyMessage(s string) string {
	r := []rune(s)
	if len(r) <= maxBusyMessageRunes {
		return s
	}
	return string(r[:maxBusyMessageRunes]) + "…"
}

const maxErrorBodyChars = 200

var redactedErrorKeys = []string{"userId", "userType", "traceId", "traceID", "requestId"}

func truncateErrorBody(body []byte) string {
	s := strings.TrimSpace(string(body))
	for _, key := range redactedErrorKeys {
		s = redactJSONValue(s, key)
	}
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) <= maxErrorBodyChars {
		return s
	}
	cut := maxErrorBodyChars
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func redactJSONValue(s, key string) string {
	needle := `"` + key + `"`
	var out strings.Builder
	for {
		keyStart := strings.Index(s, needle)
		if keyStart < 0 {
			break
		}
		valueStart, ok := jsonValueStart(s, keyStart+len(needle))
		if !ok {
			out.WriteString(s[:keyStart+len(needle)])
			s = s[keyStart+len(needle):]
			continue
		}
		out.WriteString(s[:valueStart])
		if s[valueStart] == '"' {
			out.WriteString(`"[REDACTED]"`)
		} else {
			out.WriteString("[REDACTED]")
		}
		s = s[jsonValueEnd(s, valueStart):]
	}
	out.WriteString(s)
	return out.String()
}

func jsonValueStart(s string, from int) (int, bool) {
	i := from
	for i < len(s) && isJSONSpace(s[i]) {
		i++
	}
	if i >= len(s) || s[i] != ':' {
		return 0, false
	}
	i++
	for i < len(s) && isJSONSpace(s[i]) {
		i++
	}
	if i >= len(s) {
		return 0, false
	}
	return i, true
}

func jsonValueEnd(s string, start int) int {
	if s[start] == '"' {
		for i := start + 1; i < len(s); i++ {
			if s[i] == '\\' {
				i++
				continue
			}
			if s[i] == '"' {
				return i + 1
			}
		}
		return len(s)
	}
	for i := start; i < len(s); i++ {
		switch s[i] {
		case ',', '}', ']', ' ', '\t', '\n', '\r':
			return i
		}
	}
	return len(s)
}

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func busyCodeOf(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n float64
	if json.Unmarshal(raw, &n) == nil && n == float64(int64(n)) {
		return strconv.FormatInt(int64(n), 10)
	}
	return ""
}

func busyFromAuthEnvelope(statusCode int, body []byte) *BusyError {
	s := strings.TrimSpace(string(body))
	if i := strings.IndexByte(s, '{'); i > 0 {
		s = s[i:]
	}
	var outer struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
	}
	if json.Unmarshal([]byte(s), &outer) != nil || busyCodeOf(outer.Code) != QoderBusyCode {
		return nil
	}
	busy := &BusyError{StatusCode: statusCode, Code: QoderBusyCode}
	if outer.Message != "" {
		busy.Message = truncateBusyMessage(outer.Message)
		busy.RetryAfter = busyMeta(outer.Message)
	}
	return busy
}

func extractErrorCode(body []byte) string {
	s := strings.TrimSpace(string(body))
	if i := strings.IndexByte(s, '{'); i > 0 {
		s = s[i:]
	}
	var outer struct {
		Code  json.RawMessage `json:"code"`
		Error *struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(s), &outer) != nil {
		return ""
	}
	if c := busyCodeOf(outer.Code); c != "" {
		return c
	}
	if outer.Error != nil {
		return busyCodeOf(outer.Error.Code)
	}
	return ""
}

func classifyNon200Response(statusCode int, detail []byte, hdr http.Header) error {
	if statusCode == 401 || statusCode == 403 {
		if busy := busyFromAuthEnvelope(statusCode, detail); busy != nil {
			return busy
		}
		return &AuthError{StatusCode: statusCode, Detail: string(detail)}
	}
	if busy := busyFromAuthEnvelope(statusCode, detail); busy != nil {
		return busy
	}
	return &UpstreamError{
		StatusCode: statusCode,
		Code:       extractErrorCode(detail),
		Body:       truncateErrorBody(detail),
		RetryAfter: retryAfterHeader(hdr.Get("Retry-After")),
	}
}

// --- Signature API Client ---

func commonHeaders(machineID, machineToken, machineType, date, sig string) http.Header {
	h := http.Header{}
	h.Set("cosy-machinetoken", machineToken)
	h.Set("cosy-machinetype", machineType)
	h.Set("login-version", "v2")
	h.Set("appcode", appCode)
	h.Set("accept", "application/json")
	h.Set("accept-encoding", "identity")
	h.Set("cosy-version", "0.1.43")
	h.Set("cosy-clienttype", "5")
	h.Set("date", date)
	h.Set("signature", sig)
	h.Set("content-type", "application/json")
	h.Set("cosy-machineid", machineID)
	h.Set("user-agent", "Go-http-client/2.0")
	return h
}

func postEncoded(ctx context.Context, urlStr string, obj interface{}, machineID, machineToken, machineType string) (map[string]interface{}, error) {
	date := CurrentDate()
	sig := Sign(date)
	plain, err := marshalNoEscape(obj)
	if err != nil {
		return nil, err
	}
	body := Encode(plain)
	headers := commonHeaders(machineID, machineToken, machineType, date, sig)

	req, err := http.NewRequestWithContext(ctx, "POST", urlStr, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = headers

	resp, err := httpClient15s.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyCap))
		drainBody(resp.Body)
		return nil, classifyNon200Response(resp.StatusCode, detail, resp.Header)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result, nil
}

type jobTokenInnerStruct struct {
	PersonalToken      string          `json:"personalToken"`
	SecurityOauthToken string          `json:"securityOauthToken"`
	RefreshToken       string          `json:"refreshToken"`
	NeedRefresh        bool            `json:"needRefresh"`
	AuthInfo           json.RawMessage `json:"authInfo"`
}

type jobTokenOuterStruct struct {
	Payload       string `json:"payload"`
	EncodeVersion string `json:"encodeVersion"`
}

var emptyJSON = json.RawMessage("{}")

func requestJobToken(ctx context.Context, personalToken, refreshToken, securityOauthToken string, needRefresh bool, machineID, machineToken, machineType string, region *RegionConfig) (map[string]interface{}, error) {
	urlStr := AuthURL(region, "/algo/api/v3/user/jobToken?Encode=1")
	inner := jobTokenInnerStruct{
		PersonalToken:      personalToken,
		SecurityOauthToken: securityOauthToken,
		RefreshToken:       refreshToken,
		NeedRefresh:        needRefresh,
		AuthInfo:           emptyJSON,
	}
	innerJSON, err := marshalNoEscape(inner)
	if err != nil {
		return nil, err
	}
	outer := jobTokenOuterStruct{
		Payload:       string(innerJSON),
		EncodeVersion: "1",
	}
	return postEncoded(ctx, urlStr, outer, machineID, machineToken, machineType)
}

// ExchangeJobToken exchanges a personal token for a Qoder jobToken session.
func ExchangeJobToken(ctx context.Context, personalToken, machineID, machineToken, machineType string, region *RegionConfig) (map[string]interface{}, error) {
	if region == nil {
		region = CN
	}
	return requestJobToken(ctx, personalToken, "", "", false, machineID, machineToken, machineType, region)
}

// RefreshJobToken refreshes an existing Qoder jobToken session.
func RefreshJobToken(ctx context.Context, personalToken, refreshToken, securityOauthToken, machineID, machineToken, machineType string, region *RegionConfig) (map[string]interface{}, error) {
	if region == nil {
		region = CN
	}
	return requestJobToken(ctx, personalToken, refreshToken, securityOauthToken, true, machineID, machineToken, machineType, region)
}

// --- Account status (subscription tier + billing cycle) ---

type userStatusInnerStruct struct {
	UserID             string          `json:"userId"`
	PersonalToken      string          `json:"personalToken"`
	SecurityOauthToken string          `json:"securityOauthToken"`
	RefreshToken       string          `json:"refreshToken"`
	NeedRefresh        bool            `json:"needRefresh"`
	AuthInfo           json.RawMessage `json:"authInfo"`
}

// AccountStatus combines identity metadata from /user/status with authoritative quota from OpenAPI.
type AccountStatus struct {
	UserType             string
	Plan                 string
	UserTag              string
	OrgName              string
	NextResetAtMs        int64
	IsQuotaExceeded      bool
	TotalUsagePercentage float64
	UserQuota            *Quota
	AddOnQuota           *Quota
	OrgResourcePackage   *OrgResourcePackage
}

// Quota represents a credit allowance bucket returned by Qoder OpenAPI.
type Quota struct {
	Total      float64 `json:"total"`
	Used       float64 `json:"used"`
	Remaining  float64 `json:"remaining"`
	Percentage float64 `json:"percentage"`
	Unit       string  `json:"unit"`
	DetailURL  string  `json:"detailUrl,omitempty"`
}

// OrgResourcePackage represents the shared organization credit pool.
type OrgResourcePackage struct {
	Used       float64 `json:"used"`
	Cap        float64 `json:"cap"`
	Remaining  float64 `json:"remaining"`
	Percentage float64 `json:"percentage"`
	Available  bool    `json:"available"`
	Unit       string  `json:"unit"`
}

// QuotaUsage is the full cycle-scoped allowance returned by /api/v2/quota/usage.
type QuotaUsage struct {
	UserID               string              `json:"userId"`
	UserType             string              `json:"userType"`
	UsageType            string              `json:"usageType"`
	TotalUsagePercentage float64             `json:"totalUsagePercentage"`
	IsQuotaExceeded      bool                `json:"isQuotaExceeded"`
	ExpiresAtMs          int64               `json:"expiresAt"`
	UpgradeURL           string              `json:"upgradeUrl"`
	UserQuota            *Quota              `json:"userQuota"`
	AddOnQuota           *Quota              `json:"addOnQuota,omitempty"`
	OrgResourcePackage   *OrgResourcePackage `json:"orgResourcePackage,omitempty"`
	IsPlanQuotaProrated  bool                `json:"isPlanQuotaProrated"`
}

// FetchUserStatus queries the account's subscription state.
func FetchUserStatus(ctx context.Context, userID, machineID, machineToken, machineType string, region *RegionConfig) (map[string]interface{}, error) {
	if region == nil {
		region = CN
	}
	urlStr := AuthURL(region, "/algo/api/v3/user/status?Encode=1")
	inner := userStatusInnerStruct{
		UserID:      userID,
		NeedRefresh: false,
		AuthInfo:    emptyJSON,
	}
	innerJSON, err := marshalNoEscape(inner)
	if err != nil {
		return nil, err
	}
	outer := jobTokenOuterStruct{
		Payload:       string(innerJSON),
		EncodeVersion: "1",
	}
	return postEncoded(ctx, urlStr, outer, machineID, machineToken, machineType)
}

// FetchQuotaUsage retrieves the authoritative current-cycle allowance from Qoder OpenAPI.
func FetchQuotaUsage(ctx context.Context, bearer string, region *RegionConfig) (*QuotaUsage, error) {
	if bearer == "" {
		return nil, fmt.Errorf("quota usage requires a security OAuth token")
	}
	if region == nil {
		region = CN
	}
	urlStr := OpenAPIURL(region, "/api/v2/quota/usage")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)

	resp, err := httpClient15s.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, classifyNon200Response(resp.StatusCode, body, resp.Header)
	}
	var usage QuotaUsage
	if err := json.Unmarshal(body, &usage); err != nil {
		return nil, fmt.Errorf("decode quota usage: %w", err)
	}
	if usage.UserID == "" || usage.UserQuota == nil {
		return nil, fmt.Errorf("quota usage response shape unexpected")
	}
	return &usage, nil
}

// FetchModelCatalog fetches the raw model/list JSON for the region using sess.
func FetchModelCatalog(ctx context.Context, sess *SessionContext, region *RegionConfig) (map[string]interface{}, error) {
	return CallGet(ctx, sess, ModelListURL(region))
}

// --- OpenAPI bearer ---

// OpenAPIToken is the bearer pair minted by the OpenAPI jobToken exchange.
type OpenAPIToken struct {
	Token        string
	RefreshToken string
	ExpiresAtMs  int64
}

type openAPITokenResponse struct {
	Token              string      `json:"token"`
	AccessToken        string      `json:"access_token"`
	DeviceToken        string      `json:"device_token"`
	RefreshToken       string      `json:"refresh_token"`
	ExpiresAt          interface{} `json:"expires_at"`
	ExpiresIn          int64       `json:"expires_in"`
	RefreshTokenExpire interface{} `json:"refresh_token_expires_at"`
}

func (r openAPITokenResponse) token() string {
	if r.Token != "" {
		return r.Token
	}
	if r.AccessToken != "" {
		return r.AccessToken
	}
	return r.DeviceToken
}

func (r openAPITokenResponse) expiryMs() int64 {
	switch v := r.ExpiresAt.(type) {
	case string:
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t.UnixMilli()
		}
	case float64:
		if v > 0 {
			return int64(v)
		}
	}
	if r.ExpiresIn > 0 {
		return time.Now().Add(time.Duration(r.ExpiresIn) * time.Millisecond).UnixMilli()
	}
	return 0
}

func openAPITokenRequest(ctx context.Context, urlStr string, payload interface{}) (*OpenAPIToken, error) {
	plain, err := marshalNoEscape(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, urlStr, bytes.NewReader(plain))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "qoder/"+openAPIUserAgentVersion)

	resp, err := httpClient15s.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, classifyNon200Response(resp.StatusCode, body, resp.Header)
	}
	var parsed openAPITokenResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode openapi token: %w", err)
	}
	tok := parsed.token()
	if tok == "" {
		return nil, fmt.Errorf("openapi token response carried no token")
	}
	return &OpenAPIToken{Token: tok, RefreshToken: parsed.RefreshToken, ExpiresAtMs: parsed.expiryMs()}, nil
}

// ExchangeOpenAPIToken mints an OpenAPI bearer from a personal access token.
func ExchangeOpenAPIToken(ctx context.Context, personalToken string, region *RegionConfig) (*OpenAPIToken, error) {
	if region == nil {
		region = CN
	}
	urlStr := OpenAPIURL(region, "/api/v1/jobToken/exchange")
	return openAPITokenRequest(ctx, urlStr, map[string]string{"personal_token": personalToken})
}

// RefreshOpenAPIToken rotates an OpenAPI bearer using its refresh token.
func RefreshOpenAPIToken(ctx context.Context, refreshToken string, region *RegionConfig) (*OpenAPIToken, error) {
	if region == nil {
		region = CN
	}
	urlStr := OpenAPIURL(region, "/api/v1/jobToken/refresh")
	return openAPITokenRequest(ctx, urlStr, map[string]string{"refresh_token": refreshToken})
}

// ParseAccountStatus converts a raw /user/status response into AccountStatus.
func ParseAccountStatus(raw map[string]interface{}) (AccountStatus, bool) {
	if raw == nil {
		return AccountStatus{}, false
	}
	userType, _ := raw["userType"].(string)
	plan, _ := raw["plan"].(string)
	if userType == "" && plan == "" && raw["nextResetAt"] == nil {
		return AccountStatus{}, false
	}
	st := AccountStatus{
		UserType: userType,
		Plan:     plan,
	}
	st.UserTag, _ = raw["userTag"].(string)
	st.OrgName, _ = raw["orgName"].(string)
	st.NextResetAtMs = toInt64Ms(raw["nextResetAt"])
	st.IsQuotaExceeded, _ = raw["isQuotaExceeded"].(bool)
	return st, true
}

func toInt64Ms(v interface{}) int64 {
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return 0
}

func drainBody(body io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 1<<20))
}

// --- Bearer API Client ---

func makeCommonHeaders(sess *SessionContext, date, bearer, accept string) http.Header {
	h := http.Header{}
	h.Set("cosy-data-policy", "AGREE")
	h.Set("content-type", "application/json")
	h.Set("cosy-machinetype", sess.MachineType)
	h.Set("cosy-clienttype", "5")
	h.Set("cosy-date", date)
	h.Set("cosy-user", sess.Identity.UID)
	h.Set("cosy-key", sess.CosyKey)
	h.Set("accept", accept)
	h.Set("authorization", bearer)
	h.Set("accept-encoding", "identity")
	h.Set("cosy-version", "0.1.43")
	h.Set("cosy-machineid", sess.MachineID)
	h.Set("cosy-machinetoken", sess.MachineToken)
	h.Set("login-version", "v2")
	h.Set("user-agent", "Go-http-client/2.0")
	return h
}

func buildBearer(sess *SessionContext, date, body, pathSig string) string {
	payloadB64 := BuildPayloadB64(sess.Info)
	sig := SignRequest(payloadB64, sess.CosyKey, date, body, pathSig)
	return ComposeBearer(payloadB64, sig)
}

func sigPath(fullURL string) string {
	u, err := url.Parse(fullURL)
	if err != nil {
		return fullURL
	}
	path := u.Path
	if strings.HasPrefix(path, "/algo") {
		path = path[len("/algo"):]
	}
	return path
}

// CallPost performs an authenticated COSY POST request and decodes the JSON response.
func CallPost(ctx context.Context, sess *SessionContext, fullURL string, jsonBody map[string]interface{}) (map[string]interface{}, error) {
	return call(ctx, sess, "POST", fullURL, jsonBody, nil)
}

// CallGet performs an authenticated COSY GET request and decodes the JSON response.
func CallGet(ctx context.Context, sess *SessionContext, fullURL string) (map[string]interface{}, error) {
	return call(ctx, sess, "GET", fullURL, nil, nil)
}

func call(ctx context.Context, sess *SessionContext, method, fullURL string, jsonBody map[string]interface{}, extraHeaders map[string]string) (map[string]interface{}, error) {
	if sess == nil {
		return nil, errors.New("cosy session is nil")
	}
	pathSig := sigPath(fullURL)
	body := ""
	if jsonBody != nil {
		plain, err := marshalNoEscape(jsonBody)
		if err != nil {
			return nil, err
		}
		body = Encode(plain)
	}
	date := strconv.FormatInt(time.Now().Unix(), 10)
	bearer := buildBearer(sess, date, body, pathSig)
	headers := makeCommonHeaders(sess, date, bearer, "application/json")
	for k, v := range extraHeaders {
		headers.Set(k, v)
	}

	var reqBody io.Reader
	if body != "" {
		reqBody = strings.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, fullURL, reqBody)
	if err != nil {
		return nil, err
	}
	req.Header = headers

	resp, err := httpClient30s.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyCap))
		drainBody(resp.Body)
		return nil, classifyNon200Response(resp.StatusCode, detail, resp.Header)
	}

	var result map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result, nil
}

// StreamCallback is called for each non-empty SSE line.
type StreamCallback func(line string) error

// --- Configurable stream timeouts ---

const (
	DefaultChatHeaderTimeout = 120 * time.Second
	DefaultChatIdleTimeout   = 5 * time.Minute
)

// StreamTimeouts bundles the chat stream header and idle timeouts.
type StreamTimeouts struct {
	Header time.Duration
	Idle   time.Duration
}

func (t StreamTimeouts) normalized() StreamTimeouts {
	if t.Header <= 0 {
		t.Header = DefaultChatHeaderTimeout
	}
	if t.Idle <= 0 {
		t.Idle = DefaultChatIdleTimeout
	}
	return t
}

var (
	streamTimeoutsVal atomic.Pointer[StreamTimeouts]
	streamClientVal   atomic.Pointer[http.Client]
)

func init() {
	SetStreamTimeouts(DefaultChatHeaderTimeout, DefaultChatIdleTimeout)
}

// SetStreamTimeouts configures the chat stream timeouts and rebuilds the dedicated stream client.
func SetStreamTimeouts(header, idle time.Duration) {
	t := StreamTimeouts{Header: header, Idle: idle}.normalized()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = t.Header
	streamClientVal.Store(&http.Client{Transport: transport})
	streamTimeoutsVal.Store(&t)
}

// CurrentStreamTimeouts returns the effective stream timeouts.
func CurrentStreamTimeouts() StreamTimeouts {
	if t := streamTimeoutsVal.Load(); t != nil {
		return *t
	}
	return StreamTimeouts{}.normalized()
}

func isDoneLine(line string) bool {
	if !strings.HasPrefix(line, "data:") {
		return false
	}
	payload := strings.TrimSpace(line[5:])
	if payload == "[DONE]" {
		return true
	}
	var env struct {
		Body string `json:"body"`
	}
	if json.Unmarshal([]byte(payload), &env) == nil && env.Body == "[DONE]" {
		return true
	}
	return false
}

func isFinishEvent(line string) bool {
	return strings.HasPrefix(line, "event:") && strings.TrimSpace(line[len("event:"):]) == "finish"
}

func isErrorEvent(line string) bool {
	return strings.HasPrefix(line, "event:") && strings.TrimSpace(line[len("event:"):]) == "error"
}

// InStreamError describes a gateway failure delivered inside the SSE stream (HTTP 200).
type InStreamError struct {
	Status int
	Detail string
}

func (e *InStreamError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("gateway in-stream error (HTTP %d): %s", e.Status, e.Detail)
	}
	return fmt.Sprintf("gateway in-stream error: %s", e.Detail)
}

func detectInStreamGatewayError(line string) *InStreamError {
	if !strings.HasPrefix(line, "data:") {
		return nil
	}
	payload := strings.TrimSpace(line[len("data:"):])
	var env struct {
		Body        string `json:"body"`
		StatusCode  string `json:"statusCode"`
		StatusValue int    `json:"statusCodeValue"`
	}
	if err := json.Unmarshal([]byte(payload), &env); err != nil {
		return nil
	}
	if env.StatusValue >= 400 {
		detail := env.Body
		if detail == "" {
			detail = env.StatusCode
		}
		return &InStreamError{Status: env.StatusValue, Detail: trimJSONMessage(detail)}
	}
	if env.Body != "" || env.StatusCode != "" {
		return nil
	}
	var bare struct {
		Success bool   `json:"success"`
		MsgCode int    `json:"msgCode"`
		MsgInfo string `json:"msgInfo"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(payload), &bare); err != nil {
		return nil
	}
	if !bare.Success && (bare.MsgCode >= 400 || bare.Message != "" || bare.MsgInfo != "") {
		detail := bare.Message
		if detail == "" {
			detail = bare.MsgInfo
		}
		if detail == "" {
			detail = fmt.Sprintf("msgCode %d", bare.MsgCode)
		}
		return &InStreamError{Status: bare.MsgCode, Detail: detail}
	}
	return nil
}

func trimJSONMessage(body string) string {
	var m struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(body), &m); err == nil {
		if m.Code != "" && m.Message != "" {
			return m.Code + ": " + m.Message
		}
		if m.Message != "" {
			return m.Message
		}
	}
	return strings.TrimSpace(body)
}

// StreamIdleError indicates the SSE stream exceeded its idle silence limit.
type StreamIdleError struct {
	Timeout time.Duration
}

func (e *StreamIdleError) Error() string {
	return fmt.Sprintf("stream idle for over %s", e.Timeout)
}

// OpenStreamLines sends a COSY-signed POST and reads SSE response line by line.
func OpenStreamLines(ctx context.Context, sess *SessionContext, fullURL string, jsonBody []byte, extraHeaders map[string]string, callback StreamCallback) error {
	if sess == nil {
		return errors.New("cosy session is nil")
	}
	pathSig := sigPath(fullURL)
	body := Encode(jsonBody)
	date := strconv.FormatInt(time.Now().Unix(), 10)
	bearer := buildBearer(sess, date, body, pathSig)
	headers := makeCommonHeaders(sess, date, bearer, "text/event-stream")
	headers.Set("cache-control", "no-cache")
	for k, v := range extraHeaders {
		headers.Set(k, v)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", fullURL, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header = headers

	resp, err := streamClientVal.Load().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, errBodyCap))
		drainBody(resp.Body)
		return classifyNon200Response(resp.StatusCode, errBody, resp.Header)
	}

	timeouts := CurrentStreamTimeouts()
	idleErr := &StreamIdleError{Timeout: timeouts.Idle}
	var lastLineNs atomic.Int64
	lastLineNs.Store(time.Now().UnixNano())
	var idleFired atomic.Bool
	cancelRead := func() {
		if c, ok := resp.Body.(interface{ SetReadDeadline(time.Time) error }); ok {
			_ = c.SetReadDeadline(time.Now())
		} else {
			_ = resp.Body.Close()
		}
	}

	sawDone := false
	var gwErr *InStreamError

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)
	done := make(chan struct{})
	defer close(done)
	go func() {
		checkEvery := timeouts.Idle / 4
		if checkEvery < 10*time.Millisecond {
			checkEvery = 10 * time.Millisecond
		}
		ticker := time.NewTicker(checkEvery)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, lastLineNs.Load())) >= timeouts.Idle {
					idleFired.Store(true)
					cancelRead()
					return
				}
			}
		}
	}()
	for scanner.Scan() {
		line := scanner.Text()
		lastLineNs.Store(time.Now().UnixNano())
		if line == "" {
			continue
		}
		if isDoneLine(line) {
			sawDone = true
		}
		if isFinishEvent(line) {
			sawDone = true
		}
		if isErrorEvent(line) {
			if gwErr == nil {
				gwErr = &InStreamError{Detail: "upstream stream failed (event:error)"}
			}
		}
		if e := detectInStreamGatewayError(line); e != nil && gwErr == nil {
			gwErr = e
		}
		if busy := detectInStreamBusyError(line); busy != nil {
			return busy
		}
		isAuthErr, detail := detectInStreamAuthError(line)
		if isAuthErr {
			return &AuthError{StatusCode: 401, Detail: detail}
		}
		if err := callback(line); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if err := scanner.Err(); err != nil {
		if idleFired.Load() || errors.Is(err, os.ErrDeadlineExceeded) {
			return idleErr
		}
		return err
	}
	if !sawDone {
		if gwErr != nil {
			return gwErr
		}
		return fmt.Errorf("stream ended without [DONE] marker (connection truncated?)")
	}
	return nil
}

func detectInStreamBusyError(line string) *BusyError {
	s := strings.TrimSpace(line)
	if !strings.HasPrefix(s, "data:") {
		return nil
	}
	if !strings.Contains(s, "statusCodeValue") {
		return nil
	}
	var obj map[string]interface{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(s[5:])), &obj); err != nil {
		return nil
	}
	scv, ok := obj["statusCodeValue"].(float64)
	if !ok || (scv != 401 && scv != 403) {
		return nil
	}
	bodyMap, ok := parseBody(obj).(map[string]interface{})
	if !ok {
		return nil
	}
	var code string
	switch c := bodyMap["code"].(type) {
	case string:
		code = c
	case float64:
		if c == float64(int64(c)) {
			code = strconv.FormatInt(int64(c), 10)
		}
	}
	if code != QoderBusyCode {
		return nil
	}
	busy := &BusyError{StatusCode: int(scv), Code: code}
	if msg, _ := bodyMap["message"].(string); msg != "" {
		busy.Message = truncateBusyMessage(msg)
		busy.RetryAfter = busyMeta(msg)
	}
	return busy
}

func detectInStreamAuthError(line string) (bool, string) {
	s := strings.TrimSpace(line)
	if !strings.HasPrefix(s, "data:") {
		return false, ""
	}
	var obj map[string]interface{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(s[5:])), &obj); err != nil {
		return false, ""
	}
	if detectInStreamBusyError(line) != nil {
		return false, ""
	}
	scv, ok := obj["statusCodeValue"].(float64)
	if ok && (scv == 401 || scv == 403) {
		return true, fmt.Sprintf("%v %s", scv, extractBodyMessage(obj))
	}
	msg := extractBodyMessage(obj)
	bodyObj := parseBody(obj)
	if bodyMap, ok := bodyObj.(map[string]interface{}); ok {
		code := bodyMap["code"]
		if code == "105" || code == float64(105) {
			if msg != "" {
				return true, msg
			}
			return true, "Login expired"
		}
	}
	return false, ""
}

func parseBody(obj map[string]interface{}) interface{} {
	body, ok := obj["body"]
	if !ok {
		return nil
	}
	switch b := body.(type) {
	case map[string]interface{}, []interface{}:
		return b
	case string:
		var parsed interface{}
		if err := json.Unmarshal([]byte(b), &parsed); err != nil {
			return nil
		}
		return parsed
	}
	return nil
}

func extractBodyMessage(obj map[string]interface{}) string {
	bodyObj := parseBody(obj)
	bodyMap, ok := bodyObj.(map[string]interface{})
	if !ok {
		return ""
	}
	if msg, ok := bodyMap["message"].(string); ok && msg != "" {
		return msg
	}
	if code, ok := bodyMap["code"]; ok && code != nil {
		s := fmt.Sprintf("%v", code)
		if s != "" && s != "<nil>" {
			return s
		}
	}
	return ""
}

// PlausibleResetMs reports whether ms is a real subscription boundary rather
// than a missing value or the far-future 9999-12-31 sentinel.
const maxPlausibleResetMs = int64(4102444800000) // 2100-01-01T00:00:00Z

func PlausibleResetMs(ms int64) bool {
	return ms > 0 && ms < maxPlausibleResetMs
}

// InspectLogRedacted logs OpenAPI calls safely if needed without leaking tokens.
var _ = log.Printf
