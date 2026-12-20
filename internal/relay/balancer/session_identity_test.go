package balancer

import (
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/model"
)

func TestSessionAffinityIdentity(t *testing.T) {
	const apiKeyID, modelName = 94600, "affinity-identity-model"
	const cacheChannel, conversationChannel, legacyChannel = 94601, 94602, 94603
	group := model.Group{
		SessionKeepTime: 60,
		Items: []model.GroupItem{
			{ChannelID: cacheChannel, ModelName: modelName},
			{ChannelID: conversationChannel, ModelName: modelName},
			{ChannelID: legacyChannel, ModelName: modelName},
		},
	}
	SetStickyFor(apiKeyID, modelName, "cache-key", cacheChannel, 11, modelName, "conversation")
	SetStickyFor(apiKeyID, modelName, "", conversationChannel, 22, modelName, "conversation")
	SetSticky(apiKeyID, modelName, legacyChannel, 33, modelName)
	t.Cleanup(func() { RemoveAPIKeySticky(apiKeyID) })
	for _, test := range []struct {
		name         string
		cacheKey     string
		conversation string
		wantChannel  int
		wantKey      int
	}{
		{"cache key precedence", " cache-key ", "conversation", cacheChannel, 11},
		{"cache key with another conversation", "cache-key", "another-conversation", cacheChannel, 11},
		{"conversation fallback", "", " conversation ", conversationChannel, 22},
		{"blank cache key fallback", "  ", "conversation", conversationChannel, 22},
		{"unknown cache key keeps precedence", "unknown-cache", "conversation", 0, 0},
		{"different conversation", "", "another-conversation", 0, 0},
		{"no stable identifier", "", "", 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			iter := NewIterator(group, apiKeyID, modelName, nil, test.cacheKey, test.conversation)
			if !iter.Next() {
				t.Fatal("iterator has no candidate")
			}
			if got := iter.HasSticky(); got != (test.wantChannel != 0) {
				t.Fatalf("HasSticky() = %t, want %t", got, test.wantChannel != 0)
			}
			if test.wantChannel != 0 && iter.Item().ChannelID != test.wantChannel {
				t.Fatalf("sticky channel ID = %d, want %d", iter.Item().ChannelID, test.wantChannel)
			}
			if got := iter.StickyKeyID(); got != test.wantKey {
				t.Fatalf("StickyKeyID() = %d, want %d", got, test.wantKey)
			}
			if test.wantChannel != 0 {
				if !iter.Next() || iter.StickyKeyID() != 0 {
					t.Fatal("later candidate retained the previous channel's sticky key")
				}
			}
		})
	}
	legacy := NewIterator(group, apiKeyID, modelName, nil)
	if !legacy.Next() || legacy.Item().ChannelID != legacyChannel || legacy.StickyKeyID() != 33 {
		t.Fatal("legacy iterator no longer uses the API-key/model session")
	}
}

func TestSessionAffinityNoStableIDDoesNotStore(t *testing.T) {
	const apiKeyID, modelName = 94610, "affinity-no-id-model"
	t.Cleanup(func() { RemoveAPIKeySticky(apiKeyID) })
	SetStickyFor(apiKeyID, modelName, "", 1, 2, modelName, "")
	if got := GetSticky(apiKeyID, modelName, time.Minute); got != nil {
		t.Fatalf("request without stable ID stored a legacy session: %+v", got)
	}
	if got := GetStickyFor(apiKeyID, modelName, "", time.Minute, ""); got != nil {
		t.Fatalf("request without stable ID returned a session: %+v", got)
	}
}

func TestSessionAffinityIdentityNamespaces(t *testing.T) {
	const apiKeyID, modelName = 94615, "affinity-namespace-model"
	const identity = "shared-identifier"
	SetStickyFor(apiKeyID, modelName, identity, 1, 11, modelName)
	SetStickyFor(apiKeyID, modelName, "", 2, 22, modelName, identity)
	t.Cleanup(func() { RemoveAPIKeySticky(apiKeyID) })

	cacheEntry := GetStickyFor(apiKeyID, modelName, identity, time.Minute)
	if cacheEntry == nil || cacheEntry.ChannelID != 1 {
		t.Fatalf("cache-key identity resolved to the conversation namespace: %+v", cacheEntry)
	}
	conversationEntry := GetStickyFor(apiKeyID, modelName, "", time.Minute, identity)
	if conversationEntry == nil || conversationEntry.ChannelID != 2 {
		t.Fatalf("conversation identity resolved to the cache-key namespace: %+v", conversationEntry)
	}
}

