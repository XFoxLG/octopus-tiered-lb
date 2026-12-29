package balancer

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lingyuins/octopus/internal/model"
)

func TestEndpointCooldownKeysKeepLegacyAndDistinctScopes(t *testing.T) {
	if got := cooldownKey(8011, 1, " model ", ""); got != "8011:1:model" {
		t.Fatalf("legacy key=%q", got)
	}
	if got := channelRateLimitKey(8011, " model ", ""); got != "8011:model" {
		t.Fatalf("legacy channel key=%q", got)
	}
	for _, scope := range []string{"primary", " primary"} {
		if cooldownKey(8011, 1, "model", scope) == cooldownKey(8011, 1, "model") {
			t.Fatal("endpoint scope collided with a legacy key")
		}
	}
	if cooldownKey(8011, 1, "model:primary", "secondary") == cooldownKey(8011, 1, "model", "primary:secondary") {
		t.Fatal("model and endpoint separators collided")
	}
	if channelRateLimitKey(8011, "model:primary", "secondary") == channelRateLimitKey(8011, "model", "primary:secondary") {
		t.Fatal("channel model and endpoint separators collided")
	}
	if cooldownKey(8011, 1, "model", "primary") == cooldownKey(8011, 1, "model", " primary") {
		t.Fatal("distinct configured endpoint IDs were normalized together")
	}
}

func TestEndpointKeyCooldownIsolationMemoryAndRedis(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "redis" {
				startMiniredisForCooldown(t)
			}
			resetKeyCooldown()
			t.Cleanup(resetKeyCooldown)
			for _, status := range []int{401, 403, 408, 429, 503} {
				RecordKeyCooldownWithRetryAfter(8012, status, "model", status, time.Minute, "primary")
				if !IsKeyOnCooldownScoped(8012, status, "model", "primary") {
					t.Fatalf("status %d did not cool primary", status)
				}
				if IsKeyOnCooldownScoped(8012, status, "model", "secondary") || IsKeyOnCooldown(8012, status, "model") {
					t.Fatalf("status %d leaked to another scope", status)
				}
				ClearKeyCooldown(8012, status, "model", "primary")
				if IsKeyOnCooldownScoped(8012, status, "model", "primary") {
					t.Fatal("scoped clear left a cooldown")
				}
			}
			RecordKeyCooldown(8012, 1, "model", http.StatusTooManyRequests, "")
			if !IsKeyOnCooldown(8012, 1, "model") {
				t.Fatal("empty scope no longer uses legacy state")
			}
			RecordKeyCooldown(8012, 2, "model", http.StatusTooManyRequests, "primary")
			RecordKeyCooldown(8013, 2, "model", http.StatusTooManyRequests, "primary")
			RemoveChannelKeyCooldowns(8012)
			if IsKeyOnCooldown(8012, 1, "model") || IsKeyOnCooldownScoped(8012, 2, "model", "primary") {
				t.Fatal("channel cleanup left legacy or scoped state")
			}
			if !IsKeyOnCooldownScoped(8013, 2, "model", "primary") {
				t.Fatal("channel cleanup erased another channel")
			}
		})
	}
}

func TestEndpointKeyCleanupDoesNotMatchChannelOrScopeText(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "redis" {
				startMiniredisForCooldown(t)
			}
			resetKeyCooldown()
			t.Cleanup(resetKeyCooldown)
			RecordKeyCooldown(8021, 1, "model", 429, "primary")
			RecordKeyCooldown(1, 2, "model:1:", 429, "endpoint:1:key=1:")
			RemoveKeyCooldowns(1)
			if IsKeyOnCooldownScoped(8021, 1, "model", "primary") {
				t.Fatal("scoped key cleanup missed its target")
			}
			if !IsKeyOnCooldownScoped(1, 2, "model:1:", "endpoint:1:key=1:") {
				t.Fatal("scoped key cleanup matched channel or endpoint text")
			}
		})
	}
}

