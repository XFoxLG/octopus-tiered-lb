package channel

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lingyuins/octopus/internal/db"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/ratelimitstore"
	"github.com/lingyuins/octopus/internal/store"
	"github.com/lingyuins/octopus/internal/utils/cache"
	"github.com/lingyuins/octopus/internal/utils/crypto"
	"github.com/lingyuins/octopus/internal/utils/xstrings"
	"gorm.io/gorm/clause"
)

var chCache = cache.New[int, model.Channel](16)
var keyCache = cache.New[int, model.ChannelKey](16)
var keyCacheNeedUpdate = make(map[int]struct{})
var keyCacheNeedUpdateLock sync.Mutex
var runtimeUpdateLock sync.Mutex

// OnDeleted is injected by op to clean up dependent caches and runtime state
// (group items cache, stats, balancer hooks) after a channel deletion commits.
var OnDeleted func(channelID int)

// GetCache returns the internal channel cache (for backward compatibility).
func GetCache() cache.Cache[int, model.Channel] { return chCache }

// GetKeyCache returns the internal channel key cache (for backward compatibility).
func GetKeyCache() cache.Cache[int, model.ChannelKey] { return keyCache }

// GetKeyCacheNeedUpdate returns the key cache dirty set (for backward compatibility).
func GetKeyCacheNeedUpdate() (map[int]struct{}, *sync.Mutex) {
	return keyCacheNeedUpdate, &keyCacheNeedUpdateLock
}

// GetRuntimeUpdateLock returns the runtime update mutex (for backward compatibility).
func GetRuntimeUpdateLock() *sync.Mutex { return &runtimeUpdateLock }

func List(ctx context.Context) ([]model.Channel, error) {
	channels := make([]model.Channel, 0, chCache.Len())
	for _, ch := range chCache.GetAll() {
		channels = append(channels, ch)
	}
	return channels, nil
}

// GetByName 按渠道名精确查找已启用的渠道（指定渠道路由用）。
// 名称比较严格区分大小写且不 trim，与 XyzenSun direct-channel ADR 一致。
func GetByName(name string) (*model.Channel, error) {
	for _, cached := range chCache.GetAll() {
		if cached.Name == name {
			channel := cached
			return &channel, nil
		}
	}
	return nil, fmt.Errorf("channel not found")
}

// encryptChannelKeysForDB 将渠道 Key 加密（enc: 前缀）以便落库。
// 调用方负责保证加密后不把密文写回运行时缓存；落库完成后应恢复明文。
// validateStatusCodesCSV 校验逗号分隔的 HTTP 状态码列表(100-599)。
// 空串合法(= 该项未配置);任一非法片段即报错,避免脏值落库后在运行时被静默丢弃,
// 造成「设置了但不生效」的困惑。
func validateStatusCodesCSV(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		code, err := strconv.Atoi(part)
		if err != nil {
			return fmt.Errorf("invalid status code %q", part)
		}
		if code < 100 || code > 599 {
			return fmt.Errorf("status code %d out of range (100-599)", code)
		}
	}
	return nil
}

func encryptChannelKeysForDB(keys []model.ChannelKey) error {
	for i := range keys {
		if keys[i].ChannelKey == "" {
			continue
		}
		enc, err := crypto.Encrypt(keys[i].ChannelKey)
		if err != nil {
			return fmt.Errorf("encrypt channel key %d: %w", keys[i].ID, err)
		}
		keys[i].ChannelKey = enc
	}
	return nil
}

// decryptChannelKeysInPlace 将渠道 Key 解密回明文（无 enc: 前缀的存量明文原样
// 保留）。用于落库完成后恢复内存对象与运行时缓存。
func decryptChannelKeysInPlace(keys []model.ChannelKey) {
	for i := range keys {
		if keys[i].ChannelKey == "" {
			continue
		}
		if plain, err := crypto.Decrypt(keys[i].ChannelKey); err == nil {
			keys[i].ChannelKey = plain
		}
	}
}

