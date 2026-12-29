package balancer

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lingyuins/octopus/internal/model"
	ch "github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/store"
)

// channelRateLimitEntry aggregates 429s by channel and model. A single 429
// remains a key-scoped event; repeated failures in a short window indicate
// that the channel/account pool itself has no usable capacity.
type channelRateLimitEntry struct {
	mu           sync.Mutex
	keyFailures  map[int]time.Time
	failureTimes []time.Time
	blockedUntil time.Time
	lastActivity time.Time
}

var globalChannelRateLimits sync.Map // key: channel/model/endpoint scope -> *channelRateLimitEntry

const channelRateLimitKVPrefix = "channel-rate-limit:"

func channelRateLimitKey(channelID int, modelName string, scope ...string) string {
	modelName = strings.TrimSpace(modelName)
	if len(scope) == 0 || scope[0] == "" {
		return buildKey2(channelID, modelName)
	}
	return cooldownScopeKeyPrefix + buildKey2(channelID, fmt.Sprintf("%q:%q", modelName, scope[0]))
}

func channelRateLimitKVKey(channelID int, modelName string, scope ...string) string {
	return channelRateLimitKVPrefix + channelRateLimitKey(channelID, modelName, scope...)
}

func getChannelRateLimitThreshold() int {
	v, err := setting.GetInt(model.SettingKeyRateLimitChannelThreshold)
	if err != nil || v < 1 {
		return 2
	}
	return v
}

func getChannelRateLimitWindow() time.Duration {
	v, err := setting.GetInt(model.SettingKeyRateLimitChannelWindow)
	if err != nil || v < 1 {
		return 30 * time.Second
	}
	return time.Duration(v) * time.Second
}

func getChannelRateLimitCooldown() time.Duration {
	v, err := setting.GetInt(model.SettingKeyRateLimitChannelCooldown)
	if err != nil || v < 1 {
		return 30 * time.Second
	}
	return time.Duration(v) * time.Second
}

func getOrCreateChannelRateLimitEntry(key string) *channelRateLimitEntry {
	if value, ok := globalChannelRateLimits.Load(key); ok {
		if entry, ok := value.(*channelRateLimitEntry); ok {
			return entry
		}
	}
	entry := &channelRateLimitEntry{
		keyFailures:  make(map[int]time.Time),
		lastActivity: time.Now(),
	}
	actual, _ := globalChannelRateLimits.LoadOrStore(key, entry)
	if existing, ok := actual.(*channelRateLimitEntry); ok {
		return existing
	}
	return entry
}

func purgeChannelRateLimitEvents(entry *channelRateLimitEntry, now time.Time) {
	cutoff := now.Add(-getChannelRateLimitWindow())
	if len(entry.failureTimes) > 0 {
		kept := entry.failureTimes[:0]
		for _, timestamp := range entry.failureTimes {
			if timestamp.After(cutoff) {
				kept = append(kept, timestamp)
			}
		}
		entry.failureTimes = kept
	}
	for keyID, timestamp := range entry.keyFailures {
		if !timestamp.After(cutoff) {
			delete(entry.keyFailures, keyID)
		}
	}
}

// IsChannelRateLimited reports whether a channel/model is temporarily
// quarantined because its account pool repeatedly returned 429. Empty scope
// keeps the legacy channel/model key.
func IsChannelRateLimited(channelID int, modelName string, scope ...string) (bool, time.Duration) {
	if channelID == 0 || strings.TrimSpace(modelName) == "" {
		return false, 0
	}

	return cooldownStatus(channelID, 0, modelName, scope...)
}

// IsChannelRateLimitedForScopes reports a block only when every supplied
// endpoint scope is cooling. A channel remains usable when any endpoint is ready.
func IsChannelRateLimitedForScopes(channelID int, modelName string, scopes ...string) (bool, time.Duration) {
	if len(scopes) == 0 {
		return IsChannelRateLimited(channelID, modelName)
	}
	var remaining time.Duration
	unknown := false
	for _, scope := range scopes {
		blocked, value := IsChannelRateLimited(channelID, modelName, scope)
		if !blocked {
			return false, 0
		}
		if value <= 0 {
			unknown = true
		} else if remaining == 0 || value < remaining {
			remaining = value
		}
	}
	if unknown {
		return true, 0
	}
	return true, remaining
}

