package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/relay/balancer"

	dbmodel "github.com/lingyuins/octopus/internal/model"
)

func TestStructuredUpstreamRecovery(t *testing.T) {
	for _, tt := range []struct {
		name, body, category string
		status               int
		scope                RetryScope
		wait                 time.Duration
	}{
		{"quota is not invalid credentials", `{"error":{"type":"new_api_error","code":"insufficient_user_quota","message":"precharge exceeds remaining balance"}}`, "insufficient_balance", 403, ScopeSameChannel, 0},
		{"model cooldown", `{"error":{"code":"model_cooldown","model":"claude-opus-4-6-thinking","reset_seconds":904,"reset_time":"15m3s"}}`, "model_cooldown", 429, ScopeSameChannel, 904 * time.Second},
		{"account pool without structured recovery time", `{"error":{"code":"all_accounts_limited","type":"rate_limit_error","message":"All accounts limited. Wait 5887s."}}`, "account_pool_exhausted", 503, ScopeNextChannel, 0},
		{"protocol route unavailable", `{"error":{"type":"no_route","message":"model only supports chat"}}`, "protocol_no_route", 503, ScopeNextChannel, 0},
		{"regional restriction", `{"error":{"code":"unsupported_country_region_territory"}}`, "region_restricted", 403, ScopeNextChannel, 0},
		{"credential invalid (401)", `{"error":{"code":"invalid_api_key"}}`, "credential_invalid", 401, ScopeSameChannel, 0},
		{"credential invalid (403)", `{"error":{"code":"invalid_api_key"}}`, "credential_invalid", 403, ScopeSameChannel, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := readUpstreamHTTPError(&http.Response{StatusCode: tt.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tt.body))}, 1024)
			d := ClassifyRelayError(tt.status, err, false)
			if d.Scope != tt.scope || d.Code != tt.status || d.RetryAfter != tt.wait || d.UpstreamError == nil || d.UpstreamError.Category != tt.category {
				t.Fatalf("decision = %+v, evidence=%+v", d, d.UpstreamError)
			}
			if shouldRecordChannelFailure(d) {
				t.Fatal("structured non-health failure penalized channel")
			}
			if tt.wait > 0 && shouldHoldOnRateLimit(rateLimitHoldConfig{Enabled: true, Interval: 10 * time.Second, MaxWait: time.Minute}, d) {
				if _, ok := rateLimitHoldWaitDuration(rateLimitHoldConfig{Enabled: true, Interval: 10 * time.Second, MaxWait: time.Minute}, d, 0); ok {
					t.Fatal("long cooldown entered short hold")
				}
			}
		})
	}
}

func TestProviderContentPolicyErrorIsDeterministic(t *testing.T) {
	for _, tc := range []struct {
		name, field, code string
		status            int
		message           string
	}{
		{"content filter code", "code", "content_filter", http.StatusBadRequest, "request was blocked"},
		{"content policy violation code", "code", "content_policy_violation", http.StatusBadRequest, "request was blocked"},
		{"image moderation blocked code", "code", "moderation_blocked", http.StatusBadRequest, "request was blocked"},
		{"content filter type", "type", "content_filter", http.StatusBadRequest, "request was blocked"},
		{"unprocessable policy with reasoning text", "code", "content_policy_violation", http.StatusUnprocessableEntity, "Thinking level EXTRA_HIGH is not supported for this model"},
		{"unprocessable policy with official xhigh text", "code", "content_policy_violation", http.StatusUnprocessableEntity, "Thinking level is unsupported: THINKING_LEVEL_XHIGH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"error":{"message":"` + tc.message + `","` + tc.field + `":"` + tc.code + `"}}`
			err := readUpstreamHTTPError(&http.Response{StatusCode: tc.status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, 1024)
			decision := ClassifyRelayError(tc.status, err, false)
			if decision.Scope != ScopeNone || !decision.SkipFailureAccounting || decision.UpstreamError == nil || decision.UpstreamError.Category != "content_policy" {
				t.Fatalf("policy failure classification = %+v", decision)
			}
			if shouldRecordChannelFailure(decision) {
				t.Fatal("content-policy rejection counted as channel failure")
			}
			if got := applyErrorPolicy(decision, &dbmodel.Channel{RetryableStatusCodes: "400,422", RetryableKeywords: "thinking level"}, tc.status, err.Error()); got.Scope != ScopeNone || !got.SkipFailureAccounting {
				t.Fatalf("channel retry policy reopened content-policy rejection: %+v", got)
			}
			if got := ClassifyRelayError(tc.status, err, true); got.Scope != ScopeAbortAll {
				t.Fatalf("committed stream decision = %+v, want abort", got)
			}
			recordUpstreamRecovery(91031, 91031, "policy-model", decision)
			if balancer.IsKeyOnCooldown(91031, 91031, "policy-model") {
				t.Fatal("content-policy rejection placed key on cooldown")
			}
		})
	}
}

