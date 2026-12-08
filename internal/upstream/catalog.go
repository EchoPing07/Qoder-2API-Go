package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCatalogFetchTimeout       = 8 * time.Second
	defaultCatalogListWaitTimeout    = 6 * time.Second
	defaultCatalogDebounceWindow     = 60 * time.Second
	defaultCatalogBackgroundInterval = 10 * time.Minute
	defaultCatalogManualAntiSpam     = 5 * time.Second
)

// ThinkingMeta captures a model's full thinking_config & reasoning metadata.
type ThinkingMeta struct {
	HasConfig     bool     `json:"has_config"`
	CanDisable    bool     `json:"can_disable"`
	CanEnable     bool     `json:"can_enable"`
	Efforts       []string `json:"efforts,omitempty"`
	DefaultEffort string   `json:"default_effort,omitempty"`
	DefaultOn     bool     `json:"default_on"`
}

// ModelEntry represents one parsed model from Qoder's /algo/api/v2/model/list.
type ModelEntry struct {
	ID              string       `json:"id"`
	Key             string       `json:"key"`
	DisplayName     string       `json:"display_name"`
	IsVL            bool         `json:"is_vl"`
	Thinking        ThinkingMeta `json:"thinking"`
	MaxOutputTokens int          `json:"max_output_tokens"`
	MaxInputTokens  int          `json:"max_input_tokens"`
	ContextOptions  []string     `json:"context_options,omitempty"`
	PriceFactor     float64      `json:"price_factor"`
	HasPrice        bool         `json:"has_price"`
	Status          string       `json:"status,omitempty"`
	IsFree          bool         `json:"is_free"`
	IsNew           bool         `json:"is_new"`
	Tags            []string     `json:"tags,omitempty"`
}

// RegionCatalog holds the immutable parsed catalog snapshot for one region.
type RegionCatalog struct {
	Region    string
	ByID      map[string]ModelEntry // lower(display_name) -> entry
	ByKey     map[string]ModelEntry // lower(internal key) -> entry
	Ordered   []ModelEntry
	FetchedAt time.Time
}

// RegionStatus describes the current cache & fetch state for one region.
type RegionStatus struct {
	Region        string    `json:"region"`
	Count         int       `json:"count"`
	FetchedAt     time.Time `json:"fetched_at"`
	LastAttemptAt time.Time `json:"last_attempt_at"`
	LastError     string    `json:"last_error,omitempty"`
	Inflight      bool      `json:"inflight"`
}

// UnsupportedModelError is returned when a model ID does not exist in the region's catalog.
type UnsupportedModelError struct {
	Region    string
	Model     string
	Supported string
}

func (e *UnsupportedModelError) Error() string {
	if e.Supported != "" {
		return "Unsupported model '" + e.Model + "'. Supported: " + e.Supported
	}
	return "Unsupported model '" + e.Model + "' (region '" + e.Region + "' catalog unavailable)"
}

// AccountFetcher provides available upstream clients for a given region ("cn" / "global").
type AccountFetcher interface {
	AvailableClients(region string) []*Client
}

// AccountFetcherFunc adapts a function to AccountFetcher.
type AccountFetcherFunc func(region string) []*Client

func (f AccountFetcherFunc) AvailableClients(region string) []*Client {
	return f(region)
}

// CatalogOption configures CatalogManager.
type CatalogOption func(*CatalogManager)

// WithFetchTimeout sets the independent background fetch timeout (default 8s).
func WithFetchTimeout(d time.Duration) CatalogOption {
	return func(m *CatalogManager) {
		if d > 0 {
			m.fetchTimeout = d
		}
	}
}

// WithListWaitTimeout sets how long ListForRegion waits on a triggered refresh before falling back to stale cache (default 6s).
func WithListWaitTimeout(d time.Duration) CatalogOption {
	return func(m *CatalogManager) {
		if d > 0 {
			m.listWaitTimeout = d
		}
	}
}

// WithDebounceWindow sets the per-region debounce window for ListForRegion and Resolve misses (default 60s).
func WithDebounceWindow(d time.Duration) CatalogOption {
	return func(m *CatalogManager) {
		if d >= 0 {
			m.debounceWindow = d
		}
	}
}

// WithBackgroundInterval sets the minimum interval between background refreshes (default 10m).
func WithBackgroundInterval(d time.Duration) CatalogOption {
	return func(m *CatalogManager) {
		if d >= 0 {
			m.backgroundInterval = d
		}
	}
}

