package balancer

import (
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/model"
	ch "github.com/lingyuins/octopus/internal/op/channel"
)

func TestAutoDemotesChannelWhenEveryConfiguredEndpointIsQuarantined(t *testing.T) {
	for _, quarantine := range []string{"circuit", "channel rate limit"} {
		t.Run(quarantine, func(t *testing.T) {
			clearAutoStatsForTest()
			clearCircuitBreakerForTest()
			t.Cleanup(clearAutoStatsForTest)

			const modelName = "auto-endpoint-quarantine"
			const blockedChannelID = 993101
			const healthyChannelID = 993102
			const keyID = 51
			blockedChannel := model.Channel{
				ID:                     blockedChannelID,
				Enabled:                true,
				CircuitBreakerThreshold: 1,
				ConnectionConfig: &model.ConnectionConfig{
					Version: model.ConnectionConfigVersionDirect, Selection: "configured",
					Endpoints: []model.ChannelEndpoint{
						{ID: "primary", Protocol: "chat", URL: "http://192.0.2.1/v1", URLMode: "base", Auth: "default"},
						{ID: "secondary", Protocol: "responses", URL: "http://192.0.2.2/v1", URLMode: "base", Auth: "default"},
					},
					Catalog: model.ModelCatalog{Format: "manual"},
				},
				Keys: []model.ChannelKey{{ID: keyID, ChannelID: blockedChannelID, Enabled: true, ChannelKey: "fixture"}},
			}
			ch.GetCache().Set(blockedChannelID, blockedChannel)
			t.Cleanup(func() {
				ch.GetCache().Del(blockedChannelID)
				RemoveChannelEntries(blockedChannelID)
				RemoveChannelRateLimitEntries(blockedChannelID)
				RemoveChannelStats(blockedChannelID)
			})

			for _, scope := range []string{"primary", "secondary"} {
				switch quarantine {
				case "circuit":
					RecordFailure(blockedChannelID, keyID, modelName, scope)
				case "channel rate limit":
					RecordChannelRateLimit(blockedChannelID, keyID, modelName, true, time.Minute, scope)
				}
			}

			items := []model.GroupItem{
				{ChannelID: blockedChannelID, ModelName: modelName, Weight: 100, Priority: 1},
				{ChannelID: healthyChannelID, ModelName: modelName, Weight: 1, Priority: 2},
			}
			got := (&Auto{}).Candidates(items)
			if len(got) != 2 || got[0].ChannelID != healthyChannelID {
				t.Fatalf("Auto candidate order = %+v, want healthy channel %d before fully quarantined channel", got, healthyChannelID)
			}
			if quarantine == "channel rate limit" {
				for _, scope := range []string{"primary", "secondary"} {
					if blocked, _ := IsChannelRateLimited(blockedChannelID, modelName, scope); !blocked {
						t.Fatalf("fixture endpoint %s was not quarantined", scope)
					}
				}
			}
		})
	}
}
