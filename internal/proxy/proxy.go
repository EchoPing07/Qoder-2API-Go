// Package proxy implements the OpenAI-compatible HTTP endpoints
// (/v1/chat/completions, /v1/models, /v1/credits, /health) and CORS middleware.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"qoder2api/internal/apikey"
	"qoder2api/internal/config"
	"qoder2api/internal/pool"
	"qoder2api/internal/store"
	"qoder2api/internal/upstream"
)

const (
	// maxChatBodyBytes caps /v1/chat/completions payloads at 48 MiB (D12).
	maxChatBodyBytes = 48 << 20
	recordQueueSize  = 256
)

// ChatFunc executes a single upstream chat request for an account.
// When nil on Handler, (*upstream.Client).Chat is invoked.
type ChatFunc func(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error

// Option configures optional Handler behavior (intended for tests).
type Option func(*Handler)

// WithChatFunc overrides upstream chat execution for unit tests.
func WithChatFunc(fn ChatFunc) Option {
	return func(h *Handler) {
		h.chatFn = fn
	}
}

type recordJob struct {
	log  *store.RequestLog
	stat *store.StatDelta
}

// Handler serves /v1/chat/completions, /v1/models, /v1/credits, and /health.
type Handler struct {
	cfg     *config.Manager
	st      *store.Store
	keys    *apikey.Manager
	catalog *upstream.CatalogManager
	pool    *pool.Manager
	chatFn  ChatFunc

	recMu     sync.RWMutex
	recClosed bool
	recCh     chan recordJob
	recDone   chan struct{}
	closeOnce sync.Once
}

// New constructs a proxy Handler and starts its buffered async log/stat persistence worker.
func New(cfg *config.Manager, st *store.Store, keys *apikey.Manager, catalog *upstream.CatalogManager, p *pool.Manager, opts ...Option) *Handler {
	h := &Handler{
		cfg:     cfg,
		st:      st,
		keys:    keys,
		catalog: catalog,
		pool:    p,
		recCh:   make(chan recordJob, recordQueueSize),
		recDone: make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	go h.recordWorker()
	return h
}

// Close stops accepting new log/stat records and drains any queued writes before returning.
// Safe to call multiple times.
func (h *Handler) Close() {
	if h == nil {
		return
	}
	h.closeOnce.Do(func() {
		h.recMu.Lock()
		h.recClosed = true
		close(h.recCh)
		h.recMu.Unlock()
		<-h.recDone
	})
}

func (h *Handler) recordWorker() {
	defer close(h.recDone)
	for job := range h.recCh {
		if h.st == nil {
			continue
		}
		if job.log != nil {
			if err := h.st.InsertLog(job.log); err != nil {
				slog.Error("proxy: insert request log failed", "error", err)
			}
		}
		if job.stat != nil {
			if err := h.st.RecordRequestStat(*job.stat); err != nil {
				slog.Error("proxy: record request stat failed", "error", err)
			}
		}
	}
}

func (h *Handler) enqueueRecord(logEntry *store.RequestLog, statDelta *store.StatDelta) {
	if h == nil || h.st == nil || (logEntry == nil && statDelta == nil) {
		return
	}
	if logEntry != nil && logEntry.CreatedAt == 0 {
		logEntry.CreatedAt = time.Now().Unix()
	}
	if statDelta != nil && statDelta.UpdatedAt == 0 {
		statDelta.UpdatedAt = time.Now().Unix()
	}
	h.recMu.RLock()
	defer h.recMu.RUnlock()
	if h.recClosed {
		return
	}
	select {
	case h.recCh <- recordJob{log: logEntry, stat: statDelta}:
	default:
		slog.Warn("proxy: record queue full, dropping request log/stat")
	}
}

// RegisterRoutes registers the OpenAI-compatible API and health routes on mux using Go 1.22+ patterns.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.HandleFunc("POST /v1/chat/completions", h.ChatCompletions)
	mux.HandleFunc("GET /v1/models", h.Models)
	mux.HandleFunc("GET /v1/credits", h.Credits)
	mux.HandleFunc("GET /health", h.Health)
}

// Health handles GET /health.
func (h *Handler) Health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Models handles GET /v1/models.
// Requires Bearer API key authentication (D3) and returns models dynamically
// for active configured regions with lowercase canonical IDs (gl/ prefix on global)
// without incrementing any account request counter.
func (h *Handler) Models(w http.ResponseWriter, r *http.Request) {
	if !h.authenticate(w, r, nil) {
		return
	}
	var regions []string
	if h.pool != nil {
		regions = h.pool.ActiveRegions()
	}
	var payload map[string]interface{}
	if h.catalog != nil {
		payload = h.catalog.ModelsPayload(r.Context(), regions)
	} else {
		payload = map[string]interface{}{
			"object": "list",
			"data":   []map[string]interface{}{},
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

// Credits handles GET /v1/credits.
// Enabled by default via CreditsEndpointEnabled; requires Bearer API key auth
// and returns the aggregated available credits across all usable pool accounts.
// To work zero-config with clients expecting OpenRouter-style keys (such as
// `data.total_usage` or `data.total_credits`), total_usage, total_credits,
// remaining, and total_remaining all report the total available credits.
func (h *Handler) Credits(w http.ResponseWriter, r *http.Request) {
	if !h.creditsEndpointEnabled() {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "endpoint_disabled", "Credits endpoint is disabled")
		return
	}
	if !h.authenticate(w, r, nil) {
		return
	}
	var sum pool.CreditsSummary
	if h.pool != nil {
		sum = h.pool.CreditsSummary()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"total_credits":      sum.TotalRemaining,
			"total_usage":        sum.TotalRemaining,
			"remaining":          sum.TotalRemaining,
			"total_remaining":    sum.TotalRemaining,
			"total_cap":          sum.TotalCap,
			"cn_remaining":       sum.CNRemaining,
			"global_remaining":   sum.GlobalRemaining,
			"available_accounts": sum.AvailableAccounts,
			"total_accounts":     sum.TotalAccounts,
		},
	})
}

func (h *Handler) creditsEndpointEnabled() bool {
	if h == nil || h.cfg == nil {
		return config.DefaultCreditsEndpointEnabled
	}
	return h.cfg.Get().CreditsEndpointEnabled
}

// ChatCompletions handles POST /v1/chat/completions.
func (h *Handler) ChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	var keyInfo apikey.KeyInfo
	if !h.authenticate(w, r, &keyInfo) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxChatBodyBytes)
	var reqBody map[string]any
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&reqBody); err != nil {
		msg := "Invalid JSON body: " + err.Error()
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			msg = fmt.Sprintf("Request body exceeds maximum size of %d bytes", maxChatBodyBytes)
		}
		h.recordValidationFailure(start, keyInfo, "", "", false, http.StatusBadRequest, msg)
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_error", msg)
		return
	}

	streamWanted, _ := reqBody["stream"].(bool)
	rawModel, modelOK := reqBody["model"].(string)
	if !modelOK || strings.TrimSpace(rawModel) == "" {
		msg := "model is required and cannot be empty"
		h.recordValidationFailure(start, keyInfo, "", "", streamWanted, http.StatusBadRequest, msg)
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", msg)
		return
	}

	region, bareModel, extModel, err := upstream.ParseModelRegion(rawModel)
	if err != nil {
		h.recordValidationFailure(start, keyInfo, "", strings.ToLower(strings.TrimSpace(rawModel)), streamWanted, http.StatusBadRequest, err.Error())
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_model", err.Error())
		return
	}

	if h.catalog == nil {
		msg := fmt.Sprintf("Unsupported model '%s' (model catalog unavailable)", extModel)
		h.recordValidationFailure(start, keyInfo, region, extModel, streamWanted, http.StatusBadRequest, msg)
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_model", msg)
		return
	}

	entry, err := h.catalog.Resolve(r.Context(), region, bareModel)
	if err != nil {
		classified := upstream.ClassifyChatError(err)
		status := classified.HTTPStatus
		if status <= 0 {
			status = http.StatusBadRequest
		}
		errType := classified.ErrType
		if errType == "" {
			errType = "invalid_request_error"
		}
		code := errorCodeForClassified(classified)
		if errors.As(err, new(*upstream.UnsupportedModelError)) {
			code = "unsupported_model"
		}
		h.recordValidationFailure(start, keyInfo, region, extModel, streamWanted, status, classified.Message)
		writeOpenAIError(w, status, errType, code, classified.Message)
		return
	}

	// Read live config before any pool lock (§6.4 lock ordering) and validate
	// reasoning_effort upfront before entering the account failover loop.
	reasoningCfg := h.currentReasoningConfig()
	if _, err := upstream.ResolveReasoning(reqBody, entry.Thinking, reasoningCfg); err != nil {
		h.recordValidationFailure(start, keyInfo, region, extModel, streamWanted, http.StatusBadRequest, err.Error())
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_error", err.Error())
		return
	}

	if h.pool == nil {
		msg := fmt.Sprintf("No accounts configured for region %q (pool uninitialized)", region)
		h.recordAttemptOutcome(start, keyInfo, "", "", region, extModel, streamWanted, nil, http.StatusServiceUnavailable, false, msg)
		writeOpenAIError(w, http.StatusServiceUnavailable, "service_unavailable", "pool_exhausted", msg)
		return
	}

	sessionKey := pool.ExtractSessionKey(r.Header, reqBody, keyInfo.ID)
	maxRetry := h.pool.MaxRetry()
	tried := make(map[string]bool)

	var (
		hasLastAttempt  bool
		lastClassified  upstream.ClassifiedError
		lastAccountID   string
		lastAccountNote string
	)

	for attempt := 0; attempt <= maxRetry; attempt++ {
		res, ok := h.pool.Resolve(region, sessionKey, extModel, tried)
		if !ok {
			if hasLastAttempt {
				h.writeClassifiedFailure(w, lastClassified)
				h.recordAttemptOutcome(start, keyInfo, lastAccountID, lastAccountNote, region, extModel, streamWanted, nil, lastClassified.HTTPStatus, false, lastClassified.Message)
				return
			}
			msg := h.poolExhaustedMessage(region, extModel)
			h.recordAttemptOutcome(start, keyInfo, "", "", region, extModel, streamWanted, nil, http.StatusServiceUnavailable, false, msg)
			writeOpenAIError(w, http.StatusServiceUnavailable, "service_unavailable", "pool_exhausted", msg)
			return
		}

		done, classified, usage := h.executeAttempt(w, r, res, region, extModel, sessionKey, entry, reqBody, reasoningCfg, streamWanted)
		if done {
			if classified.Kind == upstream.ErrKindNone {
				var totalTokens int64
				var credits float64
				var billable bool
				if usage != nil {
					totalTokens = int64(usage.TotalTokens)
					credits = usage.Credits
					billable = usage.Billable
				}
				h.pool.NoteSuccess(res.AccountID, sessionKey, extModel, res.Overflowed, credits, billable)
				h.keys.RecordUsage(keyInfo.ID, totalTokens)
				h.recordAttemptOutcome(start, keyInfo, res.AccountID, res.AccountNote, region, extModel, streamWanted, usage, http.StatusOK, true, "")
				return
			}

			// ErrKindStreamReported: headers/bytes already sent; do not retry, but still record penalty/log/stats.
			h.pool.NoteError(res.AccountID, sessionKey, extModel, classified)
			h.recordAttemptOutcome(start, keyInfo, res.AccountID, res.AccountNote, region, extModel, streamWanted, usage, http.StatusOK, false, classified.Message)
			return
		}

		h.pool.NoteError(res.AccountID, sessionKey, extModel, classified)
		if classified.Kind.Retryable() && attempt < maxRetry {
			tried[res.AccountID] = true
			hasLastAttempt = true
			lastClassified = classified
			lastAccountID = res.AccountID
			lastAccountNote = res.AccountNote
			slog.Info("proxy: failing over to another account",
				"region", region,
				"model", extModel,
				"failed_account", res.AccountID,
				"kind", classified.Kind.String(),
				"attempt", attempt+1,
			)
			continue
		}

		h.writeClassifiedFailure(w, classified)
		h.recordAttemptOutcome(start, keyInfo, res.AccountID, res.AccountNote, region, extModel, streamWanted, usage, classified.HTTPStatus, false, classified.Message)
		return
	}
}

