package relay

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestClassifyRelayError_Success(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		err        error
		written    bool
		wantScope  RetryScope
		wantError  bool
	}{
		{
			name:       "success 200",
			statusCode: 200,
			err:        nil,
			written:    false,
			wantScope:  ScopeNone,
			wantError:  false,
		},
		{
			name:       "success 201",
			statusCode: 201,
			err:        nil,
			written:    false,
			wantScope:  ScopeNone,
			wantError:  false,
		},
		{
			name:       "success 299",
			statusCode: 299,
			err:        nil,
			written:    false,
			wantScope:  ScopeNone,
			wantError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyRelayError(tt.statusCode, tt.err, tt.written)
			if got.Scope != tt.wantScope {
				t.Errorf("ClassifyRelayError() Scope = %v, want %v", got.Scope, tt.wantScope)
			}
			if got.IsError != tt.wantError {
				t.Errorf("ClassifyRelayError() IsError = %v, want %v", got.IsError, tt.wantError)
			}
		})
	}
}

func TestClassifyRelayError_Written(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		err        error
		written    bool
		wantScope  RetryScope
		wantError  bool
	}{
		{
			name:       "written with error",
			statusCode: 500,
			err:        errors.New("some error"),
			written:    true,
			wantScope:  ScopeAbortAll,
			wantError:  true,
		},
		{
			name:       "written with success",
			statusCode: 200,
			err:        nil,
			written:    true,
			wantScope:  ScopeNone,
			wantError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyRelayError(tt.statusCode, tt.err, tt.written)
			if got.Scope != tt.wantScope {
				t.Errorf("ClassifyRelayError() Scope = %v, want %v", got.Scope, tt.wantScope)
			}
			if got.IsError != tt.wantError {
				t.Errorf("ClassifyRelayError() IsError = %v, want %v", got.IsError, tt.wantError)
			}
		})
	}
}

func TestClassifyRelayError_FirstVisibleTimeoutExhaustsRequest(t *testing.T) {
	got := ClassifyRelayError(http.StatusOK, fmt.Errorf("wrapped: %w", errFirstVisibleOutputTimeout), false)
	if got.Scope != ScopeAbortAll {
		t.Fatalf("first-visible timeout scope = %s, want %s", got.Scope, ScopeAbortAll)
	}
	if !got.IsError {
		t.Fatal("first-visible timeout must remain an error")
	}
	if !got.SkipFailureAccounting {
		t.Fatal("recovery deadline must skip channel failure accounting")
	}
	if shouldTryAdapterFallback(attemptResult{Err: errFirstVisibleOutputTimeout, Decision: got}, 0, 2) {
		t.Fatal("request-wide first-visible timeout must not try another protocol adapter")
	}
}

func TestClassifyRelayError_CandidateTimeoutRotatesWithoutProtocolFallback(t *testing.T) {
	for _, written := range []bool{false, true} {
		err := fmt.Errorf("%w: %w", errFirstVisibleCandidateTimeout, errFirstVisibleOutputTimeout)
		decision := ClassifyRelayError(http.StatusOK, err, written)
		wantScope := ScopeNextChannel
		if written {
			wantScope = ScopeAbortAll
		}
		if decision.Scope != wantScope || !decision.SkipFailureAccounting || shouldRecordChannelFailure(decision) {
			t.Fatalf("candidate timeout decision = %+v", decision)
		}
		if shouldTryAdapterFallback(attemptResult{Err: err, Written: written, Decision: decision}, 0, 2) {
			t.Fatal("candidate timeout tried another protocol in the same channel")
		}
	}
}

