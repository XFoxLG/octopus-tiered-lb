package relay

import (
	"testing"

	transmodel "github.com/lingyuins/octopus/internal/transformer/model"
)

func TestObserveOutboundBudgetRecordsWireReasoningFields(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantValue string
		wantField string
	}{
		{
			name:      "anthropic output config effort",
			body:      `{"thinking":{"type":"adaptive"},"output_config":{"effort":"xhigh"}}`,
			wantValue: "xhigh",
			wantField: "output_config.effort",
		},
		{
			name:      "volcengine thinking type",
			body:      `{"thinking":{"type":"enabled"}}`,
			wantValue: "enabled",
			wantField: "thinking.type",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			snapshot := observeOutboundBudget(
				outboundBudgetRequest(t, testCase.body),
				&transmodel.InternalLLMRequest{},
			)
			if snapshot.ReasoningEffort != testCase.wantValue || snapshot.ReasoningField != testCase.wantField {
				t.Fatalf("reasoning observation = %q/%q, want %q/%q",
					snapshot.ReasoningEffort, snapshot.ReasoningField,
					testCase.wantValue, testCase.wantField)
			}
		})
	}
}

func TestObserveOutboundBudgetPreservesReasoningFieldPriority(t *testing.T) {
	snapshot := observeOutboundBudget(
		outboundBudgetRequest(t, `{
			"reasoning_effort":"legacy",
			"reasoning":{"effort":"nested"},
			"output_config":{"effort":"xhigh"},
			"thinking":{"type":"enabled"},
			"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}
		}`),
		&transmodel.InternalLLMRequest{},
	)
	if snapshot.ReasoningEffort != "high" || snapshot.ReasoningField != "generationConfig.thinkingConfig.thinkingLevel" {
		t.Fatalf("reasoning priority = %q/%q, want high/generationConfig.thinkingConfig.thinkingLevel",
			snapshot.ReasoningEffort, snapshot.ReasoningField)
	}

	snapshot = observeOutboundBudget(
		outboundBudgetRequest(t, `{
			"reasoning_effort":"legacy",
			"reasoning":{"effort":"nested"},
			"output_config":{"effort":"xhigh"},
			"thinking":{"type":"enabled"}
		}`),
		&transmodel.InternalLLMRequest{},
	)
	if snapshot.ReasoningEffort != "nested" || snapshot.ReasoningField != "reasoning.effort" {
		t.Fatalf("nested reasoning priority = %q/%q, want nested/reasoning.effort",
			snapshot.ReasoningEffort, snapshot.ReasoningField)
	}

	snapshot = observeOutboundBudget(
		outboundBudgetRequest(t, `{
			"reasoning_effort":"legacy",
			"output_config":{"effort":"xhigh"},
			"thinking":{"type":"enabled"}
		}`),
		&transmodel.InternalLLMRequest{},
	)
	if snapshot.ReasoningEffort != "legacy" || snapshot.ReasoningField != "reasoning_effort" {
		t.Fatalf("legacy reasoning priority = %q/%q, want legacy/reasoning_effort",
			snapshot.ReasoningEffort, snapshot.ReasoningField)
	}

	snapshot = observeOutboundBudget(
		outboundBudgetRequest(t, `{
			"output_config":{"effort":"xhigh"},
			"thinking":{"type":"enabled"}
		}`),
		&transmodel.InternalLLMRequest{},
	)
	if snapshot.ReasoningEffort != "xhigh" || snapshot.ReasoningField != "output_config.effort" {
		t.Fatalf("Anthropic wire priority = %q/%q, want xhigh/output_config.effort",
			snapshot.ReasoningEffort, snapshot.ReasoningField)
	}
}

func TestObserveOutboundBudgetLeavesReasoningUnsetWithoutWireField(t *testing.T) {
	snapshot := observeOutboundBudget(
		outboundBudgetRequest(t, `{"model":"chat"}`),
		&transmodel.InternalLLMRequest{},
	)
	if snapshot.ReasoningEffort != "" || snapshot.ReasoningField != "" {
		t.Fatalf("unset reasoning observation = %q/%q, want empty values",
			snapshot.ReasoningEffort, snapshot.ReasoningField)
	}
}
