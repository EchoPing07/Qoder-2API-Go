package upstream

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestResolveReasoningMatrix(t *testing.T) {
	// Model with [low, high, max] and CanDisable=false (like GLM-5.3 / Kimi-K3.1-Pro)
	forcedThinking := ThinkingMeta{
		HasConfig:     true,
		CanDisable:    false,
		CanEnable:     true,
		Efforts:       []string{"low", "high", "max"},
		DefaultEffort: "high",
		DefaultOn:     true,
	}
	// Model with [high, max] and CanDisable=true (like DeepSeek-V4-Pro)
	disableableThinking := ThinkingMeta{
		HasConfig:     true,
		CanDisable:    true,
		CanEnable:     true,
		Efforts:       []string{"high", "max"},
		DefaultEffort: "max",
		DefaultOn:     true,
	}
	// Model without thinking_config and DefaultOn=false
	noConfigOff := ThinkingMeta{
		HasConfig: false,
		DefaultOn: false,
	}

	t.Run("omitted uses model DefaultOn without injecting effort", func(t *testing.T) {
		res, err := ResolveReasoning(map[string]interface{}{}, forcedThinking, DefaultReasoningConfig())
		if err != nil {
			t.Fatal(err)
		}
		if res.Effort != "" || !res.IsReasoning || res.SuppressThinking {
			t.Errorf("unexpected res: %+v", res)
		}

		res2, err := ResolveReasoning(map[string]interface{}{}, noConfigOff, DefaultReasoningConfig())
		if err != nil {
			t.Fatal(err)
		}
		if res2.Effort != "" || res2.IsReasoning || res2.SuppressThinking {
			t.Errorf("unexpected res2: %+v", res2)
		}
	})

	t.Run("guard disabled passes through verbatim", func(t *testing.T) {
		cfg := ReasoningConfig{GuardEnabled: false, MismatchMode: MismatchStrict, NoneFallback: false}
		res, err := ResolveReasoning(map[string]interface{}{"reasoning_effort": "minimal"}, forcedThinking, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if res.Effort != "minimal" || !res.IsReasoning || res.SuppressThinking {
			t.Errorf("expected verbatim minimal passthrough, got %+v", res)
		}

		resNone, err := ResolveReasoning(map[string]interface{}{"reasoning_effort": "none"}, forcedThinking, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if resNone.Effort != "none" || resNone.IsReasoning || !resNone.SuppressThinking {
			t.Errorf("expected none off-switch when guard disabled, got %+v", resNone)
		}
	})

	t.Run("input precedence and aliases", func(t *testing.T) {
		cfg := DefaultReasoningConfig()
		// reasoning_effort wins over reasoning.effort
		res, err := ResolveReasoning(map[string]interface{}{
			"reasoning_effort": "  MINIMAL ",
			"reasoning":        map[string]interface{}{"effort": "max"},
		}, forcedThinking, cfg)
		if err != nil || res.Effort != "low" {
			t.Fatalf("got (%+v, %v), want low", res, err)
		}

		// reasoning.effort fallback
		res2, err := ResolveReasoning(map[string]interface{}{
			"reasoning": map[string]interface{}{"effort": "OFF"},
		}, disableableThinking, cfg)
		if err != nil || res2.Effort != "none" || res2.IsReasoning || !res2.SuppressThinking {
			t.Fatalf("got (%+v, %v), want none", res2, err)
		}

		// enable_thinking:false fallback -> none -> disabled alias
		res3, err := ResolveReasoning(map[string]interface{}{
			"enable_thinking": false,
		}, disableableThinking, cfg)
		if err != nil || res3.Effort != "none" || res3.IsReasoning || !res3.SuppressThinking {
			t.Fatalf("got (%+v, %v), want none", res3, err)
		}

		// disabled alias
		res4, err := ResolveReasoning(map[string]interface{}{
			"reasoning_effort": "disabled",
		}, disableableThinking, cfg)
		if err != nil || res4.Effort != "none" || res4.IsReasoning || !res4.SuppressThinking {
			t.Fatalf("got (%+v, %v), want none", res4, err)
		}
	})

	t.Run("none_fallback true vs false on forced thinking model", func(t *testing.T) {
		// Fallback enabled: snaps none -> lowest effort (high on [high, max])
		noLowForced := ThinkingMeta{HasConfig: true, CanDisable: false, CanEnable: true, Efforts: []string{"high", "max"}, DefaultOn: true}
		res, err := ResolveReasoning(map[string]interface{}{"reasoning_effort": "none"}, noLowForced, ReasoningConfig{
			GuardEnabled: true, MismatchMode: MismatchSnapUp, NoneFallback: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Effort != "high" || !res.IsReasoning || res.SuppressThinking || !res.Adjusted {
			t.Errorf("expected fallback to high with IsReasoning=true, got %+v", res)
		}

		// Fallback disabled: returns 400 RequestParamError
		_, err = ResolveReasoning(map[string]interface{}{"reasoning_effort": "none"}, noLowForced, ReasoningConfig{
			GuardEnabled: true, MismatchMode: MismatchSnapUp, NoneFallback: false,
		})
		var paramErr *RequestParamError
		if !errors.As(err, &paramErr) {
			t.Fatalf("expected *RequestParamError, got %v", err)
		}
	})

	t.Run("strict vs snap_up vs snap_down", func(t *testing.T) {
		// strict rejects unsupported tier
		_, err := ResolveReasoning(map[string]interface{}{"reasoning_effort": "medium"}, forcedThinking, ReasoningConfig{
			GuardEnabled: true, MismatchMode: MismatchStrict, NoneFallback: true,
		})
		var paramErr *RequestParamError
		if !errors.As(err, &paramErr) {
			t.Fatalf("strict mode expected *RequestParamError, got %v", err)
		}

		// snap_up: medium -> high on [low, high, max]
		resUp, err := ResolveReasoning(map[string]interface{}{"reasoning_effort": "medium"}, forcedThinking, ReasoningConfig{
			GuardEnabled: true, MismatchMode: MismatchSnapUp, NoneFallback: true,
		})
		if err != nil || resUp.Effort != "high" || !resUp.Adjusted {
			t.Fatalf("snap_up medium got (%+v, %v), want high", resUp, err)
		}

		// snap_up above highest: xhigh -> high on [low, high]
		cappedUp := ThinkingMeta{HasConfig: true, CanDisable: true, Efforts: []string{"low", "high"}, DefaultOn: true}
		resCap, err := ResolveReasoning(map[string]interface{}{"reasoning_effort": "xhigh"}, cappedUp, ReasoningConfig{
			GuardEnabled: true, MismatchMode: MismatchSnapUp, NoneFallback: true,
		})
		if err != nil || resCap.Effort != "high" {
			t.Fatalf("snap_up out-of-bounds got (%+v, %v), want high", resCap, err)
		}

		// snap_down: medium -> low on [low, high, max]
		resDown, err := ResolveReasoning(map[string]interface{}{"reasoning_effort": "medium"}, forcedThinking, ReasoningConfig{
			GuardEnabled: true, MismatchMode: MismatchSnapDown, NoneFallback: true,
		})
		if err != nil || resDown.Effort != "low" || !resDown.Adjusted {
			t.Fatalf("snap_down medium got (%+v, %v), want low", resDown, err)
		}

		// snap_down below lowest: low -> high on [high, max]
		resFloor, err := ResolveReasoning(map[string]interface{}{"reasoning_effort": "low"}, disableableThinking, ReasoningConfig{
			GuardEnabled: true, MismatchMode: MismatchSnapDown, NoneFallback: true,
		})
		if err != nil || resFloor.Effort != "high" {
			t.Fatalf("snap_down below lowest got (%+v, %v), want high", resFloor, err)
		}

		// Unknown tier string -> 400 in snap_up and snap_down
		_, err = ResolveReasoning(map[string]interface{}{"reasoning_effort": "turbo"}, forcedThinking, ReasoningConfig{
			GuardEnabled: true, MismatchMode: MismatchSnapUp, NoneFallback: true,
		})
		if !errors.As(err, &paramErr) {
			t.Fatalf("unknown tier expected *RequestParamError, got %v", err)
		}
	})
}

func TestBuildParametersMaxTokensProtocolFallbackAndVerbatim(t *testing.T) {
	// 1. Omitted both max_tokens and max_completion_tokens -> protocol fallback 32000
	raw, err := BuildParameters(map[string]interface{}{}, ReasoningResolution{IsReasoning: true})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if string(out["max_tokens"]) != "32000" {
		t.Errorf("omitted max_tokens = %s, want 32000", out["max_tokens"])
	}

	// 2. Client max_completion_tokens forwarded verbatim
	raw2, err := BuildParameters(map[string]interface{}{
		"max_completion_tokens": json.Number("65536"),
	}, ReasoningResolution{Effort: "none", IsReasoning: false, SuppressThinking: true})
	if err != nil {
		t.Fatal(err)
	}
	var out2 map[string]json.RawMessage
	_ = json.Unmarshal(raw2, &out2)
	if string(out2["max_tokens"]) != "65536" {
		t.Errorf("max_tokens = %s, want 65536", out2["max_tokens"])
	}
	if string(out2["max_thinking_tokens"]) != "0" {
		t.Errorf("max_thinking_tokens = %s, want 0", out2["max_thinking_tokens"])
	}
	if string(out2["reasoning_effort"]) != `"none"` {
		t.Errorf("reasoning_effort = %s, want \"none\"", out2["reasoning_effort"])
	}

	// 3. max_tokens takes precedence over max_completion_tokens
	raw3, err := BuildParameters(map[string]interface{}{
		"max_tokens":            json.Number("9007199254740993"),
		"max_completion_tokens": json.Number("1000"),
	}, ReasoningResolution{})
	if err != nil {
		t.Fatal(err)
	}
	var out3 map[string]json.RawMessage
	_ = json.Unmarshal(raw3, &out3)
	if string(out3["max_tokens"]) != "9007199254740993" {
		t.Errorf("max_tokens = %s, want 9007199254740993", out3["max_tokens"])
	}
}
