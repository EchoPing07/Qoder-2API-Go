package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCOSYEncodeDecodeSignAndSession(t *testing.T) {
	for _, s := range []string{"", "a", "hello world", `{"k":"中文"}`} {
		enc := Encode([]byte(s))
		dec, err := Decode(enc)
		if err != nil {
			t.Fatalf("Decode(%q) failed: %v", s, err)
		}
		if !bytes.Equal(dec, []byte(s)) {
			t.Errorf("roundtrip mismatch: got %q, want %q", dec, s)
		}
	}
	if len(Sign("Mon, 08 Dec 2026 00:00:00 GMT")) != 32 {
		t.Error("Sign should return 32-char MD5 hex")
	}
	sess := NewSession(AuthIdentity{UID: "u1", Name: "n1", UserType: "pro"}, "mid", "mtok", "mtype")
	if sess.CosyKey == "" || sess.Info == "" || len(sess.TempKey) != 16 {
		t.Fatalf("unexpected session fields: %+v", sess)
	}
	bearer := ComposeBearer(BuildPayloadB64(sess.Info), SignRequest("p", sess.CosyKey, "d", "b", "/api"))
	if !strings.HasPrefix(bearer, "Bearer COSY.") {
		t.Errorf("unexpected bearer: %q", bearer)
	}
}

func TestOpenStreamLinesEventsAndTimeouts(t *testing.T) {
	defer SetStreamTimeouts(DefaultChatHeaderTimeout, DefaultChatIdleTimeout)
	sess := NewSession(AuthIdentity{UID: "u", Name: "n"}, "mid", "mtok", "mtype")

	t.Run("10605 busy envelope", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(403)
			_, _ = io.WriteString(w, `403 {"code":"10605","message":"{\"isQueued\":false,\"retryAfterSeconds\":4}"}`)
		}))
		defer srv.Close()

		err := OpenStreamLines(context.Background(), sess, srv.URL, []byte(`{}`), nil, func(string) error { return nil })
		var busy *BusyError
		if !errors.As(err, &busy) || busy.Code != QoderBusyCode || busy.RetryAfter != 4*time.Second {
			t.Fatalf("expected *BusyError with 4s retry, got %v", err)
		}
	})

	t.Run("in-stream 429 envelope followed by event:error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"body\":\"{\\\"code\\\":\\\"provider_error\\\",\\\"message\\\":\\\"All backends failed\\\"}\",\"statusCodeValue\":429}\n\n")
			_, _ = io.WriteString(w, "event:error\n\n")
		}))
		defer srv.Close()

		err := OpenStreamLines(context.Background(), sess, srv.URL, []byte(`{}`), nil, func(string) error { return nil })
		var isErr *InStreamError
		if !errors.As(err, &isErr) || isErr.Status != 429 {
			t.Fatalf("expected *InStreamError{Status: 429}, got %v", err)
		}
	})

	t.Run("event:finish terminates cleanly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"body\":\"{\\\"choices\\\":[{\\\"delta\\\":{\\\"content\\\":\\\"ok\\\"}}]}\"}\n\n")
			_, _ = io.WriteString(w, "event:finish\n\n")
		}))
		defer srv.Close()

		if err := OpenStreamLines(context.Background(), sess, srv.URL, []byte(`{}`), nil, func(string) error { return nil }); err != nil {
			t.Fatalf("event:finish should succeed cleanly, got %v", err)
		}
	})

	t.Run("idle timeout returns StreamIdleError", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "data: {\"body\":\"{}\"}\n\n")
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-release:
			case <-time.After(2 * time.Second):
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		SetStreamTimeouts(time.Second, 50*time.Millisecond)
		err := OpenStreamLines(context.Background(), sess, srv.URL, []byte(`{}`), nil, func(string) error { return nil })
		var idleErr *StreamIdleError
		if !errors.As(err, &idleErr) {
			t.Fatalf("expected *StreamIdleError, got %v", err)
		}
	})
}

