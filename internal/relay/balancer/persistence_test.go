package balancer

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/model"
	ch "github.com/lingyuins/octopus/internal/op/channel"
)

func clearCircuitBreakerForTest() {
	globalBreaker.Range(func(key, _ any) bool {
		globalBreaker.Delete(key)
		return true
	})
}

func TestRestoreChannelStatsKeepsRecentSamplesWithinWindow(t *testing.T) {
	clearAutoStatsForTest()

	now := time.Now()
	stats := restoreChannelStats([]model.AutoStrategyRecord{
		{Timestamp: now.Add(-10 * time.Minute).UnixMilli(), Success: true},
		{Timestamp: now.Add(-4 * time.Minute).UnixMilli(), Success: true},
		{Timestamp: now.Add(-3 * time.Minute).UnixMilli(), Success: false},
		{Timestamp: now.Add(-2 * time.Minute).UnixMilli(), Success: true},
		{Timestamp: now.Add(-1 * time.Minute).UnixMilli(), Success: true},
	}, now, 5*time.Minute, 3)

	if stats == nil {
		t.Fatalf("restoreChannelStats() = nil, want non-nil")
	}

	successRate, totalSamples := stats.GetStats(5 * time.Minute)
	if totalSamples != 3 {
		t.Fatalf("GetStats() totalSamples = %d, want 3", totalSamples)
	}

	wantRate := 2.0 / 3.0
	if math.Abs(successRate-wantRate) > 1e-9 {
		t.Fatalf("GetStats() successRate = %f, want %f", successRate, wantRate)
	}
}

func TestRestoreCircuitEntryConvertsHalfOpenToOpen(t *testing.T) {
	clearCircuitBreakerForTest()

	entry := restoreCircuitEntry(model.CircuitBreakerState{
		State:               int(StateHalfOpen),
		ConsecutiveFailures: 1,
		LastFailureTime:     time.Now().Add(-time.Minute).UnixMilli(),
		TripCount:           2,
	})

	if entry == nil {
		t.Fatalf("restoreCircuitEntry() = nil, want non-nil")
	}
	if entry.State != StateOpen {
		t.Fatalf("restoreCircuitEntry() state = %v, want %v", entry.State, StateOpen)
	}
	if entry.TripCount != 2 {
		t.Fatalf("restoreCircuitEntry() tripCount = %d, want 2", entry.TripCount)
	}
}

func TestCircuitStateKeySnapshotRestoreSupportsLegacyAndScopedKeys(t *testing.T) {
	clearCircuitBreakerForTest()

	tests := []struct {
		name      string
		channelID int
		keyID     int
		modelName string
		scope     string
	}{
		{
			name:      "legacy",
			channelID: 992001,
			keyID:     51,
			modelName: "model:with:colons",
		},
		{
			name:      "scoped",
			channelID: 992002,
			keyID:     52,
			modelName: "model:雪",
			scope:     "https://endpoint.example/v1:blue",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			key := circuitKey(test.channelID, test.keyID, test.modelName, test.scope)
			channelID, keyID, modelName, scope, ok := parseCircuitStateKey(key)
			if !ok {
				t.Fatal("parseCircuitStateKey() rejected a generated key")
			}
			if channelID != test.channelID || keyID != test.keyID || modelName != test.modelName || scope != test.scope {
				t.Fatalf("parseCircuitStateKey() = (%d, %d, %q, %q), want (%d, %d, %q, %q)",
					channelID, keyID, modelName, scope, test.channelID, test.keyID, test.modelName, test.scope)
			}

			lastFailure := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
			entry := &circuitEntry{
				State:               StateOpen,
				ConsecutiveFailures: 3,
				LastFailureTime:     lastFailure,
				TripCount:           2,
			}
			state, ok := snapshotCircuitEntry(key, channelID, keyID, modelName, entry, time.Now().UnixMilli())
			if !ok {
				t.Fatal("snapshotCircuitEntry() omitted an open circuit")
			}
			if state.Key != key || state.ModelName != test.modelName {
				t.Fatalf("snapshot key/model = (%q, %q), want (%q, %q)", state.Key, state.ModelName, key, test.modelName)
			}

			restored := restoreCircuitEntry(state)
			if restored == nil || restored.State != StateOpen || restored.TripCount != entry.TripCount {
				t.Fatalf("restoreCircuitEntry() = %#v, want open entry with tripCount %d", restored, entry.TripCount)
			}
			globalBreaker.Store(strings.TrimSpace(state.Key), restored)
			if loaded, ok := globalBreaker.Load(key); !ok || loaded != restored {
				t.Fatal("restored state did not retain its legacy or scoped circuit key")
			}
		})
	}
}

func TestSnapshotCircuitBreakerStatesKeepsScopedEntriesAndSkipsRemovedKeys(t *testing.T) {
	clearCircuitBreakerForTest()
	const channelID = 992003
	const keyID = 53
	const modelName = "model:cleanup"
	seedChannelWithKeys(channelID, []int{keyID})
	t.Cleanup(func() {
		ch.GetCache().Del(channelID)
		clearCircuitBreakerForTest()
	})

	legacyKey := circuitKey(channelID, keyID, modelName)
	scopedKey := circuitKey(channelID, keyID, modelName, "endpoint:primary")
	globalBreaker.Store(legacyKey, &circuitEntry{State: StateOpen, TripCount: 1, LastFailureTime: time.Now()})
	globalBreaker.Store(scopedKey, &circuitEntry{State: StateOpen, TripCount: 1, LastFailureTime: time.Now()})

	states := snapshotCircuitBreakerStates(time.Now())
	if len(states) != 2 {
		t.Fatalf("snapshotCircuitBreakerStates() returned %d entries, want legacy and scoped states", len(states))
	}
	foundLegacy, foundScoped := false, false
	for _, state := range states {
		foundLegacy = foundLegacy || state.Key == legacyKey
		foundScoped = foundScoped || state.Key == scopedKey
	}
	if !foundLegacy || !foundScoped {
		t.Fatalf("snapshot keys = %#v, want %q and %q", states, legacyKey, scopedKey)
	}

	seedChannelWithKeys(channelID, nil)
	if states := snapshotCircuitBreakerStates(time.Now()); len(states) != 0 {
		t.Fatalf("snapshotCircuitBreakerStates() retained entries for a removed key: %#v", states)
	}
}