// WithManualAntiSpam sets the anti-spam cooldown for manual force refreshes (default 5s).
func WithManualAntiSpam(d time.Duration) CatalogOption {
	return func(m *CatalogManager) {
		if d >= 0 {
			m.manualAntiSpam = d
		}
	}
}

// WithCatalogFetchFunc overrides upstream fetching (intended for unit tests).
func WithCatalogFetchFunc(fn func(ctx context.Context, region string) (map[string]interface{}, error)) CatalogOption {
	return func(m *CatalogManager) {
		m.customFetch = fn
	}
}

// WithCatalogClock overrides time.Now (intended for unit tests).
func WithCatalogClock(now func() time.Time) CatalogOption {
	return func(m *CatalogManager) {
		if now != nil {
			m.nowFn = now
		}
	}
}

type inflightFetch struct {
	done chan struct{}
	cat  *RegionCatalog
	err  error
}

type regionSlot struct {
	mu            sync.Mutex
	catalog       *RegionCatalog
	lastAttemptAt time.Time
	lastError     string
	inflight      *inflightFetch
	gen           uint64
}

// CatalogManager manages per-region dynamic model catalogs with singleflight deduplication,
// debounce, independent background context, and stale-while-revalidate caching.
type CatalogManager struct {
	fetcher AccountFetcher

	ctx    context.Context
	cancel context.CancelFunc

	fetchTimeout       time.Duration
	listWaitTimeout    time.Duration
	debounceWindow     time.Duration
	backgroundInterval time.Duration
	manualAntiSpam     time.Duration

	customFetch func(ctx context.Context, region string) (map[string]interface{}, error)
	nowFn       func() time.Time

	slots map[string]*regionSlot
}