func TestClientAuthRefreshAndBusyImmediateReturn(t *testing.T) {
	var jobTokenCalls atomic.Int32
	var chatCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/algo/api/v3/user/jobToken":
			n := jobTokenCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id":                 "u1",
				"name":               "tester",
				"securityOauthToken": "sot-" + string(rune('0'+n)),
				"refreshToken":       "rt",
				"expireTime":         float64(time.Now().Add(24 * time.Hour).UnixMilli()),
			})
		case "/algo/api/v3/user/status":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"userType": "pro"})
		default:
			c := chatCalls.Add(1)
			if c == 1 {
				w.WriteHeader(401)
				_, _ = io.WriteString(w, `{"message":"expired"}`)
				return
			}
			if c == 2 {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"body\":\"[DONE]\"}\n\n")
				return
			}
			w.WriteHeader(403)
			_, _ = io.WriteString(w, `{"code":"10605","message":"{\"retryAfterSeconds\":2}"}`)
		}
	}))
	defer srv.Close()

	reg := &RegionConfig{Name: RegionCN, AuthBase: srv.URL, ChatBase: srv.URL, OpenAPIBase: srv.URL}
	client := NewClient("pat-test", reg, WithAccountID("acc-1"), WithLabel("acc-1(cn)"))

	if err := client.EnsureFreshSession(context.Background()); err != nil {
		t.Fatalf("bootstrap failed: %v", err)
	}
	// First chat hits 401 -> force-refreshes once -> succeeds on attempt 2.
	if err := client.OpenStream(context.Background(), ChatURL(reg), []byte(`{}`), nil, func(string) error { return nil }); err != nil {
		t.Fatalf("expected OpenStream to recover via single ForceRefresh, got %v", err)
	}
	if got := jobTokenCalls.Load(); got != 2 {
		t.Errorf("jobTokenCalls = %d, want 2 (bootstrap + 1 ForceRefresh)", got)
	}

	// Next chat hits 10605 BusyError -> MUST return immediately without local retry so pool can fail over.
	err := client.OpenStream(context.Background(), ChatURL(reg), []byte(`{}`), nil, func(string) error { return nil })
	var busy *BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("expected *BusyError, got %v", err)
	}
	if got := chatCalls.Load(); got != 3 {
		t.Errorf("chatCalls = %d, want 3 (no local retry on 10605)", got)
	}
}

