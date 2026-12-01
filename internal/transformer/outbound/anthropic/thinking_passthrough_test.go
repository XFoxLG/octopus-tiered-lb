package anthropic

import (
	"testing"

	anthropicModel "github.com/lingyuins/octopus/internal/transformer/inbound/anthropic"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestConvertToAnthropicRequest_PassthroughEffortAsAdaptive(t *testing.T) {
	for effort, want := range map[string]string{
		"low":     "low",
		"medium":  "medium",
		"high":    "high",
		"xhigh":   "xhigh",
		"max":     "max",
		"MINIMAL": "low", // not an Anthropic tier; collapses to the lowest one
		"minimal": "low",
	} {
		got := convertToAnthropicRequest(&model.InternalLLMRequest{
			Model:           "claude-opus-4-8",
			ReasoningEffort: effort,
			Messages: []model.Message{{
				Role:    "user",
				Content: model.MessageContent{Content: strPtr("hi")},
			}},
		})
		if got.Thinking == nil || got.Thinking.Type != anthropicModel.ThinkingTypeAdaptive {
			t.Fatalf("effort %q: expected adaptive thinking, got %#v", effort, got.Thinking)
		}
		if got.Thinking.BudgetTokens != nil {
			t.Fatalf("effort %q: expected no budget_tokens, got %v", effort, *got.Thinking.BudgetTokens)
		}
		if got.OutputConfig == nil || got.OutputConfig.Effort != want {
			t.Fatalf("effort %q: expected output_config.effort=%q, got %#v", effort, want, got.OutputConfig)
		}
	}
}

func TestConvertToAnthropicRequest_GeminiXHighSuffixBecomesEffortOnly(t *testing.T) {
	got := convertToAnthropicRequest(&model.InternalLLMRequest{
		Model:           "gemini-4-hydrogen",
		ReasoningEffort: "xhigh",
		Messages: []model.Message{{
			Role:    "user",
			Content: model.MessageContent{Content: strPtr("hi")},
		}},
	})
	if got.Thinking == nil || got.Thinking.Type != anthropicModel.ThinkingTypeAdaptive {
		t.Fatalf("thinking = %#v, want adaptive without a token budget", got.Thinking)
	}
	if got.Thinking.BudgetTokens != nil {
		t.Fatalf("thinking budget = %v, want omitted for the model-level xhigh suffix", got.Thinking.BudgetTokens)
	}
	if got.OutputConfig == nil || got.OutputConfig.Effort != "xhigh" {
		t.Fatalf("output_config = %#v, want effort=xhigh", got.OutputConfig)
	}
}

func TestConvertToAnthropicRequest_UsesAnthropicEffortContractForModelAliases(t *testing.T) {
	tests := []struct {
		model  string
		effort string
		want   string
	}{
		{model: "gemini-4-carbon", effort: "xhigh", want: "xhigh"},
		{model: "gemini-4-neon", effort: "max", want: "max"},
		{model: "gemini-3.8-flash", effort: "minimal", want: "low"},
	}

	for _, tc := range tests {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			got := convertToAnthropicRequest(&model.InternalLLMRequest{
				Model:           tc.model,
				ReasoningEffort: tc.effort,
				Messages: []model.Message{{
					Role:    "user",
					Content: model.MessageContent{Content: strPtr("hi")},
				}},
			})
			if got.OutputConfig == nil || got.OutputConfig.Effort != tc.want {
				t.Fatalf("output_config = %#v, want effort=%q", got.OutputConfig, tc.want)
			}
			if got.Thinking == nil || got.Thinking.Type != anthropicModel.ThinkingTypeAdaptive {
				t.Fatalf("thinking = %#v, want adaptive", got.Thinking)
			}
			if got.Thinking.BudgetTokens != nil {
				t.Fatalf("thinking budget = %v, want omitted", got.Thinking.BudgetTokens)
			}
		})
	}
}

