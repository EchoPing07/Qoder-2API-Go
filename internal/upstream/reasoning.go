package upstream

import (
	"fmt"
	"sort"
	"strings"
)

const (
	MismatchStrict   = "strict"
	MismatchSnapUp   = "snap_up"
	MismatchSnapDown = "snap_down"
)

// ReasoningConfig controls how client reasoning_effort / enable_thinking inputs
// are validated or snapped against a model's ThinkingMeta (D21).
type ReasoningConfig struct {
	GuardEnabled bool   `json:"reasoning_guard_enabled"`
	MismatchMode string `json:"reasoning_mismatch_mode"` // "strict" | "snap_up" | "snap_down"
	NoneFallback bool   `json:"reasoning_none_fallback"`
}

// DefaultReasoningConfig returns the default reasoning guard configuration.
func DefaultReasoningConfig() ReasoningConfig {
	return ReasoningConfig{
		GuardEnabled: true,
		MismatchMode: MismatchSnapUp,
		NoneFallback: true,
	}
}

// ReasoningResolution is the resolved thinking instruction for a single chat request.
type ReasoningResolution struct {
	Effort           string
	IsReasoning      bool
	SuppressThinking bool
	Adjusted         bool
	Reason           string
}

var effortOrder = map[string]int{
	"low":    1,
	"medium": 2,
	"high":   3,
	"xhigh":  4,
	"max":    5,
}

// EffortRank returns the standard ordering rank (1..5) for a known reasoning effort tier.
func EffortRank(effort string) (int, bool) {
	r, ok := effortOrder[strings.ToLower(strings.TrimSpace(effort))]
	return r, ok
}

// SortEfforts sorts effort tiers in standard ascending order:
// low < medium < high < xhigh < max (unknown tiers follow alphabetically).
func SortEfforts(efforts []string) {
	sort.Slice(efforts, func(i, j int) bool {
		ri, oki := effortOrder[efforts[i]]
		rj, okj := effortOrder[efforts[j]]
		if oki && okj {
			if ri != rj {
				return ri < rj
			}
			return efforts[i] < efforts[j]
		}
		if oki != okj {
			return oki
		}
		return efforts[i] < efforts[j]
	})
}

// ExtractRawReasoningEffort extracts the client's thinking preference without
// validating or snapping it against a model catalog.
// Precedence: reasoning_effort > reasoning.effort > (enable_thinking:false -> "none").
func ExtractRawReasoningEffort(reqBody map[string]interface{}) (raw string, present bool, err error) {
	if reqBody == nil {
		return "", false, nil
	}
	if v, ok := reqBody["reasoning_effort"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return "", false, &RequestParamError{Msg: fmt.Sprintf("reasoning_effort must be a string, got %s", jsonTypeName(v))}
		}
		if strings.TrimSpace(s) == "" {
			return "", false, nil
		}
		return s, true, nil
	}
	if reasoningRaw, ok := reqBody["reasoning"]; ok && reasoningRaw != nil {
		reasoning, ok := reasoningRaw.(map[string]interface{})
		if !ok {
			return "", false, &RequestParamError{Msg: fmt.Sprintf("reasoning must be an object, got %s", jsonTypeName(reasoningRaw))}
		}
		if v, ok := reasoning["effort"]; ok && v != nil {
			s, ok := v.(string)
			if !ok {
				return "", false, &RequestParamError{Msg: fmt.Sprintf("reasoning.effort must be a string, got %s", jsonTypeName(v))}
			}
			if strings.TrimSpace(s) == "" {
				return "", false, nil
			}
			return s, true, nil
		}
	}
	if v, ok := reqBody["enable_thinking"]; ok && v != nil {
		b, ok := v.(bool)
		if !ok {
			return "", false, &RequestParamError{Msg: fmt.Sprintf("enable_thinking must be a boolean, got %s", jsonTypeName(v))}
		}
		if !b {
			return "none", true, nil
		}
	}
	return "", false, nil
}

// NormalizeReasoningEffort normalizes case, whitespace, and standard aliases
// ("minimal" -> "low", "off"/"disabled" -> "none").
func NormalizeReasoningEffort(raw string) string {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "minimal":
		return "low"
	case "off", "disabled":
		return "none"
	default:
		return norm
	}
}

