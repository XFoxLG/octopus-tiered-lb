package balancer

import (
	"strings"
	"sync"
	"time"
)

// SessionEntry 会话保持条目
type SessionEntry struct {
	ChannelID     int
	ChannelKeyID  int
	ResolvedModel string
	Timestamp     time.Time
}

// 全局会话存储
var globalSession sync.Map // key: string -> value: *SessionEntry

// sessionKey 生成会话键：apiKeyID:requestModel
func sessionKey(apiKeyID int, requestModel string) string {
	return buildKey2(apiKeyID, requestModel)
}

// sessionKeyWithCache 生成会话键：apiKeyID:requestModel[:promptCacheKey]（v2.9.0）。
// 客户端在请求体里携带 prompt_cache_key（或等价的缓存键字段）时，说明同一段
// 前缀会被反复复用；此时把亲和粒度从「Key × 模型」细化到「Key × 模型 × 缓存键」，
// 让同一会话稳定落在同一渠道，保住上游前缀缓存、避免跨账号重放历史
// （GPT-Load rc.18 / Codex-Proxy-RS #443 的外部实证）。缺失时退回原两级键。
func sessionKeyWithCache(apiKeyID int, requestModel, promptCacheKey string) string {
	key := sessionKey(apiKeyID, requestModel)
	cacheKey := strings.TrimSpace(promptCacheKey)
	if cacheKey == "" {
		return key
	}
	return key + ":" + cacheKey
}

// sessionKeyFor preserves legacy callers without a conversation argument.
// Request-aware callers pass a conversation ID, including an empty value, so
// requests with neither stable identifier cannot share an API-key-wide session.
func sessionKeyFor(apiKeyID int, requestModel, promptCacheKey string, conversationID []string) (string, bool) {
	cacheKey := strings.TrimSpace(promptCacheKey)
	if cacheKey != "" {
		return sessionKey(apiKeyID, requestModel) + ":cache:" + cacheKey, true
	}
	if len(conversationID) > 0 {
		base := sessionKey(apiKeyID, requestModel)
		conversation := strings.TrimSpace(conversationID[0])
		if conversation == "" {
			return "", false
		}
		return base + ":conversation:" + conversation, true
	}
	return sessionKeyWithCache(apiKeyID, requestModel, cacheKey), true
}

// stickyEvictSuccessThreshold is the success-rate floor for a sticky channel.
// When a sticky channel's Auto-strategy success rate (computed over the sliding
// window with at least getMinSamples() samples) drops below this threshold, the
// sticky entry is evicted so the iterator falls back to normal strategy order
// (issue #183): stickiness must not keep pinning traffic to a channel whose
// score has collapsed, otherwise the session keeps serving failures until TTL.
const stickyEvictSuccessThreshold = 0.3

// ShouldEvictSticky reports whether the sticky channel should be evicted from
// the session because its recent success rate has collapsed below the floor.
// It consults the Auto-strategy stats for (channelID, requestModel): eviction
// requires at least getMinSamples() valid samples in the time window AND
// successRate < stickyEvictSuccessThreshold. Fewer samples, no stats entry, or
// a healthy channel all return false (keep the session sticky).
func ShouldEvictSticky(apiKeyID int, requestModel string, channelID int) bool {
	stats := getOrCreateStats(channelID, requestModel)
	successRate, samples := stats.GetStats(getTimeWindow())
	if samples < getMinSamples() {
		return false
	}
	return successRate < stickyEvictSuccessThreshold
}

// RemoveSticky deletes the sticky session entry for (apiKeyID, requestModel).
// No-op when no entry exists. Called by GetSticky when the sticky channel's
// success rate has collapsed, so the eviction is durable across the TTL window
// (the next request re-selects via the normal strategy order and, on success,
// writes a fresh sticky entry).
func RemoveSticky(apiKeyID int, requestModel string) {
	RemoveStickyFor(apiKeyID, requestModel, "")
}

// RemoveStickyFor 删除指定亲和键（含 prompt_cache_key）的粘性会话条目。
func RemoveStickyFor(apiKeyID int, requestModel, promptCacheKey string, conversationID ...string) {
	if key, ok := sessionKeyFor(apiKeyID, requestModel, promptCacheKey, conversationID); ok {
		globalSession.Delete(key)
	}
}

