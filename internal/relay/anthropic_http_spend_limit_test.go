package relay

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/relay/balancer"
)

func TestAnthropicEnforcedSpendLimitHTTPDoesNotRetryOrCoolKey(t *testing.T) {
	const channelID, keyID = 93071, 93071
	body := `{"type":"error","error":{"type":"rate_limit_error","message":"Spend cap reached","details":{"error_code":"enforced_spend_limit_reached","future_field":true}}}`
	err := readUpstreamHTTPError(&http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, 1024)
	decision := ClassifyRelayError(http.StatusTooManyRequests, err, false)
	if decision.Scope != ScopeNone || !decision.SkipFailureAccounting {
		t.Fatalf("enforced spend-limit decision = %+v, want no retry and skipped accounting", decision)
	}
	if !strings.Contains(err.Error(), `"error_code":"enforced_spend_limit_reached"`) || !strings.Contains(err.Error(), `"future_field":true`) {
		t.Fatalf("upstream body details were not retained: %v", err)
	}
	recordUpstreamRecovery(channelID, keyID, "claude-test", decision)
	if balancer.IsKeyOnCooldown(channelID, keyID, "claude-test") {
		t.Fatal("enforced spend limit placed key on cooldown")
	}
}

func TestAnthropicOrdinaryHTTPRateLimitsRemainSameChannelRetryable(t *testing.T) {
	for _, errorCode := range []string{"", "contract_spend_limit_reached", "future_rate_limit_code"} {
		errorBody := `{"error":{"type":"rate_limit_error","message":"ordinary rate limit"}`
		if errorCode != "" {
			errorBody += `,"details":{"error_code":"` + errorCode + `"}`
		}
		errorBody += `}`
		err := readUpstreamHTTPError(&http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(errorBody)),
		}, 1024)
		decision := ClassifyRelayError(http.StatusTooManyRequests, err, false)
		if decision.Scope != ScopeSameChannel || decision.Code != http.StatusTooManyRequests || decision.SkipFailureAccounting {
			t.Fatalf("rate limit %q decision = %+v, want ordinary same-channel retry", errorCode, decision)
		}
	}
}