func Create(ch *model.Channel, ctx context.Context) error {
	if ch != nil {
		if err := ch.ConnectionConfig.Validate(); err != nil {
			return err
		}
		if ch.RelayLogRawSSEUntil < 0 {
			return fmt.Errorf("relay log raw SSE expiry must be greater than or equal to 0")
		}
		if ch.MaxConcurrency < 0 || ch.RPMLimit < 0 {
			return fmt.Errorf("max concurrency and rpm limit must be greater than or equal to 0")
		}
		if err := ch.RequestRewrite.Validate(ch.RequestRewriteType()); err != nil {
			return err
		}
		errorPresentationMode, err := model.NormalizeChannelErrorPresentationMode(ch.ErrorPresentationMode)
		if err != nil {
			return err
		}
		ch.ErrorPresentationMode = errorPresentationMode
		normalizedOverride, err := model.NormalizeOutboundFormatOverride(ch.OutboundFormatOverride)
		if err != nil {
			return err
		}
		ch.OutboundFormatOverride = normalizedOverride
		if err := normalizeChannelProtocolFields(ch); err != nil {
			return err
		}
		if err := normalizeChannelProxyFields(ch); err != nil {
			return err
		}
		if ch.GroupID == 0 {
			defaultGroupID, err := GroupDefaultID(ctx)
			if err != nil {
				return err
			}
			ch.GroupID = defaultGroupID
		} else if _, err := GroupGet(ch.GroupID, ctx); err != nil {
			return err
		}
		// 渠道 Key 加密落库；落库后（含失败路径）恢复明文，保证缓存与
		// 调用方拿到的对象始终是明文。
		if err := encryptChannelKeysForDB(ch.Keys); err != nil {
			return err
		}
		defer decryptChannelKeysInPlace(ch.Keys)
	}
	if err := db.GetDB().WithContext(ctx).Create(ch).Error; err != nil {
		return err
	}
	runtimeUpdateLock.Lock()
	defer runtimeUpdateLock.Unlock()
	chCache.Set(ch.ID, *ch)
	for _, k := range ch.Keys {
		if k.ID != 0 {
			keyCache.Set(k.ID, k)
		}
	}
	return nil
}

// normalizeChannelProxyFields 把 ProxyMode / ProxyConfigID / 旧 Proxy+ChannelProxy
// 统一成可持久化的一致状态：
// - ProxyMode 为空时从旧字段推导
// - pool 模式必须带 ProxyConfigID 或 ChannelProxy
// normalizeChannelProtocolFields 校验并规范化渠道级协议、超时与缓冲策略字段。
// 非法值直接报错而不是静默丢弃：静默丢弃会让用户在界面看到"设置了"、
// 实际运行时却不生效（历史上渠道 override 就有过这类困惑）。
func normalizeChannelProtocolFields(ch *model.Channel) error {
	if ch == nil {
		return nil
	}
	normalizedProtocols, err := model.NormalizeUpstreamProtocols(ch.UpstreamProtocols)
	if err != nil {
		return err
	}
	ch.UpstreamProtocols = normalizedProtocols

	for _, item := range []struct {
		name  string
		value int
	}{
		{"first_token_time_out", ch.FirstTokenTimeOut},
		{"attempt_time_out", ch.AttemptTimeOut},
		{"stream_idle_timeout", ch.StreamIdleTimeout},
	} {
		if item.value < -1 {
			return fmt.Errorf("%s must be 0 (follow group), -1 (disabled), or a positive number of seconds", item.name)
		}
	}

	normalizedStrategy, err := normalizeReasoningBufferStrategy(ch.ReasoningBufferStrategy)
	if err != nil {
		return err
	}
	ch.ReasoningBufferStrategy = normalizedStrategy
	return nil
}

// normalizeReasoningBufferStrategy 校验渠道级推理缓冲策略：空串 = 跟随分组，
// buffer / immediate = 显式指定，其它值报错。
func normalizeReasoningBufferStrategy(value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch normalized {
	case "", "buffer", "immediate":
		return normalized, nil
	default:
		return "", fmt.Errorf("unsupported reasoning buffer strategy: %s (allowed: buffer, immediate)", value)
	}
}

// - 非 pool 模式清空 ProxyConfigID
// - Proxy 布尔值与 ProxyMode 同步
func normalizeChannelProxyFields(ch *model.Channel) error {
	if ch == nil {
		return nil
	}

	customProxy := ""
	if ch.ChannelProxy != nil {
		customProxy = strings.TrimSpace(*ch.ChannelProxy)
		if customProxy == "" {
			ch.ChannelProxy = nil
		} else {
			ch.ChannelProxy = &customProxy
		}
	}

	mode := ch.ProxyMode
	if strings.TrimSpace(string(mode)) == "" {
		mode, ch.ProxyConfigID = deriveProxyModeFromLegacy(ch.Proxy, ch.ChannelProxy)
	}
	if err := mode.Validate(false); err != nil {
		return err
	}

	switch mode {
	case model.ProxyUsageModeDirect:
		ch.ProxyMode = model.ProxyUsageModeDirect
		ch.ProxyConfigID = nil
		ch.Proxy = false
		// direct 模式下运行时不会使用 ChannelProxy，但仍允许 UI 暂存自定义地址。
	case model.ProxyUsageModeSystem:
		ch.ProxyMode = model.ProxyUsageModeSystem
		ch.ProxyConfigID = nil
		ch.Proxy = true
	case model.ProxyUsageModePool:
		ch.ProxyMode = model.ProxyUsageModePool
		ch.Proxy = true
		if ch.ProxyConfigID != nil && *ch.ProxyConfigID <= 0 {
			ch.ProxyConfigID = nil
		}
		// 投影渠道/代理池：必须有 config id；旧自定义 URL 可无 config id
		if (ch.ProxyConfigID == nil || *ch.ProxyConfigID <= 0) && customProxy == "" {
			return fmt.Errorf("proxy config id is required when proxy mode is pool")
		}
	default:
		return fmt.Errorf("unsupported proxy mode: %s", mode)
	}
	return nil
}

