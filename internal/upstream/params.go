package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

// DefaultProtocolMaxOutputTokens is the protocol-level fallback sent to Qoder
// ONLY when the client omitted both max_tokens and max_completion_tokens (D22).
// It is NEVER exposed as a model's catalog MaxOutputTokens.
const DefaultProtocolMaxOutputTokens = 32000

// RequestParamError marks a client request field that cannot be encoded,
// fails structural validation (e.g. n != 1, empty model, strict reasoning mismatch),
// or violates model capabilities (e.g. images on non-VL model).
// Maps to HTTP 400 invalid_request_error.
type RequestParamError struct {
	Msg string
}

func (e *RequestParamError) Error() string { return e.Msg }

var passthroughParams = []string{
	"frequency_penalty", "logit_bias", "n", "presence_penalty",
	"response_format", "seed", "stop", "temperature", "top_p",
}

func validateSingleChoice(reqBody map[string]interface{}) error {
	raw, present := reqBody["n"]
	if !present {
		return nil
	}
	num, ok := numberJSON(raw)
	if !ok {
		return &RequestParamError{fmt.Sprintf("n must be a number, got %s", jsonTypeName(raw))}
	}
	f, err := strconv.ParseFloat(string(num), 64)
	if err != nil || f != 1 {
		return &RequestParamError{fmt.Sprintf("n=%s is not supported: this backend always returns a single choice", num)}
	}
	return nil
}

// BuildParameters assembles the gateway "parameters" object from the client request
// and resolved reasoning parameters. Client max_tokens / max_completion_tokens are
// passed through verbatim; DefaultProtocolMaxOutputTokens (32000) is applied ONLY
// when the client omitted both.
func BuildParameters(reqBody map[string]interface{}, res ReasoningResolution) (json.RawMessage, error) {
	if err := validateSingleChoice(reqBody); err != nil {
		return nil, err
	}
	obj := newJSONObject()

	maxRaw, err := maxTokensField(reqBody)
	if err != nil {
		return nil, err
	}
	if maxRaw == nil {
		maxRaw = json.RawMessage(strconv.Itoa(DefaultProtocolMaxOutputTokens))
	}
	obj.set("max_tokens", maxRaw)

	mttRaw, mttPresent, err := maxThinkingTokensField(reqBody)
	if err != nil {
		return nil, err
	}
	if mttPresent {
		obj.set("max_thinking_tokens", mttRaw)
	} else if res.SuppressThinking {
		obj.set("max_thinking_tokens", json.RawMessage("0"))
	}
	if res.Effort != "" {
		obj.set("reasoning_effort", res.Effort)
	}

	if tc, present := reqBody["tool_choice"]; present {
		b, err := marshalNoEscape(tc)
		if err != nil {
			return nil, err
		}
		obj.set("tool_choice", json.RawMessage(b))
	}

	for _, key := range passthroughParams {
		if raw, present := reqBody[key]; present {
			b, err := marshalNoEscape(raw)
			if err != nil {
				return nil, err
			}
			obj.set(key, json.RawMessage(b))
		}
	}

	return obj.marshal()
}

func maxThinkingTokensField(reqBody map[string]interface{}) (json.RawMessage, bool, error) {
	raw, present := reqBody["max_thinking_tokens"]
	if !present {
		return nil, false, nil
	}
	num, ok := numberJSON(raw)
	if !ok {
		return nil, false, &RequestParamError{fmt.Sprintf("max_thinking_tokens must be a number, got %s", jsonTypeName(raw))}
	}
	return num, true, nil
}

func maxTokensField(reqBody map[string]interface{}) (json.RawMessage, error) {
	var chosen json.RawMessage
	for _, key := range []string{"max_tokens", "max_completion_tokens"} {
		raw, present := reqBody[key]
		if !present || raw == nil {
			continue
		}
		num, ok := numberJSON(raw)
		if !ok {
			return nil, &RequestParamError{fmt.Sprintf("%s must be a number, got %s", key, jsonTypeName(raw))}
		}
		if chosen == nil {
			chosen = num
		}
	}
	return chosen, nil
}

// StreamIncludeUsage reads stream_options.include_usage from an OpenAI chat request.
func StreamIncludeUsage(reqBody map[string]interface{}) bool {
	so, ok := reqBody["stream_options"].(map[string]interface{})
	if !ok {
		return false
	}
	v, _ := so["include_usage"].(bool)
	return v
}

func numberJSON(v interface{}) (json.RawMessage, bool) {
	switch n := v.(type) {
	case json.Number:
		return json.RawMessage(n), true
	case float64:
		b, err := json.Marshal(n)
		if err != nil {
			return nil, false
		}
		return b, true
	case int:
		return json.RawMessage(strconv.Itoa(n)), true
	case int64:
		return json.RawMessage(strconv.FormatInt(n, 10)), true
	default:
		return nil, false
	}
}

func jsonTypeName(v interface{}) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64, json.Number, int, int64:
		return "number"
	case string:
		return "string"
	case []interface{}:
		return "array"
	case map[string]interface{}:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

type jsonObject struct {
	keys []string
	vals map[string]interface{}
}

func newJSONObject() *jsonObject {
	return &jsonObject{vals: make(map[string]interface{})}
}

func (o *jsonObject) set(key string, val interface{}) {
	if _, exists := o.vals[key]; !exists {
		o.keys = append(o.keys, key)
	}
	o.vals[key] = val
}

func (o *jsonObject) marshal() (json.RawMessage, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		vb, err := marshalNoEscape(o.vals[k])
		if err != nil {
			return nil, err
		}
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func applyToolConfig(body *ChatRequestBody, reqBody map[string]interface{}) bool {
	toolsEnabled := false
	if tools, ok := reqBody["tools"].([]interface{}); ok && len(tools) > 0 {
		toolsEnabled = true
		b, _ := marshalNoEscape(tools)
		body.Tools = b
	}
	if ptc, ok := reqBody["parallel_tool_calls"]; ok {
		b, _ := marshalNoEscape(ptc)
		body.ParallelToolCalls = b
	}
	return toolsEnabled
}

func extractMessages(raw interface{}) []map[string]interface{} {
	list, ok := raw.([]interface{})
	if !ok {
		return nil
	}
	result := make([]map[string]interface{}, 0, len(list))
	for _, item := range list {
		if m, ok := item.(map[string]interface{}); ok {
			result = append(result, m)
		}
	}
	return result
}