func TestEndpointChannelRateLimitEventsAndCleanupMemoryAndRedis(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "redis" {
				startMiniredisForCooldown(t)
			}
			resetKeyCooldown()
			t.Cleanup(resetKeyCooldown)
			t.Cleanup(func() { RemoveChannelRateLimitEntries(8014) })
			if blocked, _ := RecordChannelRateLimit(8014, 1, "model", false, 0, "primary"); blocked {
				t.Fatal("first primary event opened the channel")
			}
			if blocked, _ := RecordChannelRateLimit(8014, 1, "model", false, 0, "secondary"); blocked {
				t.Fatal("events from separate endpoints aggregated")
			}
			if blocked, _ := RecordChannelRateLimit(8014, 2, "model", false, time.Minute, "primary"); !blocked {
				t.Fatal("repeated primary events did not open primary")
			}
			if blocked, _ := IsChannelRateLimited(8014, "model", "secondary"); blocked {
				t.Fatal("primary pool cooldown blocked secondary")
			}
			if blocked, _ := IsChannelRateLimitedForScopes(8014, "model", "primary", "secondary"); blocked {
				t.Fatal("healthy secondary was hidden")
			}
			RecordChannelRateLimit(8014, 1, "model", true, time.Minute, "secondary")
			if blocked, remaining := IsChannelRateLimitedForScopes(8014, "model", "primary", "secondary"); !blocked || remaining <= 0 {
				t.Fatalf("all endpoints cooldown=%t %v", blocked, remaining)
			}
			RemoveChannelRateLimitEntries(8014)
			for _, scope := range []string{"primary", "secondary"} {
				if _, found := globalChannelRateLimits.Load(channelRateLimitKey(8014, "model", scope)); found {
					t.Fatal("channel cleanup left scoped event state")
				}
			}
			RemoveChannelKeyCooldowns(8014)
			if blocked, _ := IsChannelRateLimited(8014, "model", "primary"); blocked {
				t.Fatal("channel deletion cleanup left endpoint cooldown state")
			}
		})
	}
}

func TestEndpointRecoveryProbesAreIndependentAndFenced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetKeyCooldown()
		t.Cleanup(resetKeyCooldown)
		for _, scope := range []string{"primary", "secondary"} {
			storeCooldown(8015, 0, "model", 429, time.Now().Add(time.Minute), scope)
			storeCooldown(8015, 1, "model", 429, time.Now().Add(time.Minute), scope)
		}
		time.Sleep(time.Minute)
		first, allowed, err := AcquireCooldownProbe(context.Background(), 8015, 1, "model", "primary")
		if err != nil || !allowed {
			t.Fatalf("primary probe=%t %v", allowed, err)
		}
		if _, allowed, err := AcquireCooldownProbe(context.Background(), 8015, 2, "model", "primary"); err != nil || allowed {
			t.Fatal("same endpoint admitted another key probe")
		}
		second, allowed, err := AcquireCooldownProbe(context.Background(), 8015, 1, "model", "secondary")
		if err != nil || !allowed {
			t.Fatalf("secondary probe=%t %v", allowed, err)
		}
		storeCooldown(8015, 1, "model", 429, time.Now().Add(2*time.Minute), "primary")
		first(true)
		second(true)
		if blocked, remaining := KeyCooldownRemaining(8015, 1, "model", "primary"); !blocked || remaining != 2*time.Minute {
			t.Fatal("late probe erased a newer scoped cooldown")
		}
		if blocked, _ := KeyCooldownRemaining(8015, 1, "model", "secondary"); blocked {
			t.Fatal("secondary recovery stayed blocked")
		}
	})
}