func TestClassifyRelayError_HTTP4xx(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		err        error
		wantScope  RetryScope
		wantReason string
	}{
		{
			name:       "400 bad request",
			statusCode: 400,
			err:        errors.New("bad request"),
			wantScope:  ScopeNone,
			wantReason: "bad request",
		},
		{
			name:       "401 unauthorized",
			statusCode: 401,
			err:        errors.New("unauthorized"),
			wantScope:  ScopeSameChannel,
			wantReason: "unauthorized",
		},
		{
			name:       "403 forbidden",
			statusCode: 403,
			err:        errors.New("forbidden"),
			wantScope:  ScopeSameChannel,
			wantReason: "forbidden",
		},
		{
			name:       "404 not found",
			statusCode: 404,
			err:        errors.New("not found"),
			wantScope:  ScopeNextChannel,
			wantReason: "not found",
		},
		{
			name:       "429 rate limited",
			statusCode: 429,
			err:        errors.New("rate limited"),
			wantScope:  ScopeSameChannel,
			wantReason: "rate limited",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyRelayError(tt.statusCode, tt.err, false)
			if got.Scope != tt.wantScope {
				t.Errorf("ClassifyRelayError() Scope = %v, want %v", got.Scope, tt.wantScope)
			}
			if !got.IsError {
				t.Errorf("ClassifyRelayError() IsError should be true for %d", tt.statusCode)
			}
		})
	}
}

func TestClassifyRelayError_HTTP5xx(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		err        error
		wantScope  RetryScope
	}{
		{
			name:       "500 internal server error",
			statusCode: 500,
			err:        errors.New("internal error"),
			wantScope:  ScopeNextChannel,
		},
		{
			name:       "502 bad gateway",
			statusCode: 502,
			err:        errors.New("bad gateway"),
			wantScope:  ScopeNextChannel,
		},
		{
			name:       "503 service unavailable",
			statusCode: 503,
			err:        errors.New("service unavailable"),
			wantScope:  ScopeNextChannel,
		},
		{
			name:       "504 gateway timeout",
			statusCode: 504,
			err:        errors.New("gateway timeout"),
			wantScope:  ScopeNextChannel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyRelayError(tt.statusCode, tt.err, false)
			if got.Scope != tt.wantScope {
				t.Errorf("ClassifyRelayError() Scope = %v, want %v", got.Scope, tt.wantScope)
			}
			if !got.IsError {
				t.Errorf("ClassifyRelayError() IsError should be true for %d", tt.statusCode)
			}
		})
	}
}

func TestClassifyRelayError_NetworkErrors(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		wantScope RetryScope
	}{
		{
			name:      "timeout error",
			err:       &timeoutError{},
			wantScope: ScopeNextChannel,
		},
		{
			name:      "connection refused",
			err:       errors.New("connection refused"),
			wantScope: ScopeNextChannel,
		},
		{
			name:      "connection reset",
			err:       errors.New("connection reset by peer"),
			wantScope: ScopeNextChannel,
		},
		{
			name:      "network unreachable",
			err:       errors.New("network is unreachable"),
			wantScope: ScopeNextChannel,
		},
		{
			name:      "DNS error",
			err:       errors.New("no such host"),
			wantScope: ScopeNextChannel,
		},
		{
			name:      "generic error",
			err:       errors.New("some unknown error"),
			wantScope: ScopeNextChannel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyRelayError(0, tt.err, false)
			if got.Scope != tt.wantScope {
				t.Errorf("ClassifyRelayError() Scope = %v, want %v", got.Scope, tt.wantScope)
			}
			if !got.IsError {
				t.Errorf("ClassifyRelayError() IsError should be true")
			}
		})
	}
}

func TestClassifyRelayError_TransformerError(t *testing.T) {
	// 200 status code but with error (transformer error)
	got := ClassifyRelayError(200, errors.New("transformer failed"), false)
	if got.Scope != ScopeNextChannel {
		t.Errorf("ClassifyRelayError() Scope = %v, want %v", got.Scope, ScopeNextChannel)
	}
	if !got.IsError {
		t.Errorf("ClassifyRelayError() IsError should be true for transformer error")
	}
}

func TestRelayAttemptForward_ReturnsUpstreamStatusCodeOnError(t *testing.T) {
	ra := &relayAttempt{}
	resp := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Body:       io.NopCloser(strings.NewReader("rate limited")),
	}

	statusCode, err := ra.handleForwardResponse(resp)
	if statusCode != http.StatusTooManyRequests {
		t.Fatalf("handleForwardResponse() statusCode = %d, want %d", statusCode, http.StatusTooManyRequests)
	}
	if err == nil {
		t.Fatal("handleForwardResponse() error = nil, want non-nil")
	}
	if !strings.Contains(err.Error(), "429") {
		t.Fatalf("handleForwardResponse() error = %q, want to contain 429", err.Error())
	}
}