func TestSessionAffinityCacheAndConversationNamespacesNeverCollide(t *testing.T) {
	const apiKeyID, modelName, identifier = 94616, "affinity-collision-model", "shared-identifier"
	t.Cleanup(func() { RemoveAPIKeySticky(apiKeyID) })

	SetStickyFor(apiKeyID, modelName, identifier, 1, 11, modelName, "")
	SetStickyFor(apiKeyID, modelName, "", 2, 22, modelName, identifier)

	cacheEntry := GetStickyFor(apiKeyID, modelName, identifier, time.Minute, "")
	conversationEntry := GetStickyFor(apiKeyID, modelName, "", time.Minute, identifier)
	if cacheEntry == nil || cacheEntry.ChannelID != 1 {
		t.Fatalf("cache-key namespace returned %+v", cacheEntry)
	}
	if conversationEntry == nil || conversationEntry.ChannelID != 2 {
		t.Fatalf("conversation namespace returned %+v", conversationEntry)
	}
}

func TestSessionAffinitySessionKeepTime(t *testing.T) {
	const apiKeyID, modelName, conversationID = 94620, "affinity-expiry-model", "conversation"
	group := model.Group{
		SessionKeepTime: 10,
		Items:           []model.GroupItem{{ChannelID: 1, ModelName: modelName}},
	}
	t.Cleanup(func() { RemoveAPIKeySticky(apiKeyID) })
	key, ok := sessionKeyFor(apiKeyID, modelName, "", []string{conversationID})
	if !ok {
		t.Fatal("conversation identity was rejected")
	}
	for _, test := range []struct {
		name       string
		age        time.Duration
		keepTime   int
		wantSticky bool
	}{
		{"recent success", 9 * time.Second, 10, true},
		{"expired success", 11 * time.Second, 10, false},
		{"session keep time disabled", time.Second, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			globalSession.Store(key, &SessionEntry{ChannelID: 1, ChannelKeyID: 2, ResolvedModel: modelName, Timestamp: time.Now().Add(-test.age)})
			group.SessionKeepTime = test.keepTime
			iter := NewIterator(group, apiKeyID, modelName, nil, "", conversationID)
			if got := iter.HasSticky(); got != test.wantSticky {
				t.Fatalf("HasSticky() = %t, want %t", got, test.wantSticky)
			}
			if test.name == "expired success" {
				if _, ok := globalSession.Load(key); ok {
					t.Fatal("expired session remained in the store")
				}
			}
		})
	}
	SetStickyFor(apiKeyID, modelName, "", 1, 4, modelName, conversationID)
	if got := GetStickyFor(apiKeyID, modelName, "", 10*time.Second, conversationID); got == nil || got.ChannelKeyID != 4 {
		t.Fatalf("new successful key did not refresh the session: %+v", got)
	}
}

func TestSessionAffinityExcludedChannel(t *testing.T) {
	const apiKeyID, modelName = 94630, "affinity-excluded-model"
	SetStickyFor(apiKeyID, modelName, "cache-key", 2, 3, modelName)
	t.Cleanup(func() { RemoveAPIKeySticky(apiKeyID) })
	iter := NewIterator(model.Group{
		SessionKeepTime: 60,
		Items:           []model.GroupItem{{ChannelID: 1, ModelName: modelName}, {ChannelID: 2, ModelName: modelName}},
	}, apiKeyID, modelName, map[int]struct{}{2: {}}, "cache-key", "conversation")
	if !iter.Next() || iter.Item().ChannelID != 1 || iter.HasSticky() || iter.StickyKeyID() != 0 {
		t.Fatal("excluded channel retained its affinity")
	}
}
