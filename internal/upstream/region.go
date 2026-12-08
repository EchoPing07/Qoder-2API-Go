// Package upstream implements Qoder gateway protocol, dual-region routing,
// dynamic model catalog management, reasoning effort resolution, and unified
// error classification.
package upstream

import "strings"

const (
	// RegionCN is the mainland China Qoder region (default, unprefixed model IDs).
	RegionCN = "cn"
	// RegionGlobal is the international Qoder region (model IDs prefixed with "gl/").
	RegionGlobal = "global"
	// GlobalPrefix is the sole supported model prefix for international routing.
	GlobalPrefix = "gl/"
)

// RegionConfig holds the upstream endpoint configuration for a Qoder region.
type RegionConfig struct {
	Name        string
	AuthBase    string
	ChatBase    string
	OpenAPIBase string
	// NeedsOpenAPIToken marks regions whose quota API does not accept the
	// COSY session token. Global (qoder.sh) requires a separate OpenAPI bearer
	// obtained via /api/v1/jobToken/exchange; CN accepts the COSY
	// securityOauthToken directly.
	NeedsOpenAPIToken bool
}

// CN is the mainland China Qoder region.
var CN = &RegionConfig{
	Name:        RegionCN,
	AuthBase:    "https://gateway.qoder.com.cn",
	ChatBase:    "https://gateway.qoder.com.cn",
	OpenAPIBase: "https://openapi.qoder.com.cn",
}

// Global is the international Qoder region (qoder.sh). Chat/status go through
// api1.qoder.sh; quota/billing through openapi.qoder.sh and require a separate
// OpenAPI bearer token.
var Global = &RegionConfig{
	Name:              RegionGlobal,
	AuthBase:          "https://api1.qoder.sh",
	ChatBase:          "https://api1.qoder.sh",
	OpenAPIBase:       "https://openapi.qoder.sh",
	NeedsOpenAPIToken: true,
}

// RegionByName maps a stored account region ("cn"/"global", empty = cn) to its
// configuration. Unknown values fall back to CN.
func RegionByName(name string) *RegionConfig {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case RegionGlobal, "intl", "international":
		return Global
	default:
		return CN
	}
}

// NormalizeRegion canonicalizes an account region for storage/display.
func NormalizeRegion(name string) string {
	if RegionByName(name).Name == RegionGlobal {
		return RegionGlobal
	}
	return RegionCN
}

// ParseModelRegion parses and normalizes a client-supplied model ID
// (case-insensitive):
//   - Trims surrounding whitespace; empty/whitespace fails with *RequestParamError.
//   - If lowercased value starts with "gl/": requires non-empty bare model
//     after "gl/", returning (RegionGlobal, lowerBare, "gl/"+lowerBare).
//   - Otherwise returns (RegionCN, lowerRaw, lowerRaw).
//
// Legacy prefixes (cn/, auto/, global/) are intentionally NOT recognized.
func ParseModelRegion(raw string) (region, bareLower, canonicalExt string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", &RequestParamError{Msg: "model is required and cannot be empty"}
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, GlobalPrefix) {
		bare := strings.TrimSpace(lower[len(GlobalPrefix):])
		if bare == "" {
			return "", "", "", &RequestParamError{Msg: "model after 'gl/' prefix cannot be empty"}
		}
		return RegionGlobal, bare, GlobalPrefix + bare, nil
	}
	return RegionCN, lower, lower, nil
}

// FormatExternalModel formats a bare model ID into its canonical lowercase
// external model ID for the given region.
func FormatExternalModel(region, bareID string) string {
	lower := strings.ToLower(strings.TrimSpace(bareID))
	if lower == "" {
		return ""
	}
	if NormalizeRegion(region) == RegionGlobal {
		if strings.HasPrefix(lower, GlobalPrefix) {
			return lower
		}
		return GlobalPrefix + lower
	}
	return lower
}

// AuthURL builds a full auth endpoint URL for the region.
func AuthURL(region *RegionConfig, path string) string {
	if region == nil {
		region = CN
	}
	return region.AuthBase + path
}

// ChatURL builds the SSE chat generation endpoint URL for the region.
func ChatURL(region *RegionConfig) string {
	if region == nil {
		region = CN
	}
	return region.ChatBase + "/algo/api/v2/service/pro/sse/agent_chat_generation?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1"
}

// ModelListURL builds the dynamic model catalog endpoint URL for the region.
func ModelListURL(region *RegionConfig) string {
	if region == nil {
		region = CN
	}
	return region.ChatBase + "/algo/api/v2/model/list?Encode=1"
}

// OpenAPIURL builds an OpenAPI endpoint URL for the region.
func OpenAPIURL(region *RegionConfig, path string) string {
	if region == nil {
		region = CN
	}
	return region.OpenAPIBase + path
}
