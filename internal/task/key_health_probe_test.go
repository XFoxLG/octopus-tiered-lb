package task

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/helper"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestKeyHealthProbeChannelOnlyChecksEnabledNonEmptyKeys(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })
	t.Setenv("OCTOPUS_DEV_MOCK_SUCCESS", "")

	var receivedKeys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			http.Error(w, "models unavailable", http.StatusBadRequest)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-key-health","object":"chat.completion","created":1,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
		default:
			t.Errorf("request path = %q, want /v1/models or /v1/chat/completions", r.URL.Path)
		}
		receivedKeys = append(receivedKeys, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}))
	t.Cleanup(server.Close)

	channel := &model.Channel{
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []model.BaseUrl{{URL: server.URL}},
		Keys: []model.ChannelKey{
			{Enabled: false, ChannelKey: "disabled-key"},
			{Enabled: true, ChannelKey: "enabled-key"},
			{Enabled: true, ChannelKey: "  "},
		},
		Model: "test-model",
	}
	probeChannel, ok := keyHealthProbeChannel(channel)
	if !ok {
		t.Fatal("keyHealthProbeChannel() returned no probe channel")
	}
	if len(channel.Keys) != 3 {
		t.Fatalf("original channel keys = %d, want 3", len(channel.Keys))
	}

	summary, err := helper.TestChannel(context.Background(), probeChannel)
	if err != nil {
		t.Fatalf("TestChannel() error = %v", err)
	}
	if !summary.Passed {
		t.Fatalf("TestChannel() passed = false, want true: %#v", summary)
	}
	if len(receivedKeys) != 2 {
		t.Fatalf("received %d requests, want GET plus fallback POST for enabled key: %#v", len(receivedKeys), receivedKeys)
	}
	for _, key := range receivedKeys {
		if key != "enabled-key" {
			t.Fatalf("received key = %q, want enabled-key for every probe request", key)
		}
	}
	if len(summary.Results) != 1 || summary.Results[0].Message != "ok (via model call)" {
		t.Fatalf("summary results = %#v, want one enabled-key fallback result", summary.Results)
	}
}
