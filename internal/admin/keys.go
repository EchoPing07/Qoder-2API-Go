package admin

import (
	"errors"
	"net/http"
	"strings"

	"qoder2api/internal/store"
)

func (a *Admin) handleListKeys(w http.ResponseWriter, _ *http.Request) {
	keys, err := a.keys.List()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if keys == nil {
		keys = []store.APIKey{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (a *Admin) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key  string `json:"key"`
		Note string `json:"note"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	entry, err := a.keys.Create(body.Key, body.Note)
	if err != nil {
		if errors.Is(err, store.ErrDuplicateKey) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, entry)
}

func (a *Admin) handleKeyNote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 id 参数")
		return
	}
	if err := a.keys.UpdateNote(id, body.Note); err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *Admin) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少 id 参数")
		return
	}
	if err := a.keys.Delete(id); err != nil {
		if errors.Is(err, store.ErrKeyNotFound) {
			writeJSONError(w, http.StatusNotFound, err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
