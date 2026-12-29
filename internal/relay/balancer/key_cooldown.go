package balancer

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lingyuins/octopus/internal/model"
	ch "github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/store"
)

// keyCooldownEntry 记录某个 (channelID, keyID, modelName, scope) 维度的冷却状态。
//
// 背景：原 ChannelKey.StatusCode / LastUseTimeStamp 是整 key 共享字段，某 key 对
// model A 触发 429 后会连带冷却 model B/C——即使其他模型在该 key 上完全正常
// （见 issue #94 公益站部分模型出问题、其他模型没问题的场景）。
// 这里改成与熔断器、失败提示缓存同维度的内存 map，按模型和 endpoint scope 独立冷却。
type keyCooldownEntry struct {
	statusCode int       // 触发冷却的错误码（>= 400）
	expiresAt  time.Time // 冷却到期时间 = 记录时刻 + cooldown
	probeSince time.Time
	generation string
	expired    bool // Redis TTL is authoritative; not serialized.
}

// globalKeyCooldown 全局 key 冷却存储，空 scope 时保持旧的
// "channelID:keyID:modelName" 格式，非空 scope 使用独立命名空间及编码后的模型、endpoint ID。
// 与 globalBreaker / globalFailureHintCache 同维度，便于复用清理与日志。
// Redis 启用时冷却记录写入 store.KVStore（TTL 原生过期），此 map 仅作内存回退。
var globalKeyCooldown sync.Map // key: string -> *keyCooldownEntry

const cooldownScopeKeyPrefix = "scoped:"

func cooldownKey(channelID, keyID int, modelName string, scope ...string) string {
	modelName = strings.TrimSpace(modelName)
	if len(scope) == 0 || scope[0] == "" {
		return buildKey3(channelID, keyID, modelName)
	}
	encodedModel := base64.RawURLEncoding.EncodeToString([]byte(modelName))
	encodedScope := base64.RawURLEncoding.EncodeToString([]byte(scope[0]))
	return cooldownScopeKeyPrefix + buildKey2(channelID, fmt.Sprintf("key=%d:%s.%s", keyID, encodedModel, encodedScope))
}

// cooldownKVKeyPrefix 是 key 冷却在 KVStore 中的子系统前缀。
// 空 scope 的完整 Redis key 仍为 octopus:cooldown:{channelID}:{keyID}:{modelName}。
const cooldownKVKeyPrefix = "cooldown:"
const cooldownScopedKVKeyPrefix = "endpoint-cooldown:"

func cooldownKVKey(channelID, keyID int, modelName string, scope ...string) string {
	key := cooldownKey(channelID, keyID, modelName, scope...)
	if len(scope) > 0 && scope[0] != "" {
		return cooldownScopedKVKeyPrefix + strings.TrimPrefix(key, cooldownScopeKeyPrefix)
	}
	return cooldownKVKeyPrefix + key
}

// getRatelimitCooldown 读取 key 错误冷却配置（秒），与 relay.getRatelimitCooldown 一致。
// 0 表示关闭冷却。默认 300s（见 model.SettingKeyRatelimitCooldown）。
func getRatelimitCooldown() time.Duration {
	v, err := setting.GetInt(model.SettingKeyRatelimitCooldown)
	if err != nil || v < 0 {
		return 300 * time.Second
	}
	return time.Duration(v) * time.Second
}

func getAuthErrorCooldown() time.Duration {
	v, err := setting.GetInt(model.SettingKeyAuthErrorCooldown)
	if err != nil || v < 0 {
		return 300 * time.Second
	}
	return time.Duration(v) * time.Second
}

func getServerErrorCooldown() time.Duration {
	v, err := setting.GetInt(model.SettingKeyServerErrorCooldown)
	if err != nil || v < 0 {
		return 30 * time.Second
	}
	return time.Duration(v) * time.Second
}

// channelKeyCooldownOverrides 渠道级 Key 冷却覆盖（阶段3，0 = 跟随全局）。
// 通过渠道缓存读取（缓存优先，未命中才落库），不做每请求直查数据库。
// 渠道不存在/读取失败时返回全 0（= 全部跟随全局），行为不变。
func channelKeyCooldownOverrides(channelID int) (ratelimitSec, authErrorSec, serverErrorSec int) {
	channel, err := ch.Get(channelID, context.Background())
	if err != nil || channel == nil {
		return 0, 0, 0
	}
	return channel.KeyCooldownRatelimit, channel.KeyCooldownAuthError, channel.KeyCooldownServerError
}

