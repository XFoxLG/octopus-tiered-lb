package relay

import (
	"context"
	"encoding/base64"

	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/store"
)

func getFailureHintTTLUnauthorized() time.Duration {
	if v, err := setting.GetInt(dbmodel.SettingKeyFailureHintTTLUnauthorized); err == nil && v > 0 {
		return time.Duration(v) * time.Second
	}
	return 10 * time.Second
}

func getFailureHintTTLRateLimitCap() time.Duration {
	if v, err := setting.GetInt(dbmodel.SettingKeyFailureHintTTLRateLimit); err == nil && v > 0 {
		return time.Duration(v) * time.Second
	}
	return 5 * time.Second
}

func getFailureHintTTLNetwork() time.Duration {
	if v, err := setting.GetInt(dbmodel.SettingKeyFailureHintTTLNetwork); err == nil && v > 0 {
		return time.Duration(v) * time.Second
	}
	return 2 * time.Second
}

type failureHintEntry struct {
	decision   RetryDecision
	reason     string
	expiresAt  time.Time
	statusCode int
}

type failureHintCache struct {
	mu      sync.Mutex
	entries map[string]failureHintEntry
}

var globalFailureHintCache = &failureHintCache{entries: make(map[string]failureHintEntry)}

const failureHintScopedKeyPrefix = "scoped:"

func failureHintKey(channelID, keyID int, modelName string, scope ...string) string {
	if len(scope) == 0 || scope[0] == "" {
		return buildFailureHintKey(channelID, keyID, modelName)
	}
	encodedModel := base64.RawURLEncoding.EncodeToString([]byte(strings.TrimSpace(modelName)))
	encodedScope := base64.RawURLEncoding.EncodeToString([]byte(scope[0]))
	return failureHintScopedKeyPrefix + buildFailureHintKey(channelID, keyID, encodedModel+":"+encodedScope)
}

func shouldStoreFailureHint(statusCode int, err error) (time.Duration, bool) {
	switch statusCode {
	case http.StatusTooManyRequests:
		return getFailureHintTTLRateLimitCap(), true
	case http.StatusUnauthorized, http.StatusForbidden:
		return getFailureHintTTLUnauthorized(), true
	case http.StatusBadRequest:
		return 0, false
	}
	if err == nil {
		return 0, false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return getFailureHintTTLNetwork(), true
	}
	return 0, false
}

func minFailureHintTTL(ttl time.Duration, ratelimitCooldown int) time.Duration {
	if ttl <= 0 {
		return ttl
	}
	if ratelimitCooldown <= 0 {
		return ttl
	}
	cooldown := time.Duration(ratelimitCooldown) * time.Second
	if cooldown < ttl {
		return cooldown
	}
	return ttl
}

func recordFailureHint(channelID, keyID int, modelName string, decision RetryDecision, err error, ratelimitCooldown int, scope ...string) {
	if decision.SkipFailureAccounting {
		return
	}
	ttl, ok := shouldStoreFailureHint(decision.Code, err)
	if !ok {
		return
	}
	if decision.Code == http.StatusTooManyRequests {
		ttl = minFailureHintTTL(ttl, ratelimitCooldown)
	}
	if ttl <= 0 {
		return
	}
	globalFailureHintCache.set(channelID, keyID, modelName, failureHintEntry{
		decision:   decision,
		reason:     decision.Reason,
		expiresAt:  time.Now().Add(ttl),
		statusCode: decision.Code,
	}, scope...)
}

// failureHintKeyPrefix 是失败提示缓存在 KVStore 中的子系统前缀（追加到 store 统一前缀后）。
// 完整 Redis key 形如 octopus:fhint:{channelID}:{keyID}:{modelName}。
const failureHintKeyPrefix = "fhint:"

func failureHintKVKey(channelID, keyID int, modelName string, scope ...string) string {
	return failureHintKeyPrefix + failureHintKey(channelID, keyID, modelName, scope...)
}

func (c *failureHintCache) set(channelID, keyID int, modelName string, entry failureHintEntry, scope ...string) {
	// Redis 后端：序列化整条 entry 写入 KVStore，TTL 由 Redis 原生过期保证，
	// 无需维护 expiresAt 与主动 purge。降级（Redis err）时回退内存。
	if store.Enabled() {
		data, err := jsonAPI.Marshal(entry)
		if err == nil {
			ttl := time.Until(entry.expiresAt)
			if ttl > 0 {
				kv := store.GetKV()
				if err := kv.Set(context.Background(), failureHintKVKey(channelID, keyID, modelName, scope...), data, ttl); err == nil {
					return
				}
			}
		}
		// 序列化/写入失败时回退内存路径，保证失败提示不丢（容错）。
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[failureHintKey(channelID, keyID, modelName, scope...)] = entry
}

func (c *failureHintCache) get(channelID, keyID int, modelName string, scope ...string) (failureHintEntry, bool) {
	// Redis 后端：直接读 KVStore，TTL 过期由 Redis 保证。
	if store.Enabled() {
		kv := store.GetKV()
		data, found, err := kv.Get(context.Background(), failureHintKVKey(channelID, keyID, modelName, scope...))
		if err == nil && found {
			var entry failureHintEntry
			if jsonAPI.Unmarshal(data, &entry) == nil {
				return entry, true
			}
		}
		// 未找到或出错（Redis 宕机）时回退内存读取，保证降级可用。
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	key := failureHintKey(channelID, keyID, modelName, scope...)
	entry, ok := c.entries[key]
	if !ok {
		return failureHintEntry{}, false
	}
	if time.Now().After(entry.expiresAt) {
		delete(c.entries, key)
		return failureHintEntry{}, false
	}
	return entry, true
}

// purgeExpired 主动清理所有已过期的条目，防止 map 无限增长。
// 由定时任务周期性调用。Redis 模式下 TTL 自动过期，此处为 no-op。
func (c *failureHintCache) purgeExpired() {
	if store.Enabled() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for key, entry := range c.entries {
		if now.After(entry.expiresAt) {
			delete(c.entries, key)
		}
	}
}

// PurgeFailureHintCache 导出接口供定时任务调用，清理过期的失败提示缓存条目。
func PurgeFailureHintCache() {
	globalFailureHintCache.purgeExpired()
}

func resetFailureHintCache() {
	globalFailureHintCache.mu.Lock()
	defer globalFailureHintCache.mu.Unlock()
	globalFailureHintCache.entries = make(map[string]failureHintEntry)
}

func failureHintSkipReason(entry failureHintEntry) string {
	remaining := time.Until(entry.expiresAt)
	if remaining < 0 {
		remaining = 0
	}
	codeLabel := entry.statusCode
	if codeLabel > 0 {
		return fmt.Sprintf("recent failure hint: %d cooldown %s remaining", codeLabel, remaining.Round(time.Second))
	}
	return fmt.Sprintf("recent failure hint: %s (%s remaining)", strings.TrimSpace(entry.reason), remaining.Round(time.Second))
}