func TestEndpointRecoveryRedisProbesAreIndependentAndFenced(t *testing.T) {
	mr, _ := startMiniredisForCooldown(t)
	for _, scope := range []string{"primary", "secondary"} {
		storeCooldown(8018, 0, "model", 429, time.Now().Add(time.Minute), scope)
		storeCooldown(8018, 1, "model", 429, time.Now().Add(time.Minute), scope)
	}
	mr.FastForward(61 * time.Second)
	first, allowed, err := AcquireCooldownProbe(context.Background(), 8018, 1, "model", "primary")
	if err != nil || !allowed {
		t.Fatalf("primary Redis probe=%t %v", allowed, err)
	}
	if _, allowed, err := AcquireCooldownProbe(context.Background(), 8018, 2, "model", "primary"); err != nil || allowed {
		t.Fatal("same Redis endpoint admitted another key probe")
	}
	second, allowed, err := AcquireCooldownProbe(context.Background(), 8018, 1, "model", "secondary")
	if err != nil || !allowed {
		t.Fatalf("secondary Redis probe=%t %v", allowed, err)
	}
	storeCooldown(8018, 1, "model", 429, time.Now().Add(5*time.Minute), "primary")
	first(true)
	second(false)
	if blocked, remaining := KeyCooldownRemaining(8018, 1, "model", "primary"); !blocked || remaining <= 0 {
		t.Fatal("late Redis probe erased newer scoped cooldown")
	}
	second, allowed, err = AcquireCooldownProbe(context.Background(), 8018, 1, "model", "secondary")
	if err != nil || !allowed {
		t.Fatalf("cancelled Redis probe stayed held=%t %v", allowed, err)
	}
	second(true)
}

func TestEndpointUnknownCooldownDoesNotHideReadyScope(t *testing.T) {
	resetKeyCooldown()
	t.Cleanup(resetKeyCooldown)
	globalKeyCooldown.Store(cooldownKey(8016, 0, "model", "primary"), &keyCooldownEntry{})
	if blocked, _ := IsChannelRateLimitedForScopes(8016, "model", "primary", "secondary"); blocked {
		t.Fatal("unknown primary cooldown hid a ready secondary")
	}
}

func TestEndpointKeySelectionUsesReadyEndpointAndExistingStrategies(t *testing.T) {
	resetKeyCooldown()
	t.Cleanup(resetKeyCooldown)
	const channelID = 8017
	RecordKeyCooldown(channelID, 1, "model", 429, "primary")
	RecordChannelRateLimit(channelID, 1, "model", true, time.Minute, "secondary")
	t.Cleanup(func() { RemoveChannelRateLimitEntries(channelID) })
	c := &model.Channel{ID: channelID, Keys: []model.ChannelKey{
		{ID: 1, Enabled: true, ChannelKey: "fixture", TotalCost: 0},
		{ID: 2, Enabled: true, ChannelKey: "fixture", TotalCost: 1},
	}}
	if key := SelectKeyForCooldownScopes(c, nil, "model", 300, "primary", "secondary"); key.ID != 2 {
		t.Fatalf("selected key %d, want key usable on primary", key.ID)
	}
	previousAvailability, previousSpeed := model.KeyAvailabilityScoreFunc, model.KeySpeedTPSFunc
	model.KeyAvailabilityScoreFunc = func(_, keyID int, _ string) float64 { return float64(keyID) }
	model.KeySpeedTPSFunc = func(_, keyID int, _ string) float64 { return float64(keyID) }
	t.Cleanup(func() {
		model.KeyAvailabilityScoreFunc, model.KeySpeedTPSFunc = previousAvailability, previousSpeed
	})
	c.Keys[0].Priority, c.Keys[1].Priority = 1, 2
	for _, strategy := range []string{"cost", "priority", "availability", "speed"} {
		c.KeySelectionStrategy = strategy
		want := c.GetChannelKeyWithCooldown("other-model", 300)
		got := SelectKeyForCooldownScopes(c, nil, "other-model", 300, "primary", "secondary")
		if got.ID != want.ID {
			t.Fatalf("%s selected %d, legacy selected %d", strategy, got.ID, want.ID)
		}
	}
}