// overrideOrGlobalSeconds 渠道覆盖值（秒）>0 时优先，否则回退全局获取器。
func overrideOrGlobalSeconds(overrideSec int, globalFallback func() time.Duration) time.Duration {
	if overrideSec > 0 {
		return time.Duration(overrideSec) * time.Second
	}
	return globalFallback()
}

// keyCooldownDuration keeps credential errors, rate limits and upstream
// failures independent. The legacy ratelimit_cooldown setting now applies to
// 429 only; otherwise reducing it to improve rate-limit recovery would also
// release invalid credentials and make their errors repeat.
func keyCooldownDuration(statusCode int, retryAfter time.Duration) time.Duration {
	return keyCooldownDurationForChannel(0, statusCode, retryAfter)
}

// keyCooldownDurationForChannel 是 keyCooldownDuration 的渠道感知变体（阶段3）。
// channelID 为 0（或渠道不存在）时与全局版本行为一致。Retry-After 仍取较大值：
// 渠道覆盖只能收紧/放宽本渠道的上游约定时长，不能越过上游显式要求。
func keyCooldownDurationForChannel(channelID, statusCode int, retryAfter time.Duration) time.Duration {
	ratelimitOverride, authOverride, serverOverride := channelKeyCooldownOverrides(channelID)
	var cooldown time.Duration
	switch {
	case statusCode == 429:
		cooldown = overrideOrGlobalSeconds(ratelimitOverride, getRatelimitCooldown)
	case statusCode == 401 || statusCode == 403:
		cooldown = overrideOrGlobalSeconds(authOverride, getAuthErrorCooldown)
	case statusCode == 408 || statusCode >= 500:
		cooldown = overrideOrGlobalSeconds(serverOverride, getServerErrorCooldown)
	default:
		return 0
	}
	if retryAfter > cooldown {
		cooldown = retryAfter
	}
	return cooldown
}

// IsKeyOnCooldown 检查某个 (channelID, keyID, modelName) 是否处于冷却中。
// 空 scope 保持旧的 (channelID, keyID, modelName) 存储键。
// 冷却时长来自 SettingKeyRatelimitCooldown（默认 300s）。
// modelName 为空时直接放行——后台任务（拉模型/探测）不携带模型语义，不应被冷却。
func IsKeyOnCooldown(channelID, keyID int, modelName string) bool {
	return IsKeyOnCooldownScoped(channelID, keyID, modelName, "")
}

// IsKeyOnCooldownScoped checks one endpoint scope without changing the legacy
// three-argument KeyCooldownFunc contract used by internal/model.
func IsKeyOnCooldownScoped(channelID, keyID int, modelName, scope string) bool {
	if strings.TrimSpace(modelName) == "" {
		return false
	}
	blocked, _ := cooldownStatus(channelID, keyID, modelName, scope)
	return blocked
}

// RecordKeyCooldown 记录某 (channelID, keyID, modelName) 的冷却。
// 保留此签名供后台/测试调用；需要尊重 Retry-After 时使用
// RecordKeyCooldownWithRetryAfter。scope 为空时写入旧的兼容键。
func RecordKeyCooldown(channelID, keyID int, modelName string, statusCode int, scope ...string) {
	RecordKeyCooldownWithRetryAfter(channelID, keyID, modelName, statusCode, 0, scope...)
}

// RecordKeyCooldownWithRetryAfter records only status classes that represent a
// reusable credential/upstream failure. 400/404 and other request-specific
// errors do not quarantine a key. scope 为空时写入旧的兼容键。
func RecordKeyCooldownWithRetryAfter(channelID, keyID int, modelName string, statusCode int, retryAfter time.Duration, scope ...string) {
	if strings.TrimSpace(modelName) == "" || keyID == 0 {
		return
	}
	cooldown := keyCooldownDurationForChannel(channelID, statusCode, retryAfter)
	if cooldown <= 0 {
		return
	}
	storeCooldown(channelID, keyID, modelName, statusCode, time.Now().Add(cooldown), scope...)
}

