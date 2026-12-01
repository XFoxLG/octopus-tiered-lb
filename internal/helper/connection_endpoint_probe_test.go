package helper

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/store"
	"github.com/lingyuins/octopus/internal/utils/xurl"
	"github.com/redis/go-redis/v9"
)

func TestConnectionEndpointConnectivityProbeStoresReachabilityAndStatus(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	var methods, paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		paths = append(paths, r.URL.Path)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	mr, err := miniredis.Run()
	if err != nil {
		t.Fatal(err)
	}
	defer mr.Close()
	redisClient := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer redisClient.Close()
	restoreStore := store.InjectForTest(redisClient)
	t.Cleanup(restoreStore)

	endpoint := model.ChannelEndpoint{
		ID:       "chat-main",
		Protocol: "chat",
		URL:      server.URL + "/v1",
		URLMode:  "base",
		Auth:     "default",
	}
	channel := &model.Channel{
		ID:    77,
		Model: "model-a",
		ConnectionConfig: &model.ConnectionConfig{
			Version:   model.ConnectionConfigVersionMedia,
			Selection: "configured",
			Endpoints: []model.ChannelEndpoint{endpoint, {
				ID:               "chat-replay-feature",
				Protocol:         "chat",
				URL:              server.URL + "/other",
				URLMode:          "base",
				Auth:             "default",
				BackgroundReplay: true,
			}},
			Catalog: model.ModelCatalog{Format: "manual"},
		},
	}
	if err := channel.ConnectionConfig.Validate(); err != nil {
		t.Fatalf("valid channel config rejected: %v", err)
	}
	if err := updateConnectionEndpointConnectivity(channel, context.Background()); err != nil {
		t.Fatalf("updateConnectionEndpointConnectivity: %v", err)
	}

	foundPrimary := false
	for index, method := range methods {
		if method == http.MethodHead && paths[index] == "/v1/chat/completions" {
			foundPrimary = true
			break
		}
	}
	if !foundPrimary {
		t.Fatalf("probes used %s %v; expected HEAD /v1/chat/completions", methods, paths)
	}
	observations, err := store.GetChannelDelay().GetEndpointConnectivity(context.Background(), channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	observation, ok := observations[endpoint.ID]
	if !ok {
		t.Fatal("missing connectivity observation")
	}
	if observation.StatusCode != http.StatusUnauthorized || observation.ElapsedMS < 0 || observation.ObservedAt == 0 {
		t.Fatalf("unexpected observation: %+v", observation)
	}
	if observation.URLFingerprint != model.EndpointURLFingerprint(server.URL+"/v1/chat/completions") {
		t.Fatalf("unexpected URL fingerprint: %+v", observation)
	}
	if strings.Contains(observation.ErrorCode, "secret") {
		t.Fatalf("probe persisted an unexpected error: %+v", observation)
	}
}