func (h *Handler) executeAttempt(
	w http.ResponseWriter,
	r *http.Request,
	res pool.ResolveResult,
	region, extModel, sessionKey string,
	entry upstream.ModelEntry,
	reqBody map[string]any,
	reasoningCfg upstream.ReasoningConfig,
	streamWanted bool,
) (done bool, classified upstream.ClassifiedError, usage *upstream.Usage) {
	h.pool.AcquireInflight(res.AccountID)
	defer h.pool.ReleaseInflight(res.AccountID)

	opts := upstream.ChatOptions{
		Entry:           entry,
		ExternalModel:   extModel,
		ReasoningConfig: reasoningCfg,
		UsageSink: func(u *upstream.Usage) {
			if u != nil {
				usage = u
			}
		},
	}

	err := h.callChat(r.Context(), res.Client, w, reqBody, opts)
	if err == nil {
		return true, upstream.ClassifiedError{Kind: upstream.ErrKindNone, HTTPStatus: http.StatusOK}, usage
	}

	classified = upstream.ClassifyChatError(err)
	if classified.Kind == upstream.ErrKindStreamReported {
		return true, classified, usage
	}
	return false, classified, usage
}

func (h *Handler) callChat(ctx context.Context, client *upstream.Client, w http.ResponseWriter, reqBody map[string]any, opts upstream.ChatOptions) error {
	if h.chatFn != nil {
		return h.chatFn(ctx, client, w, reqBody, opts)
	}
	if client == nil {
		return errors.New("upstream client is nil")
	}
	return client.Chat(ctx, w, reqBody, opts)
}