func deriveProxyModeFromLegacy(proxy bool, channelProxy *string) (model.ProxyUsageMode, *int) {
	if !proxy {
		return model.ProxyUsageModeDirect, nil
	}
	if channelProxy != nil && strings.TrimSpace(*channelProxy) != "" {
		// 旧自定义代理 URL：没有 proxy_config_id，运行时直接使用 ChannelProxy
		return model.ProxyUsageModePool, nil
	}
	return model.ProxyUsageModeSystem, nil
}

func KeyUpdate(key model.ChannelKey) error {
	if key.ID == 0 || key.ChannelID == 0 {
		return fmt.Errorf("invalid channel key")
	}
	runtimeUpdateLock.Lock()
	defer runtimeUpdateLock.Unlock()

	ch, ok := chCache.Get(key.ChannelID)
	if !ok {
		return fmt.Errorf("channel not found")
	}
	if len(ch.Keys) > 0 {
		keys := make([]model.ChannelKey, len(ch.Keys))
		copy(keys, ch.Keys)
		for i := range keys {
			if keys[i].ID == key.ID {
				keys[i] = key
				break
			}
		}
		ch.Keys = keys
	}
	chCache.Set(key.ChannelID, ch)
	keyCache.Set(key.ID, key)
	keyCacheNeedUpdateLock.Lock()
	keyCacheNeedUpdate[key.ID] = struct{}{}
	keyCacheNeedUpdateLock.Unlock()
	return nil
}

func BaseUrlUpdate(channelID int, baseUrl []model.BaseUrl) error {
	runtimeUpdateLock.Lock()
	defer runtimeUpdateLock.Unlock()

	ch, ok := chCache.Get(channelID)
	if !ok {
		return fmt.Errorf("channel not found")
	}
	if baseUrl == nil {
		ch.BaseUrls = nil
	} else {
		cp := make([]model.BaseUrl, len(baseUrl))
		copy(cp, baseUrl)
		ch.BaseUrls = cp
	}
	chCache.Set(channelID, ch)

	// Redis 后端：同步探测延迟到 ChannelDelayStore，重启后保留（issue #123）。
	// 内存模式下 ChannelDelayStore 为 no-op，行为与旧版一致（重启丢失探测结果）。
	if store.Enabled() && len(ch.BaseUrls) > 0 {
		ds := store.GetChannelDelay()
		for _, bu := range ch.BaseUrls {
			_ = ds.SetDelay(context.Background(), channelID, bu.URL, bu.Delay)
		}
	}
	return nil
}

func KeySaveDB(ctx context.Context) error {
	keyCacheNeedUpdateLock.Lock()
	keyIDs := make([]int, 0, len(keyCacheNeedUpdate))
	for id := range keyCacheNeedUpdate {
		keyIDs = append(keyIDs, id)
	}
	for id := range keyCacheNeedUpdate {
		delete(keyCacheNeedUpdate, id)
	}
	keyCacheNeedUpdateLock.Unlock()

	if len(keyIDs) == 0 {
		return nil
	}

	keys := make([]model.ChannelKey, 0, len(keyIDs))
	for _, id := range keyIDs {
		k, ok := keyCache.Get(id)
		if !ok {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil
	}

	// 渠道 Key 加密落库（缓存中保持明文，仅加密本地的副本）。
	if err := encryptChannelKeysForDB(keys); err != nil {
		// 与写库失败一致：把脏 ID 重新入队，等待下次重试。
		keyCacheNeedUpdateLock.Lock()
		for _, id := range keyIDs {
			keyCacheNeedUpdate[id] = struct{}{}
		}
		keyCacheNeedUpdateLock.Unlock()
		return err
	}

	if err := db.GetDB().WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"channel_id",
			"enabled",
			"channel_key",
			"status_code",
			"last_use_time_stamp",
			"total_cost",
			"priority",
			"remark",
		}),
	}).Create(&keys).Error; err != nil {
		keyCacheNeedUpdateLock.Lock()
		for _, id := range keyIDs {
			keyCacheNeedUpdate[id] = struct{}{}
		}
		keyCacheNeedUpdateLock.Unlock()
		return err
	}
	return nil
}

