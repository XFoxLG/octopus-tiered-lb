package relay

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lingyuins/octopus/internal/client"
	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/relay/balancer"
)

func TestHandlerEndpointCooldownAllowsFallbackAndAdapterChange(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
		pool   bool
	}{
		{"key", 401, `{"error":{"code":"invalid_api_key","message":"fixture rejected"}}`, false},
		{"forbidden_key", 403, `{"error":{"code":"invalid_api_key","message":"fixture rejected"}}`, false},
		{"rate_limit", 429, `{"error":{"message":"fixture rate limited"}}`, false},
		{"model_cooldown", 429, `{"error":{"code":"model_cooldown","reset_seconds":60,"message":"fixture cooling"}}`, false},
		{"pool", 429, `{"error":{"code":"all_accounts_limited","message":"fixture exhausted"}}`, true},
		{"capacity", 503, `{"error":{"code":"capacity_exceeded","message":"fixture unavailable"}}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if runIndependentRequestTestInSubprocess(t) {
				return
			}
			var paths []string
			id := prepareIndependentRequestFixture(t, nil)
			fixtureClient, err := client.GetHTTPClientSystemProxy(false)
			if err != nil {
				t.Fatal(err)
			}
			fixtureClient.Transport = independentRequestTransport(func(request *http.Request) (*http.Response, error) {
				paths = append(paths, request.URL.Host+request.URL.Path)
				if request.URL.Host == "192.0.2.1" {
					response := newIndependentFixtureResponse(request, test.status, test.body)
					response.Header.Set("Retry-After", "60")
					return response, nil
				}
				if request.URL.Host != "192.0.2.2" {
					return nil, fmt.Errorf("unexpected fixture host %q", request.URL.Host)
				}
				return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"fixture","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"secondary answer"},"finish_reason":"stop"}]}`), nil
			})
			c, err := channel.Get(id, context.Background())
			if err != nil {
				t.Fatal(err)
			}
			c.ConnectionConfig = &appmodel.ConnectionConfig{
				Version: appmodel.ConnectionConfigVersionDirect, Selection: "configured",
				Endpoints: []appmodel.ChannelEndpoint{
					{ID: "primary", Protocol: "chat", URL: "http://192.0.2.1/v1", URLMode: "base", Auth: "default"},
					{ID: "secondary", Protocol: "chat", URL: "http://192.0.2.2/v1", URLMode: "base", Auth: "default"},
				},
				Catalog: appmodel.ModelCatalog{Format: "manual"},
			}
			channel.GetCache().Set(id, *c)
			g, ok := group.GetCache().Get(id)
			if !ok {
				t.Fatal("fixture group missing")
			}
			g.OutboundFormat = ""
			group.GetCache().Set(id, g)
			group.RebuildIndexes()
			if err := setting.SetString(appmodel.SettingKeyRelayMaxTotalAttempts, "4"); err != nil {
				t.Fatal(err)
			}
			for request := range 2 {
				if request == 1 {
					g.ForwardMode = "raw"
					group.GetCache().Set(id, g)
					group.RebuildIndexes()
				}
				response := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"fixture"}]}`)
				if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "secondary answer") {
					t.Fatalf("request %d status=%d body=%s", request, response.Code, response.Body.String())
				}
			}
			want := "192.0.2.1/v1/chat/completions,192.0.2.2/v1/chat/completions,192.0.2.2/v1/chat/completions"
			if strings.Join(paths, ",") != want {
				t.Fatalf("paths=%v", paths)
			}
			if !balancer.IsKeyOnCooldownScoped(id, id, "creative-fixture", "primary") || balancer.IsKeyOnCooldownScoped(id, id, "creative-fixture", "secondary") {
				t.Fatal("key cooldown was not isolated to primary")
			}
			if blocked, _ := balancer.IsChannelRateLimited(id, "creative-fixture", "primary"); blocked != test.pool {
				t.Fatalf("pool cooldown=%t, want %t", blocked, test.pool)
			}
			if blocked, _ := balancer.IsChannelRateLimited(id, "creative-fixture", "secondary"); blocked {
				t.Fatal("primary pool cooldown leaked to secondary")
			}
		})
	}
}

func TestRecoveryCandidatesTrackEveryConfiguredEndpoint(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = 91056
		c := &appmodel.Channel{ID: id, Enabled: true, Keys: []appmodel.ChannelKey{{ID: id, Enabled: true, ChannelKey: "fixture"}}}
		candidates := make(recoveryCandidates)
		candidates.observe(c, "model", "primary", "secondary")
		if len(candidates) != 2 {
			t.Fatal("separate endpoints collapsed into one recovery candidate")
		}
		balancer.RecordKeyCooldownWithRetryAfter(id, id, "model", 429, 10*time.Minute, "primary")
		t.Cleanup(func() {
			balancer.RemoveChannelKeyCooldowns(id)
			balancer.RemoveChannelRateLimitEntries(id)
		})
		if !candidates.earliestRecovery(nil).IsZero() {
			t.Fatal("healthy secondary incorrectly produced a global recovery time")
		}
		balancer.RecordKeyCooldownWithRetryAfter(id, id, "model", 429, 20*time.Minute, "secondary")
		if got := time.Until(candidates.earliestRecovery(nil)); got != 10*time.Minute {
			t.Fatalf("recovery=%v, want earliest endpoint deadline", got)
		}
		balancer.RecordChannelRateLimit(id, id, "model", true, 30*time.Minute, "primary")
		if got := time.Until(candidates.earliestRecovery(nil)); got != 20*time.Minute {
			t.Fatalf("recovery=%v, want key and channel cooldowns combined per endpoint", got)
		}
	})
}
