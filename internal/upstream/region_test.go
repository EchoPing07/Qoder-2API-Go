package upstream

import (
	"errors"
	"testing"
)

func TestParseModelRegion(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantReg   string
		wantBare  string
		wantExt   string
		wantError bool
	}{
		{"cn lowercase", "qwen4-max", RegionCN, "qwen4-max", "qwen4-max", false},
		{"cn mixed case", "Qwen4-Max", RegionCN, "qwen4-max", "qwen4-max", false},
		{"cn trimmed", "  GLM-5.4  ", RegionCN, "glm-5.4", "glm-5.4", false},
		{"global lowercase", "gl/gpt-5.4", RegionGlobal, "gpt-5.4", "gl/gpt-5.4", false},
		{"global uppercase prefix and model", "GL/Qwen4-Max", RegionGlobal, "qwen4-max", "gl/qwen4-max", false},
		{"global mixed case with spaces", "  Gl/ Claude-Sonnet-4  ", RegionGlobal, "claude-sonnet-4", "gl/claude-sonnet-4", false},
		// Legacy prefixes MUST NOT be recognized; treated as literal CN model names.
		{"legacy cn/ not stripped", "cn/Qwen4-Max", RegionCN, "cn/qwen4-max", "cn/qwen4-max", false},
		{"legacy auto/ not stripped", "auto/Qwen4-Max", RegionCN, "auto/qwen4-max", "auto/qwen4-max", false},
		{"legacy global/ not stripped", "global/Qwen4-Max", RegionCN, "global/qwen4-max", "global/qwen4-max", false},
		// Reject empty or bare gl/.
		{"empty string", "", "", "", "", true},
		{"whitespace only", "   \t\n ", "", "", "", true},
		{"bare gl/", "gl/", "", "", "", true},
		{"bare GL/ with spaces", "  GL/   ", "", "", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg, bare, ext, err := ParseModelRegion(tc.input)
			if tc.wantError {
				if err == nil {
					t.Fatalf("expected error for %q, got (%q, %q, %q)", tc.input, reg, bare, ext)
				}
				var paramErr *RequestParamError
				if !errors.As(err, &paramErr) {
					t.Errorf("expected *RequestParamError, got %T", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.input, err)
			}
			if reg != tc.wantReg || bare != tc.wantBare || ext != tc.wantExt {
				t.Errorf("ParseModelRegion(%q) = (%q, %q, %q), want (%q, %q, %q)",
					tc.input, reg, bare, ext, tc.wantReg, tc.wantBare, tc.wantExt)
			}
		})
	}
}

func TestRegionByNameAndNormalize(t *testing.T) {
	if r := RegionByName("global"); r != Global {
		t.Errorf("expected Global, got %+v", r)
	}
	if r := RegionByName("intl"); r != Global {
		t.Errorf("expected Global for intl, got %+v", r)
	}
	if r := RegionByName("cn"); r != CN {
		t.Errorf("expected CN, got %+v", r)
	}
	if r := RegionByName(""); r != CN {
		t.Errorf("expected CN for empty, got %+v", r)
	}
	if got := NormalizeRegion("GLOBAL"); got != RegionGlobal {
		t.Errorf("NormalizeRegion(GLOBAL) = %q", got)
	}
	if got := NormalizeRegion("unknown"); got != RegionCN {
		t.Errorf("NormalizeRegion(unknown) = %q", got)
	}
	if got := FormatExternalModel(RegionGlobal, "GPT-5"); got != "gl/gpt-5" {
		t.Errorf("FormatExternalModel = %q", got)
	}
	if got := FormatExternalModel(RegionCN, "Qwen4-Max"); got != "qwen4-max" {
		t.Errorf("FormatExternalModel = %q", got)
	}
}
