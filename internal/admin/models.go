package admin

import (
	"net/http"
	"sync"
	"time"

	"qoder2api/internal/upstream"
)

type modelView struct {
	ID              string                `json:"id"`
	DisplayName     string                `json:"display_name"`
	Key             string                `json:"key"`
	Region          string                `json:"region"`
	PriceFactor     float64               `json:"price_factor"`
	HasPrice        bool                  `json:"has_price"`
	IsFree          bool                  `json:"is_free"`
	IsNew           bool                  `json:"is_new"`
	IsVL            bool                  `json:"is_vl"`
	MaxInputTokens  int                   `json:"max_input_tokens"`
	MaxOutputTokens int                   `json:"max_output_tokens"`
	ContextOptions  []string              `json:"context_options"`
	Thinking        upstream.ThinkingMeta `json:"thinking"`
	Status          string                `json:"status"`
	Tags            []string              `json:"tags"`
}

type regionModelsView struct {
	Region        string      `json:"region"`
	HasAccounts   bool        `json:"has_accounts"`
	Count         int         `json:"count"`
	FetchedAt     string      `json:"fetched_at"`
	LastAttemptAt string      `json:"last_attempt_at"`
	LastError     string      `json:"last_error"`
	Inflight      bool        `json:"inflight"`
	Models        []modelView `json:"models"`
}

func formatTimeOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (a *Admin) buildRegionView(region string) regionModelsView {
	hasAccounts := a.pool != nil && a.pool.HasRegionAccounts(region)
	view := regionModelsView{
		Region:      region,
		HasAccounts: hasAccounts,
		Models:      []modelView{},
	}
	if a.catalog == nil {
		return view
	}

	st := a.catalog.Status(region)
	view.Count = st.Count
	view.FetchedAt = formatTimeOrEmpty(st.FetchedAt)
	view.LastAttemptAt = formatTimeOrEmpty(st.LastAttemptAt)
	view.LastError = st.LastError
	view.Inflight = st.Inflight

	cat := a.catalog.CachedCatalog(region)
	if cat == nil || len(cat.Ordered) == 0 {
		return view
	}

	models := make([]modelView, 0, len(cat.Ordered))
	for _, entry := range cat.Ordered {
		ctxOpts := entry.ContextOptions
		if ctxOpts == nil {
			ctxOpts = []string{}
		}
		tags := entry.Tags
		if tags == nil {
			tags = []string{}
		}
		thinking := entry.Thinking
		if thinking.Efforts != nil {
			thinking.Efforts = append([]string(nil), thinking.Efforts...)
		}
		models = append(models, modelView{
			ID:              upstream.FormatExternalModel(region, entry.ID),
			DisplayName:     entry.DisplayName,
			Key:             entry.Key,
			Region:          region,
			PriceFactor:     entry.PriceFactor,
			HasPrice:        entry.HasPrice,
			IsFree:          entry.IsFree,
			IsNew:           entry.IsNew,
			IsVL:            entry.IsVL,
			MaxInputTokens:  entry.MaxInputTokens,
			MaxOutputTokens: entry.MaxOutputTokens,
			ContextOptions:  ctxOpts,
			Thinking:        thinking,
			Status:          entry.Status,
			Tags:            tags,
		})
	}
	view.Models = models
	view.Count = len(models)
	return view
}

func (a *Admin) buildModelsResponse() map[string]any {
	return map[string]any{
		"regions": map[string]regionModelsView{
			upstream.RegionCN:     a.buildRegionView(upstream.RegionCN),
			upstream.RegionGlobal: a.buildRegionView(upstream.RegionGlobal),
		},
	}
}

func (a *Admin) handleModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.buildModelsResponse())
}

func (a *Admin) handleModelsRefresh(w http.ResponseWriter, r *http.Request) {
	var body struct{}
	if err := readOptionalJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	if a.catalog != nil {
		active := a.pool.ActiveRegions()
		var wg sync.WaitGroup
		for _, reg := range active {
			wg.Add(1)
			go func(region string) {
				defer wg.Done()
				_, _, _ = a.catalog.ForceRefreshRegion(r.Context(), region, false)
			}(reg)
		}
		wg.Wait()
	}
	writeJSON(w, http.StatusOK, a.buildModelsResponse())
}
