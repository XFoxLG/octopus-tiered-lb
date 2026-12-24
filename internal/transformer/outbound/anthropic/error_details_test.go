package anthropic

import (
	"context"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestAnthropicStreamErrorPreservesDetailsAndExactSpendCapPolicy(t *testing.T) {
	internalResponse, err := (&MessageOutbound{}).TransformStream(context.Background(), []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"Spend cap reached","details":{"error_code":"enforced_spend_limit_reached","vendor":{"reason":"fixture"}}}}`))
	if err != nil {
		t.Fatalf("transform stream error: %v", err)
	}
	termination := internalResponse.Termination
	if termination.Cause != model.TerminationCauseError || termination.ProviderCode != "rate_limit_error" {
		t.Fatalf("provider terminal = %#v", termination)
	}
	if termination.ProviderDetails["error_code"] != "enforced_spend_limit_reached" || termination.ProviderDetails["vendor"] == nil {
		t.Fatalf("provider details were not preserved: %#v", termination.ProviderDetails)
	}
	if !termination.NoRetry {
		t.Fatal("exact enforced spend cap must not be retried")
	}
}

func TestAnthropicRateLimitDetailsOnlySuppressExactEnforcedSpendCap(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		typeVal string
		code    string
	}{
		{name: "contract spend cap", typeVal: "rate_limit_error", code: "contract_spend_limit_reached"},
		{name: "unknown details code", typeVal: "rate_limit_error", code: "other"},
		{name: "code on another error type", typeVal: "api_error", code: "enforced_spend_limit_reached"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			payload := []byte(`{"type":"error","error":{"type":"` + testCase.typeVal + `","message":"fixture","details":{"error_code":"` + testCase.code + `","future_field":{"reason":"retained"}}}}`)
			internalResponse, err := (&MessageOutbound{}).TransformStream(context.Background(), payload)
			if err != nil {
				t.Fatalf("transform stream error: %v", err)
			}
			termination := internalResponse.Termination
			if termination.NoRetry {
				t.Fatalf("non-matching spend-cap code marked no-retry: %#v", termination)
			}
			if termination.ProviderDetails["error_code"] != testCase.code || termination.ProviderDetails["future_field"] == nil {
				t.Fatalf("provider details were not preserved: %#v", termination.ProviderDetails)
			}
		})
	}
}
