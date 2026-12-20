package relay

import (
	"testing"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	ch "github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	transformerModel "github.com/lingyuins/octopus/internal/transformer/model"
)

func TestSessionAffinityModelNameMatchesMappedIteratorModel(t *testing.T) {
	const (
		apiKeyID     = 94150
		channelID    = 94151
		requestAlias = "public-alias"
		routeModel   = "mapped-model"
	)
	const preferredKeyID = 94152
	cacheKey := "cache-key"

	t.Cleanup(func() {
		balancer.RemoveStickyFor(apiKeyID, routeModel, "cache-key", "conversation")
	})

	iter := balancer.NewIterator(dbmodel.Group{
		SessionKeepTime: 60,
		Items: []dbmodel.GroupItem{
			{ChannelID: channelID, ModelName: routeModel},
			{ChannelID: channelID + 1, ModelName: routeModel},
		},
	}, apiKeyID, routeModel, nil, "cache-key", "conversation")
	if !iter.Next() {
		t.Fatal("iterator has no candidate")
	}

	attempt := &relayAttempt{
		relayRequest: &relayRequest{
			apiKeyID:     apiKeyID,
			requestModel: requestAlias,
			iter:         iter,
			internalRequest: &transformerModel.InternalLLMRequest{
				Model:          requestAlias,
				PromptCacheKey: &cacheKey,
				ConversationID: "conversation",
			},
		},
		channel: &dbmodel.Channel{ID: channelID},
		usedKey: dbmodel.ChannelKey{ID: preferredKeyID},
	}
	attempt.updateSessionAffinity()

	nextIter := balancer.NewIterator(dbmodel.Group{
		SessionKeepTime: 60,
		Items: []dbmodel.GroupItem{
			{ChannelID: channelID + 1, ModelName: routeModel},
			{ChannelID: channelID, ModelName: routeModel},
		},
	}, apiKeyID, routeModel, nil, "cache-key", "conversation")
	if !nextIter.Next() || nextIter.Item().ChannelID != channelID {
		t.Fatalf("mapped route model did not reuse sticky channel: first candidate = %+v", nextIter.Item())
	}
	if got := attempt.sessionAffinityModelName(); got != routeModel {
		t.Fatalf("session affinity model = %q, want mapped route model %q", got, routeModel)
	}
}