// ClearKeyCooldown 清除指定 (channelID, keyID, modelName, scope) 的冷却。
// 用于「429 渠道内延时重试」：等待间隔到期后允许再次选中同一 Key。
func ClearKeyCooldown(channelID, keyID int, modelName string, scope ...string) {
	if keyID == 0 || strings.TrimSpace(modelName) == "" {
		return
	}
	if store.Enabled() {
		_ = store.GetKV().Del(context.Background(), cooldownKVKey(channelID, keyID, modelName, scope...))
		_ = store.GetKV().Del(context.Background(), recoveryKVKey(channelID, keyID, modelName, scope...))
	}
	globalKeyCooldown.Delete(cooldownKey(channelID, keyID, modelName, scope...))
}

// SelectKeyForCooldownScopes mirrors channel key selection while treating a key
// as eligible when any configured endpoint scope is ready. Empty scopes use the
// legacy model-level cooldown key.
func SelectKeyForCooldownScopes(c *model.Channel, excludeKeyIDs []int, modelName string, ratelimitCooldownSec int, scopes ...string) model.ChannelKey {
	if c == nil || len(c.Keys) == 0 {
		return model.ChannelKey{}
	}
	if !hasCooldownScope(scopes) {
		return c.GetChannelKeyExcludingWithCooldown(excludeKeyIDs, modelName, ratelimitCooldownSec)
	}

	excludeSet := make(map[int]struct{}, len(excludeKeyIDs))
	for _, id := range excludeKeyIDs {
		excludeSet[id] = struct{}{}
	}
	modelName = strings.TrimSpace(modelName)
	candidates := make([]model.ChannelKey, 0, len(c.Keys))
	for _, key := range c.Keys {
		if !key.Enabled {
			continue
		}
		if _, excluded := excludeSet[key.ID]; excluded {
			continue
		}
		matchesModel := modelName == "" || model.ModelMatches(key.SupportedModels, modelName)
		if modelName != "" && !matchesModel && !c.AutoSyncKeyModels {
			continue
		}
		if modelName != "" && keyCoolingAcrossScopes(c.ID, key.ID, modelName, scopes) {
			continue
		}
		candidates = append(candidates, key)
	}
	if c.AutoSyncKeyModels && modelName != "" {
		matched := make([]model.ChannelKey, 0, len(candidates))
		for _, key := range candidates {
			if strings.TrimSpace(key.SupportedModels) != "" && model.ModelMatches(key.SupportedModels, modelName) {
				matched = append(matched, key)
			}
		}
		if len(matched) > 0 {
			candidates = matched
		}
	}
	if len(candidates) == 0 {
		return model.ChannelKey{}
	}

	strategy := strings.TrimSpace(c.KeySelectionStrategy)
	if strategy == "" && model.GlobalKeySelectionStrategyFunc != nil {
		strategy = strings.TrimSpace(model.GlobalKeySelectionStrategyFunc())
	}
	switch strategy {
	case "priority":
		best := candidates[0]
		for _, candidate := range candidates[1:] {
			if candidate.Priority > best.Priority || (candidate.Priority == best.Priority && candidate.TotalCost < best.TotalCost) {
				best = candidate
			}
		}
		return best
	case "availability":
		if model.KeyAvailabilityScoreFunc != nil && modelName != "" {
			best := model.ChannelKey{}
			bestScore := 0.0
			found := false
			for _, candidate := range candidates {
				score := model.KeyAvailabilityScoreFunc(c.ID, candidate.ID, modelName)
				if score > 0 && (!found || score > bestScore) {
					best, bestScore, found = candidate, score, true
				}
			}
			if found {
				return best
			}
		}
	case "speed":
		if model.KeySpeedTPSFunc != nil && modelName != "" {
			best := model.ChannelKey{}
			bestTPS := 0.0
			found := false
			for _, candidate := range candidates {
				tps := model.KeySpeedTPSFunc(c.ID, candidate.ID, modelName)
				if tps > 0 && (!found || tps > bestTPS) {
					best, bestTPS, found = candidate, tps, true
				}
			}
			if found {
				return best
			}
		}
	}
	best := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.TotalCost < best.TotalCost {
			best = candidate
		}
	}
	return best
}

func hasCooldownScope(scopes []string) bool {
	for _, scope := range scopes {
		if scope != "" {
			return true
		}
	}
	return false
}

