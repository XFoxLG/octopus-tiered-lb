package thinking

import "testing"

func TestParseModelSuffix(t *testing.T) {
	cases := []struct {
		model      string
		wantName   string
		hasSuffix  bool
		wantEffort string
		wantBudget int64
	}{
		// recognised level suffixes
		{"claude-sonnet-4-5(high)", "claude-sonnet-4-5", true, "high", 0},
		{"gemini-3.1-pro-preview(xhigh)", "gemini-3.1-pro-preview", true, "xhigh", 0},
		{"gpt-5.2(MAX)", "gpt-5.2", true, "max", 0},
		{"model(minimal)", "model", true, "minimal", 0},
		{"model( minimal )", "model", true, "minimal", 0}, // surrounding spaces are tolerated
		{"gemini-4-neon-xhigh", "gemini-4-neon", true, "xhigh", 0},
		{"models/gemini-4-hydrogen-XHIGH", "models/gemini-4-hydrogen", true, "xhigh", 0},

		// numeric budgets (leading zeros accepted)
		{"model(8192)", "model", true, "", 8192},
		{"model(08192)", "model", true, "", 8192},
		{"model(0)", "model", true, "", 0},
		{"model(-1)", "model", true, "", -1},
		{"model(-5)", "model(-5)", false, "", 0},
		{"model(99999999999999999999999)", "model(99999999999999999999999)", false, "", 0},

		// special control values
		{"model(none)", "model", true, "", 0},
		{"model(NONE)", "model", true, "", 0},
		{"model(auto)", "model", true, "", -1},
		{"model(AUTO)", "model", true, "", -1},

		// unrecognised / malformed → untouched
		{"gemini-2.5-pro", "gemini-2.5-pro", false, "", 0},
		{"gemini-3.8-flash-high", "gemini-3.8-flash-high", false, "", 0},
		{"foo(experimental)", "foo(experimental)", false, "", 0},
		{"foo()", "foo()", false, "", 0},
		{"(high)", "(high)", false, "", 0},
		{"model(high", "model(high", false, "", 0},
		{"model)high(", "model)high(", false, "", 0},
		{"", "", false, "", 0},
	}
	for _, c := range cases {
		got := ParseModelSuffix(c.model)
		if got.ModelName != c.wantName || got.HasSuffix != c.hasSuffix ||
			got.Effort != c.wantEffort || got.Budget != c.wantBudget {
			t.Errorf("ParseModelSuffix(%q) = %+v, want {%q %v %q %d}",
				c.model, got, c.wantName, c.hasSuffix, c.wantEffort, c.wantBudget)
		}
	}
}

func TestGeminiThinkingLevelForEffortUsesModelCapabilities(t *testing.T) {
	tests := []struct {
		model  string
		effort string
		want   string
	}{
		{"gemini-4-neon", "xhigh", "xhigh"},
		{"gemini-4-hydrogen", "max", "xhigh"},
		{"gemini-4-carbon", "xhigh", "high"},
		{"gemini-4-argon-cyber-permissive", "max", "high"},
		{"gemini-3.8-flash", "minimal", "low"},
		{"gemini-3.7-flash", "xhigh", "high"},
		{"gemini-3.1-pro", "minimal", "low"},
		{"gemini-3.1-flash-lite", "minimal", "minimal"},
		{"gemini-3.1-flash-lite-image", "medium", "high"},
		{"gemini-3.6-flash", "minimal", "minimal"},
		{"gemini-3.5-flash-lite", "minimal", "minimal"},
		{"gemini-3-pro", "medium", "high"},
		{"gemini-3-pro-image", "low", "high"},
		{"gemini-robotics-er-2-preview", "xhigh", "high"},
		{"gemini-nano-banana-2.1", "low", "minimal"},
	}
	for _, tc := range tests {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			got, ok := GeminiThinkingLevelForEffort(tc.model, tc.effort)
			if !ok || got != tc.want {
				t.Fatalf("GeminiThinkingLevelForEffort(%q, %q) = (%q, %v), want (%q, true)", tc.model, tc.effort, got, ok, tc.want)
			}
		})
	}

	if _, ok := GeminiThinkingLevelForEffort("gemini-2.5-pro", "xhigh"); ok {
		t.Fatal("Gemini 2.5 must stay on thinkingBudget handling")
	}
}

// TestParseModelSuffixUsesLastParenthesisedGroup pins the CLI-compatible
// behaviour: only the final group counts, so a name with its own parentheses
// keeps the earlier part verbatim.
func TestParseModelSuffixUsesLastParenthesisedGroup(t *testing.T) {
	got := ParseModelSuffix("vendor/foo(experimental)(high)")
	if !got.HasSuffix || got.ModelName != "vendor/foo(experimental)" || got.Effort != "high" {
		t.Fatalf("got %+v", got)
	}
}
