package upstream

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ChatErrKind classifies upstream chat errors so the pool/proxy layer can
// decide whether to retry on another account, whether to penalize the account
// or (account, model) pair, and what HTTP status to return to the client (§5).
type ChatErrKind int

const (
	ErrKindNone ChatErrKind = iota
	// ErrKindCredential indicates 401/403 persisted after single ForceRefresh (account-level disable).
	ErrKindCredential
	// ErrKindQuotaExhausted indicates account credit/quota exhaustion (account-level streak/disable).
	ErrKindQuotaExhausted
	// ErrKindBusy indicates gateway admission-control rejection code 10605 (model-level short cool).
	ErrKindBusy
	// ErrKindModelRate indicates HTTP 429 / in-stream 429 rate limit (model-level cool).
	ErrKindModelRate
	// ErrKindBadParams indicates 400/413/422 or local validation/unsupported-model errors (no penalty).
	ErrKindBadParams
	// ErrKindServer indicates HTTP 5xx or unknown in-stream server failure (no retry, no penalty).
	ErrKindServer
	// ErrKindTransport indicates network/DNS/TLS/EOF/timeout or client cancellation (no retry, no penalty).
	ErrKindTransport
	// ErrKindStreamReported indicates an error occurred after SSE bytes were already written to the client.
	ErrKindStreamReported
)

func (k ChatErrKind) String() string {
	switch k {
	case ErrKindNone:
		return "none"
	case ErrKindCredential:
		return "credential"
	case ErrKindQuotaExhausted:
		return "quota_exhausted"
	case ErrKindBusy:
		return "busy"
	case ErrKindModelRate:
		return "model_rate"
	case ErrKindBadParams:
		return "bad_params"
	case ErrKindServer:
		return "server"
	case ErrKindTransport:
		return "transport"
	case ErrKindStreamReported:
		return "stream_reported"
	default:
		return "unknown"
	}
}

// Retryable reports whether the proxy should fail over to another account.
// Only pre-execution rejections (credential, quota, 10605 busy, 429 model rate)
// are retried; 5xx and transport errors are NOT retried to avoid duplicate billing.
func (k ChatErrKind) Retryable() bool {
	switch k {
	case ErrKindCredential, ErrKindQuotaExhausted, ErrKindBusy, ErrKindModelRate:
		return true
	default:
		return false
	}
}

// Punishes reports whether this failure applies any pool penalty (account or model).
func (k ChatErrKind) Punishes() bool {
	return k.PunishesAccount() || k.PunishesModel()
}

// PunishesAccount reports whether this failure applies an account-level penalty.
func (k ChatErrKind) PunishesAccount() bool {
	return k == ErrKindCredential || k == ErrKindQuotaExhausted
}

// PunishesModel reports whether this failure applies an (account, model) cooldown.
func (k ChatErrKind) PunishesModel() bool {
	return k == ErrKindBusy || k == ErrKindModelRate
}

// ClassifiedError is the structured classification result returned by ClassifyChatError.
type ClassifiedError struct {
	Kind           ChatErrKind
	InnerKind      ChatErrKind // For ErrKindStreamReported, the underlying upstream error kind
	HTTPStatus     int
	ErrType        string
	Message        string
	RetryAfter     time.Duration
	ClientCanceled bool
}

// EffectivePenaltyKind returns InnerKind when Kind == ErrKindStreamReported, else Kind.
// Callers use this so mid-stream Credential/Quota/Busy/ModelRate errors still
// apply their pool penalty/cooldown even though the stream cannot be retried.
func (c ClassifiedError) EffectivePenaltyKind() ChatErrKind {
	if c.Kind == ErrKindStreamReported {
		return c.InnerKind
	}
	return c.Kind
}