func TestConvertToAnthropicRequest_ExplicitBudgetKeepsEnabledBudget(t *testing.T) {
	budget := int64(12345)
	got := convertToAnthropicRequest(&model.InternalLLMRequest{
		Model:           "claude-sonnet-4-6",
		MaxTokens:       int64Ptr(20000), // > budget，合法组合：本用例只验证透传形状
		ReasoningEffort: "max",
		ReasoningBudget: &budget,
		Messages: []model.Message{{
			Role:    "user",
			Content: model.MessageContent{Content: strPtr("hi")},
		}},
	})
	if got.Thinking == nil || got.Thinking.Type != anthropicModel.ThinkingTypeEnabled {
		t.Fatalf("expected enabled thinking, got %#v", got.Thinking)
	}
	if got.Thinking.BudgetTokens == nil || *got.Thinking.BudgetTokens != budget {
		t.Fatalf("expected budget %d, got %#v", budget, got.Thinking.BudgetTokens)
	}
	if got.OutputConfig != nil {
		t.Fatalf("expected no output_config when explicit budget is set, got %#v", got.OutputConfig)
	}
}

func TestConvertToAnthropicRequest_NoEffortOmitsThinking(t *testing.T) {
	got := convertToAnthropicRequest(&model.InternalLLMRequest{
		Model: "claude-sonnet-4-6",
		Messages: []model.Message{{
			Role:    "user",
			Content: model.MessageContent{Content: strPtr("hi")},
		}},
	})
	if got.Thinking != nil {
		t.Fatalf("expected no thinking, got %#v", got.Thinking)
	}
	if got.OutputConfig != nil {
		t.Fatalf("expected no output_config, got %#v", got.OutputConfig)
	}
}

func TestConvertToAnthropicRequest_AdaptiveThinkingWithoutEffortUsesProviderDefault(t *testing.T) {
	got := convertToAnthropicRequest(&model.InternalLLMRequest{
		Model:            "claude-sonnet-4-6",
		AdaptiveThinking: true,
		Messages: []model.Message{{
			Role:    "user",
			Content: model.MessageContent{Content: strPtr("hi")},
		}},
	})
	if got.Thinking == nil || got.Thinking.Type != anthropicModel.ThinkingTypeAdaptive {
		t.Fatalf("thinking = %#v, want adaptive", got.Thinking)
	}
	if got.OutputConfig != nil {
		t.Fatalf("output_config = %#v, want omitted so the provider selects its default", got.OutputConfig)
	}
}

func TestConvertToAnthropicRequest_AutoUsesProviderDefault(t *testing.T) {
	got := convertToAnthropicRequest(&model.InternalLLMRequest{
		Model:           "claude-sonnet-4-6",
		ReasoningEffort: "auto",
		Messages: []model.Message{{
			Role:    "user",
			Content: model.MessageContent{Content: strPtr("hi")},
		}},
	})
	if got.Thinking == nil || got.Thinking.Type != anthropicModel.ThinkingTypeAdaptive {
		t.Fatalf("thinking = %#v, want adaptive", got.Thinking)
	}
	if got.OutputConfig != nil {
		t.Fatalf("output_config = %#v, want omitted for auto", got.OutputConfig)
	}
}

// TestConvertToAnthropicRequest_NonPositiveBudgetOmitsThinking pins the
// disable/dynamic semantics: Anthropic's enabled thinking cannot express
// budget 0 or -1 (the schema requires 1024 ≤ budget < max_tokens), so instead
// of clamping "disable" up to an unwanted 1024-token thinking block the field
// is omitted entirely. This is the path a `model(none)` suffix takes.
func TestConvertToAnthropicRequest_NonPositiveBudgetOmitsThinking(t *testing.T) {
	for _, budget := range []int64{0, -1} {
		got := convertToAnthropicRequest(&model.InternalLLMRequest{
			Model:           "claude-sonnet-4-6",
			ReasoningBudget: &budget,
			Messages: []model.Message{{
				Role:    "user",
				Content: model.MessageContent{Content: strPtr("hi")},
			}},
		})
		if got.Thinking != nil {
			t.Fatalf("budget=%d: expected thinking omitted, got %#v", budget, got.Thinking)
		}
		if got.OutputConfig != nil {
			t.Fatalf("budget=%d: expected no output_config, got %#v", budget, got.OutputConfig)
		}
	}
}

func strPtr(s string) *string { return &s }