func TestGetMaxAttemptsPerCandidate_Default(t *testing.T) {
	got := getMaxAttemptsPerCandidate(nil, nil, nil)
	want := defaultMaxRetryPerCandidate + 1
	if got != want {
		t.Fatalf("getMaxAttemptsPerCandidate(nil, nil, nil) = %d, want %d", got, want)
	}
}

func TestGetMaxAttemptsPerCandidate_ItemOverridePriority(t *testing.T) {
	zero := 0
	two := 2
	five := 5
	minusOne := -1

	testCases := []struct {
		name     string
		channel  *dbmodel.Channel
		group    *dbmodel.Group
		item     *dbmodel.GroupItem
		expected int
	}{
		{
			// 条目 0 = 该条目候选不重试，压过渠道/分组配置（条目 > 渠道 > 分组 > 全局）。
			name:     "item zero overrides channel and group",
			channel:  &dbmodel.Channel{RelayRetryCountOverride: 5},
			group:    &dbmodel.Group{RelayRetryCount: 3},
			item:     &dbmodel.GroupItem{RelayRetryCountOverride: &zero},
			expected: 1,
		},
		{
			name:     "item positive overrides channel and group",
			channel:  &dbmodel.Channel{RelayRetryCountOverride: 5},
			group:    &dbmodel.Group{RelayRetryCount: 3},
			item:     &dbmodel.GroupItem{RelayRetryCountOverride: &two},
			expected: 3,
		},
		{
			// 条目 NULL（nil）= 跟随下层：渠道覆盖生效。
			name:     "item nil falls back to channel override",
			channel:  &dbmodel.Channel{RelayRetryCountOverride: 5},
			group:    &dbmodel.Group{RelayRetryCount: 3},
			item:     &dbmodel.GroupItem{},
			expected: 6,
		},
		{
			// 条目负值同样视为未配置（防御性：前端不应发负数，但拒绝生效）。
			name:     "item negative falls back to channel override",
			channel:  &dbmodel.Channel{RelayRetryCountOverride: 5},
			group:    &dbmodel.Group{RelayRetryCount: 3},
			item:     &dbmodel.GroupItem{RelayRetryCountOverride: &minusOne},
			expected: 6,
		},
		{
			// 条目 NULL 且渠道未覆盖（-1）：分组 RelayRetryCount 生效。
			name:     "item nil channel unset uses group",
			channel:  &dbmodel.Channel{RelayRetryCountOverride: -1},
			group:    &dbmodel.Group{RelayRetryCount: 3},
			item:     &dbmodel.GroupItem{},
			expected: 4,
		},
		{
			// 全链路未配置：回退全局默认。
			name:     "all unset uses global default",
			channel:  &dbmodel.Channel{RelayRetryCountOverride: -1},
			group:    &dbmodel.Group{RelayRetryCount: -1},
			item:     &dbmodel.GroupItem{RelayRetryCountOverride: &five},
			expected: 6,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			got := getMaxAttemptsPerCandidate(testCase.channel, testCase.group, testCase.item)
			if got != testCase.expected {
				t.Fatalf("getMaxAttemptsPerCandidate() = %d, want %d", got, testCase.expected)
			}
		})
	}
}