// NewCatalogManager constructs a dual-region dynamic CatalogManager.
func NewCatalogManager(fetcher AccountFetcher, opts ...CatalogOption) *CatalogManager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &CatalogManager{
		fetcher:            fetcher,
		ctx:                ctx,
		cancel:             cancel,
		fetchTimeout:       defaultCatalogFetchTimeout,
		listWaitTimeout:    defaultCatalogListWaitTimeout,
		debounceWindow:     defaultCatalogDebounceWindow,
		backgroundInterval: defaultCatalogBackgroundInterval,
		manualAntiSpam:     defaultCatalogManualAntiSpam,
		nowFn:              time.Now,
		slots: map[string]*regionSlot{
			RegionCN:     {},
			RegionGlobal: {},
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m
}

// Close cancels any in-flight background catalog fetches.
func (m *CatalogManager) Close() {
	if m != nil && m.cancel != nil {
		m.cancel()
	}
}

func (m *CatalogManager) slotFor(region string) (*regionSlot, string) {
	norm := NormalizeRegion(region)
	return m.slots[norm], norm
}

func (m *CatalogManager) now() time.Time {
	return m.nowFn()
}

// Resolve resolves a lowercased bare model ID (or upstream key) in region.
// On cache miss, if the 60s debounce window has elapsed, it triggers one singleflight
// refresh (on an independent background context) and re-checks before returning
// *UnsupportedModelError.
func (m *CatalogManager) Resolve(ctx context.Context, region, bareModel string) (ModelEntry, error) {
	normRegion := NormalizeRegion(region)
	bareLower := strings.ToLower(strings.TrimSpace(bareModel))
	if bareLower == "" {
		return ModelEntry{}, &RequestParamError{Msg: "model is required and cannot be empty"}
	}

	if cat := m.cachedRef(normRegion); cat != nil {
		if entry, ok := lookupEntry(cat, bareLower); ok {
			return cloneModelEntry(entry), nil
		}
	}

	inf := m.triggerRefresh(normRegion, m.debounceWindow)
	if inf != nil {
		select {
		case <-inf.done:
		case <-ctx.Done():
			return ModelEntry{}, ctx.Err()
		}
	}

	cat := m.cachedRef(normRegion)
	if cat != nil {
		if entry, ok := lookupEntry(cat, bareLower); ok {
			return cloneModelEntry(entry), nil
		}
	}

	return ModelEntry{}, &UnsupportedModelError{
		Region:    normRegion,
		Model:     FormatExternalModel(normRegion, bareLower),
		Supported: formatSupportedList(normRegion, cat),
	}
}

// ResolveModel parses a client model ID (handling optional gl/ prefix and case folding)
// and resolves it against the target region's dynamic catalog.
func (m *CatalogManager) ResolveModel(ctx context.Context, rawModel string) (region string, entry ModelEntry, canonicalExt string, err error) {
	region, bareLower, canonicalExt, err := ParseModelRegion(rawModel)
	if err != nil {
		return "", ModelEntry{}, "", err
	}
	entry, err = m.Resolve(ctx, region, bareLower)
	if err != nil {
		return "", ModelEntry{}, "", err
	}
	return region, entry, canonicalExt, nil
}

// ListForRegion returns the cached models for region, refreshing if the 60s
// debounce window has elapsed (bounded by listWaitTimeout, degrading to stale cache on failure/timeout).
func (m *CatalogManager) ListForRegion(ctx context.Context, region string) ([]ModelEntry, RegionStatus, error) {
	_, norm := m.slotFor(region)
	inf := m.triggerRefresh(norm, m.debounceWindow)
	var waitErr error
	if inf != nil {
		timer := time.NewTimer(m.listWaitTimeout)
		select {
		case <-inf.done:
			timer.Stop()
			waitErr = inf.err
		case <-timer.C:
			// Degrade gracefully to stale cache.
		case <-ctx.Done():
			timer.Stop()
			return m.cachedEntries(norm), m.Status(norm), ctx.Err()
		}
	}
	return m.cachedEntries(norm), m.Status(norm), waitErr
}

// ModelsPayload builds the OpenAI /v1/models JSON payload across activeRegions concurrently.
func (m *CatalogManager) ModelsPayload(ctx context.Context, activeRegions []string) map[string]interface{} {
	regions := dedupRegions(activeRegions)
	type regionResult struct {
		region  string
		entries []ModelEntry
	}
	results := make([]regionResult, len(regions))
	var wg sync.WaitGroup
	for i, r := range regions {
		wg.Add(1)
		go func(idx int, reg string) {
			defer wg.Done()
			entries, _, _ := m.ListForRegion(ctx, reg)
			results[idx] = regionResult{region: reg, entries: entries}
		}(i, r)
	}
	wg.Wait()

	data := make([]map[string]interface{}, 0)
	for _, res := range results {
		for _, entry := range res.entries {
			data = append(data, map[string]interface{}{
				"id":       FormatExternalModel(res.region, entry.ID),
				"object":   "model",
				"created":  0,
				"owned_by": "qoder",
			})
		}
	}
	return map[string]interface{}{
		"object": "list",
		"data":   data,
	}
}

// BackgroundRefresh refreshes each active region whose lastAttemptAt is at least backgroundInterval (10m) old.
func (m *CatalogManager) BackgroundRefresh(ctx context.Context, activeRegions []string) {
	regions := dedupRegions(activeRegions)
	var wg sync.WaitGroup
	for _, r := range regions {
		inf := m.triggerRefresh(r, m.backgroundInterval)
		if inf == nil {
			continue
		}
		wg.Add(1)
		go func(f *inflightFetch) {
			defer wg.Done()
			select {
			case <-f.done:
			case <-ctx.Done():
			}
		}(inf)
	}
	wg.Wait()
}

// ForceRefreshRegion triggers an immediate refresh for region.
// When bypassAntiSpam is false (manual admin trigger), a 5s anti-spam cooldown applies.
// When bypassAntiSpam is true (first account added to region), cooldown is 0s.
func (m *CatalogManager) ForceRefreshRegion(ctx context.Context, region string, bypassAntiSpam bool) (*RegionCatalog, RegionStatus, error) {
	_, norm := m.slotFor(region)
	minInterval := m.manualAntiSpam
	if bypassAntiSpam {
		minInterval = 0
	}
	inf := m.triggerRefresh(norm, minInterval)
	var fetchErr error
	if inf != nil {
		select {
		case <-inf.done:
			fetchErr = inf.err
		case <-ctx.Done():
			return m.CachedCatalog(norm), m.Status(norm), ctx.Err()
		}
	}
	return m.CachedCatalog(norm), m.Status(norm), fetchErr
}

// ClearRegion drops cached catalog state for a region (e.g. when its last account is deleted).
func (m *CatalogManager) ClearRegion(region string) {
	slot, _ := m.slotFor(region)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	slot.gen++
	slot.catalog = nil
	slot.lastAttemptAt = time.Time{}
	slot.lastError = ""
}

// Status returns a snapshot of the region's catalog state without performing network I/O.
func (m *CatalogManager) Status(region string) RegionStatus {
	slot, norm := m.slotFor(region)
	slot.mu.Lock()
	defer slot.mu.Unlock()
	st := RegionStatus{
		Region:        norm,
		LastAttemptAt: slot.lastAttemptAt,
		LastError:     slot.lastError,
		Inflight:      slot.inflight != nil,
	}
	if slot.catalog != nil {
		st.Count = len(slot.catalog.Ordered)
		st.FetchedAt = slot.catalog.FetchedAt
	}
	return st
}

// CachedCatalog returns a cloned RegionCatalog snapshot without network I/O (or nil if empty).
func (m *CatalogManager) CachedCatalog(region string) *RegionCatalog {
	cat := m.cachedRef(region)
	if cat == nil {
		return nil
	}
	cp := &RegionCatalog{
		Region:    cat.Region,
		ByID:      make(map[string]ModelEntry, len(cat.ByID)),
		ByKey:     make(map[string]ModelEntry, len(cat.ByKey)),
		Ordered:   make([]ModelEntry, len(cat.Ordered)),
		FetchedAt: cat.FetchedAt,
	}
	for k, v := range cat.ByID {
		cp.ByID[k] = cloneModelEntry(v)
	}
	for k, v := range cat.ByKey {
		cp.ByKey[k] = cloneModelEntry(v)
	}
	for i, v := range cat.Ordered {
		cp.Ordered[i] = cloneModelEntry(v)
	}
	return cp
}

func (m *CatalogManager) cachedRef(region string) *RegionCatalog {
	slot, _ := m.slotFor(region)
	slot.mu.Lock()
	cat := slot.catalog
	slot.mu.Unlock()
	return cat
}

func (m *CatalogManager) cachedEntries(region string) []ModelEntry {
	cat := m.cachedRef(region)
	if cat == nil {
		return nil
	}
	out := make([]ModelEntry, len(cat.Ordered))
	for i, e := range cat.Ordered {
		out[i] = cloneModelEntry(e)
	}
	return out
}

func (m *CatalogManager) triggerRefresh(region string, minInterval time.Duration) *inflightFetch {
	slot, norm := m.slotFor(region)
	slot.mu.Lock()
	if slot.inflight != nil {
		inf := slot.inflight
		slot.mu.Unlock()
		return inf
	}
	if minInterval > 0 && !slot.lastAttemptAt.IsZero() && m.now().Sub(slot.lastAttemptAt) < minInterval {
		slot.mu.Unlock()
		return nil
	}
	inf := &inflightFetch{done: make(chan struct{})}
	slot.inflight = inf
	startGen := slot.gen
	slot.mu.Unlock()

	go m.runFetch(norm, slot, inf, startGen)
	return inf
}

func (m *CatalogManager) runFetch(region string, slot *regionSlot, inf *inflightFetch, startGen uint64) {
	fetchCtx, cancel := context.WithTimeout(m.ctx, m.fetchTimeout)
	defer cancel()

	cat, err := m.fetchRegionCatalog(fetchCtx, region)

	slot.mu.Lock()
	if slot.gen == startGen {
		slot.lastAttemptAt = m.now()
		if err == nil && cat != nil {
			slot.catalog = cat
			slot.lastError = ""
			inf.cat = cat
		} else {
			if err == nil {
				err = errors.New("empty model catalog returned")
			}
			slot.lastError = err.Error()
			inf.err = err
		}
	} else {
		inf.err = errors.New("region cleared during fetch")
	}
	slot.inflight = nil
	close(inf.done)
	slot.mu.Unlock()
}

func (m *CatalogManager) fetchRegionCatalog(ctx context.Context, region string) (*RegionCatalog, error) {
	if m.customFetch != nil {
		raw, err := m.customFetch(ctx, region)
		if err != nil {
			return nil, err
		}
		return ParseRegionCatalog(region, raw, m.now())
	}
	if m.fetcher == nil {
		return nil, fmt.Errorf("no account fetcher configured for region %s", region)
	}
	clients := m.fetcher.AvailableClients(region)
	if len(clients) == 0 {
		return nil, fmt.Errorf("no available accounts in region %s", region)
	}
	limit := 2
	if len(clients) < limit {
		limit = len(clients)
	}
	var lastErr error
	for i := 0; i < limit; i++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		raw, err := clients[i].FetchRawCatalog(ctx)
		if err != nil {
			lastErr = err
			continue
		}
		cat, err := ParseRegionCatalog(region, raw, m.now())
		if err != nil {
			lastErr = err
			continue
		}
		return cat, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("failed to fetch catalog for region %s", region)
	}
	return nil, lastErr
}