func Update(req *model.ChannelUpdateRequest, ctx context.Context) (*model.Channel, error) {
	current, ok := chCache.Get(req.ID)
	if !ok {
		return nil, fmt.Errorf("channel not found")
	}
	staleScope := capabilityStaleScopeForUpdate(&current, req)
	if (current.ConnectionConfig != nil || req.ConnectionConfig != nil) && (req.Type != nil || req.BaseUrls != nil || req.UpstreamProtocols != nil || req.OutboundFormatOverride != nil) {
		return nil, fmt.Errorf("connection_config_conflict: update endpoints instead of legacy connection fields")
	}
	if err := req.ConnectionConfig.Validate(); err != nil {
		return nil, err
	}

	effectiveType := current.Type
	if req.Type != nil {
		effectiveType = *req.Type
	}
	connectionChannel := current
	if req.ConnectionConfig != nil {
		connectionChannel.ConnectionConfig = req.ConnectionConfig
	}
	if connectionChannel.ConnectionConfig != nil {
		effectiveType = connectionChannel.RequestRewriteType()
	}

	effectiveRewrite := current.RequestRewrite
	if req.RequestRewrite != nil {
		effectiveRewrite = req.RequestRewrite
	}
	if err := effectiveRewrite.Validate(effectiveType); err != nil {
		return nil, err
	}

	groupID := 0
	if req.GroupID != nil {
		groupID = *req.GroupID
		if groupID == 0 {
			defaultGroupID, err := GroupDefaultID(ctx)
			if err != nil {
				return nil, err
			}
			groupID = defaultGroupID
		} else if _, err := GroupGet(groupID, ctx); err != nil {
			return nil, err
		}
	}

	tx := db.GetDB().WithContext(ctx).Begin()
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	var selectFields []string
	updates := model.Channel{ID: req.ID}
	if req.ConnectionConfig != nil {
		selectFields = append(selectFields, "connection_config")
		updates.ConnectionConfig = req.ConnectionConfig
	}

	if req.Name != nil {
		selectFields = append(selectFields, "name")
		updates.Name = *req.Name
	}
	if req.GroupID != nil {
		selectFields = append(selectFields, "group_id")
		updates.GroupID = groupID
	}
	if req.Type != nil {
		selectFields = append(selectFields, "type")
		updates.Type = *req.Type
	}
	if req.Enabled != nil {
		selectFields = append(selectFields, "enabled")
		updates.Enabled = *req.Enabled
	}
	if req.BaseUrls != nil {
		selectFields = append(selectFields, "base_urls")
		updates.BaseUrls = *req.BaseUrls
	}
	if req.Model != nil {
		selectFields = append(selectFields, "model")
		updates.Model = *req.Model
	}
	if req.CustomModel != nil {
		selectFields = append(selectFields, "custom_model")
		updates.CustomModel = *req.CustomModel
	}
	if req.ProxyMode != nil || req.ProxyConfigID != nil || req.Proxy != nil || req.ChannelProxy != nil {
		mode := current.ProxyMode
		configID := current.ProxyConfigID
		legacyProxy := current.Proxy
		legacyChannelProxy := current.ChannelProxy

		if req.ProxyMode != nil {
			mode = *req.ProxyMode
		}
		if req.ProxyConfigID != nil {
			configID = req.ProxyConfigID
		}
		if req.Proxy != nil {
			legacyProxy = *req.Proxy
		}
		if req.ChannelProxy != nil {
			legacyChannelProxy = req.ChannelProxy
		}

		// 仅传旧字段时，从 legacy 推导新模式。
		// issue #195：旧字段（proxy 开关 / channel_proxy 文本）表达不了代理池绑定，
		// 已绑定代理池的渠道若被 legacy-only 请求推导覆盖，proxy_config_id 会被静默清成
		// NULL 落库。此处保留原有 pool 绑定，解绑必须显式传 proxy_mode。
		if req.ProxyMode == nil && (req.Proxy != nil || req.ChannelProxy != nil) {
			if current.ProxyMode == model.ProxyUsageModePool && current.ProxyConfigID != nil {
				mode, configID = current.ProxyMode, current.ProxyConfigID
			} else {
				mode, configID = deriveProxyModeFromLegacy(legacyProxy, legacyChannelProxy)
			}
		}

		tmp := model.Channel{
			ProxyMode:     mode,
			ProxyConfigID: configID,
			Proxy:         legacyProxy,
			ChannelProxy:  legacyChannelProxy,
		}
		if err := normalizeChannelProxyFields(&tmp); err != nil {
			tx.Rollback()
			return nil, err
		}

		selectFields = append(selectFields, "proxy_mode", "proxy_config_id", "proxy", "channel_proxy")
		updates.ProxyMode = tmp.ProxyMode
		updates.ProxyConfigID = tmp.ProxyConfigID
		updates.Proxy = tmp.Proxy
		updates.ChannelProxy = tmp.ChannelProxy
	}
	if req.AutoSync != nil {
		selectFields = append(selectFields, "auto_sync")
		updates.AutoSync = *req.AutoSync
	}
	if req.AnthropicAutoCachingEnabled != nil {
		selectFields = append(selectFields, "anthropic_auto_caching_enabled")
		updates.AnthropicAutoCachingEnabled = *req.AnthropicAutoCachingEnabled
	}
	if req.AutoSyncKeyModels != nil {
		selectFields = append(selectFields, "auto_sync_key_models")
		updates.AutoSyncKeyModels = *req.AutoSyncKeyModels
	}
	if req.SkipModelTest != nil {
		selectFields = append(selectFields, "skip_model_test")
		updates.SkipModelTest = *req.SkipModelTest
	}
	if req.Disposable != nil {
		selectFields = append(selectFields, "disposable")
		updates.Disposable = *req.Disposable
	}
	if req.ExpireAt != nil {
		selectFields = append(selectFields, "expire_at")
		updates.ExpireAt = req.ExpireAt
	}
	if req.KeySelectionStrategy != nil {
		selectFields = append(selectFields, "key_selection_strategy")
		updates.KeySelectionStrategy = *req.KeySelectionStrategy
	}
	if req.AutoGroup != nil {
		selectFields = append(selectFields, "auto_group")
		updates.AutoGroup = *req.AutoGroup
	}
	if req.CustomHeader != nil {
		selectFields = append(selectFields, "custom_header")
		updates.CustomHeader = *req.CustomHeader
	}
	if req.ParamOverride != nil {
		selectFields = append(selectFields, "param_override")
		updates.ParamOverride = req.ParamOverride
	}
	if req.OutboundFormatOverride != nil {
		normalizedOverride, err := model.NormalizeOutboundFormatOverride(*req.OutboundFormatOverride)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		selectFields = append(selectFields, "outbound_format_override")
		updates.OutboundFormatOverride = normalizedOverride
	}
	if req.UpstreamProtocols != nil {
		normalizedProtocols, err := model.NormalizeUpstreamProtocols(*req.UpstreamProtocols)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		selectFields = append(selectFields, "upstream_protocols")
		// nil（未声明）与空切片在 GORM 的 serializer:json 下写法不同：
		// 显式置空必须写入空值，避免"想清除协议声明"时被当成未修改。
		if len(normalizedProtocols) == 0 {
			updates.UpstreamProtocols = []string{}
		} else {
			updates.UpstreamProtocols = normalizedProtocols
		}
	}
	if req.FirstTokenTimeOut != nil {
		if *req.FirstTokenTimeOut < -1 {
			tx.Rollback()
			return nil, fmt.Errorf("first token timeout must be 0 (follow group), -1 (disabled), or a positive number of seconds")
		}
		selectFields = append(selectFields, "first_token_time_out")
		updates.FirstTokenTimeOut = *req.FirstTokenTimeOut
	}
	if req.AttemptTimeOut != nil {
		if *req.AttemptTimeOut < -1 {
			tx.Rollback()
			return nil, fmt.Errorf("attempt timeout must be 0 (follow group), -1 (disabled), or a positive number of seconds")
		}
		selectFields = append(selectFields, "attempt_time_out")
		updates.AttemptTimeOut = *req.AttemptTimeOut
	}
	if req.StreamIdleTimeout != nil {
		if *req.StreamIdleTimeout < -1 {
			tx.Rollback()
			return nil, fmt.Errorf("stream idle timeout must be 0 (follow group), -1 (disabled), or a positive number of seconds")
		}
		selectFields = append(selectFields, "stream_idle_timeout")
		updates.StreamIdleTimeout = *req.StreamIdleTimeout
	}
	if req.ReasoningBufferStrategy != nil {
		normalizedStrategy, err := normalizeReasoningBufferStrategy(*req.ReasoningBufferStrategy)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		selectFields = append(selectFields, "reasoning_buffer_strategy")
		updates.ReasoningBufferStrategy = normalizedStrategy
	}
	if req.RequestRewrite != nil {
		selectFields = append(selectFields, "request_rewrite")
		updates.RequestRewrite = req.RequestRewrite
	}
	if req.RelayLogRawSSEUntil != nil {
		if *req.RelayLogRawSSEUntil < 0 {
			tx.Rollback()
			return nil, fmt.Errorf("relay log raw SSE expiry must be greater than or equal to 0")
		}
		selectFields = append(selectFields, "relay_log_raw_sse_until")
		updates.RelayLogRawSSEUntil = *req.RelayLogRawSSEUntil
	}
	if req.MatchRegex != nil {
		selectFields = append(selectFields, "match_regex")
		updates.MatchRegex = req.MatchRegex
	}
	if req.MaxConcurrency != nil {
		if *req.MaxConcurrency < 0 {
			tx.Rollback()
			return nil, fmt.Errorf("max concurrency must be greater than or equal to 0")
		}
		selectFields = append(selectFields, "max_concurrency")
		updates.MaxConcurrency = *req.MaxConcurrency
	}
	if req.RPMLimit != nil {
		if *req.RPMLimit < 0 {
			tx.Rollback()
			return nil, fmt.Errorf("rpm limit must be greater than or equal to 0")
		}
		selectFields = append(selectFields, "rpm_limit")
		updates.RPMLimit = *req.RPMLimit
	}
	if req.RetryableStatusCodes != nil {
		normalized := strings.TrimSpace(*req.RetryableStatusCodes)
		if err := validateStatusCodesCSV(normalized); err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("retryable status codes: %w", err)
		}
		selectFields = append(selectFields, "retryable_status_codes")
		updates.RetryableStatusCodes = normalized
	}
	if req.NonRetryableStatusCodes != nil {
		normalized := strings.TrimSpace(*req.NonRetryableStatusCodes)
		if err := validateStatusCodesCSV(normalized); err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("non-retryable status codes: %w", err)
		}
		selectFields = append(selectFields, "non_retryable_status_codes")
		updates.NonRetryableStatusCodes = normalized
	}
	if req.RetryableKeywords != nil {
		normalized := strings.TrimSpace(*req.RetryableKeywords)
		if len(normalized) > 512 {
			tx.Rollback()
			return nil, fmt.Errorf("retryable keywords must be at most 512 characters")
		}
		selectFields = append(selectFields, "retryable_keywords")
		updates.RetryableKeywords = normalized
	}
	if req.ErrorMessageTemplate != nil {
		normalized := strings.TrimSpace(*req.ErrorMessageTemplate)
		if len(normalized) > 512 {
			tx.Rollback()
			return nil, fmt.Errorf("error message template must be at most 512 characters")
		}
		selectFields = append(selectFields, "error_message_template")
		updates.ErrorMessageTemplate = normalized
	}
	if req.ErrorPresentationMode != nil {
		normalizedMode, err := model.NormalizeChannelErrorPresentationMode(*req.ErrorPresentationMode)
		if err != nil {
			tx.Rollback()
			return nil, err
		}
		selectFields = append(selectFields, "error_presentation_mode")
		updates.ErrorPresentationMode = normalizedMode
	}
	if len(selectFields) > 0 {
		if err := tx.Model(&model.Channel{}).Where("id = ?", req.ID).Select(selectFields).Updates(&updates).Error; err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("failed to update channel: %w", err)
		}
	}

	if len(req.KeysToDelete) > 0 {
		if err := tx.Where("id IN ? AND channel_id = ?", req.KeysToDelete, req.ID).Delete(&model.ChannelKey{}).Error; err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("failed to delete channel keys: %w", err)
		}
	}

	if len(req.KeysToUpdate) > 0 {
		for _, ku := range req.KeysToUpdate {
			updates := map[string]interface{}{}
			if ku.Enabled != nil {
				updates["enabled"] = *ku.Enabled
			}
			if ku.ChannelKey != nil {
				enc, err := crypto.Encrypt(*ku.ChannelKey)
				if err != nil {
					tx.Rollback()
					return nil, fmt.Errorf("failed to encrypt channel key %d: %w", ku.ID, err)
				}
				updates["channel_key"] = enc
			}
			if ku.Priority != nil {
				updates["priority"] = *ku.Priority
			}
			if ku.Remark != nil {
				updates["remark"] = *ku.Remark
			}
			if ku.SupportedModels != nil {
				updates["supported_models"] = *ku.SupportedModels
			}
			if len(updates) == 0 {
				continue
			}
			if err := tx.Model(&model.ChannelKey{}).
				Where("id = ? AND channel_id = ?", ku.ID, req.ID).
				Updates(updates).Error; err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("failed to update channel key %d: %w", ku.ID, err)
			}
		}
	}

	if len(req.KeysToAdd) > 0 {
		newKeys := make([]model.ChannelKey, 0, len(req.KeysToAdd))
		for _, ka := range req.KeysToAdd {
			enc, err := crypto.Encrypt(ka.ChannelKey)
			if err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("failed to encrypt new channel key: %w", err)
			}
			newKeys = append(newKeys, model.ChannelKey{
				ChannelID:       req.ID,
				Enabled:         ka.Enabled,
				ChannelKey:      enc,
				Priority:        ka.Priority,
				Remark:          ka.Remark,
				SupportedModels: ka.SupportedModels,
			})
		}
		if err := tx.Create(&newKeys).Error; err != nil {
			tx.Rollback()
			return nil, fmt.Errorf("failed to create channel keys: %w", err)
		}
	}

	if err := markCapabilitiesStaleTx(tx, req.ID, staleScope, time.Now()); err != nil {
		tx.Rollback()
		return nil, fmt.Errorf("mark capability evidence stale: %w", err)
	}
	if err := tx.Commit().Error; err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	if err := RefreshCacheByID(req.ID, ctx); err != nil {
		return nil, err
	}

	ch, _ := chCache.Get(req.ID)
	return &ch, nil
}

