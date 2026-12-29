package balancer

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/store"
)

func TestLegacyCooldownStateExpiresWithoutBlockingEndpointScopes(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			advanceCooldownClock := func() { time.Sleep(50 * time.Millisecond) }
			if backend == "redis" {
				mr, _ := startMiniredisForCooldown(t)
				advanceCooldownClock = func() { mr.FastForward(50 * time.Millisecond) }
			}

			resetKeyCooldown()
			const keyChannelID = 993101
			const channelChannelID = 993102
			const keyID = 61
			const modelName = "legacy-upgrade-fixture"
			t.Cleanup(func() {
				ClearKeyCooldown(keyChannelID, keyID, modelName)
				RemoveChannelRateLimitEntries(channelChannelID)
				resetKeyCooldown()
			})

			// Seed the original three-part key to represent cooldown data written
			// before endpoint scopes were introduced.
			storeCooldown(keyChannelID, keyID, modelName, http.StatusTooManyRequests, time.Now().Add(20*time.Millisecond))
			if !IsKeyOnCooldown(keyChannelID, keyID, modelName) {
				t.Fatal("legacy key cooldown was not visible to an unscoped lookup")
			}
			for _, scope := range []string{"endpoint-a", "endpoint-b"} {
				if IsKeyOnCooldownScoped(keyChannelID, keyID, modelName, scope) {
					t.Fatalf("legacy key cooldown blocked independent endpoint %q", scope)
				}
			}

			advanceCooldownClock()
			if IsKeyOnCooldown(keyChannelID, keyID, modelName) {
				t.Fatal("legacy key cooldown remained active after its TTL")
			}
			finishKeyProbe, allowed, err := AcquireCooldownProbe(context.Background(), keyChannelID, keyID, modelName)
			if err != nil || !allowed {
				t.Fatalf("legacy key recovery probe allowed=%t err=%v, want allowed", allowed, err)
			}
			finishKeyProbe(true)

			// The same old unscoped channel quarantine remains readable by legacy
			// callers while new endpoint lookups stay independent.
			if blocked, _ := RecordChannelRateLimit(channelChannelID, keyID, modelName, true, 0); !blocked {
				t.Fatal("explicit legacy channel quarantine did not open")
			}
			storeCooldown(channelChannelID, 0, modelName, http.StatusTooManyRequests, time.Now().Add(20*time.Millisecond))
			if blocked, _ := IsChannelRateLimited(channelChannelID, modelName); !blocked {
				t.Fatal("legacy channel quarantine was not visible to an unscoped lookup")
			}
			if blocked, _ := IsChannelRateLimited(channelChannelID, modelName, "endpoint-a"); blocked {
				t.Fatal("legacy channel quarantine blocked an independent endpoint")
			}

			advanceCooldownClock()
			if blocked, _ := IsChannelRateLimited(channelChannelID, modelName); blocked {
				t.Fatal("legacy channel quarantine remained active after its TTL")
			}
			finishChannelProbe, allowed, err := AcquireCooldownProbe(context.Background(), channelChannelID, keyID, modelName)
			if err != nil || !allowed {
				t.Fatalf("legacy channel recovery probe allowed=%t err=%v, want allowed", allowed, err)
			}
			finishChannelProbe(true)
		})
	}
}

func TestLegacyCircuitStateRoundTripsOnlyForUnscopedCalls(t *testing.T) {
	const channelID = 993103
	const keyID = 62
	const modelName = "legacy-breaker-fixture"
	legacyKey := circuitKey(channelID, keyID, modelName)
	t.Cleanup(func() { globalBreaker.Delete(legacyKey) })

	entry := &circuitEntry{
		State:               StateOpen,
		ConsecutiveFailures: 4,
		LastFailureTime:     time.Now(),
		TripCount:           2,
	}
	state, ok := snapshotCircuitEntry(legacyKey, channelID, keyID, modelName, entry, time.Now().UnixMilli())
	if !ok {
		t.Fatal("snapshotCircuitEntry omitted the legacy breaker state")
	}
	if state.Key != legacyKey {
		t.Fatalf("snapshot key=%q, want original legacy key %q", state.Key, legacyKey)
	}

	parsedChannelID, parsedKeyID, parsedModel, scope, ok := parseCircuitStateKey(state.Key)
	if !ok || parsedChannelID != channelID || parsedKeyID != keyID || parsedModel != modelName || scope != "" {
		t.Fatalf("parsed legacy key=(%d, %d, %q, %q, %t), want (%d, %d, %q, empty scope, true)",
			parsedChannelID, parsedKeyID, parsedModel, scope, ok, channelID, keyID, modelName)
	}

	newRTTestRedis(t)
	runtimeState := store.GetRuntimeState()
	if err := runtimeState.SaveCircuit(context.Background(), state.Key, state); err != nil {
		t.Fatalf("SaveCircuit legacy state: %v", err)
	}
	states, err := runtimeState.LoadCircuit(context.Background())
	if err != nil {
		t.Fatalf("LoadCircuit legacy state: %v", err)
	}
	if len(states) != 1 || states[0].Key != legacyKey {
		t.Fatalf("Redis circuit states=%#v, want the original legacy key %q", states, legacyKey)
	}

	restored := restoreCircuitEntry(states[0])
	if restored == nil || restored.State != StateOpen || restored.TripCount != entry.TripCount {
		t.Fatalf("restored legacy breaker=%#v, want open state with trip count %d", restored, entry.TripCount)
	}
	globalBreaker.Store(legacyKey, restored)
	if tripped, _ := IsTripped(channelID, keyID, modelName); !tripped {
		t.Fatal("restored legacy breaker did not affect an unscoped lookup")
	}
	for _, scope := range []string{"endpoint-a", "endpoint-b"} {
		if tripped, _ := IsTripped(channelID, keyID, modelName, scope); tripped {
			t.Fatalf("restored legacy breaker blocked independent endpoint %q", scope)
		}
	}
}
