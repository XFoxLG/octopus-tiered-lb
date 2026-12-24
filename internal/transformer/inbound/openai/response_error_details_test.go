package openai

import (
	"context"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestResponseInboundPreservesProviderDetailsOnFailedTerminal(t *testing.T) {
	inbound := &ResponseInbound{}
	finishReason := "error"
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		ID:     "resp_1",
		Model:  "gpt-test",
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &finishReason,
			Termination: model.TerminationMetadata{
				Cause:        model.TerminationCauseError,
				ProviderCode: "rate_limit_error",
				ProviderDetails: map[string]any{
					"error_code":   "enforced_spend_limit_reached",
					"future_field": map[string]any{"source": "upstream"},
				},
				Detail: "Spend cap reached",
			},
		}},
	})
	if err != nil {
		t.Fatalf("transform stream: %v", err)
	}
	streamText := string(streamPayload)
	if !strings.Contains(streamText, `"type":"response.failed"`) ||
		!strings.Contains(streamText, `"error_code":"enforced_spend_limit_reached"`) ||
		!strings.Contains(streamText, `"future_field":{"source":"upstream"}`) {
		t.Fatalf("failed terminal lost provider details: %s", streamText)
	}
}
