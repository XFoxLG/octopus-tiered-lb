package relay

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/client"
	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
)

func prepareErrorPresentationRoutingFixture(
	t *testing.T,
	respond func(*http.Request, int32) (*http.Response, error),
) (int, int, *atomic.Int32) {
	t.Helper()

	var upstreamCalls atomic.Int32
	firstChannelID := prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		return respond(request, upstreamCalls.Add(1))
	})
	secondChannelID := firstChannelID + 100

	firstChannel, err := channel.Get(firstChannelID, context.Background())
	if err != nil {
		t.Fatalf("get first fixture channel: %v", err)
	}
	firstChannel.Name = "error-presentation-first-fixture"
	firstChannel.RelayRetryCountOverride = 0
	channel.GetCache().Set(firstChannelID, *firstChannel)

	secondChannel := *firstChannel
	secondChannel.ID = secondChannelID
	secondChannel.Name = "error-presentation-second-fixture"
	secondChannel.Keys = []appmodel.ChannelKey{{
		ID:         secondChannelID,
		ChannelID:  secondChannelID,
		Enabled:    true,
		ChannelKey: "fixture-only-key",
	}}
	channel.GetCache().Set(secondChannelID, secondChannel)
	channel.GetKeyCache().Set(secondChannelID, secondChannel.Keys[0])
	t.Cleanup(func() {
		channel.GetCache().Del(secondChannelID)
		channel.GetKeyCache().Del(secondChannelID)
	})

	fixtureGroup, ok := group.GetCache().Get(firstChannelID)
	if !ok {
		t.Fatal("get fixture group from cache")
	}
	fixtureGroup.Mode = appmodel.GroupModeFailover
	fixtureGroup.RelayRetryCount = -1
	fixtureGroup.RelayRouteRetries = 1
	fixtureGroup.Items = append(fixtureGroup.Items, appmodel.GroupItem{
		ChannelID: secondChannelID,
		ModelName: "creative-fixture",
		Priority:  2,
		Weight:    1,
	})
	group.GetCache().Set(firstChannelID, fixtureGroup)
	group.RebuildIndexes()

	for key, value := range map[appmodel.SettingKey]string{
		appmodel.SettingKeyRelayRetryCount:       "1",
		appmodel.SettingKeyRelayRouteRetries:     "1",
		appmodel.SettingKeyRelayMaxTotalAttempts: "2",
	} {
		if err := setting.SetString(key, value); err != nil {
			t.Fatalf("set fixture setting %s: %v", key, err)
		}
	}

	fixtureClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatalf("get fixture HTTP client: %v", err)
	}
	if fixtureClient.Transport == nil {
		t.Fatal("fixture HTTP client has no transport")
	}

	return firstChannelID, secondChannelID, &upstreamCalls
}

func serveErrorPresentationRoutingFixture() *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	requestContext, _ := gin.CreateTestContext(recorder)
	requestContext.Request = httptest.NewRequest(
		http.MethodPost,
		"/v1/chat/completions",
		strings.NewReader(`{"model":"creative-fixture","messages":[{"role":"user","content":"fixture"}]}`),
	)
	requestContext.Request.Header.Set("Content-Type", "application/json")
	requestContext.Set("api_key_id", 890000)
	Handler(appmodel.EndpointTypeChat, inbound.InboundTypeOpenAIChat, requestContext)
	return recorder
}

func TestHandlerRetryableServerErrorFailsOverToNextCandidate(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	_, _, upstreamCalls := prepareErrorPresentationRoutingFixture(t, func(request *http.Request, call int32) (*http.Response, error) {
		if request.Method != http.MethodPost || request.URL.Host != "192.0.2.1" || request.URL.Path != "/v1/chat/completions" {
			return nil, fmt.Errorf("unexpected fixture request target")
		}
		if call == 1 {
			return newIndependentFixtureResponse(request, http.StatusServiceUnavailable, `{"error":{"message":"first candidate unavailable"}}`), nil
		}
		return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"recovered","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"recovered answer"},"finish_reason":"stop"}]}`), nil
	})

	recorder := serveErrorPresentationRoutingFixture()
	if upstreamCalls.Load() != 2 || recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "recovered answer") {
		t.Fatalf("ordinary server error did not fail over: calls=%d status=%d body=%s", upstreamCalls.Load(), recorder.Code, recorder.Body.String())
	}
	logs, lock := relaylog.GetCacheAndLock()
	lock.Lock()
	defer lock.Unlock()
	if len(logs) != 1 || len(logs[0].Attempts) != 2 || logs[0].Error != "" {
		t.Fatalf("failover attempt history = %+v", logs)
	}
}

