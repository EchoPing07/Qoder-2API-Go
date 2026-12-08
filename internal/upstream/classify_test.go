package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"testing"
	"time"
)

func TestClassifyChatErrorAllKinds(t *testing.T) {
	t.Run("nil error", func(t *testing.T) {
		c := ClassifyChatError(nil)
		if c.Kind != ErrKindNone || c.HTTPStatus != 200 || c.Kind.Retryable() || c.Kind.Punishes() {
			t.Fatalf("unexpected classification for nil: %+v", c)
		}
	})

	t.Run("credential error", func(t *testing.T) {
		err := fmt.Errorf("wrapped: %w", &AuthError{StatusCode: 401, Detail: "invalid session"})
		c := ClassifyChatError(err)
		if c.Kind != ErrKindCredential || c.HTTPStatus != 502 || !c.Kind.Retryable() || !c.Kind.PunishesAccount() || c.Kind.PunishesModel() {
			t.Fatalf("unexpected credential classification: %+v", c)
		}
	})

	t.Run("quota exhausted via 402 / 14018 / 403 quota text", func(t *testing.T) {
		for _, err := range []error{
			&UpstreamError{StatusCode: 402, Body: "payment required"},
			&UpstreamError{StatusCode: 429, Code: "14018", Body: `{"code":14018,"msg":"quota"}`},
			&AuthError{StatusCode: 403, Detail: `{"code":"quota_exceeded","message":"insufficient credits"}`},
			&InStreamError{Status: 402, Detail: "credits exhausted"},
		} {
			c := ClassifyChatError(err)
			if c.Kind != ErrKindQuotaExhausted || !c.Kind.Retryable() || !c.Kind.PunishesAccount() || c.Kind.PunishesModel() {
				t.Errorf("err %v classified as %+v, want ErrKindQuotaExhausted", err, c)
			}
		}
	})

	t.Run("busy 10605", func(t *testing.T) {
		err := &BusyError{StatusCode: 403, Code: QoderBusyCode, Message: "too many concurrent", RetryAfter: 3 * time.Second}
		c := ClassifyChatError(err)
		if c.Kind != ErrKindBusy || c.HTTPStatus != 429 || !c.Kind.Retryable() || !c.Kind.PunishesModel() || c.Kind.PunishesAccount() {
			t.Fatalf("unexpected busy classification: %+v", c)
		}
		if c.RetryAfter != 3*time.Second {
			t.Errorf("RetryAfter = %s, want 3s", c.RetryAfter)
		}
		if got := FormatRetryAfterSeconds(2500 * time.Millisecond); got != "3" {
			t.Errorf("FormatRetryAfterSeconds = %q, want 3", got)
		}
	})

	t.Run("model rate 429 HTTP and pre-stream", func(t *testing.T) {
		c1 := ClassifyChatError(&UpstreamError{StatusCode: 429, Body: "slow down", RetryAfter: 7 * time.Second})
		if c1.Kind != ErrKindModelRate || c1.HTTPStatus != 429 || !c1.Kind.Retryable() || !c1.Kind.PunishesModel() || c1.RetryAfter != 7*time.Second {
			t.Fatalf("unexpected 429 HTTP classification: %+v", c1)
		}
		c2 := ClassifyChatError(&InStreamError{Status: 429, Detail: "provider_error: All backends failed"})
		if c2.Kind != ErrKindModelRate || c2.HTTPStatus != 429 || !c2.Kind.Retryable() || !c2.Kind.PunishesModel() {
			t.Fatalf("unexpected 429 in-stream classification: %+v", c2)
		}
	})

	t.Run("bad params 400 / 413 / 422 / validation / unsupported model", func(t *testing.T) {
		for _, err := range []error{
			&RequestParamError{Msg: "bad param"},
			&UnsupportedModelError{Region: RegionCN, Model: "foo"},
			&UpstreamError{StatusCode: 400, Body: "bad request"},
			&UpstreamError{StatusCode: 413, Body: "payload too large"},
			&UpstreamError{StatusCode: 422, Body: "unprocessable"},
			&InStreamError{Status: 400, Detail: "bad in-stream"},
		} {
			c := ClassifyChatError(err)
			if c.Kind != ErrKindBadParams || c.HTTPStatus != 400 || c.Kind.Retryable() || c.Kind.Punishes() {
				t.Errorf("err %v classified as %+v, want ErrKindBadParams", err, c)
			}
		}
	})

	t.Run("5xx server errors do not retry or penalize", func(t *testing.T) {
		for _, err := range []error{
			&UpstreamError{StatusCode: 500, Body: "internal error"},
			&UpstreamError{StatusCode: 503, Body: "service unavailable"},
			&InStreamError{Status: 500, Detail: "server error"},
			&InStreamError{Status: 0, Detail: "event:error"},
		} {
			c := ClassifyChatError(err)
			if c.Kind != ErrKindServer || c.HTTPStatus != 502 || c.Kind.Retryable() || c.Kind.Punishes() {
				t.Errorf("err %v classified as %+v, want ErrKindServer", err, c)
			}
		}
	})

	t.Run("transport and client cancel", func(t *testing.T) {
		cCancel := ClassifyChatError(fmt.Errorf("aborted: %w", context.Canceled))
		if cCancel.Kind != ErrKindTransport || !cCancel.ClientCanceled || cCancel.HTTPStatus != 499 || cCancel.Kind.Retryable() || cCancel.Kind.Punishes() {
			t.Fatalf("unexpected cancel classification: %+v", cCancel)
		}

		for _, err := range []error{
			context.DeadlineExceeded,
			io.EOF,
			io.ErrUnexpectedEOF,
			&StreamIdleError{Timeout: 5 * time.Minute},
			&url.Error{Op: "Post", URL: "https://x", Err: errors.New("dial tcp: lookup failed")},
			&net.OpError{Op: "read", Err: errors.New("connection reset by peer")},
			errors.New("stream ended without [DONE] marker (connection truncated?)"),
		} {
			c := ClassifyChatError(err)
			if c.Kind != ErrKindTransport || c.ClientCanceled || c.HTTPStatus != 502 || c.Kind.Retryable() || c.Kind.Punishes() {
				t.Errorf("err %v classified as %+v, want ErrKindTransport", err, c)
			}
		}
	})

	t.Run("mid-stream StreamReportedError preserves InnerKind for pool penalties", func(t *testing.T) {
		rep := &StreamReportedError{Err: &UpstreamError{StatusCode: 429, Body: "rate limit", RetryAfter: 10 * time.Second}}
		c := ClassifyChatError(rep)
		if c.Kind != ErrKindStreamReported || c.Kind.Retryable() || c.HTTPStatus != 200 {
			t.Fatalf("unexpected StreamReported classification: %+v", c)
		}
		if c.EffectivePenaltyKind() != ErrKindModelRate || !c.EffectivePenaltyKind().PunishesModel() || c.RetryAfter != 10*time.Second {
			t.Errorf("expected InnerKind=ErrKindModelRate with RetryAfter=10s, got %+v", c)
		}

		repAuth := &StreamReportedError{Err: &AuthError{StatusCode: 401, Detail: "expired"}}
		cAuth := ClassifyChatError(repAuth)
		if cAuth.EffectivePenaltyKind() != ErrKindCredential || !cAuth.EffectivePenaltyKind().PunishesAccount() {
			t.Errorf("expected InnerKind=ErrKindCredential, got %+v", cAuth)
		}
	})
}