func (h *Handler) authenticate(w http.ResponseWriter, r *http.Request, out *apikey.KeyInfo) bool {
	if h.keys == nil {
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_request_error", "invalid_api_key", "API key manager not configured")
		return false
	}
	info, ok := h.keys.AuthenticateRequest(w, r)
	if !ok {
		return false
	}
	if out != nil {
		*out = info
	}
	return true
}

func (h *Handler) currentReasoningConfig() upstream.ReasoningConfig {
	if h.cfg == nil {
		return upstream.DefaultReasoningConfig()
	}
	c := h.cfg.Get()
	return upstream.ReasoningConfig{
		GuardEnabled: c.ReasoningGuardEnabled,
		MismatchMode: c.ReasoningMismatchMode,
		NoneFallback: c.ReasoningNoneFallback,
	}
}

func (h *Handler) poolExhaustedMessage(region, extModel string) string {
	if !h.pool.HasRegionAccounts(region) {
		return fmt.Sprintf("No accounts configured for region %q (model %q).", region, extModel)
	}
	return fmt.Sprintf("No available accounts for region %q (model %q): all accounts are disabled or cooling down.", region, extModel)
}

func (h *Handler) writeClassifiedFailure(w http.ResponseWriter, c upstream.ClassifiedError) {
	status := c.HTTPStatus
	if status <= 0 {
		status = http.StatusBadGateway
	}
	errType := c.ErrType
	if errType == "" {
		errType = "upstream_error"
	}
	if c.RetryAfter > 0 && (status == http.StatusTooManyRequests || c.Kind == upstream.ErrKindBusy || c.Kind == upstream.ErrKindModelRate) {
		if secs := upstream.FormatRetryAfterSeconds(c.RetryAfter); secs != "" {
			w.Header().Set("Retry-After", secs)
		}
	}
	writeOpenAIError(w, status, errType, errorCodeForClassified(c), c.Message)
}

