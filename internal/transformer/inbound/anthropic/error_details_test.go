package anthropic

import (
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestAnthropicProviderFailureEnvelopePreservesDetails(t *testing.T) {
	termination := model.TerminationMetadata{
		Cause:               model.TerminationCauseError,
		ProviderCode:        "rate_limit_error",
		ProviderDetails:     map[string]any{"error_code": "enforced_spend_limit_reached", "future_field": map[string]any{"reason": "fixture"}},
		Detail:              "Spend cap reached",
		UpstreamStreamError: true,
	}
	payload, err := transformAnthropicStreamProviderFailure(termination)
	if err != nil {
		t.Fatalf("transform provider failure: %v", err)
	}
	dataStart := strings.Index(string(payload), "data:")
	if dataStart < 0 {
		t.Fatalf("provider failure has no SSE data frame: %s", payload)
	}
	data := []byte(strings.TrimSpace(string(payload[dataStart+len("data:"):])) )
	var event StreamEvent
	if err := transformer.Unmarshal(data, &event); err != nil {
		t.Fatalf("decode provider failure: %v", err)
	}
	if event.Error == nil || event.Error.Type != "rate_limit_error" || event.Error.Details["error_code"] != "enforced_spend_limit_reached" {
		t.Fatalf("provider failure details = %#v", event.Error)
	}
	if event.Error.Details["future_field"] == nil {
		t.Fatalf("unknown provider details discarded: %#v", event.Error.Details)
	}
}