func TestRetryScope_String(t *testing.T) {
	tests := []struct {
		scope RetryScope
		want  string
	}{
		{ScopeNone, "none"},
		{ScopeSameChannel, "same_channel"},
		{ScopeNextChannel, "next_channel"},
		{ScopeAbortAll, "abort_all"},
		{RetryScope(99), "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			if got := tt.scope.String(); got != tt.want {
				t.Errorf("RetryScope.String() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsRetryAllowed(t *testing.T) {
	tests := []struct {
		name         string
		decision     RetryDecision
		wantContinue bool
		wantSwitch   bool
	}{
		{
			name:         "ScopeNone - no retry",
			decision:     RetryDecision{Scope: ScopeNone},
			wantContinue: false,
			wantSwitch:   false,
		},
		{
			name:         "ScopeSameChannel - retry same channel",
			decision:     RetryDecision{Scope: ScopeSameChannel},
			wantContinue: true,
			wantSwitch:   false,
		},
		{
			name:         "ScopeNextChannel - switch channel",
			decision:     RetryDecision{Scope: ScopeNextChannel},
			wantContinue: true,
			wantSwitch:   true,
		},
		{
			name:         "ScopeAbortAll - stop all",
			decision:     RetryDecision{Scope: ScopeAbortAll},
			wantContinue: false,
			wantSwitch:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			continueRetry, switchChannel := IsRetryAllowed(tt.decision)
			if continueRetry != tt.wantContinue {
				t.Errorf("IsRetryAllowed() continueRetry = %v, want %v", continueRetry, tt.wantContinue)
			}
			if switchChannel != tt.wantSwitch {
				t.Errorf("IsRetryAllowed() switchChannel = %v, want %v", switchChannel, tt.wantSwitch)
			}
		})
	}
}

// timeoutError implements net.Error with Timeout() returning true
type timeoutError struct{}

func (e *timeoutError) Error() string   { return "timeout" }
func (e *timeoutError) Timeout() bool   { return true }
func (e *timeoutError) Temporary() bool { return true }

var _ net.Error = &timeoutError{}

func TestExtractUpstreamErrorDetail(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "nil error returns empty",
			err:  nil,
			want: "",
		},
		{
			name: "upstream error with status and body",
			err:  errors.New("upstream error: 429: {\"error\":\"rate limit exceeded\"}"),
			want: "429: {\"error\":\"rate limit exceeded\"}",
		},
		{
			name: "upstream error body too large",
			err:  errors.New("upstream error: 500: response body too large"),
			want: "500: response body too large",
		},
		{
			name: "non-http network error returned as-is",
			err:  errors.New("connection refused"),
			want: "connection refused",
		},
		{
			name: "transformer error returned as-is",
			err:  errors.New("failed to create request: invalid payload"),
			want: "failed to create request: invalid payload",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractUpstreamErrorDetail(tt.err); got != tt.want {
				t.Errorf("extractUpstreamErrorDetail() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractUpstreamErrorDetailFromWrappedAttemptError(t *testing.T) {
	// attempt() 会把 forward 错误再包一层 "channel X adapter=Y attempt N/M: ..."
	// 透传逻辑必须仍能抽出上游 body。
	err := errors.New(`channel foo adapter=openai-chat attempt 1/4: upstream error: 400: {"error":{"message":"输入内容过长","type":"invalid_request_error","code":"context_length_exceeded"}}`)
	got := extractUpstreamErrorDetail(err)
	want := `400: {"error":{"message":"输入内容过长","type":"invalid_request_error","code":"context_length_exceeded"}}`
	if got != want {
		t.Fatalf("extractUpstreamErrorDetail() = %q, want %q", got, want)
	}
}

func TestWriteClientTerminalErrorPassesUpstreamJSONBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	upstreamBody := `{"error":{"message":"输入内容过长，已超过当前模型的上下文限制，请减少历史消息、文件内容或提示词后重试。","type":"invalid_request_error","param":"","code":"context_length_exceeded"}}`
	err := fmt.Errorf("channel demo adapter=openai-chat attempt 1/4: upstream error: 400: %s", upstreamBody)

	writeClientTerminalError(c, nil, outbound.OutboundTypeOpenAIChat, http.StatusBadRequest, err)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusBadRequest, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("content-type = %q, want application/json", ct)
	}
	if got := strings.TrimSpace(w.Body.String()); got != upstreamBody {
		t.Fatalf("body = %s, want %s", got, upstreamBody)
	}
	if !strings.Contains(w.Body.String(), "context_length_exceeded") {
		t.Fatalf("body missing context_length_exceeded: %s", w.Body.String())
	}
}

func TestWriteClientTerminalErrorPassthroughPreservesUpstreamResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	body := `{"upstream":"keep exact"}`
	err := &upstreamHTTPError{
		statusCode:  418,
		body:        body,
		contentType: "text/custom; charset=utf-8",
	}
	channel := &dbmodel.Channel{ErrorPresentationMode: dbmodel.ChannelErrorPresentationPassthrough}

	writeClientTerminalError(c, channel, outbound.OutboundTypeOpenAIChat, err.statusCode, err)

	if recorder.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusTeapot)
	}
	if got := recorder.Header().Get("Content-Type"); got != err.contentType {
		t.Fatalf("content-type = %q, want %q", got, err.contentType)
	}
	if got := recorder.Body.String(); got != body {
		t.Fatalf("body = %q, want %q", got, body)
	}
}

