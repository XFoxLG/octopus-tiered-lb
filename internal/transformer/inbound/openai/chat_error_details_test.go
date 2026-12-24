package openai

import (
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestChatStreamProviderFailureEnvelopePreservesDetails(t *testing.T) {
	payload, err := formatChatStreamProviderError(model.TerminationMetadata{
		ProviderCode: "rate_limit_error",
		ProviderDetails: map[string]any{
			"error_code": "enforced_spend_limit_reached",
			"future_field": map[string]any{"reason": "fixture"},
		},
		Detail: "Spend cap reached",
	})
	if err != nil {
		t.Fatalf("format provider failure: %v", err)
	}
	streamText := string(payload)
	if !strings.Contains(streamText, `"code":"rate_limit_error"`) ||
		!strings.Contains(streamText, `"details":{"error_code":"enforced_spend_limit_reached"`) {
		t.Fatalf("provider details missing from OpenAI-compatible error: %s", streamText)
	}
	if !strings.Contains(streamText, `"future_field":{"reason":"fixture"}`) {
		t.Fatalf("unknown provider details discarded: %s", streamText)
	}
}
