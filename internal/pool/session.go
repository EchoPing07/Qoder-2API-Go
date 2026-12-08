package pool

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

// sessionHeaders defines header extraction priority for session affinity (D10, §6.2).
var sessionHeaders = []string{
	"x-session-affinity",
	"session_id",
	"x-client-request-id",
	"x-session-id",
	"x-opencode-session",
}

// maxSessionKeyLen bounds raw session key segments so arbitrary client headers
// or cache keys cannot inflate in-memory router map keys.
const maxSessionKeyLen = 128

func normalizeSessionKey(prefix, val string) string {
	if len(val) <= maxSessionKeyLen {
		return prefix + val
	}
	sum := sha256.Sum256([]byte(val))
	return prefix + "sha256:" + hex.EncodeToString(sum[:])
}

// ExtractSessionKey extracts a layered session affinity key from request headers,
// parsed JSON request body, and authenticated apiKeyID (§6.2, D10):
//  1. Headers: x-session-affinity > session_id > x-client-request-id > x-session-id > x-opencode-session
//  2. Body: prompt_cache_key > metadata.conversation_id / conversationId > conversation_id / conversationId / conversation
//  3. Derived fallback: "d:" + sha256(apiKeyID + "\x00" + first user text), EXCLUDING system/developer/tools
//  4. Returns "" when no key can be extracted (caller uses pure non-sticky dispatch).
func ExtractSessionKey(headers http.Header, reqBody map[string]any, apiKeyID string) string {
	var hdrFn func(string) string
	if headers != nil {
		hdrFn = func(name string) string {
			if v := headers.Get(name); v != "" {
				return v
			}
			// Fallback for manually constructed map literals with non-canonical keys.
			if vals := headers[name]; len(vals) > 0 {
				return vals[0]
			}
			return ""
		}
	}
	return ExtractSessionKeyWithHeaderFunc(hdrFn, reqBody, apiKeyID)
}

// ExtractSessionKeyWithHeaderFunc is the header-lookup-function variant of ExtractSessionKey.
func ExtractSessionKeyWithHeaderFunc(header func(string) string, reqBody map[string]any, apiKeyID string) string {
	if header != nil {
		for _, h := range sessionHeaders {
			if v := strings.TrimSpace(header(h)); v != "" {
				return normalizeSessionKey("h:", v)
			}
		}
	}
	if reqBody != nil {
		if v, ok := reqBody["prompt_cache_key"].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return normalizeSessionKey("c:", trimmed)
			}
		}
		for _, nested := range []string{"metadata", "metadata_json"} {
			m, ok := reqBody[nested].(map[string]any)
			if !ok {
				continue
			}
			for _, k := range []string{"conversation_id", "conversationId"} {
				if v, ok := m[k].(string); ok {
					if trimmed := strings.TrimSpace(v); trimmed != "" {
						return normalizeSessionKey("m:", trimmed)
					}
				}
			}
		}
		for _, k := range []string{"conversation_id", "conversationId", "conversation"} {
			if v, ok := reqBody[k].(string); ok {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return normalizeSessionKey("b:", trimmed)
				}
			}
		}
		if txt := firstUserText(reqBody); txt != "" {
			return "d:" + deriveSessionKey(apiKeyID, txt)
		}
	}
	return ""
}

func deriveSessionKey(apiKeyID, firstUser string) string {
	h := sha256.New()
	h.Write([]byte(apiKeyID))
	h.Write([]byte{0})
	h.Write([]byte(firstUser))
	return hex.EncodeToString(h.Sum(nil))
}

// firstUserText extracts text from the FIRST role=="user" message only,
// deliberately ignoring system, developer, assistant, tool messages, and top-level tools.
func firstUserText(body map[string]any) string {
	msgs, ok := body["messages"].([]any)
	if !ok {
		return ""
	}
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := mm["role"].(string); role != "user" {
			continue
		}
		if txt := extractMessageText(mm["content"]); txt != "" {
			return txt
		}
	}
	return ""
}

func extractMessageText(v any) string {
	switch c := v.(type) {
	case string:
		return strings.TrimSpace(c)
	case []any:
		var sb strings.Builder
		for _, part := range c {
			p, ok := part.(map[string]any)
			if !ok {
				continue
			}
			if t, _ := p["type"].(string); t != "" && t != "text" {
				continue
			}
			if s, ok := p["text"].(string); ok && s != "" {
				sb.WriteString(s)
			}
		}
		return strings.TrimSpace(sb.String())
	case map[string]any:
		if t, _ := c["type"].(string); t == "" || t == "text" {
			if s, ok := c["text"].(string); ok {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}