// BatchUpdateGroup 批量将多个渠道移动到同一个目标分组（覆盖原有分组）。
// 逐个更新，单个失败不影响其余渠道，返回成功与失败明细。
// groupID 为 0 时解析为默认分组，非 0 时校验分组存在。
func BatchUpdateGroup(ids []int, groupID int, ctx context.Context) (*model.ChannelBatchGroupResult, error) {
	result := &model.ChannelBatchGroupResult{
		SuccessIDs:  make([]int, 0, len(ids)),
		FailedItems: make([]model.ChannelBatchGroupFailure, 0),
	}
	for _, id := range ids {
		gid := groupID
		req := &model.ChannelUpdateRequest{ID: id, GroupID: &gid}
		if _, err := Update(req, ctx); err != nil {
			result.FailedItems = append(result.FailedItems, model.ChannelBatchGroupFailure{ID: id, Message: err.Error()})
			continue
		}
		result.SuccessIDs = append(result.SuccessIDs, id)
	}
	return result, nil
}

func Enabled(id int, enabled bool, ctx context.Context) error {
	runtimeUpdateLock.Lock()
	defer runtimeUpdateLock.Unlock()

	oldCh, ok := chCache.Get(id)
	if !ok {
		return fmt.Errorf("channel not found")
	}
	if err := db.GetDB().WithContext(ctx).Model(&model.Channel{}).Where("id = ?", id).Update("enabled", enabled).Error; err != nil {
		return err
	}
	oldCh.Enabled = enabled
	chCache.Set(id, oldCh)
	return nil
}

