package balancer

import (
	"testing"

	"github.com/lingyuins/octopus/internal/model"
	ch "github.com/lingyuins/octopus/internal/op/channel"
)

func TestCircuitBreakerEndpointScopesAreIndependent(t *testing.T) {
	clearCircuitBreakerForTest()
	const channelID = 991501
	const keyID = 41
	const modelName = "endpoint-scope-test"
	const primaryScope = "https://primary.example/v1"
	const secondaryScope = "https://secondary.example/v1"

	ch.GetCache().Set(channelID, model.Channel{
		ID:                     channelID,
		CircuitBreakerThreshold: 2,
		Keys: []model.ChannelKey{{
			ID:        keyID,
			ChannelID: channelID,
			Enabled:   true,
		}},
	})
	t.Cleanup(func() {
		ch.GetCache().Del(channelID)
		RemoveChannelEntries(channelID)
		RemoveChannelStats(channelID)
	})

	RecordFailure(channelID, keyID, modelName, primaryScope)
	RecordFailure(channelID, keyID, modelName, primaryScope)
	if tripped, _ := IsTripped(channelID, keyID, modelName, primaryScope); !tripped {
		t.Fatal("primary endpoint circuit should trip after its threshold")
	}
	if tripped, _ := IsTripped(channelID, keyID, modelName, secondaryScope); tripped {
		t.Fatal("primary endpoint failures leaked into the secondary endpoint circuit")
	}
	if tripped, _ := IsTripped(channelID, keyID, modelName); tripped {
		t.Fatal("scoped failures leaked into the legacy circuit")
	}

	iterator := &Iterator{}
	if !iterator.SkipCircuitBreak(channelID, keyID, "endpoint-test", modelName, primaryScope) {
		t.Fatal("SkipCircuitBreak should skip the tripped endpoint scope")
	}
	if iterator.SkipCircuitBreak(channelID, keyID, "endpoint-test", modelName, secondaryScope) {
		t.Fatal("SkipCircuitBreak should keep the healthy endpoint scope eligible")
	}

	RecordSuccess(channelID, keyID, modelName, secondaryScope)
	if tripped, _ := IsTripped(channelID, keyID, modelName, primaryScope); !tripped {
		t.Fatal("success on the secondary endpoint cleared the primary endpoint circuit")
	}
	RecordSuccess(channelID, keyID, modelName, primaryScope)
	if tripped, _ := IsTripped(channelID, keyID, modelName, primaryScope); tripped {
		t.Fatal("success should clear the matching endpoint circuit")
	}
}

func TestCircuitKeyScopeEncodingIsUnambiguousAndPreservesLegacyKeys(t *testing.T) {
	legacyKey := circuitKey(991502, 42, "model:part")
	if got := circuitKey(991502, 42, "model:part", ""); got != legacyKey {
		t.Fatalf("empty scope key = %q, want legacy key %q", got, legacyKey)
	}

	first := circuitKey(991502, 42, "model:part", "endpoint:part")
	second := circuitKey(991502, 42, "model", "part:endpoint:part")
	if first == second {
		t.Fatal("different model/scope pairs encoded to the same circuit key")
	}
	if first == legacyKey {
		t.Fatal("scoped circuit key collided with the legacy key")
	}
}

func TestRemoveChannelEntriesRemovesLegacyAndScopedKeys(t *testing.T) {
	clearCircuitBreakerForTest()
	const channelID = 991503
	const otherChannelID = 991504
	targetKeys := []string{
		circuitKey(channelID, 43, "legacy-model"),
		circuitKey(channelID, 43, "scoped:model", "scope:with:delimiters"),
	}
	otherKey := circuitKey(otherChannelID, 43, "model", "scope:991503:43")
	for _, key := range append(targetKeys, otherKey) {
		globalBreaker.Store(key, &circuitEntry{State: StateOpen})
	}

	RemoveChannelEntries(channelID)
	for _, key := range targetKeys {
		if _, ok := globalBreaker.Load(key); ok {
			t.Fatalf("channel cleanup left circuit key %q", key)
		}
	}
	if _, ok := globalBreaker.Load(otherKey); !ok {
		t.Fatal("channel cleanup removed an unrelated scoped circuit key")
	}
	globalBreaker.Delete(otherKey)
}