func errorCodeForClassified(c upstream.ClassifiedError) string {
	switch c.Kind {
	case upstream.ErrKindBadParams:
		return "invalid_request_error"
	case upstream.ErrKindQuotaExhausted:
		return "insufficient_quota"
	case upstream.ErrKindBusy:
		return "upstream_busy"
	case upstream.ErrKindModelRate:
		return "rate_limit_exceeded"
	case upstream.ErrKindTransport:
		if c.ClientCanceled {
			return "client_canceled"
		}
		return "upstream_unavailable"
	default:
		return "upstream_error"
	}
}

func (h *Handler) recordValidationFailure(start time.Time, keyInfo apikey.KeyInfo, region, extModel string, stream bool, status int, errMsg string) {
	h.enqueueRecord(&store.RequestLog{
		KeyID:      keyInfo.ID,
		KeyNote:    keyInfo.Note,
		Region:     region,
		Model:      extModel,
		Stream:     stream,
		DurationMs: time.Since(start).Milliseconds(),
		StatusCode: status,
		ErrorMsg:   truncRunes(errMsg, 500),
		CreatedAt:  time.Now().Unix(),
	}, nil)
}

func (h *Handler) recordAttemptOutcome(
	start time.Time,
	keyInfo apikey.KeyInfo,
	accountID, accountNote, region, extModel string,
	stream bool,
	usage *upstream.Usage,
	status int,
	success bool,
	errMsg string,
) {
	nowUnix := time.Now().Unix()
	var (
		promptTokens     int
		completionTokens int
		totalTokens      int
		cachedTokens     int
		credits          float64
		billable         bool
	)
	if usage != nil {
		promptTokens = usage.PromptTokens
		completionTokens = usage.CompletionTokens
		totalTokens = usage.TotalTokens
		cachedTokens = usage.CachedPromptTokens()
		credits = usage.Credits
		billable = usage.Billable
	}

	logEntry := &store.RequestLog{
		KeyID:            keyInfo.ID,
		KeyNote:          keyInfo.Note,
		AccountID:        accountID,
		AccountNote:      accountNote,
		Region:           region,
		Model:            extModel,
		Stream:           stream,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		TotalTokens:      totalTokens,
		CachedTokens:     cachedTokens,
		Credits:          credits,
		Billable:         billable,
		DurationMs:       time.Since(start).Milliseconds(),
		StatusCode:       status,
		ErrorMsg:         truncRunes(errMsg, 500),
		CreatedAt:        nowUnix,
	}

	statDelta := &store.StatDelta{
		AccountID:        accountID,
		Model:            extModel,
		Success:          success,
		Billed:           success && billable,
		PromptTokens:     int64(promptTokens),
		CompletionTokens: int64(completionTokens),
		CachedTokens:     int64(cachedTokens),
		Credits:          credits,
		UpdatedAt:        nowUnix,
	}

	h.enqueueRecord(logEntry, statDelta)
}

func writeOpenAIError(w http.ResponseWriter, status int, errType, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
			"code":    code,
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		http.Error(w, `{"error":{"message":"json encode failed","type":"server_error"}}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func truncRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