func LLMList(ctx context.Context) ([]model.LLMChannel, error) {
	models := []model.LLMChannel{}
	seen := make(map[string]struct{})

	for _, ch := range chCache.GetAll() {
		modelNames := xstrings.SplitTrimCompact(",", ch.Model, ch.CustomModel)
		for _, modelName := range modelNames {
			if modelName == "" {
				continue
			}
			item := model.LLMChannel{
				Name:        modelName,
				Enabled:     ch.Enabled,
				ChannelID:   ch.ID,
				ChannelName: ch.Name,
			}
			key := fmt.Sprintf("%d|%s", item.ChannelID, item.Name)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			models = append(models, item)
		}
	}
	return models, nil
}

func Get(id int, ctx context.Context) (*model.Channel, error) {
	ch, ok := chCache.Get(id)
	if !ok {
		return nil, fmt.Errorf("channel not found")
	}
	return &ch, nil
}

// ensureChannelUIDPersisted repairs rows written by binaries that predate the
// column (or wrote NULL during a rollback). A conditional update keeps two
// instances from overwriting each other's identifier; the loser re-reads the
// winner's value. The cache never carries an identifier that is not in the DB.
func ensureChannelUIDPersisted(ctx context.Context, ch *model.Channel) error {
	if ch == nil {
		return fmt.Errorf("channel is nil")
	}
	if strings.TrimSpace(ch.ChannelUID) != "" {
		return nil
	}
	candidate := model.NewChannelUID()
	// channel_uid is create-only for the model, so repair it with explicit SQL.
	result := db.GetDB().WithContext(ctx).Exec(
		"UPDATE channels SET channel_uid = ? WHERE id = ? AND (channel_uid IS NULL OR channel_uid = '')",
		candidate, ch.ID,
	)
	if result.Error != nil {
		return fmt.Errorf("persist channel_uid for channel %d: %w", ch.ID, result.Error)
	}
	if result.RowsAffected == 1 {
		ch.ChannelUID = candidate
		return nil
	}
	var stored model.Channel
	if err := db.GetDB().WithContext(ctx).
		Select("id", "channel_uid").
		First(&stored, ch.ID).Error; err != nil {
		return fmt.Errorf("reload channel_uid for channel %d: %w", ch.ID, err)
	}
	if strings.TrimSpace(stored.ChannelUID) == "" {
		return fmt.Errorf("channel %d still has no channel_uid after persistence attempt", ch.ID)
	}
	ch.ChannelUID = stored.ChannelUID
	return nil
}

