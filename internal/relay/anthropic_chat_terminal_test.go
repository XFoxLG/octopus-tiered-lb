package relay

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
	tm "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestAnthropicStreamErrorAfterOutputUsesChatErrorEvent(t *testing.T) {
	attempt, recorder := newStreamTestAttempt(t, context.Background())
	attempt.adapterType = outbound.OutboundTypeAnthropic
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
	attempt.group = &appmodel.Group{ReasoningBufferStrategy: "immediate"}
	body := `event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

event: error
data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}

`

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	})
	termination, ok := terminalCauseFromError(err)
	if !ok || termination.ProviderCode != "overloaded_error" {
		t.Fatalf("terminal outcome = (%#v, %t), err=%v", termination, ok, err)
	}
	got := recorder.Body.String()
	if !strings.Contains(got, "partial") || !strings.Contains(got, "event: error") ||
		!strings.Contains(got, `"code":"overloaded_error"`) || !strings.Contains(got, `"message":"Overloaded"`) {
		t.Fatalf("partial output or typed provider error missing: %s", got)
	}
	if strings.Contains(got, `"finish_reason":"length"`) || strings.Contains(got, "[DONE]") {
		t.Fatalf("provider failure became a successful or token-limit terminal: %s", got)
	}
}

func TestAnthropicStreamErrorStatusFeedsRecoveryClassification(t *testing.T) {
	for _, testCase := range []struct {
		providerCode string
		status       int
	}{
		{providerCode: "authentication_error", status: http.StatusUnauthorized},
		{providerCode: "rate_limit_error", status: http.StatusTooManyRequests},
	} {
		t.Run(testCase.providerCode, func(t *testing.T) {
			providerErr := providerTerminalFailureError(tm.TerminationMetadata{
				Cause:               tm.TerminationCauseError,
				ProviderCode:        testCase.providerCode,
				Detail:              "provider rejected recovery probe",
				UpstreamStreamError: true,
				ProviderHTTPStatus:  testCase.status,
			})
			status, recovered := recoveryProbeResult(http.StatusOK, providerErr)
			if status != testCase.status || recovered {
				t.Fatalf("recovery result = (%d, %t), want (%d, false)", status, recovered, testCase.status)
			}
			decision := ClassifyRelayError(status, providerErr, false)
			if decision.Scope != ScopeSameChannel || decision.Code != testCase.status {
				t.Fatalf("provider error decision = %+v", decision)
			}
		})
	}
}

func TestUnknownAnthropicStreamErrorCannotRecoverCooldownProbe(t *testing.T) {
	attempt, _ := newStreamTestAttempt(t, context.Background())
	attempt.adapterType = outbound.OutboundTypeAnthropic
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeAnthropic)
	attempt.group = &appmodel.Group{ReasoningBufferStrategy: "immediate"}

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(`event: error
data: {"type":"error","error":{"type":"future_error","message":"provider rejected recovery probe"}}

`)),
	})
	termination, ok := terminalCauseFromError(err)
	if !ok || termination.ProviderCode != "future_error" || termination.ProviderHTTPStatus != 0 {
		t.Fatalf("terminal outcome = (%#v, %t), err=%v", termination, ok, err)
	}

	status, recovered := recoveryProbeResult(http.StatusOK, err)
	if status != http.StatusOK || recovered {
		t.Fatalf("recovery result = (%d, %t), want (200, false)", status, recovered)
	}
	if decision := ClassifyRelayError(status, err, false); decision.Scope != ScopeNextChannel {
		t.Fatalf("unknown provider error scope = %s, want next candidate", decision.Scope)
	}
}
