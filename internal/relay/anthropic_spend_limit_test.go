package relay

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/inbound"
	tm "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	outanthropic "github.com/lingyuins/octopus/internal/transformer/outbound/anthropic"
)

func TestAnthropicEnforcedSpendLimitSkipsRetryAndCooldown(t *testing.T) {
	internalResponse, err := (&outanthropic.MessageOutbound{}).TransformStream(context.Background(), []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"fixture","details":{"error_code":"enforced_spend_limit_reached"}}}`))
	if err != nil {
		t.Fatalf("decode enforced spend-limit stream event: %v", err)
	}
	termination := internalResponse.Termination
	providerErr := providerTerminalFailureError(termination)
	if !termination.NoRetry || !customErrorIsDeterministicFailure(termination) {
		t.Fatalf("enforced spend-limit termination is not deterministic: %#v", termination)
	}
	decision := ClassifyRelayError(termination.ProviderHTTPStatus, providerErr, false)
	if decision.Scope != ScopeNone || !decision.SkipFailureAccounting || shouldRecordChannelFailure(decision) {
		t.Fatalf("enforced spend-limit decision = %+v, must have no retry/cooldown", decision)
	}
	if _, ok := terminalCauseFromError(providerErr); !ok {
		t.Fatal("enforced spend-limit terminal was not preserved in the provider error")
	}
}

func TestOrdinaryAnthropicRateLimitRemainsSameChannelRetryable(t *testing.T) {
	for _, errorCode := range []string{"", "contract_spend_limit_reached"} {
		internalResponse, err := (&outanthropic.MessageOutbound{}).TransformStream(context.Background(), []byte(`{"type":"error","error":{"type":"rate_limit_error","message":"fixture","details":{"error_code":"` + errorCode + `"}}}`))
		if err != nil {
			t.Fatalf("decode ordinary rate-limit stream event: %v", err)
		}
		termination := internalResponse.Termination
		if termination.NoRetry {
			t.Fatalf("ordinary rate-limit details %q were marked no-retry", errorCode)
		}
		decision := ClassifyRelayError(termination.ProviderHTTPStatus, providerTerminalFailureError(termination), false)
		if decision.Scope != ScopeSameChannel || decision.Code != http.StatusTooManyRequests {
			t.Fatalf("ordinary rate-limit decision for %q = %+v, want same-channel retry", errorCode, decision)
		}
	}
}

func TestAnthropicSpendLimitPassthroughPreservesOriginalFrame(t *testing.T) {
	attempt, recorder := newStreamTestAttempt(t, context.Background())
	attempt.adapterType = outbound.OutboundTypePassthrough
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeAnthropic)
	attempt.internalRequest.RawAPIFormat = tm.APIFormatAnthropicMessage
	attempt.internalRequest.RawRequest = []byte(`{"model":"stub-model","max_tokens":32,"messages":[],"stream":true}`)
	if _, err := attempt.outAdapter.TransformRequest(context.Background(), attempt.internalRequest, "https://upstream.example", ""); err != nil {
		t.Fatalf("initialize passthrough delegate: %v", err)
	}
	wire := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"Spend cap reached\",\"details\":{\"error_code\":\"enforced_spend_limit_reached\",\"extra\":true}}}\n\n"
	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(wire)),
	})
	if err == nil {
		t.Fatal("passthrough provider error did not produce a terminal failure")
	}
	if got := recorder.Body.String(); got != wire {
		t.Fatalf("passthrough changed upstream frame:\n got: %q\nwant: %q", got, wire)
	}
}