// ResolveReasoning resolves the effective reasoning parameters for a request given
// the model's ThinkingMeta and the configured ReasoningConfig (§4.3).
func ResolveReasoning(reqBody map[string]interface{}, thinking ThinkingMeta, cfg ReasoningConfig) (ReasoningResolution, error) {
	raw, present, err := ExtractRawReasoningEffort(reqBody)
	if err != nil {
		return ReasoningResolution{}, err
	}

	// 1. Client omitted reasoning parameters.
	if !present {
		return ReasoningResolution{
			Effort:           "",
			IsReasoning:      thinking.DefaultOn,
			SuppressThinking: false,
		}, nil
	}

	// 2. Guard disabled: pure passthrough (only "none" attaches is_reasoning=false & max_thinking_tokens=0).
	if !cfg.GuardEnabled {
		trimmed := strings.TrimSpace(raw)
		if strings.EqualFold(trimmed, "none") {
			return ReasoningResolution{
				Effort:           trimmed,
				IsReasoning:      false,
				SuppressThinking: true,
			}, nil
		}
		return ReasoningResolution{
			Effort:           raw,
			IsReasoning:      true,
			SuppressThinking: false,
		}, nil
	}

	// Guard enabled: normalize case & aliases.
	norm := NormalizeReasoningEffort(raw)
	if norm == "" {
		return ReasoningResolution{
			Effort:           "",
			IsReasoning:      thinking.DefaultOn,
			SuppressThinking: false,
		}, nil
	}

	// 3. Client requested "none" (disable thinking).
	if norm == "none" {
		if !thinking.HasConfig || thinking.CanDisable {
			return ReasoningResolution{
				Effort:           "none",
				IsReasoning:      false,
				SuppressThinking: true,
			}, nil
		}
		if cfg.NoneFallback {
			target := lowestSupportedEffort(thinking)
			return ReasoningResolution{
				Effort:           target,
				IsReasoning:      true,
				SuppressThinking: false,
				Adjusted:         true,
				Reason:           fmt.Sprintf("model cannot disable thinking; fell back from none to %s", target),
			}, nil
		}
		return ReasoningResolution{}, &RequestParamError{
			Msg: fmt.Sprintf("reasoning_effort 'none' is not supported: this model cannot disable thinking (supported: %s)", strings.Join(thinking.Efforts, ", ")),
		}
	}

	// 4. Client requested an active reasoning tier.
	if len(thinking.Efforts) == 0 {
		return ReasoningResolution{
			Effort:      norm,
			IsReasoning: true,
		}, nil
	}
	if containsEffort(thinking.Efforts, norm) {
		return ReasoningResolution{
			Effort:      norm,
			IsReasoning: true,
		}, nil
	}

	mode := strings.ToLower(strings.TrimSpace(cfg.MismatchMode))
	if mode == "" {
		mode = MismatchSnapUp
	}
	switch mode {
	case MismatchStrict:
		return ReasoningResolution{}, &RequestParamError{
			Msg: fmt.Sprintf("reasoning_effort %q is not supported by this model (supported: %s)", norm, strings.Join(thinking.Efforts, ", ")),
		}
	case MismatchSnapUp, MismatchSnapDown:
		reqRank, ok := EffortRank(norm)
		if !ok {
			return ReasoningResolution{}, &RequestParamError{
				Msg: fmt.Sprintf("unknown reasoning_effort %q (supported: %s)", norm, strings.Join(thinking.Efforts, ", ")),
			}
		}
		snapped := snapEffort(thinking.Efforts, reqRank, mode == MismatchSnapUp)
		return ReasoningResolution{
			Effort:      snapped,
			IsReasoning: true,
			Adjusted:    true,
			Reason:      fmt.Sprintf("snapped reasoning_effort %s -> %s (%s)", norm, snapped, mode),
		}, nil
	default:
		return ReasoningResolution{}, &RequestParamError{
			Msg: fmt.Sprintf("reasoning_effort %q is not supported by this model (supported: %s)", norm, strings.Join(thinking.Efforts, ", ")),
		}
	}
}

func lowestSupportedEffort(thinking ThinkingMeta) string {
	if len(thinking.Efforts) > 0 {
		return thinking.Efforts[0]
	}
	if thinking.DefaultEffort != "" {
		return thinking.DefaultEffort
	}
	return "low"
}

func containsEffort(efforts []string, target string) bool {
	for _, e := range efforts {
		if e == target {
			return true
		}
	}
	return false
}

func snapEffort(efforts []string, reqRank int, up bool) string {
	if up {
		for _, e := range efforts {
			if r, ok := EffortRank(e); ok && r >= reqRank {
				return e
			}
		}
		return efforts[len(efforts)-1]
	}
	for i := len(efforts) - 1; i >= 0; i-- {
		if r, ok := EffortRank(efforts[i]); ok && r <= reqRank {
			return efforts[i]
		}
	}
	return efforts[0]
}