func lookupEntry(cat *RegionCatalog, bareLower string) (ModelEntry, bool) {
	if cat == nil {
		return ModelEntry{}, false
	}
	if e, ok := cat.ByID[bareLower]; ok {
		return e, true
	}
	if e, ok := cat.ByKey[bareLower]; ok {
		return e, true
	}
	return ModelEntry{}, false
}

func formatSupportedList(region string, cat *RegionCatalog) string {
	if cat == nil || len(cat.Ordered) == 0 {
		return ""
	}
	names := make([]string, 0, len(cat.Ordered))
	for _, e := range cat.Ordered {
		names = append(names, FormatExternalModel(region, e.ID))
	}
	return strings.Join(names, ", ")
}

func dedupRegions(regions []string) []string {
	seen := make(map[string]bool, len(regions))
	out := make([]string, 0, len(regions))
	for _, r := range regions {
		norm := NormalizeRegion(r)
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out
}

func cloneModelEntry(e ModelEntry) ModelEntry {
	cp := e
	if len(e.Thinking.Efforts) > 0 {
		cp.Thinking.Efforts = append([]string(nil), e.Thinking.Efforts...)
	}
	if len(e.ContextOptions) > 0 {
		cp.ContextOptions = append([]string(nil), e.ContextOptions...)
	}
	if len(e.Tags) > 0 {
		cp.Tags = append([]string(nil), e.Tags...)
	}
	return cp
}

// --- model/list JSON parsing ---

var errEmptyCatalog = errors.New("model/list produced no enabled models")

// ParseRegionCatalog parses a raw /algo/api/v2/model/list JSON map into a RegionCatalog.
// Scenes are merged in priority order ("chat", "app", then all other scenes sorted).
// Entries with key "auto" / "qbot-auto" or enable=false are excluded.
// MaxOutputTokens is populated ONLY when upstream returns a positive integer (0 otherwise).
func ParseRegionCatalog(region string, raw map[string]interface{}, fetchedAt time.Time) (*RegionCatalog, error) {
	if raw == nil {
		return nil, errEmptyCatalog
	}
	normRegion := NormalizeRegion(region)
	scenes := orderedScenes(raw)

	byID := make(map[string]ModelEntry)
	byKey := make(map[string]ModelEntry)
	ordered := make([]ModelEntry, 0)

	for _, scene := range scenes {
		list, ok := raw[scene].([]interface{})
		if !ok {
			continue
		}
		for _, item := range list {
			m, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if enableVal, hasEnable := m["enable"]; hasEnable && !boolFlagDefaultTrue(enableVal) {
				continue
			}
			key, _ := m["key"].(string)
			key = strings.TrimSpace(key)
			displayName, _ := m["display_name"].(string)
			displayName = strings.TrimSpace(displayName)
			if key == "" || displayName == "" {
				continue
			}
			keyLower := strings.ToLower(key)
			if keyLower == "auto" || keyLower == "qbot-auto" {
				continue
			}
			id := strings.ToLower(displayName)
			if _, seen := byID[id]; seen {
				continue
			}

			price, hasPrice := nonNegativeFloat(m["price_factor"])
			maxOut, _ := positiveInt(m["max_output_tokens"])
			maxIn, _ := positiveInt(m["max_input_tokens"])
			status, _ := m["status"].(string)

			entry := ModelEntry{
				ID:              id,
				Key:             key,
				DisplayName:     displayName,
				IsVL:            boolVal(m["is_vl"]),
				Thinking:        parseThinkingMeta(m),
				MaxOutputTokens: maxOut, // 0 if omitted or <= 0; NEVER 32000
				MaxInputTokens:  maxIn,
				ContextOptions:  parseContextOptions(m["context_config"]),
				PriceFactor:     price,
				HasPrice:        hasPrice,
				Status:          strings.TrimSpace(status),
				IsFree:          boolVal(m["is_free"]),
				IsNew:           boolVal(m["is_new"]),
				Tags:            parseStringSlice(m["tags"]),
			}
			byID[id] = entry
			if _, seenKey := byKey[keyLower]; !seenKey {
				byKey[keyLower] = entry
			}
			ordered = append(ordered, entry)
		}
	}

	if len(ordered) == 0 {
		return nil, errEmptyCatalog
	}
	return &RegionCatalog{
		Region:    normRegion,
		ByID:      byID,
		ByKey:     byKey,
		Ordered:   ordered,
		FetchedAt: fetchedAt,
	}, nil
}

func orderedScenes(raw map[string]interface{}) []string {
	scenes := make([]string, 0, len(raw))
	seen := make(map[string]bool, 2)
	for _, primary := range []string{"chat", "app"} {
		if _, ok := raw[primary]; ok {
			scenes = append(scenes, primary)
			seen[primary] = true
		}
	}
	rest := make([]string, 0, len(raw))
	for k := range raw {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(scenes, rest...)
}

func parseThinkingMeta(m map[string]interface{}) ThinkingMeta {
	meta := ThinkingMeta{}
	if tcRaw, ok := m["thinking_config"]; ok {
		if tcMap, isMap := tcRaw.(map[string]interface{}); isMap {
			meta.HasConfig = true
			disabledVal, hasDisabled := tcMap["disabled"]
			meta.CanDisable = hasDisabled && disabledVal != nil
			enabledVal, hasEnabled := tcMap["enabled"]
			meta.CanEnable = hasEnabled && enabledVal != nil

			disabledDefault := false
			if dm, ok := disabledVal.(map[string]interface{}); ok {
				disabledDefault = boolVal(dm["is_default"])
			}

			enabledDefaultSet := false
			enabledDefaultVal := false
			if em, ok := enabledVal.(map[string]interface{}); ok {
				if v, exists := em["is_default"]; exists {
					enabledDefaultSet = true
					enabledDefaultVal = boolVal(v)
				}
				if effortsMap, ok := em["efforts"].(map[string]interface{}); ok {
					efforts := make([]string, 0, len(effortsMap))
					for rawName, val := range effortsMap {
						name := strings.ToLower(strings.TrimSpace(rawName))
						if name == "" {
							continue
						}
						efforts = append(efforts, name)
						if ev, ok := val.(map[string]interface{}); ok && boolVal(ev["is_default"]) {
							meta.DefaultEffort = name
						}
					}
					SortEfforts(efforts)
					meta.Efforts = efforts
				}
			}

			if enabledDefaultSet {
				meta.DefaultOn = enabledDefaultVal && meta.CanEnable
			} else if disabledDefault && meta.CanDisable {
				meta.DefaultOn = false
			} else {
				meta.DefaultOn = meta.CanEnable
			}
			return meta
		}
		if tcRaw != nil {
			meta.DefaultOn = true
			return meta
		}
	}
	if v, present := m["is_reasoning"]; present {
		meta.DefaultOn = boolFlagDefaultTrue(v)
		return meta
	}
	meta.DefaultOn = true
	return meta
}

func parseContextOptions(v interface{}) []string {
	cfg, ok := v.(map[string]interface{})
	if !ok || len(cfg) == 0 {
		return nil
	}
	type ctxOpt struct {
		label      string
		tokenCount int
	}
	opts := make([]ctxOpt, 0, len(cfg))
	for k, val := range cfg {
		label := strings.TrimSpace(k)
		if label == "" {
			continue
		}
		tc := 0
		if m, ok := val.(map[string]interface{}); ok {
			tc, _ = positiveInt(m["token_count"])
		}
		opts = append(opts, ctxOpt{label: label, tokenCount: tc})
	}
	sort.Slice(opts, func(i, j int) bool {
		if opts[i].tokenCount != opts[j].tokenCount {
			if opts[i].tokenCount == 0 {
				return false
			}
			if opts[j].tokenCount == 0 {
				return true
			}
			return opts[i].tokenCount < opts[j].tokenCount
		}
		return opts[i].label < opts[j].label
	})
	out := make([]string, len(opts))
	for i, o := range opts {
		out[i] = o.label
	}
	return out
}

func parseStringSlice(v interface{}) []string {
	raw, ok := v.([]interface{})
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			s = strings.TrimSpace(s)
			if s != "" {
				out = append(out, s)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func boolVal(v interface{}) bool {
	b, _ := v.(bool)
	return b
}

func boolFlagDefaultTrue(v interface{}) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return !(s == "false" || s == "0")
	case float64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case nil:
		return true
	default:
		return true
	}
}

func positiveInt(v interface{}) (int, bool) {
	switch x := v.(type) {
	case float64:
		if n := int(x); float64(n) == x && n > 0 {
			return n, true
		}
	case int:
		if x > 0 {
			return x, true
		}
	case json.Number:
		if n, err := x.Int64(); err == nil && n > 0 {
			return int(n), true
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

func nonNegativeFloat(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if x >= 0 {
			return x, true
		}
	case int:
		if x >= 0 {
			return float64(x), true
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && f >= 0 {
			return f, true
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil && f >= 0 {
			return f, true
		}
	}
	return 0, false
}