func RefreshCache(ctx context.Context) error {
	channels := []model.Channel{}
	if err := db.GetDB().WithContext(ctx).
		Preload("Keys").
		Preload("Stats").
		Find(&channels).Error; err != nil {
		return err
	}
	for i := range channels {
		if err := ensureChannelUIDPersisted(ctx, &channels[i]); err != nil {
			return err
		}
	}
	runtimeUpdateLock.Lock()
	defer runtimeUpdateLock.Unlock()

	chCache.Clear()
	keyCache.Clear()
	keyCacheNeedUpdateLock.Lock()
	for id := range keyCacheNeedUpdate {
		delete(keyCacheNeedUpdate, id)
	}
	keyCacheNeedUpdateLock.Unlock()

	for i := range channels {
		ch := channels[i]
		// 渠道 Key 密文（enc: 前缀）解密回明文供运行时使用；存量明文
		// 原样通过（兼容升级前的数据）。
		decryptChannelKeysInPlace(ch.Keys)
		// Redis 后端：恢复频道 base URL 延迟探测结果（重启后保留）。
		// 内存模式下 GetDelays 返回空（memoryChannelDelay 是 no-op），不影响行为。
		if store.Enabled() {
			if delays, err := store.GetChannelDelay().GetDelays(ctx, ch.ID); err == nil && len(delays) > 0 {
				for j := range ch.BaseUrls {
					if d, ok := delays[ch.BaseUrls[j].URL]; ok {
						ch.BaseUrls[j].Delay = d
					}
				}
			}
		}
		chCache.Set(ch.ID, ch)
		for _, k := range ch.Keys {
			if k.ID != 0 {
				keyCache.Set(k.ID, k)
			}
		}
	}
	return nil
}

