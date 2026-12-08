package admin

import (
	"net/http"
	"strconv"
	"strings"

	"qoder2api/internal/store"
)

func (a *Admin) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.LogFilter{
		Model:     strings.TrimSpace(q.Get("model")),
		Region:    strings.ToLower(strings.TrimSpace(q.Get("region"))),
		AccountID: strings.TrimSpace(q.Get("account_id")),
		KeyID:     strings.TrimSpace(q.Get("key_id")),
		Page:      atoiDefault(q.Get("page"), 1),
		PageSize:  atoiDefault(q.Get("page_size"), 20),
	}
	switch v := strings.TrimSpace(q.Get("status")); v {
	case "error":
		f.Status = -1
	case "":
		// no status filter
	default:
		if n, err := strconv.Atoi(v); err == nil {
			f.Status = n
		}
	}

	res, err := a.store.QueryLogs(f)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func atoiDefault(s string, def int) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
