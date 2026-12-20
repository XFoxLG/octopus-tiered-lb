package relay

import (
	"testing"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/relay/balancer"
)

func TestSelectRelayCandidateKeyLeavesFailureAndCircuitChecksActive(t *testing.T) {
	const channelID, keyID, modelName = 94500, 945001, "affinity-checks-model"
	channel := &dbmodel.Channel{ID: channelID, Keys: []dbmodel.ChannelKey{
		{ID: keyID, ChannelID: channelID, Enabled: true, ChannelKey: "fixture-only"},
	}}
	balancer.SetStickyFor(channelID, modelName, "cache-key", channelID, keyID, modelName)
	t.Cleanup(func() { balancer.RemoveStickyFor(channelID, modelName, "cache-key") })
	iter := balancer.NewIterator(dbmodel.Group{
		SessionKeepTime: 60,
		Items:           []dbmodel.GroupItem{{ChannelID: channelID, ModelName: modelName}},
	}, channelID, modelName, nil, "cache-key", "")
	if !iter.Next() {
		t.Fatal("iterator has no candidate")
	}
	globalFailureHintCache.set(channelID, keyID, modelName, failureHintEntry{expiresAt: time.Now().Add(time.Minute)})
	t.Cleanup(resetFailureHintCache)
	usedKey := selectRelayCandidateKey(channel, iter, nil, modelName, 60)
	if _, ok := globalFailureHintCache.get(channelID, usedKey.ID, modelName); !ok {
		t.Fatal("selected affinity key lost its failure hint")
	}
	for range 100 {
		balancer.RecordFailure(channelID, keyID, modelName)
	}
	t.Cleanup(func() { balancer.RemoveChannelEntries(channelID) })
	if !iter.SkipCircuitBreak(channelID, usedKey.ID, "fixture-channel", modelName) {
		t.Fatal("circuit check allowed the tripped affinity key")
	}
}