// GetSticky 获取粘性通道（ttl 内有效）
// ttl 由 Group.SessionKeepTime 决定，返回 nil 表示无有效会话。
// 逃生逻辑：粘性渠道的 Auto 策略成功率已崩（样本足够且低于阈值）时，
// 删除粘性记录并返回 nil，让 iterator 走正常策略排序重新选路。
func GetSticky(apiKeyID int, requestModel string, ttl time.Duration) *SessionEntry {
	return GetStickyFor(apiKeyID, requestModel, "", ttl)
}

// GetStickyFor 获取粘性通道（ttl 内有效），亲和键可携带 prompt_cache_key（v2.9.0）。
func GetStickyFor(apiKeyID int, requestModel, promptCacheKey string, ttl time.Duration, conversationID ...string) *SessionEntry {
	key, ok := sessionKeyFor(apiKeyID, requestModel, promptCacheKey, conversationID)
	if !ok || ttl <= 0 {
		return nil
	}
	v, ok := globalSession.Load(key)
	if !ok {
		return nil
	}
	entry, ok := v.(*SessionEntry)
	if !ok {
		return nil
	}

	if time.Since(entry.Timestamp) >= ttl {
		// 过期，惰性清除
		globalSession.CompareAndDelete(key, entry)
		return nil
	}

	// 评分逃生：粘性渠道近窗成功率崩塌时放弃粘性（见 ShouldEvictSticky）。
	statsModel := entry.ResolvedModel
	if statsModel == "" {
		statsModel = requestModel
	}
	if ShouldEvictSticky(apiKeyID, statsModel, entry.ChannelID) {
		globalSession.CompareAndDelete(key, entry)
		return nil
	}

	return entry
}

// SetSticky 写入/更新粘性记录
func SetSticky(apiKeyID int, requestModel string, channelID, keyID int, resolvedModel ...string) {
	statsModel := requestModel
	if len(resolvedModel) > 0 && resolvedModel[0] != "" {
		statsModel = resolvedModel[0]
	}
	SetStickyFor(apiKeyID, requestModel, "", channelID, keyID, statsModel)
}

// SetStickyFor 写入/更新粘性记录，亲和键可携带 prompt_cache_key（v2.9.0）。
func SetStickyFor(apiKeyID int, requestModel, promptCacheKey string, channelID, keyID int, resolvedModel string, conversationID ...string) {
	key, ok := sessionKeyFor(apiKeyID, requestModel, promptCacheKey, conversationID)
	if !ok {
		return
	}
	statsModel := requestModel
	if resolvedModel != "" {
		statsModel = resolvedModel
	}
	globalSession.Store(key, &SessionEntry{
		ChannelID:     channelID,
		ChannelKeyID:  keyID,
		ResolvedModel: statsModel,
		Timestamp:     time.Now(),
	})
}

// RemoveAPIKeySticky deletes all sticky session entries for the given API key.
// Called when an API key is deleted to prevent globalSession from growing unbounded.
func RemoveAPIKeySticky(apiKeyID int) {
	prefix := buildKeyPrefix(apiKeyID)
	globalSession.Range(func(key, _ any) bool {
		if k, ok := key.(string); ok && len(k) > 0 && strings.HasPrefix(k, prefix) {
			globalSession.Delete(key)
		}
		return true
	})
}

// PurgeIdleEntries 删除时间戳早于 idleFor 之前的粘性会话条目。globalSession 的 key
// 含客户端请求携带的 modelName（基数不受控），缺少周期回收会导致 map 无界增长
// （见 issue #46）。粘性会话本身有 TTL 惰性失效，但只在该 (apiKey, model) 再次被
// 请求时才触发；对一次性/随机 model 名，条目会一直驻留。返回删除的条目数。
func PurgeIdleSessions(idleFor time.Duration) int {
	if idleFor <= 0 {
		return 0
	}
	now := time.Now()
	removed := 0
	globalSession.Range(func(key, value any) bool {
		entry, ok := value.(*SessionEntry)
		if !ok {
			globalSession.Delete(key)
			removed++
			return true
		}
		if now.Sub(entry.Timestamp) >= idleFor {
			globalSession.Delete(key)
			removed++
		}
		return true
	})
	return removed
}

// StickyCount returns the number of entries in the global sticky session store.
func StickyCount() int {
	count := 0
	globalSession.Range(func(key, value any) bool {
		count++
		return true
	})
	return count
}
