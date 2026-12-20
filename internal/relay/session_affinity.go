package relay

import (
	"strings"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	transformerModel "github.com/lingyuins/octopus/internal/transformer/model"
)

// promptCacheKeyOf 提取客户端请求里的缓存亲和键（OpenAI prompt_cache_key 等，v2.9.0）。
//
// 会话粘性据此从「Key × 模型」细化到「Key × 模型 × 缓存键」：同一段前缀会被反复
// 复用时，只有稳定落在同一渠道才能保住上游前缀缓存、避免跨账号重放历史
// （GPT-Load rc.18 / Codex-Proxy-RS #443 的外部实证）。字段缺失或空白时返回空串，
// 调用方可使用 ConversationID 作为稳定会话标识。
func promptCacheKeyOf(req *transformerModel.InternalLLMRequest) string {
	if req == nil || req.PromptCacheKey == nil {
		return ""
	}
	return strings.TrimSpace(*req.PromptCacheKey)
}

// selectRelayCandidateKey applies the saved key preference through the normal
// enabled/model/cooldown filters. The relay loop still checks failure hints and
// circuit breakers for the returned key before forwarding.
func selectRelayCandidateKey(channel *dbmodel.Channel, iter *balancer.Iterator, failedKeyIDs []int, modelName string, ratelimitCooldown int) dbmodel.ChannelKey {
	if channel == nil {
		return dbmodel.ChannelKey{}
	}
	normalKey := channel.GetChannelKeyExcludingWithCooldown(failedKeyIDs, modelName, ratelimitCooldown)
	preferredID := iter.StickyKeyID()
	if preferredID == 0 || normalKey.ID == preferredID {
		return normalKey
	}

	excluded := make([]int, 0, len(failedKeyIDs)+len(channel.Keys))
	excluded = append(excluded, failedKeyIDs...)
	for _, key := range channel.Keys {
		if key.ID != preferredID {
			excluded = append(excluded, key.ID)
		}
	}
	preferredKey := channel.GetChannelKeyExcludingWithCooldown(excluded, modelName, ratelimitCooldown)
	if preferredKey.ChannelKey == "" {
		return normalKey
	}

	// An auto-synced directory permits unknown keys only when no eligible key
	// explicitly lists the model. Keep that preference across the full key set.
	modelName = strings.TrimSpace(modelName)
	if channel.AutoSyncKeyModels && modelName != "" {
		normalMatches := strings.TrimSpace(normalKey.SupportedModels) != "" && dbmodel.ModelMatches(normalKey.SupportedModels, modelName)
		preferredMatches := strings.TrimSpace(preferredKey.SupportedModels) != "" && dbmodel.ModelMatches(preferredKey.SupportedModels, modelName)
		if normalMatches && !preferredMatches {
			return normalKey
		}
	}
	return preferredKey
}