func RefreshCacheByID(id int, ctx context.Context) error {
	runtimeUpdateLock.Lock()
	defer runtimeUpdateLock.Unlock()

	var ch model.Channel
	if err := db.GetDB().WithContext(ctx).
		Preload("Keys").
		Preload("Stats").
		First(&ch, id).Error; err != nil {
		return err
	}
	if err := ensureChannelUIDPersisted(ctx, &ch); err != nil {
		return err
	}
	// 渠道 Key 解密回明文供运行时使用（存量明文原样通过）。
	decryptChannelKeysInPlace(ch.Keys)
	// Keep the existing channel and keys usable if the database read fails.
	if old, ok := chCache.Get(id); ok {
		for _, k := range old.Keys {
			if k.ID != 0 {
				keyCache.Del(k.ID)
			}
		}
	}
	chCache.Set(ch.ID, ch)
	for _, k := range ch.Keys {
		if k.ID != 0 {
			keyCache.Set(k.ID, k)
		}
	}
	return nil
}

// Delete performs channel DB deletion transaction (without stats/group cache cleanup).
func Delete(id int, ctx context.Context) error {
	ch, ok := chCache.Get(id)
	if !ok {
		return fmt.Errorf("channel not found")
	}

	tx := db.GetDB().WithContext(ctx).Begin()
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	if err := tx.Model(&model.GroupItem{}).
		Where("channel_id = ?", id).
		Delete(&model.GroupItem{}).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("failed to delete group items: %w", err)
	}

	if err := tx.Where("channel_id = ?", id).Delete(&model.ChannelKey{}).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("failed to delete channel keys: %w", err)
	}

	if err := tx.Where("channel_id = ?", id).Delete(&model.StatsChannel{}).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("failed to delete channel stats: %w", err)
	}

	if err := tx.Delete(&model.Channel{}, id).Error; err != nil {
		tx.Rollback()
		return fmt.Errorf("failed to delete channel: %w", err)
	}

	if err := tx.Commit().Error; err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	runtimeUpdateLock.Lock()
	chCache.Del(id)
	for _, k := range ch.Keys {
		if k.ID != 0 {
			keyCache.Del(k.ID)
		}
	}
	runtimeUpdateLock.Unlock()

	// 渠道级容量配额清理（阶段1）：删除并发计数器与 RPM 桶。Redis 侧 key
	// 带 TTL 会自过期，这里主动清理；内存侧靠清理任务兜底，这里直接删干净。
	ratelimitstore.RemoveChannelBuckets(id)

	if OnDeleted != nil {
		OnDeleted(id)
	}
	return nil
}

// GroupDefaultID is a placeholder; replaced by op via callback.
var GroupDefaultID = func(ctx context.Context) (int, error) {
	return 0, fmt.Errorf("channel: GroupDefaultID not registered")
}

// GroupGet is a placeholder; replaced by op via callback.
var GroupGet = func(id int, ctx context.Context) (*model.ChannelGroup, error) {
	return nil, fmt.Errorf("channel: GroupGet not registered")
}
