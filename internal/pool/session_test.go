package pool

import (
	"net/http"
	"strings"
	"testing"
)

func TestExtractSessionKeyHeaderPriority(t *testing.T) {
	mkHdr := func(kv map[string]string) http.Header {
		h := http.Header{}
		for k, v := range kv {
			h.Set(k, v)
		}
		return h
	}

	cases := []struct {
		name string
		h    http.Header
		want string
	}{
		{"x-session-affinity highest", mkHdr(map[string]string{"x-session-affinity": "a", "session_id": "b"}), "h:a"},
		{"session_id", mkHdr(map[string]string{"session_id": "b", "x-client-request-id": "c"}), "h:b"},
		{"x-client-request-id", mkHdr(map[string]string{"x-client-request-id": "c", "x-session-id": "d"}), "h:c"},
		{"x-session-id", mkHdr(map[string]string{"x-session-id": "d", "x-opencode-session": "e"}), "h:d"},
		{"x-opencode-session", mkHdr(map[string]string{"x-opencode-session": "e"}), "h:e"},
		{"blank falls through", mkHdr(map[string]string{"x-session-affinity": "  ", "session_id": "b"}), "h:b"},
		{"literal lowercase key", http.Header{"x-session-affinity": {"lit"}}, "h:lit"},
	}

	for _, tc := range cases {
		if got := ExtractSessionKey(tc.h, nil, "key-1"); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestExtractSessionKeyBodyPriority(t *testing.T) {
	body := map[string]any{"prompt_cache_key": "pc-1", "conversation_id": "conv-top"}
	if got := ExtractSessionKey(nil, body, "key-1"); got != "c:pc-1" {
		t.Errorf("prompt_cache_key: got %q, want c:pc-1", got)
	}

	body = map[string]any{"metadata": map[string]any{"conversation_id": "conv-meta"}, "conversation_id": "conv-top"}
	if got := ExtractSessionKey(nil, body, "key-1"); got != "m:conv-meta" {
		t.Errorf("metadata.conversation_id: got %q, want m:conv-meta", got)
	}

	body = map[string]any{"metadata": map[string]any{"conversationId": "conv-camel"}}
	if got := ExtractSessionKey(nil, body, "key-1"); got != "m:conv-camel" {
		t.Errorf("metadata.conversationId: got %q, want m:conv-camel", got)
	}

	for _, field := range []string{"conversation_id", "conversationId", "conversation"} {
		body = map[string]any{field: "conv-val"}
		if got := ExtractSessionKey(nil, body, "key-1"); got != "b:conv-val" {
			t.Errorf("%s: got %q, want b:conv-val", field, got)
		}
	}

	h := http.Header{}
	h.Set("session_id", "hdr-1")
	if got := ExtractSessionKey(h, map[string]any{"prompt_cache_key": "pc-1"}, "key-1"); got != "h:hdr-1" {
		t.Errorf("header must beat body, got %q", got)
	}
}

func TestExtractSessionKeyIgnoresSystemDeveloperToolsAndSubsequentTurns(t *testing.T) {
	mk := func(sys, dev string, tools []any, extraTurns ...map[string]any) string {
		msgs := []any{
			map[string]any{"role": "system", "content": sys},
			map[string]any{"role": "developer", "content": dev},
			map[string]any{"role": "tool", "content": "tool-output"},
			map[string]any{"role": "user", "content": "write a binary search"},
			map[string]any{"role": "assistant", "content": "here is binary search"},
		}
		for _, tmsg := range extraTurns {
			msgs = append(msgs, tmsg)
		}
		return ExtractSessionKey(nil, map[string]any{
			"messages": msgs,
			"tools":    tools,
		}, "api-key-1")
	}

	k1 := mk("sys v1 12:00:01", "dev v1", []any{map[string]any{"name": "toolA"}})
	k2 := mk("sys v2 12:05:09", "dev v2", []any{map[string]any{"name": "toolB"}, map[string]any{"name": "toolC"}},
		map[string]any{"role": "user", "content": "follow up turn"})

	if !strings.HasPrefix(k1, "d:") {
		t.Fatalf("expected derived prefix d:, got %q", k1)
	}
	if k1 != k2 {
		t.Errorf("changes to system/developer/tools/later turns changed derived key: %q vs %q", k1, k2)
	}
}

func TestExtractSessionKeyIsolatesAPIKeyID(t *testing.T) {
	body := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	}
	k1 := ExtractSessionKey(nil, body, "key-alpha")
	k2 := ExtractSessionKey(nil, body, "key-beta")
	if k1 == "" || k2 == "" || k1 == k2 {
		t.Errorf("expected distinct derived keys for different apiKeyIDs, got %q and %q", k1, k2)
	}
}

func TestExtractSessionKeyArrayContentAndLongKeyHashing(t *testing.T) {
	arrBody := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "inspect this"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://img/1.png"}},
				},
			},
		},
	}
	strBody := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "inspect this"}},
	}
	if k1, k2 := ExtractSessionKey(nil, arrBody, "k1"), ExtractSessionKey(nil, strBody, "k1"); k1 != k2 {
		t.Errorf("array text content should match plain text key: %q vs %q", k1, k2)
	}

	longVal := strings.Repeat("x", 200)
	h := http.Header{}
	h.Set("x-session-affinity", longVal)
	hashed := ExtractSessionKey(h, nil, "k1")
	if !strings.HasPrefix(hashed, "h:sha256:") || len(hashed) > 80 {
		t.Errorf("expected hashed >128B key, got %q (len=%d)", hashed, len(hashed))
	}
}

func TestExtractSessionKeyEmpty(t *testing.T) {
	cases := []map[string]any{
		nil,
		{},
		{"messages": []any{}},
		{"messages": []any{map[string]any{"role": "system", "content": "only system"}}},
		{"messages": []any{map[string]any{"role": "developer", "content": "only dev"}}},
		{"messages": []any{map[string]any{"role": "assistant", "content": "only assistant"}}},
		{"messages": []any{map[string]any{"role": "user", "content": "   "}}},
	}
	for i, b := range cases {
		if got := ExtractSessionKey(nil, b, "k1"); got != "" {
			t.Errorf("case %d: expected empty key, got %q", i, got)
		}
	}
}