func TestHandlerExhaustedPassthroughPreservesLastUpstreamError(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	firstChannelID, secondChannelID, upstreamCalls := prepareErrorPresentationRoutingFixture(t, func(request *http.Request, call int32) (*http.Response, error) {
		return newIndependentFixtureResponse(request, http.StatusBadRequest, `{"error":{"message":"candidate unavailable","code":"temporary_upstream_rejection"}}`), nil
	})
	firstChannel, err := channel.Get(firstChannelID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	firstChannel.RetryableStatusCodes = "400"
	channel.GetCache().Set(firstChannelID, *firstChannel)
	secondChannel, err := channel.Get(secondChannelID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secondChannel.ErrorPresentationMode = appmodel.ChannelErrorPresentationPassthrough
	secondChannel.RetryableStatusCodes = "400"
	channel.GetCache().Set(secondChannelID, *secondChannel)

	recorder := serveErrorPresentationRoutingFixture()
	if upstreamCalls.Load() != 2 || recorder.Code != http.StatusBadRequest {
		t.Fatalf("passthrough exhaustion = calls=%d status=%d body=%s", upstreamCalls.Load(), recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"candidate unavailable"`) || !strings.Contains(recorder.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("passthrough exhaustion lost upstream body or content type: headers=%v body=%s", recorder.Header(), recorder.Body.String())
	}
}

func TestHandlerExhaustedGatewayUsesGatewayPresentation(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	firstChannelID, secondChannelID, upstreamCalls := prepareErrorPresentationRoutingFixture(t, func(request *http.Request, call int32) (*http.Response, error) {
		return newIndependentFixtureResponse(request, http.StatusBadRequest, `{"error":{"message":"candidate unavailable","code":"temporary_upstream_rejection"}}`), nil
	})
	firstChannel, err := channel.Get(firstChannelID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	firstChannel.RetryableStatusCodes = "400"
	channel.GetCache().Set(firstChannelID, *firstChannel)
	secondChannel, err := channel.Get(secondChannelID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secondChannel.RetryableStatusCodes = "400"
	channel.GetCache().Set(secondChannelID, *secondChannel)

	recorder := serveErrorPresentationRoutingFixture()
	if upstreamCalls.Load() != 2 || recorder.Code != http.StatusBadGateway {
		t.Fatalf("gateway exhaustion = calls=%d status=%d body=%s", upstreamCalls.Load(), recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), `"candidate unavailable"`) {
		t.Fatalf("gateway exhaustion exposed last upstream body: %s", recorder.Body.String())
	}
}

func TestHandlerContentPolicyTerminalCannotBeReopenedByChannelRetryPolicy(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	firstChannelID, _, upstreamCalls := prepareErrorPresentationRoutingFixture(t, func(request *http.Request, call int32) (*http.Response, error) {
		if call != 1 {
			return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"unexpected-retry","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"unexpected retry"},"finish_reason":"stop"}]}`), nil
		}
		response := newIndependentFixtureResponse(request, http.StatusBadRequest, `{"error":{"code":"content_filter","message":"request blocked by provider policy"}}`)
		response.Header.Set("Content-Type", "application/problem+json")
		return response, nil
	})
	firstChannel, err := channel.Get(firstChannelID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	firstChannel.ErrorPresentationMode = appmodel.ChannelErrorPresentationPassthrough
	firstChannel.ErrorMessageTemplate = "rewritten policy error"
	firstChannel.RetryableStatusCodes = "400"
	firstChannel.RetryableKeywords = "content_filter"
	channel.GetCache().Set(firstChannelID, *firstChannel)

	recorder := serveErrorPresentationRoutingFixture()
	if upstreamCalls.Load() != 1 || recorder.Code != http.StatusBadRequest {
		t.Fatalf("policy rejection was retried or changed status: calls=%d status=%d body=%s", upstreamCalls.Load(), recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Content-Type") == "application/problem+json" || strings.Contains(recorder.Body.String(), "rewritten policy error") {
		t.Fatalf("policy rejection bypassed gateway presentation: content-type=%q body=%s", recorder.Header().Get("Content-Type"), recorder.Body.String())
	}
	logs, lock := relaylog.GetCacheAndLock()
	lock.Lock()
	defer lock.Unlock()
	if len(logs) != 1 || len(logs[0].Attempts) != 1 || logs[0].Attempts[0].HTTPStatus != http.StatusBadRequest {
		t.Fatalf("policy terminal attempt history = %+v", logs)
	}
}