func TestPromptCacheKeyOf(t *testing.T) {
	cacheKey := " cache-key "
	blankKey := "  "
	for _, test := range []struct {
		name string
		req  *transformerModel.InternalLLMRequest
		want string
	}{
		{"nil request", nil, ""},
		{"missing cache key", &transformerModel.InternalLLMRequest{ConversationID: "conversation"}, ""},
		{"trimmed cache key", &transformerModel.InternalLLMRequest{PromptCacheKey: &cacheKey, ConversationID: "conversation"}, "cache-key"},
		{"blank cache key", &transformerModel.InternalLLMRequest{PromptCacheKey: &blankKey}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := promptCacheKeyOf(test.req); got != test.want {
				t.Fatalf("promptCacheKeyOf() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSelectRelayCandidateKey(t *testing.T) {
	previousCooldownFunc := dbmodel.KeyCooldownFunc
	dbmodel.KeyCooldownFunc = balancer.IsKeyOnCooldown
	t.Cleanup(func() { dbmodel.KeyCooldownFunc = previousCooldownFunc })
	const modelName = "affinity-key-model"
	for index, test := range []struct {
		name             string
		enabled          bool
		credential       string
		supportedModels  string
		autoSync         bool
		normalModels     string
		cooling          bool
		excluded         bool
		stableID         bool
		wantPreferredKey bool
	}{
		{name: "healthy model-supported key", enabled: true, credential: "fixture-only", supportedModels: modelName, stableID: true, wantPreferredKey: true},
		{name: "empty model restriction", enabled: true, credential: "fixture-only", stableID: true, wantPreferredKey: true},
		{name: "disabled key", credential: "fixture-only", supportedModels: modelName, stableID: true},
		{name: "empty credential", enabled: true, supportedModels: modelName, stableID: true},
		{name: "cooling key", enabled: true, credential: "fixture-only", supportedModels: modelName, cooling: true, stableID: true},
		{name: "unsupported manual model", enabled: true, credential: "fixture-only", supportedModels: "another-model", stableID: true},
		{name: "previously failed key", enabled: true, credential: "fixture-only", supportedModels: modelName, excluded: true, stableID: true},
		{name: "auto sync explicit model match", enabled: true, credential: "fixture-only", supportedModels: modelName, autoSync: true, normalModels: modelName, stableID: true, wantPreferredKey: true},
		{name: "auto sync unknown directory with explicit alternative", enabled: true, credential: "fixture-only", autoSync: true, normalModels: modelName, stableID: true},
		{name: "auto sync missing model with explicit alternative", enabled: true, credential: "fixture-only", supportedModels: "another-model", autoSync: true, normalModels: modelName, stableID: true},
		{name: "auto sync unknown directory without explicit alternative", enabled: true, credential: "fixture-only", autoSync: true, stableID: true, wantPreferredKey: true},
		{name: "auto sync missing model without explicit alternative", enabled: true, credential: "fixture-only", supportedModels: "another-model", autoSync: true, stableID: true, wantPreferredKey: true},
		{name: "no stable identifier", enabled: true, credential: "fixture-only", supportedModels: modelName},
	} {
		t.Run(test.name, func(t *testing.T) {
			channelID := 94100 + index
			normalID := channelID * 10
			preferredID := normalID + 1
			channel := &dbmodel.Channel{
				ID:                channelID,
				Enabled:           true,
				AutoSyncKeyModels: test.autoSync,
				Keys: []dbmodel.ChannelKey{
					{ID: normalID, ChannelID: channelID, Enabled: true, ChannelKey: "fixture-only", SupportedModels: test.normalModels},
					{ID: preferredID, ChannelID: channelID, Enabled: test.enabled, ChannelKey: test.credential, SupportedModels: test.supportedModels, TotalCost: 100},
				},
			}
			ch.GetCache().Set(channelID, *channel)
			t.Cleanup(func() { ch.GetCache().Del(channelID) })
			conversationID := ""
			if test.stableID {
				conversationID = "conversation"
			}
			balancer.SetStickyFor(channelID, modelName, "", channelID, preferredID, modelName, conversationID)
			t.Cleanup(func() { balancer.RemoveStickyFor(channelID, modelName, "", conversationID) })
			iter := balancer.NewIterator(dbmodel.Group{
				SessionKeepTime: 60,
				Items:           []dbmodel.GroupItem{{ChannelID: channelID, ModelName: modelName}},
			}, channelID, modelName, nil, "", conversationID)
			if !iter.Next() {
				t.Fatal("iterator has no candidate")
			}
			if test.cooling {
				balancer.RecordKeyCooldownWithRetryAfter(channelID, preferredID, modelName, 429, time.Minute)
				t.Cleanup(func() { balancer.ClearKeyCooldown(channelID, preferredID, modelName) })
			}
			var excluded []int
			if test.excluded {
				excluded = []int{preferredID}
			}
			wantID := normalID
			if test.wantPreferredKey {
				wantID = preferredID
			}
			if got := selectRelayCandidateKey(channel, iter, excluded, modelName, 60); got.ID != wantID {
				t.Fatalf("selected key ID = %d, want %d", got.ID, wantID)
			}
		})
	}
}

func TestSelectRelayCandidateKeyCanReuseWithEmptyNormalCredential(t *testing.T) {
	const channelID, modelName = 94510, "affinity-empty-normal-key-model"
	channel := &dbmodel.Channel{ID: channelID, Keys: []dbmodel.ChannelKey{
		{ID: 1, ChannelID: channelID, Enabled: true},
		{ID: 2, ChannelID: channelID, Enabled: true, ChannelKey: "fixture-only", TotalCost: 1},
	}}
	balancer.SetStickyFor(channelID, modelName, "cache-key", channelID, 2, modelName)
	t.Cleanup(func() { balancer.RemoveStickyFor(channelID, modelName, "cache-key") })
	iter := balancer.NewIterator(dbmodel.Group{
		SessionKeepTime: 60,
		Items:           []dbmodel.GroupItem{{ChannelID: channelID, ModelName: modelName}},
	}, channelID, modelName, nil, "cache-key", "")
	if !iter.Next() {
		t.Fatal("iterator has no candidate")
	}
	if got := selectRelayCandidateKey(channel, iter, nil, modelName, 60); got.ID != 2 {
		t.Fatalf("selected key ID = %d, want 2", got.ID)
	}
}