// ClassifyChatError classifies any error returned by Client.Chat / upstream calls
// according to the §5 unified error contract.
func ClassifyChatError(err error) ClassifiedError {
	if err == nil {
		return ClassifiedError{Kind: ErrKindNone, HTTPStatus: 200}
	}

	// 1. Mid-stream error after SSE bytes were already committed to the client.
	var repErr *StreamReportedError
	if errors.As(err, &repErr) {
		inner := ClassifyChatError(repErr.Err)
		return ClassifiedError{
			Kind:           ErrKindStreamReported,
			InnerKind:      inner.Kind,
			HTTPStatus:     200,
			ErrType:        inner.ErrType,
			Message:        repErr.Error(),
			RetryAfter:     inner.RetryAfter,
			ClientCanceled: inner.ClientCanceled,
		}
	}

	// 2. Local validation / unsupported model -> 400 invalid_request_error.
	var paramErr *RequestParamError
	if errors.As(err, &paramErr) {
		return ClassifiedError{
			Kind:       ErrKindBadParams,
			HTTPStatus: 400,
			ErrType:    "invalid_request_error",
			Message:    paramErr.Error(),
		}
	}
	var unsupErr *UnsupportedModelError
	if errors.As(err, &unsupErr) {
		return ClassifiedError{
			Kind:       ErrKindBadParams,
			HTTPStatus: 400,
			ErrType:    "invalid_request_error",
			Message:    unsupErr.Error(),
		}
	}

	// 3. Gateway admission-control rejection (business code 10605).
	var busyErr *BusyError
	if errors.As(err, &busyErr) {
		msg := busyErr.Message
		if msg == "" {
			msg = busyErr.Error()
		}
		return ClassifiedError{
			Kind:       ErrKindBusy,
			HTTPStatus: 429,
			ErrType:    "rate_limit_error",
			Message:    "upstream busy: " + msg,
			RetryAfter: busyErr.RetryAfter,
		}
	}

	// 4. AuthError (HTTP 401/403 after single ForceRefresh). Check quota exhaustion first
	// in case Qoder returns 403 with quota-exhausted details.
	var authErr *AuthError
	if errors.As(err, &authErr) {
		if isQuotaText(authErr.Detail) {
			return ClassifiedError{
				Kind:       ErrKindQuotaExhausted,
				HTTPStatus: authErr.StatusCode,
				ErrType:    "insufficient_quota",
				Message:    "upstream quota exhausted: " + truncateErrorBody([]byte(authErr.Detail)),
			}
		}
		return ClassifiedError{
			Kind:       ErrKindCredential,
			HTTPStatus: 502,
			ErrType:    "upstream_error",
			Message:    "upstream auth: " + authErr.Error(),
		}
	}

	// 5. Generic UpstreamError (non-2xx HTTP status).
	var upErr *UpstreamError
	if errors.As(err, &upErr) {
		return classifyStatusAndDetail(upErr.StatusCode, upErr.Code, upErr.Body, upErr.RetryAfter)
	}

	// 6. Pre-stream InStreamError (HTTP 200 envelope with embedded error status).
	var isErr *InStreamError
	if errors.As(err, &isErr) {
		return classifyStatusAndDetail(isErr.Status, "", isErr.Detail, 0)
	}

	// 7. Context cancellation / transport errors.
	if errors.Is(err, context.Canceled) {
		return ClassifiedError{
			Kind:           ErrKindTransport,
			HTTPStatus:     499,
			ErrType:        "client_canceled",
			Message:        "client canceled",
			ClientCanceled: true,
		}
	}
	if isTransportError(err) {
		return ClassifiedError{
			Kind:       ErrKindTransport,
			HTTPStatus: 502,
			ErrType:    "upstream_error",
			Message:    err.Error(),
		}
	}

	// 8. Unknown error fallback: do not penalize, do not retry.
	return ClassifiedError{
		Kind:       ErrKindServer,
		HTTPStatus: 502,
		ErrType:    "upstream_error",
		Message:    err.Error(),
	}
}

func classifyStatusAndDetail(status int, code, detail string, retryAfter time.Duration) ClassifiedError {
	if code == QoderBusyCode || isBusyCodeText(detail) {
		return ClassifiedError{
			Kind:       ErrKindBusy,
			HTTPStatus: 429,
			ErrType:    "rate_limit_error",
			Message:    "upstream busy: " + detail,
			RetryAfter: retryAfter,
		}
	}
	if status == 402 || isQuotaCode(code) || isQuotaText(detail) {
		httpStatus := status
		if httpStatus <= 0 {
			httpStatus = 402
		}
		return ClassifiedError{
			Kind:       ErrKindQuotaExhausted,
			HTTPStatus: httpStatus,
			ErrType:    "insufficient_quota",
			Message:    "upstream: " + detail,
			RetryAfter: retryAfter,
		}
	}
	if status == 401 || status == 403 {
		return ClassifiedError{
			Kind:       ErrKindCredential,
			HTTPStatus: 502,
			ErrType:    "upstream_error",
			Message:    "upstream auth: " + detail,
		}
	}
	if status == 429 {
		return ClassifiedError{
			Kind:       ErrKindModelRate,
			HTTPStatus: 429,
			ErrType:    "rate_limit_error",
			Message:    "upstream: " + detail,
			RetryAfter: retryAfter,
		}
	}
	if status >= 400 && status < 500 {
		return ClassifiedError{
			Kind:       ErrKindBadParams,
			HTTPStatus: 400,
			ErrType:    "invalid_request_error",
			Message:    "upstream: " + detail,
		}
	}
	return ClassifiedError{
		Kind:       ErrKindServer,
		HTTPStatus: 502,
		ErrType:    "upstream_error",
		Message:    "upstream: " + detail,
	}
}

func isQuotaCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "402", "14018", "quota_exceeded", "insufficient_quota", "quota_exhausted", "credits_exhausted":
		return true
	default:
		return false
	}
}

func isQuotaText(detail string) bool {
	if detail == "" {
		return false
	}
	lower := strings.ToLower(detail)
	if strings.Contains(lower, QoderBusyCode) {
		return false
	}
	for _, marker := range []string{
		"quota_exceeded",
		"quota exceeded",
		"insufficient_quota",
		"insufficient quota",
		"insufficient credit",
		"insufficient_credit",
		"quota_exhausted",
		"quota exhausted",
		"credits_exhausted",
		"credits exhausted",
		"out of credits",
		"no remaining quota",
		"quota is exhausted",
		"14018",
		"额度已用尽",
		"额度不足",
		"积分不足",
		"余额不足",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func isBusyCodeText(detail string) bool {
	return strings.Contains(detail, `"code":"10605"`) || strings.Contains(detail, `"code":10605`)
}

func isTransportError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var idleErr *StreamIdleError
	if errors.As(err, &idleErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, marker := range []string{
		"connection truncated",
		"connection reset",
		"broken pipe",
		"connection refused",
		"unexpected eof",
		"tls:",
		"i/o timeout",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// FormatRetryAfterSeconds formats a RetryAfter duration as ceiling integer seconds ("" if <= 0).
func FormatRetryAfterSeconds(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	secs := int((d + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return strconv.Itoa(secs)
}