func TestClientChatStreamSyncAndMultimodalAndExternalModel(t *testing.T) {
	var seenHeaders http.Header
	var seenReq ChatRequestBody

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/algo/api/v3/user/jobToken":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id": "u1", "name": "n1", "securityOauthToken": "sot", "refreshToken": "rt",
				"expireTime": float64(time.Now().Add(24 * time.Hour).UnixMilli()),
			})
		case "/algo/api/v3/user/status":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"userType": "pro"})
		default:
			seenHeaders = r.Header.Clone()
			rawBody, _ := io.ReadAll(r.Body)
			plain, err := Decode(string(rawBody))
			if err != nil {
				t.Fatalf("Decode request body failed: %v", err)
			}
			_ = json.Unmarshal(plain, &seenReq)

			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"body":"{\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"hello \"}}]}"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12,\"credits\":0.4,\"billable\":true}}"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"body":"[DONE]"}`+"\n\n")
		}
	}))
	defer srv.Close()

	reg := &RegionConfig{Name: RegionGlobal, AuthBase: srv.URL, ChatBase: srv.URL, OpenAPIBase: srv.URL, NeedsOpenAPIToken: true}
	client := NewClient("pat", reg)
	entry := ModelEntry{
		ID:          "qwen4-max",
		Key:         "qmodel_latest",
		DisplayName: "Qwen4-Max",
		IsVL:        false,
		Thinking:    ThinkingMeta{HasConfig: true, CanDisable: true, Efforts: []string{"low", "high"}, DefaultOn: true},
	}

	// Non-VL model rejects images with *RequestParamError.
	err := client.Chat(context.Background(), httptest.NewRecorder(), map[string]interface{}{
		"model": "gl/qwen4-max",
		"messages": []interface{}{
			map[string]interface{}{
				"role": "user",
				"content": []interface{}{
					map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "data:image/png;base64,AAA"}},
				},
			},
		},
	}, ChatOptions{Entry: entry, ExternalModel: "gl/qwen4-max", ReasoningConfig: DefaultReasoningConfig()})
	var paramErr *RequestParamError
	if !errors.As(err, &paramErr) {
		t.Fatalf("expected *RequestParamError for image on non-VL model, got %v", err)
	}

	// Streaming request preserves "gl/qwen4-max" in SSE output while sending bare "qmodel_latest" upstream.
	var gotUsage *Usage
	rec := httptest.NewRecorder()
	err = client.Chat(context.Background(), rec, map[string]interface{}{
		"model":            "gl/qwen4-max",
		"stream":           true,
		"reasoning_effort": "medium",
		"stream_options":   map[string]interface{}{"include_usage": true},
		"messages":         []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
	}, ChatOptions{
		Entry:           entry,
		ExternalModel:   "gl/qwen4-max",
		ReasoningConfig: DefaultReasoningConfig(),
		UsageSink:       func(u *Usage) { gotUsage = u },
	})
	if err != nil {
		t.Fatalf("streaming Chat failed: %v", err)
	}
	if seenHeaders.Get("x-model-key") != "qmodel_latest" || seenReq.ModelConfig.Key != "qmodel_latest" {
		t.Errorf("upstream must receive bare key qmodel_latest, got header=%q body=%q", seenHeaders.Get("x-model-key"), seenReq.ModelConfig.Key)
	}
	if !strings.Contains(rec.Body.String(), `"model":"gl/qwen4-max"`) {
		t.Errorf("SSE output must preserve canonical external model gl/qwen4-max:\n%s", rec.Body.String())
	}
	if gotUsage == nil || gotUsage.Credits != 0.4 || !gotUsage.Billable {
		t.Errorf("unexpected usage sink payload: %+v", gotUsage)
	}

	// Non-streaming request returns JSON chat.completion with gl/qwen4-max.
	recSync := httptest.NewRecorder()
	err = client.Chat(context.Background(), recSync, map[string]interface{}{
		"model":    "gl/qwen4-max",
		"stream":   false,
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
	}, ChatOptions{
		Entry:           entry,
		ExternalModel:   "gl/qwen4-max",
		ReasoningConfig: DefaultReasoningConfig(),
	})
	if err != nil {
		t.Fatalf("sync Chat failed: %v", err)
	}
	var syncResp map[string]interface{}
	if err := json.Unmarshal(recSync.Body.Bytes(), &syncResp); err != nil {
		t.Fatalf("unmarshal sync resp: %v", err)
	}
	if syncResp["model"] != "gl/qwen4-max" {
		t.Errorf("sync response model = %v, want gl/qwen4-max", syncResp["model"])
	}
}

func TestCheckinAndRiskAndTransform(t *testing.T) {
	// RiskIdentity test with fake executable/script? Use ReadRiskIdentity on missing path -> nil,
	// and validate CheckinWithBearer against httptest.
	t.Setenv("QODER_RUNTIME_INFO", filepath.Join(t.TempDir(), "missing-runtime-info"))
	if r := ReadRiskIdentity(context.Background()); r != nil {
		t.Errorf("expected nil RiskIdentity when helper missing, got %+v", r)
	}

	// Create a valid temp fake json-printing script? On Windows .bat/.cmd works, or test RiskIdentity.Valid directly.
	if (&RiskIdentity{MachineToken: "a", MachineType: "b"}).Valid() {
		t.Error("partial RiskIdentity should not be Valid")
	}
	if !(&RiskIdentity{MachineToken: "a", MachineType: "b", MachineCode: "c"}).Valid() {
		t.Error("complete RiskIdentity should be Valid")
	}

	// CheckinWithBearer test
	var claimed atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sash/api/v1/me/campaigns":
			status := "CLAIMABLE"
			if claimed.Load() {
				status = "CLAIMED"
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"campaigns": []interface{}{
					map[string]interface{}{
						"campaignId":  "daily-1",
						"actionType":  "CLAIM_BENEFIT",
						"claimStatus": status,
						"benefit":     map[string]interface{}{"kind": "CREDITS", "amount": 100},
					},
				},
			})
		case "/sash/api/v1/me/campaigns/daily-1/claim":
			claimed.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "CLAIMED"})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	sess := NewSession(AuthIdentity{UID: "u"}, "mid", "mtok", "mtype")
	reg := &RegionConfig{Name: RegionCN, OpenAPIBase: srv.URL}
	res, err := CheckinWithBearer(context.Background(), sess, reg, "jt-token", nil)
	if err != nil {
		t.Fatalf("CheckinWithBearer failed: %v", err)
	}
	if res.Status != "success" || res.RewardCredits != 100 {
		t.Errorf("unexpected checkin result: %+v", res)
	}

	// Second call sees CLAIMED -> already
	res2, err := CheckinWithBearer(context.Background(), sess, reg, "jt-token", nil)
	if err != nil || res2.Status != "already" {
		t.Errorf("second checkin = (%+v, %v), want already", res2, err)
	}

	// Transform: developer role -> system, multimodal user message, billable=false extraction.
	qMsgs := BuildQoderMessages([]map[string]interface{}{
		{"role": "developer", "content": "sys instruction"},
		{"role": "user", "content": []interface{}{
			map[string]interface{}{"type": "text", "text": "look"},
			map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "https://img/a.png"}},
		}},
	}, "", false)
	if len(qMsgs) != 2 || qMsgs[0].Role != "system" || len(qMsgs[1].Contents) != 2 {
		t.Fatalf("unexpected BuildQoderMessages output: %+v", qMsgs)
	}

	delta := ExtractDelta(`{"body":"{\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3,\"total_tokens\":8,\"credits\":0,\"billable\":false}}"}`)
	if delta.Usage == nil || delta.Usage.Billable || delta.Usage.TotalTokens != 8 {
		t.Errorf("unexpected ExtractDelta usage: %+v", delta.Usage)
	}

	// Unused os import guard if needed
	_ = os.DevNull
}

func TestClientProbeAccountStatusGlobalOpenAPIRetryAndMidStreamError(t *testing.T) {
	var quotaCalls atomic.Int32
	var tokenExchanges atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/algo/api/v3/user/jobToken":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id": "u-gl", "name": "gl-user", "securityOauthToken": "cosy-tok", "refreshToken": "rt",
				"expireTime": float64(time.Now().Add(24 * time.Hour).UnixMilli()),
			})
		case "/algo/api/v3/user/status":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"userType": "pro", "plan": "PLAN_TIER_PRO", "userTag": "Pro", "nextResetAt": float64(1800000000000),
			})
		case "/api/v1/jobToken/exchange":
			n := tokenExchanges.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"token": "jt-" + string(rune('0'+n)), "refresh_token": "jrt", "expires_in": 3600000,
			})
		case "/api/v1/jobToken/refresh":
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"code":"REFRESH_EXPIRED"}`)
		case "/api/v2/quota/usage":
			if quotaCalls.Add(1) == 1 {
				w.WriteHeader(401)
				_, _ = io.WriteString(w, `{"code":"TOKEN_EXPIRE"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"userId": "u-gl", "userType": "pro", "isQuotaExceeded": false,
				"userQuota":  map[string]interface{}{"total": 2000, "used": 100, "remaining": 1900},
				"addOnQuota": map[string]interface{}{"total": 500, "used": 0, "remaining": 500},
			})
		default:
			// Chat stream emits content first, then hits in-stream 429 error before [DONE].
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"body":"{\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}"}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"body":"{\"code\":\"provider_error\",\"message\":\"rate limit\"}","statusCodeValue":429}`+"\n\n")
			_, _ = io.WriteString(w, "event:error\n\n")
		}
	}))
	defer srv.Close()

	reg := &RegionConfig{Name: RegionGlobal, AuthBase: srv.URL, ChatBase: srv.URL, OpenAPIBase: srv.URL, NeedsOpenAPIToken: true}
	client := NewClient("pat-gl", reg)

	st, err := client.ProbeAccountStatus(context.Background())
	if err != nil {
		t.Fatalf("ProbeAccountStatus failed: %v", err)
	}
	if st == nil || st.UserQuota == nil || st.UserQuota.Remaining != 1900 || st.AddOnQuota == nil || st.AddOnQuota.Remaining != 500 {
		t.Fatalf("unexpected AccountStatus: %+v", st)
	}
	if got := tokenExchanges.Load(); got != 2 {
		t.Errorf("expected 2 OpenAPI token exchanges (initial + 401 retry), got %d", got)
	}

	rec := httptest.NewRecorder()
	entry := ModelEntry{ID: "gpt-5.4", Key: "gpt54", DisplayName: "GPT-5.4"}
	err = client.Chat(context.Background(), rec, map[string]interface{}{
		"model":    "gl/gpt-5.4",
		"stream":   true,
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
	}, ChatOptions{Entry: entry, ExternalModel: "gl/gpt-5.4", ReasoningConfig: DefaultReasoningConfig()})
	cls := ClassifyChatError(err)
	if cls.Kind != ErrKindStreamReported || cls.EffectivePenaltyKind() != ErrKindModelRate || cls.HTTPStatus != 200 {
		t.Fatalf("expected ErrKindStreamReported(ErrKindModelRate), got %+v (err=%v)", cls, err)
	}
	if !strings.Contains(rec.Body.String(), "partial") {
		t.Errorf("expected partial SSE content in body:\n%s", rec.Body.String())
	}
}