func TestWriteClientTerminalErrorPassthroughPreservesOrdinaryUnauthorizedResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	body := `{"error":{"message":"invalid api key","code":"invalid_api_key"}}`
	err := &upstreamHTTPError{
		statusCode:  http.StatusUnauthorized,
		body:        body,
		contentType: "application/json",
	}
	writeClientTerminalError(c, &dbmodel.Channel{
		ErrorPresentationMode: dbmodel.ChannelErrorPresentationPassthrough,
	}, outbound.OutboundTypeOpenAIChat, err.statusCode, err)

	if recorder.Code != http.StatusUnauthorized || recorder.Body.String() != body {
		t.Fatalf("ordinary unauthorized passthrough = %d %q, want %d %q", recorder.Code, recorder.Body.String(), http.StatusUnauthorized, body)
	}
}

func TestWriteClientTerminalErrorGatewayModeKeepsGatewayPresentation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	err := &upstreamHTTPError{
		statusCode:  503,
		body:        `{"error":{"message":"upstream unavailable"}}`,
		contentType: "application/json",
	}
	writeClientTerminalError(c, &dbmodel.Channel{}, outbound.OutboundTypeOpenAIChat, err.statusCode, err)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
	if got := recorder.Body.String(); got != err.body {
		t.Fatalf("gateway body = %q, want existing gateway body %q", got, err.body)
	}
}

func TestWriteClientTerminalErrorPassthroughKeepsDeterministicRequestErrorGatewayPresentation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	err := &upstreamHTTPError{
		statusCode:  400,
		body:        `{"error":{"code":"context_length_exceeded","message":"too long"}}`,
		contentType: "application/json",
	}
	writeClientTerminalError(c, &dbmodel.Channel{
		ErrorPresentationMode: dbmodel.ChannelErrorPresentationPassthrough,
	}, outbound.OutboundTypeOpenAIChat, err.statusCode, err)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
	if got := recorder.Body.String(); got != err.body {
		t.Fatalf("deterministic body = %q, want gateway-compatible body %q", got, err.body)
	}
}

func TestWriteClientTerminalErrorPassthroughKeepsContentPolicyErrorGatewayPresentation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		code    string
		message string
		status  int
	}{
		{code: "content_filter", message: "request was blocked", status: http.StatusBadRequest},
		{code: "content_policy_violation", message: "request was blocked", status: http.StatusBadRequest},
		{code: "moderation_blocked", message: "Image generation failed due to content moderation.", status: http.StatusBadRequest},
		{code: "misalignment_policy_violation", message: "Request was stopped by misalignment monitoring.", status: http.StatusForbidden},
	} {
		t.Run(tc.code, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			body := `{"error":{"message":"` + tc.message + `","code":"` + tc.code + `"}}`
			err := &upstreamHTTPError{statusCode: tc.status, body: body, contentType: "application/problem+json"}
			writeClientTerminalError(c, &dbmodel.Channel{
				ErrorPresentationMode: dbmodel.ChannelErrorPresentationPassthrough,
				ErrorMessageTemplate:  "rewritten policy response",
			}, outbound.OutboundTypeOpenAIChat, err.statusCode, err)
			if recorder.Code != tc.status || recorder.Body.String() != body {
				t.Fatalf("policy error presentation = %d %q, want gateway HTTP 400 body %q", recorder.Code, recorder.Body.String(), body)
			}
			if got := recorder.Header().Get("Content-Type"); got == err.contentType {
				t.Fatalf("policy error Content-Type = %q, unexpectedly preserved upstream presentation", got)
			}
		})
	}
}

func TestWriteClientTerminalErrorPassthroughDoesNotRewriteCommittedSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	_, _ = c.Writer.Write([]byte("data: already committed\n\n"))

	err := &upstreamHTTPError{
		statusCode:  503,
		body:        `{"error":{"message":"upstream unavailable"}}`,
		contentType: "application/json",
	}
	writeClientTerminalError(c, &dbmodel.Channel{
		ErrorPresentationMode: dbmodel.ChannelErrorPresentationPassthrough,
	}, outbound.OutboundTypeOpenAIChat, err.statusCode, err)

	if !strings.Contains(recorder.Body.String(), "data: already committed") {
		t.Fatalf("committed response was lost: %q", recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), `"upstream unavailable"`) {
		t.Fatalf("committed response was rewritten as raw passthrough: %q", recorder.Body.String())
	}
}