func keyCoolingAcrossScopes(channelID, keyID int, modelName string, scopes []string) bool {
	for _, scope := range scopes {
		channelCooling, _ := IsChannelRateLimited(channelID, modelName, scope)
		if !channelCooling && !IsKeyOnCooldownScoped(channelID, keyID, modelName, scope) {
			return false
		}
	}
	return true
}

// PurgeExpiredKeyCooldowns 清理所有已过期的冷却条目，防止 map 无界增长。
// 由 relay log flush 定时任务周期性调用，与 PurgeFailureHintCache 同点清理。
// Redis 模式下 TTL 自动过期，此处为 no-op。
func PurgeExpiredKeyCooldowns() int {
	if store.Enabled() {
		return 0
	}
	now := time.Now()
	removed := 0
	globalKeyCooldown.Range(func(key, value any) bool {
		entry, ok := value.(*keyCooldownEntry)
		if !ok {
			globalKeyCooldown.Delete(key)
			removed++
			return true
		}
		if now.After(entry.expiresAt.Add(cooldownRecoveryRetention)) {
			globalKeyCooldown.Delete(key)
			removed++
		}
		return true
	})
	return removed
}

// RemoveChannelKeyCooldowns 删除指定渠道的所有冷却条目。
// 在渠道被删除时调用，注册于 OnChannelDeletedHooks，防止 globalKeyCooldown 无限增长。
// Redis 模式下按前缀删除（octopus:cooldown:{channelID}:*）。
func RemoveChannelKeyCooldowns(channelID int) {
	if store.Enabled() {
		// 按前缀删除：octopus:cooldown:{channelID}:*
		_ = store.GetKV().DelByPrefix(context.Background(),
			fmt.Sprintf("%s%d:", cooldownKVKeyPrefix, channelID))
		_ = store.GetKV().DelByPrefix(context.Background(), fmt.Sprintf("recovery:%s%d:", cooldownKVKeyPrefix, channelID))
		_ = store.GetKV().DelByPrefix(context.Background(), fmt.Sprintf("%s%d:", cooldownScopedKVKeyPrefix, channelID))
		_ = store.GetKV().DelByPrefix(context.Background(), fmt.Sprintf("recovery:%s%d:", cooldownScopedKVKeyPrefix, channelID))
		return
	}
	prefix := buildKeyPrefix(channelID)
	globalKeyCooldown.Range(func(key, _ any) bool {
		if k, ok := key.(string); ok && (strings.HasPrefix(k, prefix) || strings.HasPrefix(k, cooldownScopeKeyPrefix+prefix)) {
			globalKeyCooldown.Delete(key)
		}
		return true
	})
}

// RemoveKeyCooldowns 删除指定 key 的所有冷却条目（跨模型）。
// 供 key 禁用/删除时可选调用。key 形如 "channelID:keyID:modelName"，
// 按 ":keyID:" 子串定位（channelID 段不含冒号，故该子串唯一匹配该 keyID）。
// Redis 模式下用 SCAN + 子串匹配删除（前缀无法表达 ":keyID:"）。
func RemoveKeyCooldowns(keyID int) {
	if keyID == 0 {
		return
	}
	needle := buildKeyNeedle(keyID)
	scopedNeedle := fmt.Sprintf(":key=%d:", keyID)
	if store.Enabled() {
		// 在 cooldown 命名空间下按子串删除（KVStore.DelBySubstring 内部 SCAN + 客户端过滤）。
		_ = store.GetKV().DelBySubstring(context.Background(), cooldownKVKeyPrefix, needle)
		_ = store.GetKV().DelBySubstring(context.Background(), "recovery:"+cooldownKVKeyPrefix, needle)
		_ = store.GetKV().DelBySubstring(context.Background(), cooldownScopedKVKeyPrefix, scopedNeedle)
		_ = store.GetKV().DelBySubstring(context.Background(), "recovery:"+cooldownScopedKVKeyPrefix, scopedNeedle)
		return
	}
	globalKeyCooldown.Range(func(key, _ any) bool {
		k, ok := key.(string)
		if !ok {
			return true
		}
		match := strings.Contains(k, needle)
		if strings.HasPrefix(k, cooldownScopeKeyPrefix) {
			match = strings.Contains(k, scopedNeedle)
		}
		if match {
			globalKeyCooldown.Delete(key)
		}
		return true
	})
}
