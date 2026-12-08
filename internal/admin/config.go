package admin

import (
	"net/http"
	"strings"

	"qoder2api/internal/config"
)

type configView struct {
	Host                  string          `json:"host"`
	Port                  int             `json:"port"`
	ChatTimeoutSeconds    int             `json:"chat_timeout_seconds"`
	IdleTimeoutSeconds    int             `json:"idle_timeout_seconds"`
	MaxConcurrency        int             `json:"max_concurrency"`
	LogRetentionDays      int             `json:"log_retention_days"`
	LogMaxEntries         int             `json:"log_max_entries"`
	DefaultCheckinTime    string          `json:"default_checkin_time"`
	CORSEnabled           bool            `json:"cors_enabled"`
	CORSOrigins           string          `json:"cors_origins"`
	ReasoningGuardEnabled  bool            `json:"reasoning_guard_enabled"`
	ReasoningMismatchMode  string          `json:"reasoning_mismatch_mode"`
	ReasoningNoneFallback  bool            `json:"reasoning_none_fallback"`
	CreditsEndpointEnabled bool            `json:"credits_endpoint_enabled"`
	EnvManaged             map[string]bool `json:"env_managed"`
	Restart               string          `json:"restart,omitempty"`
}

func (a *Admin) buildConfigView(restart string) configView {
	c := a.cfg.Get()
	env := a.cfg.EnvManaged()
	if env == nil {
		env = make(map[string]bool)
	}
	return configView{
		Host:                  c.Host,
		Port:                  c.Port,
		ChatTimeoutSeconds:    c.ChatTimeoutSeconds,
		IdleTimeoutSeconds:    c.IdleTimeoutSeconds,
		MaxConcurrency:        c.MaxConcurrency,
		LogRetentionDays:      c.LogRetentionDays,
		LogMaxEntries:         c.LogMaxEntries,
		DefaultCheckinTime:    c.DefaultCheckinTime,
		CORSEnabled:           c.CORSEnabled,
		CORSOrigins:           c.CORSOrigins,
		ReasoningGuardEnabled:  c.ReasoningGuardEnabled,
		ReasoningMismatchMode:  c.ReasoningMismatchMode,
		ReasoningNoneFallback:  c.ReasoningNoneFallback,
		CreditsEndpointEnabled: c.CreditsEndpointEnabled,
		EnvManaged:             env,
		Restart:               restart,
	}
}

func (a *Admin) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.buildConfigView(""))
}

func (a *Admin) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Host                  *string `json:"host"`
		Port                  *int    `json:"port"`
		ChatTimeoutSeconds    *int    `json:"chat_timeout_seconds"`
		IdleTimeoutSeconds    *int    `json:"idle_timeout_seconds"`
		MaxConcurrency        *int    `json:"max_concurrency"`
		LogRetentionDays      *int    `json:"log_retention_days"`
		LogMaxEntries         *int    `json:"log_max_entries"`
		DefaultCheckinTime    *string `json:"default_checkin_time"`
		CORSEnabled           *bool   `json:"cors_enabled"`
		CORSOrigins           *string `json:"cors_origins"`
		ReasoningGuardEnabled  *bool   `json:"reasoning_guard_enabled"`
		ReasoningMismatchMode  *string `json:"reasoning_mismatch_mode"`
		ReasoningNoneFallback  *bool   `json:"reasoning_none_fallback"`
		CreditsEndpointEnabled *bool   `json:"credits_endpoint_enabled"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "请求格式错误")
		return
	}

	prev := a.cfg.Get()
	env := a.cfg.EnvManaged()

	for _, errMsg := range []string{
		checkEnvPin(env, "host", body.Host, prev.Host, strings.TrimSpace),
		checkEnvPin(env, "port", body.Port, prev.Port, nil),
		checkEnvPin(env, "chat_timeout_seconds", body.ChatTimeoutSeconds, prev.ChatTimeoutSeconds, nil),
		checkEnvPin(env, "idle_timeout_seconds", body.IdleTimeoutSeconds, prev.IdleTimeoutSeconds, nil),
		checkEnvPin(env, "max_concurrency", body.MaxConcurrency, prev.MaxConcurrency, nil),
		checkEnvPin(env, "log_retention_days", body.LogRetentionDays, prev.LogRetentionDays, nil),
		checkEnvPin(env, "log_max_entries", body.LogMaxEntries, prev.LogMaxEntries, nil),
		checkEnvPin(env, "default_checkin_time", body.DefaultCheckinTime, prev.DefaultCheckinTime, strings.TrimSpace),
		checkEnvPin(env, "cors_enabled", body.CORSEnabled, prev.CORSEnabled, nil),
		checkEnvPin(env, "cors_origins", body.CORSOrigins, prev.CORSOrigins, strings.TrimSpace),
		checkEnvPin(env, "reasoning_guard_enabled", body.ReasoningGuardEnabled, prev.ReasoningGuardEnabled, nil),
		checkEnvPin(env, "reasoning_mismatch_mode", body.ReasoningMismatchMode, prev.ReasoningMismatchMode, strings.TrimSpace),
		checkEnvPin(env, "reasoning_none_fallback", body.ReasoningNoneFallback, prev.ReasoningNoneFallback, nil),
		checkEnvPin(env, "credits_endpoint_enabled", body.CreditsEndpointEnabled, prev.CreditsEndpointEnabled, nil),
	} {
		if errMsg != "" {
			writeJSONError(w, http.StatusBadRequest, errMsg)
			return
		}
	}

	if err := a.cfg.Update(func(c *config.Config) error {
		if body.Host != nil {
			c.Host = strings.TrimSpace(*body.Host)
		}
		if body.Port != nil {
			c.Port = *body.Port
		}
		if body.ChatTimeoutSeconds != nil {
			c.ChatTimeoutSeconds = *body.ChatTimeoutSeconds
		}
		if body.IdleTimeoutSeconds != nil {
			c.IdleTimeoutSeconds = *body.IdleTimeoutSeconds
		}
		if body.MaxConcurrency != nil {
			c.MaxConcurrency = *body.MaxConcurrency
		}
		if body.LogRetentionDays != nil {
			c.LogRetentionDays = *body.LogRetentionDays
		}
		if body.LogMaxEntries != nil {
			c.LogMaxEntries = *body.LogMaxEntries
		}
		if body.DefaultCheckinTime != nil {
			c.DefaultCheckinTime = strings.TrimSpace(*body.DefaultCheckinTime)
		}
		if body.CORSEnabled != nil {
			c.CORSEnabled = *body.CORSEnabled
		}
		if body.CORSOrigins != nil {
			c.CORSOrigins = strings.TrimSpace(*body.CORSOrigins)
		}
		if body.ReasoningGuardEnabled != nil {
			c.ReasoningGuardEnabled = *body.ReasoningGuardEnabled
		}
		if body.ReasoningMismatchMode != nil {
			c.ReasoningMismatchMode = strings.TrimSpace(*body.ReasoningMismatchMode)
		}
		if body.ReasoningNoneFallback != nil {
			c.ReasoningNoneFallback = *body.ReasoningNoneFallback
		}
		if body.CreditsEndpointEnabled != nil {
			c.CreditsEndpointEnabled = *body.CreditsEndpointEnabled
		}
		return nil
	}); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	updated := a.cfg.Get()
	restart := ""
	if updated.Host != prev.Host || updated.Port != prev.Port || updated.MaxConcurrency != prev.MaxConcurrency {
		restart = "修改主机、端口或单号最大并发后需要重启服务才能生效（其余热配置已即时生效）"
	}
	writeJSON(w, http.StatusOK, a.buildConfigView(restart))
}