func TestMisalignmentPolicyViolationIsDeterministic(t *testing.T) {
	body := `{"error":{"message":"The request was blocked by misalignment monitoring.","type":"invalid_request_error","code":"misalignment_policy_violation"}}`
	err := readUpstreamHTTPError(&http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, 1024)
	decision := ClassifyRelayError(http.StatusForbidden, err, false)
	if decision.Scope != ScopeNone || !decision.SkipFailureAccounting || decision.UpstreamError == nil || decision.UpstreamError.Category != "misalignment_policy_violation" {
		t.Fatalf("misalignment policy classification = %+v", decision)
	}
	if shouldRecordChannelFailure(decision) {
		t.Fatal("misalignment policy rejection counted as channel failure")
	}

	retry := applyErrorPolicy(decision, &dbmodel.Channel{
		RetryableStatusCodes: "403",
		RetryableKeywords:    "misalignment",
	}, http.StatusForbidden, err.Error())
	if retry.Scope != ScopeNone || !retry.SkipFailureAccounting {
		t.Fatalf("channel retry policy reopened misalignment policy rejection: %+v", retry)
	}

	recordUpstreamRecovery(91032, 91032, "policy-model", decision)
	if balancer.IsKeyOnCooldown(91032, 91032, "policy-model") {
		t.Fatal("misalignment policy rejection placed key on cooldown")
	}
}

func TestRecoveryClassificationDoesNotMatchArbitraryErrors(t *testing.T) {
	for _, err := range []error{errors.New("all accounts exhausted model_cooldown"), context.Canceled, context.DeadlineExceeded} {
		if evidence := upstreamErrorEvidence(err); evidence != nil {
			t.Fatalf("local error got upstream evidence: %+v", evidence)
		}
		if isChannelWideRateLimitError(err) {
			t.Fatal("local error matched provider rule")
		}
	}
	for _, body := range []string{`{"choices":[{"message":{"content":"model_cooldown 904"}}]}`, `{"error":{"code":"model_cooldown","reset_seconds":"904"}}`, `{"error":{"code":"model_cooldown","message":"retry in 904 seconds"}}`} {
		err := readUpstreamHTTPError(&http.Response{StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, 1024)
		if retryAfterFromError(err) != 0 {
			t.Fatal("unverified field interpreted as recovery time")
		}
	}
	if d := ClassifyRelayError(200, nil, true); d.IsError {
		t.Fatal("ordinary success became error")
	}
}

func TestGeminiThinkingLevelRejectionIsRequestSpecific(t *testing.T) {
	const modelName = "gemini-4-hydrogen-xhigh-pg"
	body := `{"error":{"message":"Thinking level EXTRA_HIGH is not supported for this model. Please retry with other thinking level.","type":"transient"}}`
	err := readUpstreamHTTPError(&http.Response{StatusCode: http.StatusBadRequest, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, 1024)
	decision := ClassifyRelayError(http.StatusBadRequest, err, false)
	if decision.Scope != ScopeNextChannel || !decision.SkipFailureAccounting ||
		decision.UpstreamError == nil || decision.UpstreamError.Category != "reasoning_incompatible" {
		t.Fatalf("thinking rejection decision = %+v, evidence=%+v", decision, decision.UpstreamError)
	}
	if !requestSpecificRecoveryFailure(decision) {
		t.Fatal("same channel/key/model must be excluded from later rounds of this request")
	}
	if shouldRecordChannelFailure(decision) {
		t.Fatal("unsupported model thinking level is not evidence of channel failure")
	}
	const channelID, keyID = 91006, 91006
	recordUpstreamRecovery(channelID, keyID, modelName, decision)
	if balancer.IsKeyOnCooldown(channelID, keyID, modelName) {
		t.Fatal("unsupported model thinking level must not place the key on cooldown")
	}
}

type recoveryReadError struct{}

func (recoveryReadError) Read([]byte) (int, error) { return 0, context.Canceled }
func (recoveryReadError) Close() error             { return nil }
func TestUpstreamErrorPreservesReadFailureAndBoundedRetryAfter(t *testing.T) {
	err := readUpstreamHTTPError(&http.Response{StatusCode: 503, Header: http.Header{"Retry-After": []string{"17"}}, Body: recoveryReadError{}}, 1024)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lost transport error: %v", err)
	}
	var upstream *upstreamHTTPError
	if !errors.As(err, &upstream) || upstream.statusCode != 503 || retryAfterFromError(err) != 17*time.Second {
		t.Fatalf("lost HTTP metadata: %v", err)
	}
	if got := parseRetryAfterHeader("9223372036854775807", time.Now()); got != 24*time.Hour {
		t.Fatalf("overflowed Retry-After: %v", got)
	}
}