func TestWriteClientTerminalErrorWrapsPlainTextBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	err := errors.New("upstream error: 400: prompt is too long")
	writeClientTerminalError(c, nil, outbound.OutboundTypeOpenAIChat, http.StatusBadRequest, err)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusBadRequest, w.Body.String())
	}
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := jsonAPI.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal body: %v; body=%s", err, w.Body.String())
	}
	if payload.Error.Message != "prompt is too long" {
		t.Fatalf("message = %q, want prompt is too long", payload.Error.Message)
	}
	if payload.Error.Type != "invalid_request_error" {
		t.Fatalf("type = %q, want invalid_request_error", payload.Error.Type)
	}
}

func TestWriteClientTerminalErrorFallsBackToBadGatewayWithoutHTTPStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	writeClientTerminalError(c, nil, outbound.OutboundTypeOpenAIChat, 0, errors.New("connection refused"))

	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusBadGateway, w.Body.String())
	}
}

func TestGetMaxRetryPerCandidate_AllowsZero(t *testing.T) {
	// 设为 0 表示该候选渠道内不进行 Key 级重试（issue #95 改动1）。
	// 这里只验证函数在内存未配置时回退默认值，0 的行为由 setting 校验保证。
	got := getMaxRetryPerCandidate(nil, nil)
	if got != defaultMaxRetryPerCandidate {
		t.Fatalf("getMaxRetryPerCandidate(nil, nil) = %d, want default %d", got, defaultMaxRetryPerCandidate)
	}
}

func TestGetMaxRetryPerCandidate_OverridePriority(t *testing.T) {
	// 阶段2 三层回退：渠道覆盖 > 分组覆盖 > 全局默认。
	// 渠道/分组未配置用 -1 表示（迁移 063 的默认值），逐层往下找。
	channel := &dbmodel.Channel{RelayRetryCountOverride: 0}
	group := &dbmodel.Group{RelayRetryCount: 2}
	if got := getMaxRetryPerCandidate(channel, group); got != 0 {
		t.Fatalf("channel override should win: got %d, want 0 (0 = 不重试)", got)
	}
	channel.RelayRetryCountOverride = -1
	if got := getMaxRetryPerCandidate(channel, group); got != 2 {
		t.Fatalf("group override expected after channel -1: got %d, want 2", got)
	}
	if got := getMaxRetryPerCandidate(channel, nil); got != defaultMaxRetryPerCandidate {
		t.Fatalf("global fallback expected when group nil: got %d, want %d", got, defaultMaxRetryPerCandidate)
	}
}

func TestGetMaxRouteRetries_GroupOverride(t *testing.T) {
	// 阶段2 分组路由轮次：>=1 覆盖全局；-1/未配置跟随全局。
	if got := getMaxRouteRetries(nil); got != defaultMaxRouteRetries {
		t.Fatalf("getMaxRouteRetries(nil) = %d, want default %d", got, defaultMaxRouteRetries)
	}
	group := &dbmodel.Group{RelayRouteRetries: 5}
	if got := getMaxRouteRetries(group); got != 5 {
		t.Fatalf("group route override expected: got %d, want 5", got)
	}
	follow := &dbmodel.Group{RelayRouteRetries: -1}
	if got := getMaxRouteRetries(follow); got != defaultMaxRouteRetries {
		t.Fatalf("route retries -1 should follow global: got %d, want %d", got, defaultMaxRouteRetries)
	}
}

func TestGetMaxTotalAttempts_FallsBackToDefaultWhenZero(t *testing.T) {
	// issue #192：所有渠道均不可用（key 全冷却/熔断）时，若 0 被当作「不限制」会让
	// attempts 无上限膨胀，单条 relay_log 可达数百 MB。0 现在回退到内置默认上限。
	got := getMaxTotalAttempts()
	if got != defaultMaxTotalAttempts {
		t.Fatalf("getMaxTotalAttempts() = %d, want default %d", got, defaultMaxTotalAttempts)
	}
	if got <= 0 {
		t.Fatalf("getMaxTotalAttempts() = %d, want a positive safety cap", got)
	}
}