// IsChannelRateLimitedForConfiguredEndpoints checks the endpoint-scoped pool
// quarantine used by Auto candidate ordering. Missing channel configuration
// retains the legacy channel/model lookup.
func IsChannelRateLimitedForConfiguredEndpoints(channelID int, modelName string) bool {
	channel, err := ch.Get(channelID, context.Background())
	if err != nil || channel == nil {
		return false
	}
	scopes := configuredEndpointScopes(channel)
	if len(scopes) == 0 {
		blocked, _ := IsChannelRateLimited(channelID, modelName)
		return blocked
	}
	blocked, _ := IsChannelRateLimitedForScopes(channelID, modelName, scopes...)
	return blocked
}

// RecordChannelRateLimit records one 429. explicitChannelScope is set when
// the provider explicitly says that its account pool is exhausted. Otherwise
// the channel opens only after the configured number of failures in the
// window. scope 为空时写入旧的兼容键。
func RecordChannelRateLimit(channelID, keyID int, modelName string, explicitChannelScope bool, retryAfter time.Duration, scope ...string) (bool, time.Duration) {
	if channelID == 0 || strings.TrimSpace(modelName) == "" {
		return false, 0
	}

	now := time.Now()
	key := channelRateLimitKey(channelID, modelName, scope...)
	entry := getOrCreateChannelRateLimitEntry(key)
	entry.mu.Lock()
	defer entry.mu.Unlock()

	entry.lastActivity = now
	purgeChannelRateLimitEvents(entry, now)
	entry.failureTimes = append(entry.failureTimes, now)
	entry.keyFailures[keyID] = now

	thresholdReached := len(entry.failureTimes) >= getChannelRateLimitThreshold()
	if !explicitChannelScope && !thresholdReached {
		return false, 0
	}

	cooldown := getChannelRateLimitCooldown()
	if retryAfter > cooldown {
		cooldown = retryAfter
	}
	if cooldown <= 0 {
		return false, 0
	}

	blockedUntil := now.Add(cooldown)
	if blockedUntil.After(entry.blockedUntil) {
		entry.blockedUntil = blockedUntil
	}
	remaining := time.Until(entry.blockedUntil)
	storeCooldown(channelID, 0, modelName, 429, entry.blockedUntil, scope...)
	return true, remaining
}

// PurgeIdleChannelRateLimits bounds memory when clients submit unbounded model
// names. Active blocked entries are retained until their cooldown expires.
func PurgeIdleChannelRateLimits(idleFor time.Duration) int {
	if idleFor <= 0 {
		return 0
	}
	threshold := time.Now().Add(-idleFor)
	removed := 0
	globalChannelRateLimits.Range(func(key, value any) bool {
		entry, ok := value.(*channelRateLimitEntry)
		if !ok {
			globalChannelRateLimits.Delete(key)
			removed++
			return true
		}
		entry.mu.Lock()
		idle := entry.lastActivity.Before(threshold) && !entry.blockedUntil.After(time.Now())
		entry.mu.Unlock()
		if idle {
			globalChannelRateLimits.Delete(key)
			removed++
		}
		return true
	})
	return removed
}

// RemoveChannelRateLimitEntries removes local and Redis state for a deleted
// channel. The model suffix is intentionally handled by the namespace prefix.
func RemoveChannelRateLimitEntries(channelID int) {
	prefix := fmt.Sprintf("%s%d:", channelRateLimitKVPrefix, channelID)
	if store.Enabled() {
		_ = store.GetKV().DelByPrefix(context.Background(), prefix)
		_ = store.GetKV().DelByPrefix(context.Background(), "recovery:"+prefix)
		scopedPrefix := fmt.Sprintf("%s%s%d:", channelRateLimitKVPrefix, cooldownScopeKeyPrefix, channelID)
		_ = store.GetKV().DelByPrefix(context.Background(), scopedPrefix)
		_ = store.GetKV().DelByPrefix(context.Background(), "recovery:"+scopedPrefix)
	}
	localPrefix := fmt.Sprintf("%d:", channelID)
	globalChannelRateLimits.Range(func(key, _ any) bool {
		if keyString, ok := key.(string); ok && (strings.HasPrefix(keyString, localPrefix) || strings.HasPrefix(keyString, cooldownScopeKeyPrefix+localPrefix)) {
			globalChannelRateLimits.Delete(key)
		}
		return true
	})
}
