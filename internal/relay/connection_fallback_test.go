package relay

import (
	"context"
	"fmt"
	"github.com/lingyuins/octopus/internal/client"
	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	"net/http"
	"strings"
	"testing"
)

// A failed endpoint cools independently. A second client request proves the
// shared key remains usable on the successful endpoint.
func TestHandlerConnectionFallbackDoesNotPoisonSharedKey(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	paths := []string{}
	id := prepareIndependentRequestFixture(t, nil)
	fixtureClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatal(err)
	}
	fixtureClient.Transport = independentRequestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "192.0.2.1" || r.Header.Get("Authorization") != "Bearer fixture-only-key" {
			return nil, fmt.Errorf("unexpected fixture target or credentials")
		}
		paths = append(paths, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			return newIndependentFixtureResponse(r, 500, `{"error":{"message":"temporary failure"}}`), nil
		}
		return newIndependentFixtureResponse(r, 200, `{"id":"response-fixture","object":"response","status":"completed","model":"creative-fixture","output":[{"id":"message-fixture","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"fallback answer","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`), nil
	})
	ch, err := channel.Get(id, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ch.ConnectionConfig = &appmodel.ConnectionConfig{Version: 1, Selection: "same_protocol", Endpoints: []appmodel.ChannelEndpoint{{ID: "chat", Protocol: "chat", URL: "http://192.0.2.1/v1", URLMode: "base", Auth: "default"}, {ID: "response", Protocol: "responses", URL: "http://192.0.2.1/v1", URLMode: "base", Auth: "default"}}, Catalog: appmodel.ModelCatalog{Format: "manual"}}
	channel.GetCache().Set(id, *ch)
	// Protocol fallback requires an unconstrained group; chat_only now applies
	// equally to legacy channels and ConnectionConfig endpoints.
	g, _ := group.GetCache().Get(id)
	g.OutboundFormat = ""
	group.GetCache().Set(id, g)
	group.RebuildIndexes()
	if err := setting.SetString(appmodel.SettingKeyRelayMaxTotalAttempts, "4"); err != nil {
		t.Fatal(err)
	}
	for request := 0; request < 2; request++ {
		recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"test"}]}`)
		if recorder.Code != 200 || !strings.Contains(recorder.Body.String(), "fallback answer") {
			t.Fatalf("request %d failed status=%d body=%s", request, recorder.Code, recorder.Body.String())
		}
	}
	if strings.Join(paths, ",") != "/v1/chat/completions,/v1/responses,/v1/responses" {
		t.Fatalf("unexpected attempts %v", paths)
	}
	if !balancer.IsKeyOnCooldownScoped(id, id, "creative-fixture", "chat") || balancer.IsKeyOnCooldownScoped(id, id, "creative-fixture", "response") {
		t.Fatal("endpoint cooldown did not isolate the shared key")
	}
}

func TestHandlerModelNotFoundDoesNotFallThroughToAnotherAdapter(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	var paths []string
	channelID := prepareIndependentRequestFixture(t, nil)
	fixtureClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatal(err)
	}
	fixtureClient.Transport = independentRequestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Authorization") != "Bearer fixture-only-key" {
			return nil, fmt.Errorf("unexpected fixture credentials")
		}
		paths = append(paths, request.URL.Host+request.URL.Path)
		if request.URL.Host == "192.0.2.2" {
			return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"response-fixture","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"recovered by next channel"},"finish_reason":"stop"}]}`), nil
		}
		if request.URL.Host != "192.0.2.1" {
			return nil, fmt.Errorf("unexpected fixture host %q", request.URL.Host)
		}
		return newIndependentFixtureResponse(request, http.StatusNotFound, `{"error":{"code":"model_not_found","type":"invalid_request_error","message":"fixture model is unavailable"}}`), nil
	})

	fixtureChannel, err := channel.Get(channelID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixtureChannel.OutboundFormatOverride = ""
	fixtureChannel.UpstreamProtocols = []string{"chat", "responses"}
	channel.GetCache().Set(channelID, *fixtureChannel)

	fixtureGroup, ok := group.GetCache().Get(channelID)
	if !ok {
		t.Fatal("fixture group is missing")
	}
	fixtureGroup.OutboundFormat = ""
	fixtureGroup.Items = append(fixtureGroup.Items, appmodel.GroupItem{ChannelID: channelID + 100, ModelName: "creative-fixture", Priority: 2, Weight: 1})
	group.GetCache().Set(channelID, fixtureGroup)
	group.RebuildIndexes()
	secondChannel := appmodel.Channel{
		ID: channelID + 100, Name: "independent-model-fixture", Type: fixtureChannel.Type, Enabled: true,
		BaseUrls: []appmodel.BaseUrl{{URL: "http://192.0.2.2"}},
		Keys:     []appmodel.ChannelKey{{ID: channelID + 100, ChannelID: channelID + 100, Enabled: true, ChannelKey: "fixture-only-key"}},
	}
	channel.GetCache().Set(channelID+100, secondChannel)
	channel.GetKeyCache().Set(channelID+100, secondChannel.Keys[0])
	if err := setting.SetString(appmodel.SettingKeyRelayMaxTotalAttempts, "4"); err != nil {
		t.Fatalf("set relay max total attempts: %v", err)
	}

	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"test"}]}`)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "recovered by next channel") {
		t.Fatalf("status=%d body=%s, want success from the independent route candidate", recorder.Code, recorder.Body.String())
	}
	wantPaths := []string{"192.0.2.1/v1/chat/completions", "192.0.2.2/v1/chat/completions"}
	if fmt.Sprint(paths) != fmt.Sprint(wantPaths) {
		t.Fatalf("upstream requests = %v, want one request to each independent route candidate", paths)
	}
}

func TestHandlerModelNotFoundAllowsAnotherLegacyBaseURL(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	var paths []string
	channelID := prepareIndependentRequestFixture(t, nil)
	fixtureClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatal(err)
	}
	fixtureClient.Transport = independentRequestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Authorization") != "Bearer fixture-only-key" {
			return nil, fmt.Errorf("unexpected fixture credentials")
		}
		paths = append(paths, request.URL.Host+request.URL.Path)
		if request.URL.Host == "192.0.2.1" {
			return newIndependentFixtureResponse(request, http.StatusNotFound, `{"error":{"code":"model_not_found","type":"invalid_request_error","message":"fixture model is unavailable"}}`), nil
		}
		if request.URL.Host != "192.0.2.3" {
			return nil, fmt.Errorf("unexpected fixture host %q", request.URL.Host)
		}
		return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"response-fixture","object":"response","status":"completed","model":"creative-fixture","output":[{"id":"message-fixture","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"recovered by distinct legacy base URL","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`), nil
	})

	fixtureChannel, err := channel.Get(channelID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixtureChannel.OutboundFormatOverride = ""
	fixtureChannel.UpstreamProtocols = []string{"chat", "responses"}
	fixtureChannel.BaseUrls = []appmodel.BaseUrl{
		{URL: "http://192.0.2.1", Protocol: "chat"},
		{URL: "http://192.0.2.3", Protocol: "responses"},
	}
	channel.GetCache().Set(channelID, *fixtureChannel)
	fixtureGroup, ok := group.GetCache().Get(channelID)
	if !ok {
		t.Fatal("fixture group is missing")
	}
	fixtureGroup.OutboundFormat = ""
	group.GetCache().Set(channelID, fixtureGroup)
	group.RebuildIndexes()
	if err := setting.SetString(appmodel.SettingKeyRelayMaxTotalAttempts, "4"); err != nil {
		t.Fatalf("set relay max total attempts: %v", err)
	}

	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"test"}]}`)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "recovered by distinct legacy base URL") {
		t.Fatalf("status=%d body=%s, want success from the distinct legacy target", recorder.Code, recorder.Body.String())
	}
	wantPaths := []string{"192.0.2.1/v1/chat/completions", "192.0.2.3/v1/responses"}
	if fmt.Sprint(paths) != fmt.Sprint(wantPaths) {
		t.Fatalf("upstream requests = %v, want both protocol-specific legacy targets tried in order", paths)
	}
}

func TestHandlerModelNotFoundAllowsAnotherConfiguredEndpoint(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	var paths []string
	channelID := prepareIndependentRequestFixture(t, nil)
	fixtureClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatal(err)
	}
	fixtureClient.Transport = independentRequestTransport(func(request *http.Request) (*http.Response, error) {
		if request.Header.Get("Authorization") != "Bearer fixture-only-key" {
			return nil, fmt.Errorf("unexpected fixture credentials")
		}
		paths = append(paths, request.URL.Host+request.URL.Path)
		if request.URL.Host == "192.0.2.1" {
			return newIndependentFixtureResponse(request, http.StatusNotFound, `{"error":{"code":"model_not_found","type":"invalid_request_error","message":"fixture model is unavailable"}}`), nil
		}
		if request.URL.Host != "192.0.2.2" {
			return nil, fmt.Errorf("unexpected fixture host %q", request.URL.Host)
		}
		return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"response-fixture","object":"response","status":"completed","model":"creative-fixture","output":[{"id":"message-fixture","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"recovered by another configured endpoint","annotations":[]}]}],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`), nil
	})

	fixtureChannel, err := channel.Get(channelID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixtureChannel.ConnectionConfig = &appmodel.ConnectionConfig{
		Version:   appmodel.ConnectionConfigVersionDirect,
		Selection: "configured",
		Endpoints: []appmodel.ChannelEndpoint{
			{ID: "primary", Protocol: "chat", URL: "http://192.0.2.1/v1", URLMode: "base", Auth: "bearer"},
			{ID: "secondary", Protocol: "responses", URL: "http://192.0.2.2/v1", URLMode: "base", Auth: "bearer"},
		},
		Catalog: appmodel.ModelCatalog{Format: "manual"},
	}
	channel.GetCache().Set(channelID, *fixtureChannel)
	fixtureGroup, ok := group.GetCache().Get(channelID)
	if !ok {
		t.Fatal("fixture group is missing")
	}
	fixtureGroup.OutboundFormat = ""
	group.GetCache().Set(channelID, fixtureGroup)
	group.RebuildIndexes()
	if err := setting.SetString(appmodel.SettingKeyRelayMaxTotalAttempts, "4"); err != nil {
		t.Fatalf("set relay max total attempts: %v", err)
	}

	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"test"}]}`)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "recovered by another configured endpoint") {
		t.Fatalf("status=%d body=%s, want success from the second configured endpoint", recorder.Code, recorder.Body.String())
	}
	wantPaths := []string{"192.0.2.1/v1/chat/completions", "192.0.2.2/v1/responses"}
	if fmt.Sprint(paths) != fmt.Sprint(wantPaths) {
		t.Fatalf("upstream requests = %v, want both configured endpoints tried in order", paths)
	}
}
