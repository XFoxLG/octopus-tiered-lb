package relay

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/client"
	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/relay/balancer"
)

func TestHandlerEndpointProbeSkipsKeyAndContinuesToHealthyKey(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetFailureHintCache()
	t.Cleanup(resetFailureHintCache)

	var requestCount int
	fixtureID := prepareIndependentRequestFixture(t, nil)
	fixtureClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatal(err)
	}
	fixtureClient.Transport = independentRequestTransport(func(request *http.Request) (*http.Response, error) {
		requestCount++
		if request.URL.Host != "192.0.2.1" {
			return nil, fmt.Errorf("unexpected fixture host %q", request.URL.Host)
		}
		authValues := strings.Join([]string{
			request.Header.Get("Authorization"),
			request.Header.Get("api-key"),
			request.Header.Get("x-api-key"),
		}, "\n")
		if !strings.Contains(authValues, "fixture-only-key-2") {
			return nil, fmt.Errorf("request did not use the healthy key")
		}
		return newIndependentFixtureResponse(request, http.StatusOK,
			`{"id":"fixture","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"healthy key recovered"},"finish_reason":"stop"}]}`), nil
	})

	fixtureChannel, err := channel.Get(fixtureID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixtureChannel.ConnectionConfig = &appmodel.ConnectionConfig{
		Version: appmodel.ConnectionConfigVersionDirect, Selection: "configured",
		Endpoints: []appmodel.ChannelEndpoint{
			{ID: "primary", Protocol: "chat", URL: "http://192.0.2.1/v1", URLMode: "base", Auth: "default"},
			{ID: "secondary", Protocol: "chat", URL: "http://192.0.2.2/v1", URLMode: "base", Auth: "default"},
		},
		Catalog: appmodel.ModelCatalog{Format: "manual"},
	}
	secondKey := appmodel.ChannelKey{
		ID: fixtureID + 1, ChannelID: fixtureID, Enabled: true, ChannelKey: "fixture-only-key-2",
	}
	fixtureChannel.Keys = append(fixtureChannel.Keys, secondKey)
	channel.GetCache().Set(fixtureID, *fixtureChannel)
	channel.GetKeyCache().Set(secondKey.ID, secondKey)

	fixtureGroup, ok := group.GetCache().Get(fixtureID)
	if !ok {
		t.Fatal("fixture group missing")
	}
	fixtureGroup.OutboundFormat = ""
	group.GetCache().Set(fixtureID, fixtureGroup)
	group.RebuildIndexes()
	if err := setting.SetString(appmodel.SettingKeyRelayMaxTotalAttempts, "4"); err != nil {
		t.Fatal(err)
	}

	for _, scope := range []string{"primary", "secondary"} {
		globalFailureHintCache.set(fixtureID, fixtureID, "creative-fixture", failureHintEntry{
			statusCode: http.StatusTooManyRequests,
			expiresAt:  time.Now().Add(time.Minute),
		}, scope)
	}

	response := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"fixture"}]}`)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "healthy key recovered") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if requestCount != 1 {
		t.Fatalf("upstream request count=%d, want one request using the healthy key", requestCount)
	}
	if balancer.IsKeyOnCooldownScoped(fixtureID, secondKey.ID, "creative-fixture", "primary") {
		t.Fatal("healthy key was incorrectly cooled down")
	}
}
