package model

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type SettingKey string

const DefaultRequestFilterErrorMessage = "The request contains blocked keywords and was not sent upstream."

const (
	SettingKeyProxyURL                           SettingKey = "proxy_url"
	SettingKeyStatsSaveInterval                  SettingKey = "stats_save_interval"            // 将统计信息写入数据库的周期(分钟)
	SettingKeyModelInfoUpdateInterval            SettingKey = "model_info_update_interval"     // 模型信息更新间隔(小时)
	SettingKeySyncLLMInterval                    SettingKey = "sync_llm_interval"              // LLM 同步间隔(小时)
	SettingKeyRelayLogKeepPeriod                 SettingKey = "relay_log_keep_period"          // 日志保存时间范围(天)
	SettingKeyRelayLogKeepCount                  SettingKey = "relay_log_keep_count"           // 日志保留条数(0=不按条数)
	SettingKeyRelayLogKeepEnabled                SettingKey = "relay_log_keep_enabled"         // 是否保留历史日志
	SettingKeyRelayLogContentEnabled             SettingKey = "relay_log_content_enabled"      // 是否记录请求/响应内容大字段（关闭可大幅降低写入量与磁盘 IO）
	SettingKeyRelayLogContentKeepSizeMB          SettingKey = "relay_log_content_keep_size_mb" // 四边界正文/附件占用上限（MiB），0=不按空间清理
	SettingKeyRelayLogContentKeepPeriod          SettingKey = "relay_log_content_keep_period"  // 四边界正文/附件保留天数，0=不按时间清理
	SettingKeyRelayLogQueueDropPolicy            SettingKey = "relay_log_queue_drop_policy"    // 日志队列满时的丢弃策略：disabled(阻塞触发刷盘) | oldest(丢弃最旧) | newest(丢弃最新)
	SettingKeyStreamSessionReplayEnabled         SettingKey = "stream_session_replay_enabled"  // 是否保留完成会话的缓冲区以支持断线重连重放（关闭可降低内存占用）
	SettingKeyCORSAllowOrigins                   SettingKey = "cors_allow_origins"             // 跨域白名单(逗号分隔, 如 "example.com,example2.com"). 为空不允许跨域, "*"允许所有
	SettingKeyRelayRetryCount                    SettingKey = "relay_retry_count"              // 单个候选渠道内 Key 级最大重试次数
	SettingKeyRelayRouteRetries                  SettingKey = "relay_route_retries"            // 路由级最大重试次数（全部渠道遍历一轮算一次）
	SettingKeyRelayFirstVisibleRecoveryTimeout   SettingKey = "relay_first_visible_recovery_timeout_seconds"
	SettingKeyCircuitBreakerThreshold            SettingKey = "circuit_breaker_threshold"                // 熔断触发阈值（连续失败次数）
	SettingKeyCircuitBreakerCooldown             SettingKey = "circuit_breaker_cooldown"                 // 熔断基础冷却时间（秒）
	SettingKeyCircuitBreakerMaxCooldown          SettingKey = "circuit_breaker_max_cooldown"             // 熔断最大冷却时间（秒），指数退避上限
	SettingKeyCircuitBreakerHalfOpenProbeTimeout SettingKey = "circuit_breaker_half_open_probe_timeout"  // 熔断 HalfOpen 探测超时（秒），0=禁用；试探请求被中途放弃时避免永久跳过（issue #162）
	SettingKeyPublicAPIBaseURL                   SettingKey = "public_api_base_url"                      // 对外可访问的 API 基础地址，用于生成示例
	SettingKeyRatelimitCooldown                  SettingKey = "ratelimit_cooldown"                       // 429 Key 冷却时间（秒），0=关闭
	SettingKeyAuthErrorCooldown                  SettingKey = "auth_error_cooldown"                      // 401/403 Key 隔离时间（秒），0=关闭
	SettingKeyServerErrorCooldown                SettingKey = "server_error_cooldown"                    // 408/5xx Key 冷却时间（秒），0=关闭
	SettingKeyRateLimitChannelThreshold          SettingKey = "rate_limit_channel_threshold"             // 短窗口内触发渠道级限流所需的 429 次数
	SettingKeyRateLimitChannelWindow             SettingKey = "rate_limit_channel_window"                // 渠道级限流统计窗口（秒）
	SettingKeyRateLimitChannelCooldown           SettingKey = "rate_limit_channel_cooldown"              // 渠道级限流隔离时间（秒）
	SettingKeyKeySelectionStrategy               SettingKey = "key_selection_strategy"                   // Key 选择策略：cost(默认) | availability | priority
	SettingKeyRelayMaxTotalAttempts              SettingKey = "relay_max_total_attempts"                 // 所有候选渠道的最大决策纪录次数，0/负数回退到内置默认上限（issue #192）
	SettingKeyRetryEmptyOutput                   SettingKey = "retry_empty_output"                       // 输出为空(无可见内容)时自动重试，流式与非流式均适用（issue #106/#155）
	SettingKeyRetryTruncationEnabled             SettingKey = "retry_truncation_enabled"                 // 输出被 max_tokens 截断(finish_reason=length)时自动重试，默认关闭
	SettingKeyRobinActualContentExtractEnabled   SettingKey = "robin_actual_content_extract_enabled"     // Catiecli/Robin actual_content 工具信封转普通正文，默认关闭
	SettingKeyCustomRetryableCodes               SettingKey = "custom_retryable_codes"                   // 自定义可重试上游状态码（逗号分隔，如 "418,499"），命中则强制进入换 Key/换渠道重试
	SettingKeyCustomErrorRules                   SettingKey = "custom_error_rules"                       // 自定义错误透传规则（JSON 数组，见 relay.CustomErrorRule），按渠道类型+错误码/关键词改写最终错误呈现
	SettingKeyRelayLogMemoryLogMaxDimidiateTimes SettingKey = "relay_log_memory_log_max_dimidiate_times" // 仅内存日志模式下折半次数阈值，达到后主动 GC 一次，-1=关闭
	SettingKeyReasoningBufferStrategy            SettingKey = "reasoning_buffer_strategy"                // 推理内容缓冲策略：buffer(缓冲) | immediate(立即)，默认 buffer（issue #155）
	SettingKeyRateLimitHoldEnabled               SettingKey = "rate_limit_hold_enabled"                  // 429 限流时是否在当前渠道内延时重试（默认关闭，保持立即换 Key/渠道）
	SettingKeyRateLimitHoldInterval              SettingKey = "rate_limit_hold_interval"                 // 429 渠道内延时重试间隔（秒）
	SettingKeyRateLimitHoldMaxWait               SettingKey = "rate_limit_hold_max_wait"                 // 429 渠道内延时重试总等待上限（秒），超时后才换下一渠道
	SettingKeyGlobalRateLimitRPM                 SettingKey = "global_rate_limit_rpm"                    // 全站转发请求频率上限(每分钟),0=关闭;仅作用于 4 条转发路由
	SettingKeyGlobalMaxConcurrency               SettingKey = "global_max_concurrency"                   // 全站同时转发请求数上限,0=关闭;仅作用于 4 条转发路由

	SettingKeyAutoStrategyMinSamples               SettingKey = "auto_strategy_min_samples"                // Auto策略最小样本数阈值
	SettingKeyAutoStrategyTimeWindow               SettingKey = "auto_strategy_time_window"                // Auto策略时间窗口（秒）
	SettingKeyAutoStrategySampleThreshold          SettingKey = "auto_strategy_sample_threshold"           // Auto策略滑动窗口大小
	SettingKeyAutoStrategyLatencyWeight            SettingKey = "auto_strategy_latency_weight"             // Auto策略延迟权重（0-100）
	SettingKeyAutoStrategyTTFTWeight               SettingKey = "auto_strategy_ttft_weight"                // Auto策略TTFT权重（0-100），启用后流式评分用TTFT EMA替代总延迟EMA
	SettingKeyAutoStrategyPriceWeight              SettingKey = "auto_strategy_price_weight"               // Auto策略成本权重（0-100），启用后按渠道模型单价对评分降权
	SettingKeyAutoStrategyExploreRate              SettingKey = "auto_strategy_explore_rate"               // Auto策略探索概率（0-100），>0时按评分softmax随机化候选顺序
	SettingKeyAutoStrategyBucketTolerance          SettingKey = "auto_strategy_bucket_tolerance"           // Auto策略同分桶容差（0-100评分点），桶内随机打散避免轮流垄断
	SettingKeyAutoSoftSignalsEnabled               SettingKey = "auto_soft_signals_enabled"                // Auto软信号开关（v2.9.0）：假流式/空输出/流中断/截断罚分参与评分
	SettingKeyAutoSoftPenaltyFakeStream            SettingKey = "auto_soft_penalty_fake_stream"            // 假流式罚分（0-100评分点，默认15）：首个可见内容时间占比≥60%
	SettingKeyAutoSoftPenaltyEmptyOutput           SettingKey = "auto_soft_penalty_empty_output"           // 空输出罚分（0-100评分点，默认10）：成功但无可见输出
	SettingKeyAutoSoftPenaltyMissingTerminal       SettingKey = "auto_soft_penalty_missing_terminal"       // 流中断罚分（0-100评分点，默认10）：上游流未发终止事件
	SettingKeyAutoSoftPenaltyTruncated             SettingKey = "auto_soft_penalty_truncated"              // 截断罚分（0-100评分点，默认0=只记录不罚分）：触达 max_tokens 上限
	SettingKeyAutoSoftPenaltyCap                   SettingKey = "auto_soft_penalty_cap"                    // 软信号总罚分上限（0-100评分点，默认30）
	SettingKeyAutoSoftNeutralPrior                 SettingKey = "auto_soft_neutral_prior"                  // 样本不足时的中性先验分（0-100，默认50）
	SettingKeyAutoDeadChannelPenalty               SettingKey = "auto_dead_channel_penalty"                // 连续失败达熔断阈值的附加罚分（0-100评分点，默认20）
	SettingKeyRelayContextPrecheckEnabled          SettingKey = "relay_context_precheck_enabled"           // 请求前上下文预检开关（默认开）：已知渠道×模型上限时排除超限候选
	SettingKeyRelayContextWarnThreshold            SettingKey = "relay_context_warn_threshold"             // 上下文预检告警阈值（占上限百分比，默认90）
	SettingKeyChannelModelLimitLearnEnabled        SettingKey = "channel_model_limit_learn_enabled"        // 渠道×模型上下文上限学习开关（默认开）
	SettingKeyChannelModelLimitLearnThreshold      SettingKey = "channel_model_limit_learn_threshold"      // 学习阈值：独立上下文超限次数达到后写入 learned 上限（默认2）
	SettingKeySemanticCacheEnabled                 SettingKey = "semantic_cache_enabled"                   // 语义缓存开关
	SettingKeySemanticCacheTTL                     SettingKey = "semantic_cache_ttl"                       // 语义缓存 TTL（秒）
	SettingKeySemanticCacheThreshold               SettingKey = "semantic_cache_threshold"                 // 语义缓存相似度阈值（0-1）
	SettingKeySemanticCacheMaxEntries              SettingKey = "semantic_cache_max_entries"               // 语义缓存最大条目数
	SettingKeySemanticCacheEmbeddingBaseURL        SettingKey = "semantic_cache_embedding_base_url"        // 语义缓存 embedding 服务 Base URL
	SettingKeySemanticCacheEmbeddingAPIKey         SettingKey = "semantic_cache_embedding_api_key"         // 语义缓存 embedding 服务 API Key
	SettingKeySemanticCacheEmbeddingModel          SettingKey = "semantic_cache_embedding_model"           // 语义缓存 embedding 模型名称
	SettingKeySemanticCacheEmbeddingTimeoutSeconds SettingKey = "semantic_cache_embedding_timeout_seconds" // 语义缓存 embedding 请求超时（秒）
	SettingKeyNavOrder                             SettingKey = "nav_order"                                // 顶级页面顺序(JSON)
	SettingKeyNavVisible                           SettingKey = "nav_visible"                              // 顶级页面显示状态(JSON)
	SettingKeyAnalyticsTabOrder                    SettingKey = "analytics_tab_order"                      // 分析中心子标签顺序(JSON)
	SettingKeyAnalyticsTabVisible                  SettingKey = "analytics_tab_visible"                    // 分析中心子标签可见性(JSON)
	SettingKeyOpsTabOrder                          SettingKey = "ops_tab_order"                            // 运维中心子标签顺序(JSON)
	SettingKeyOpsTabVisible                        SettingKey = "ops_tab_visible"                          // 运维中心子标签可见性(JSON)
	SettingKeyAIRouteGroupID                       SettingKey = "ai_route_group_id"                        // AI路由目标分组 ID
	SettingKeyAIRouteBaseURL                       SettingKey = "ai_route_base_url"                        // AI路由分析服务 Base URL
	SettingKeyAIRouteAPIKey                        SettingKey = "ai_route_api_key"                         // AI路由分析服务 API Key
	SettingKeyAIRouteModel                         SettingKey = "ai_route_model"                           // AI路由分析模型名称
	SettingKeyAIRouteTimeoutSeconds                SettingKey = "ai_route_timeout_seconds"                 // AI路由分析单次请求超时（秒）
	SettingKeyAIRouteParallelism                   SettingKey = "ai_route_parallelism"                     // AI路由分析批次最大并发数
	SettingKeyAIRouteServices                      SettingKey = "ai_route_services"                        // AI路由分析服务池(JSON)
	SettingKeyAIRouteMaxModelsPerRequest           SettingKey = "ai_route_max_models_per_request"          // AI路由分析单批次最大模型数，超过按模型家族切分批次
	SettingKeyStatsTimezone                        SettingKey = "stats_timezone"                           // 统计时区（IANA 名，如 Asia/Shanghai）；空串回退到 stats_timezone_offset
	SettingKeyStatsTimezoneOffset                  SettingKey = "stats_timezone_offset"                    // [已弃用] 统计时区偏移（小时），整型；stats_timezone 为空时回退使用
	SettingKeyJWTDefaultExpiryMinutes              SettingKey = "jwt_default_expiry_minutes"               // 默认JWT过期时间（分钟）
	SettingKeyJWTRememberMeExpiryDays              SettingKey = "jwt_remember_me_expiry_days"              // 记住我JWT过期时间（天）
	SettingKeyLoginRateLimitWindow                 SettingKey = "login_rate_limit_window"                  // 登录限流时间窗口（分钟）
	SettingKeyLoginRateLimitMaxFailed              SettingKey = "login_rate_limit_max_failed"              // 登录限流最大失败次数
	SettingKeyStreamSessionTTLMinutes              SettingKey = "stream_session_ttl_minutes"               // 流会话TTL（分钟）
	SettingKeyStreamSessionMaxEvents               SettingKey = "stream_session_max_events"                // 流会话最大事件数
	SettingKeyStreamSessionMaxBytesMB              SettingKey = "stream_session_max_bytes_mb"              // 流会话最大字节数（MB）
	SettingKeyStreamSessionMaxSessions             SettingKey = "stream_session_max_sessions"              // 流会话全局并发上限（超限驱逐最旧会话；内存上限≈本值×最大字节数）
	SettingKeyFailureHintTTLUnauthorized           SettingKey = "failure_hint_ttl_unauthorized"            // 认证失败提示缓存TTL（秒）
	SettingKeyFailureHintTTLRateLimit              SettingKey = "failure_hint_ttl_rate_limit"              // 限流失败提示缓存TTL（秒）
	SettingKeyFailureHintTTLNetwork                SettingKey = "failure_hint_ttl_network"                 // 网络失败提示缓存TTL（秒）
	SettingKeyWebDAVConfig                         SettingKey = "webdav_config"                            // WebDAV 云备份配置（JSON）
	SettingKeyRequestFilterEnabled                 SettingKey = "request_filter_enabled"                   // 转发前输入关键词拦截开关
	SettingKeyRequestFilterKeywords                SettingKey = "request_filter_keywords"                  // 最新一条用户文本的拦截关键词(JSON 数组)
	SettingKeyRequestFilterErrorMessage            SettingKey = "request_filter_error_message"             // 本地拒绝请求时返回的错误信息
	SettingKeyLogLevel                             SettingKey = "log_level"                                // 应用日志级别: debug, info, warn, error
	SettingKeyLogExcludedGroups                    SettingKey = "log_excluded_groups"                      // 在日志列表/实时流中屏蔽的分组名称列表(JSON 数组)
	SettingKeyModelNormalizeRouterPrefixes         SettingKey = "model_normalize_router_prefixes"          // 模型名归一化: 路由商/平台前缀列表(JSON 数组，元素如 "dmxapi-")
	SettingKeyModelNormalizeFunctionalSuffixes     SettingKey = "model_normalize_functional_suffixes"      // 模型名归一化: 功能性后缀列表(JSON 数组，元素如 "-cc")
	SettingKeyModelNormalizeExplicitMappings       SettingKey = "model_normalize_explicit_mappings"        // 模型名归一化: 显式变体→基准名映射(JSON 数组，元素如 {"variant":"...","canonical":"..."})
	SettingKeyModelNormalizeMarketDedupeDefault    SettingKey = "model_normalize_market_dedupe_default"    // 模型名归一化: 模型广场默认开启归一化去重("true"/"false")
	SettingKeyWebAuthnRPID                         SettingKey = "webauthn_rp_id"                           // WebAuthn RP ID（域名，不含协议/端口）
	SettingKeyWebAuthnRPName                       SettingKey = "webauthn_rp_name"                         // WebAuthn RP 展示名
	SettingKeyWebAuthnOrigins                      SettingKey = "webauthn_origins"                         // WebAuthn 允许的 Origin 列表（逗号分隔，完整 scheme://host[:port]）
	SettingKeyTrustedProxies                       SettingKey = "trusted_proxies"                          // 可信反向代理 CIDR/IP 列表（逗号分隔，解析 X-Forwarded-For 取真实客户端 IP）；空=不信任任何代理，*=信任所有（有风险）；需重启生效
	SettingKeyKeyHealthCheckEnabled                SettingKey = "key_health_check_enabled"                 // 定时 Key 可用性验证开关（issue #142）
	SettingKeyKeyHealthCheckInterval               SettingKey = "key_health_check_interval"                // 定时 Key 验证间隔（分钟）
	SettingKeyKeyHealthCheckFailThreshold          SettingKey = "key_health_check_fail_threshold"          // 连续失败多少次后标记异常
	SettingKeyKeyHealthCheckNotifyEnabled          SettingKey = "key_health_check_notify_enabled"          // 是否发送 Key 验证失败通知
	SettingKeyKeyHealthCheckRecoveryNotify         SettingKey = "key_health_check_recovery_notify"         // 是否发送 Key 验证恢复通知
	SettingKeyKeyHealthCheckNotifyCooldown         SettingKey = "key_health_check_notify_cooldown"         // Key 验证通知冷却时间（秒）
	SettingKeyGroupUpstreamMetaDisplayEnabled      SettingKey = "group_upstream_meta_display_enabled"      // 分组编辑页展示上游价/余额/今日收入/性能指标
)

// Legacy keys remain identifiable so shared databases and backups retain their
// values. This deployment no longer creates, exposes, or accepts these controls.
var retiredSemanticCacheSettingKeys = [...]SettingKey{
	SettingKeySemanticCacheEnabled,
	SettingKeySemanticCacheTTL,
	SettingKeySemanticCacheThreshold,
	SettingKeySemanticCacheMaxEntries,
	SettingKeySemanticCacheEmbeddingBaseURL,
	SettingKeySemanticCacheEmbeddingAPIKey,
	SettingKeySemanticCacheEmbeddingModel,
	SettingKeySemanticCacheEmbeddingTimeoutSeconds,
}

func IsRetiredSemanticCacheSetting(key SettingKey) bool {
	for _, retiredKey := range retiredSemanticCacheSettingKeys {
		if key == retiredKey {
			return true
		}
	}
	return false
}

func RetiredSemanticCacheSettingKeys() []SettingKey {
	return append([]SettingKey(nil), retiredSemanticCacheSettingKeys[:]...)
}

type Setting struct {
	Key   SettingKey `json:"key" gorm:"primaryKey"`
	Value string     `json:"value" gorm:"not null"`
}

func DefaultSettings() []Setting {
	return []Setting{
		{Key: SettingKeyAnthropicAutoCachingEnabled, Value: "true"},
		{Key: SettingKeyProxyURL, Value: ""},
		{Key: SettingKeyStatsSaveInterval, Value: "10"},            // 默认10分钟保存一次统计信息
		{Key: SettingKeyCORSAllowOrigins, Value: ""},               // CORS 默认不允许跨域，设置为 "*" 才允许所有来源
		{Key: SettingKeyModelInfoUpdateInterval, Value: "24"},      // 默认24小时更新一次模型信息
		{Key: SettingKeySyncLLMInterval, Value: "24"},              // 默认24小时同步一次LLM
		{Key: SettingKeyRelayLogKeepPeriod, Value: "7"},            // 默认日志保存7天
		{Key: SettingKeyRelayLogKeepCount, Value: "0"},             // 默认不按条数保留(0=禁用)
		{Key: SettingKeyRelayLogContentEnabled, Value: "true"},     // 默认记录请求/响应内容，保持兼容；高负载可关闭以降低 IO
		{Key: SettingKeyRelayLogContentKeepSizeMB, Value: "256"},   // Aiven Free 1GiB 磁盘下为正文预留有界空间
		{Key: SettingKeyRelayLogContentKeepPeriod, Value: "7"},     // 正文默认随元数据保留7天，但可单独缩短
		{Key: SettingKeyRelayLogQueueDropPolicy, Value: "oldest"},  // 默认丢弃最旧日志，防止队列溢出 OOM（高 QPS 下推荐）
		{Key: SettingKeyStreamSessionReplayEnabled, Value: "true"}, // 默认启用重连重放，保持兼容；内存受限可关闭
		{Key: SettingKeyRelayLogKeepEnabled, Value: "true"},        // 默认保留历史日志
		{Key: SettingKeyRelayRetryCount, Value: "3"},               // 默认单个渠道内 Key 级重试3次
		{Key: SettingKeyRelayRouteRetries, Value: "2"},             // 默认路由级重试2次（全部渠道遍历两轮）
		{Key: SettingKeyRelayFirstVisibleRecoveryTimeout, Value: "180"},
		{Key: SettingKeyCircuitBreakerThreshold, Value: "5"},              // 默认连续失败5次触发熔断
		{Key: SettingKeyCircuitBreakerCooldown, Value: "60"},              // 默认基础冷却60秒；与 circuit.GetCooldown 的运行期回退保持一致
		{Key: SettingKeyCircuitBreakerMaxCooldown, Value: "600"},          // 默认最大冷却600秒（10分钟）
		{Key: SettingKeyCircuitBreakerHalfOpenProbeTimeout, Value: "60"},  // 默认 HalfOpen 探测超时60秒；试探被中途放弃后避免永久跳过（issue #162）
		{Key: SettingKeyRatelimitCooldown, Value: "300"},                  // 默认 Key 错误冷却300秒（5分钟），0=关闭
		{Key: SettingKeyAuthErrorCooldown, Value: "300"},                  // 默认认证错误隔离300秒（5分钟），0=关闭
		{Key: SettingKeyServerErrorCooldown, Value: "30"},                 // 默认服务错误冷却30秒，0=关闭
		{Key: SettingKeyRateLimitChannelThreshold, Value: "2"},            // 默认同窗口两个429即认为渠道容量受限
		{Key: SettingKeyRateLimitChannelWindow, Value: "30"},              // 默认渠道限流统计窗口30秒
		{Key: SettingKeyRateLimitChannelCooldown, Value: "30"},            // 默认渠道限流隔离30秒
		{Key: SettingKeyKeySelectionStrategy, Value: "cost"},              // 默认 Key 选择策略：成本最低优先；可选 availability（可用度优先）
		{Key: SettingKeyRelayMaxTotalAttempts, Value: "0"},                // 0 回退到内置默认上限（issue #192 防止 attempts 无限膨胀）
		{Key: SettingKeyRetryEmptyOutput, Value: "true"},                  // 默认启用空输出重试
		{Key: SettingKeyRetryTruncationEnabled, Value: "false"},           // 默认关闭截断重试（按需在设置页开启）
		{Key: SettingKeyRobinActualContentExtractEnabled, Value: "false"}, // 默认关闭 Catiecli/Robin 内部正文信封兼容改写
		{Key: SettingKeyCustomRetryableCodes, Value: ""},                  // 默认无自定义可重试码
		{Key: SettingKeyCustomErrorRules, Value: "[]"},                    // 默认无自定义错误透传规则
		{Key: SettingKeyRelayLogMemoryLogMaxDimidiateTimes, Value: "15"},  // 默认折半 15 次后主动 GC 一次
		{Key: SettingKeyReasoningBufferStrategy, Value: "buffer"},         // 默认缓冲策略：安全重试但可能 CF 超时
		{Key: SettingKeyRateLimitHoldEnabled, Value: "false"},             // 默认关闭：429 仍立即换 Key/渠道
		{Key: SettingKeyRateLimitHoldInterval, Value: "10"},               // 默认每 10 秒重试一次
		{Key: SettingKeyRateLimitHoldMaxWait, Value: "60"},                // 默认最多坚持 60 秒
		{Key: SettingKeyGlobalRateLimitRPM, Value: "0"},                   // 默认关闭:不限制全站转发频率
		{Key: SettingKeyGlobalMaxConcurrency, Value: "0"},                 // 默认关闭:不限制全站并发

		{Key: SettingKeyPublicAPIBaseURL, Value: ""},
		{Key: SettingKeyAutoStrategyMinSamples, Value: "10"},          // 默认最小样本数10次
		{Key: SettingKeyAutoStrategyTimeWindow, Value: "300"},         // 默认时间窗口300秒（5分钟）
		{Key: SettingKeyAutoStrategySampleThreshold, Value: "100"},    // 默认滑动窗口大小100条
		{Key: SettingKeyAutoStrategyLatencyWeight, Value: "30"},       // 默认延迟权重30%
		{Key: SettingKeyAutoStrategyTTFTWeight, Value: "0"},           // 默认0=关闭，TTFT EMA有样本后可设50切换延迟评分输入
		{Key: SettingKeyAutoStrategyPriceWeight, Value: "0"},          // 默认0=关闭，价格目录有数据后可开启省钱降权
		{Key: SettingKeyAutoStrategyExploreRate, Value: "0"},          // 默认0=纯贪心（保持旧行为），>0启用softmax探索
		{Key: SettingKeyAutoStrategyBucketTolerance, Value: "5"},      // 默认5评分点容差，桶内随机打散
		{Key: SettingKeyAutoSoftSignalsEnabled, Value: "true"},        // 默认开启软信号罚分（v2.9.0）
		{Key: SettingKeyAutoSoftPenaltyFakeStream, Value: "15"},       // 默认假流式罚15分
		{Key: SettingKeyAutoSoftPenaltyEmptyOutput, Value: "10"},      // 默认空输出罚10分
		{Key: SettingKeyAutoSoftPenaltyMissingTerminal, Value: "10"},  // 默认流中断罚10分
		{Key: SettingKeyAutoSoftPenaltyTruncated, Value: "0"},         // 默认0=截断只记录不罚分
		{Key: SettingKeyAutoSoftPenaltyCap, Value: "30"},              // 默认总罚分上限30分
		{Key: SettingKeyAutoSoftNeutralPrior, Value: "50"},            // 默认中性先验0.5
		{Key: SettingKeyAutoDeadChannelPenalty, Value: "20"},          // 默认连续失败渠道附加罚20分
		{Key: SettingKeyRelayContextPrecheckEnabled, Value: "true"},   // 默认开启上下文预检
		{Key: SettingKeyRelayContextWarnThreshold, Value: "90"},       // 默认90%触发告警
		{Key: SettingKeyChannelModelLimitLearnEnabled, Value: "true"}, // 默认开启上下文上限学习
		{Key: SettingKeyChannelModelLimitLearnThreshold, Value: "2"},  // 默认2次独立超限后写入 learned 上限
		{Key: SettingKeyNavOrder, Value: `["home","channel","group","model","analytics","log","notification","ops","apikey","setting","user"]`},
		{Key: SettingKeyNavVisible, Value: `["home","channel","group","model","analytics","log","notification","ops","apikey","setting","user"]`},
		{Key: SettingKeyAnalyticsTabOrder, Value: `["utilization","route-health","channel-model","evaluation","latency"]`},
		{Key: SettingKeyAnalyticsTabVisible, Value: `["utilization","route-health","channel-model","evaluation","latency"]`},
		{Key: SettingKeyOpsTabOrder, Value: `["maintenance","audit"]`},
		{Key: SettingKeyOpsTabVisible, Value: `["maintenance","audit"]`},
		{Key: SettingKeyAIRouteGroupID, Value: "0"},
		{Key: SettingKeyAIRouteBaseURL, Value: ""},
		{Key: SettingKeyAIRouteAPIKey, Value: ""},
		{Key: SettingKeyAIRouteModel, Value: ""},
		{Key: SettingKeyAIRouteTimeoutSeconds, Value: "180"},
		{Key: SettingKeyAIRouteParallelism, Value: "3"},
		{Key: SettingKeyAIRouteServices, Value: "[]"},
		{Key: SettingKeyAIRouteMaxModelsPerRequest, Value: "120"},
		{Key: SettingKeyStatsTimezone, Value: ""}, // 空=未配置，回退到 stats_timezone_offset 再回退 UTC
		{Key: SettingKeyStatsTimezoneOffset, Value: "0"},
		{Key: SettingKeyJWTDefaultExpiryMinutes, Value: "15"},    // 默认15分钟
		{Key: SettingKeyJWTRememberMeExpiryDays, Value: "30"},    // 默认30天
		{Key: SettingKeyLoginRateLimitWindow, Value: "10"},       // 默认10分钟
		{Key: SettingKeyLoginRateLimitMaxFailed, Value: "5"},     // 默认5次
		{Key: SettingKeyStreamSessionTTLMinutes, Value: "30"},    // 默认30分钟
		{Key: SettingKeyStreamSessionMaxEvents, Value: "4096"},   // 默认4096条
		{Key: SettingKeyStreamSessionMaxBytesMB, Value: "4"},     // 默认4MB
		{Key: SettingKeyStreamSessionMaxSessions, Value: "512"},  // 默认512个并发流会话（512×4MB≈2GB 最坏内存上限）
		{Key: SettingKeyFailureHintTTLUnauthorized, Value: "10"}, // 默认10秒
		{Key: SettingKeyFailureHintTTLRateLimit, Value: "5"},     // 默认5秒
		{Key: SettingKeyFailureHintTTLNetwork, Value: "2"},       // 默认2秒
		{Key: SettingKeyWebDAVConfig, Value: `{"enabled":false,"base_url":"","username":"","password":"","remote_path":"/octopus-backup/","interval_hours":6,"include_stats":true,"include_logs":false,"max_backups":10}`},
		{Key: SettingKeyRequestFilterEnabled, Value: "false"},
		{Key: SettingKeyRequestFilterKeywords, Value: "[]"},
		{Key: SettingKeyRequestFilterErrorMessage, Value: DefaultRequestFilterErrorMessage},
		{Key: SettingKeyLogLevel, Value: "info"},
		{Key: SettingKeyLogExcludedGroups, Value: "[]"},
		{Key: SettingKeyModelNormalizeRouterPrefixes, Value: "[]"},        // 默认无自定义路由前缀，回退到前端内置默认
		{Key: SettingKeyModelNormalizeFunctionalSuffixes, Value: "[]"},    // 默认无自定义功能后缀，回退到前端内置默认
		{Key: SettingKeyModelNormalizeExplicitMappings, Value: "[]"},      // 默认无显式变体→基准名映射
		{Key: SettingKeyModelNormalizeMarketDedupeDefault, Value: "true"}, // 模型广场默认开启归一化去重
		{Key: SettingKeyWebAuthnRPID, Value: ""},
		{Key: SettingKeyWebAuthnRPName, Value: "Octopus"},
		{Key: SettingKeyWebAuthnOrigins, Value: ""},
		{Key: SettingKeyTrustedProxies, Value: ""},                      // 默认不信任任何代理（安全默认，防 XFF 伪造）；反代/Docker 部署需配置实际代理网段
		{Key: SettingKeyKeyHealthCheckEnabled, Value: "false"},          // 默认关闭定时 Key 巡检（issue #142）
		{Key: SettingKeyKeyHealthCheckInterval, Value: "30"},            // 默认 30 分钟
		{Key: SettingKeyKeyHealthCheckFailThreshold, Value: "3"},        // 默认连续失败 3 次标记异常
		{Key: SettingKeyKeyHealthCheckNotifyEnabled, Value: "true"},     // 默认发送失败通知
		{Key: SettingKeyKeyHealthCheckRecoveryNotify, Value: "true"},    // 默认发送恢复通知
		{Key: SettingKeyKeyHealthCheckNotifyCooldown, Value: "300"},     // 默认通知冷却 5 分钟
		{Key: SettingKeyGroupUpstreamMetaDisplayEnabled, Value: "true"}, // 默认开启分组上游元信息展示
	}
}

// DefaultSettingValue 返回指定设置键在 DefaultSettings 中登记的默认值；
// 未登记的键返回 ("", false)。
func DefaultSettingValue(key SettingKey) (string, bool) {
	for _, s := range DefaultSettings() {
		if s.Key == key {
			return s.Value, true
		}
	}
	return "", false
}

func (s *Setting) Validate() error {
	if IsRetiredSemanticCacheSetting(s.Key) {
		return fmt.Errorf("semantic cache setting %q is retired", s.Key)
	}
	switch s.Key {
	case SettingKeyStatsTimezone:
		// 空串合法（=未配置，回退到 stats_timezone_offset）。非空必须是合法 IANA 时区名。
		if s.Value == "" {
			return nil
		}
		if _, err := time.LoadLocation(s.Value); err != nil {
			return fmt.Errorf("invalid IANA timezone: %s", s.Value)
		}
		return nil
	case SettingKeyModelInfoUpdateInterval, SettingKeySyncLLMInterval, SettingKeyStatsSaveInterval, SettingKeyRelayLogKeepPeriod, SettingKeyRelayLogKeepCount, SettingKeyRelayLogContentKeepSizeMB, SettingKeyRelayLogContentKeepPeriod,
		SettingKeyRelayRetryCount, SettingKeyRelayRouteRetries, SettingKeyCircuitBreakerThreshold, SettingKeyCircuitBreakerCooldown,
		SettingKeyRelayFirstVisibleRecoveryTimeout,
		SettingKeyCircuitBreakerMaxCooldown, SettingKeyCircuitBreakerHalfOpenProbeTimeout, SettingKeyRatelimitCooldown,
		SettingKeyAuthErrorCooldown, SettingKeyServerErrorCooldown, SettingKeyRateLimitChannelThreshold,
		SettingKeyRateLimitChannelWindow, SettingKeyRateLimitChannelCooldown, SettingKeyRelayMaxTotalAttempts,
		SettingKeyRateLimitHoldInterval, SettingKeyRateLimitHoldMaxWait,
		SettingKeyGlobalRateLimitRPM, SettingKeyGlobalMaxConcurrency,
		SettingKeyAutoStrategyMinSamples, SettingKeyAutoStrategyTimeWindow, SettingKeyAutoStrategySampleThreshold,
		SettingKeyAutoStrategyLatencyWeight,
		SettingKeyAutoStrategyTTFTWeight, SettingKeyAutoStrategyPriceWeight,
		SettingKeyAutoStrategyExploreRate, SettingKeyAutoStrategyBucketTolerance,
		SettingKeyAutoSoftPenaltyFakeStream, SettingKeyAutoSoftPenaltyEmptyOutput,
		SettingKeyAutoSoftPenaltyMissingTerminal, SettingKeyAutoSoftPenaltyTruncated,
		SettingKeyAutoSoftPenaltyCap, SettingKeyAutoSoftNeutralPrior, SettingKeyAutoDeadChannelPenalty,
		SettingKeyRelayContextWarnThreshold, SettingKeyChannelModelLimitLearnThreshold,
		SettingKeyAIRouteGroupID, SettingKeyAIRouteTimeoutSeconds, SettingKeyAIRouteParallelism,
		SettingKeyAIRouteMaxModelsPerRequest,
		SettingKeyStatsTimezoneOffset,
		SettingKeyJWTDefaultExpiryMinutes, SettingKeyJWTRememberMeExpiryDays,
		SettingKeyLoginRateLimitWindow, SettingKeyLoginRateLimitMaxFailed,
		SettingKeyStreamSessionTTLMinutes, SettingKeyStreamSessionMaxEvents, SettingKeyStreamSessionMaxBytesMB,
		SettingKeyStreamSessionMaxSessions,
		SettingKeyFailureHintTTLUnauthorized, SettingKeyFailureHintTTLRateLimit, SettingKeyFailureHintTTLNetwork,
		SettingKeyKeyHealthCheckInterval, SettingKeyKeyHealthCheckNotifyCooldown, SettingKeyKeyHealthCheckFailThreshold:
		v, err := strconv.Atoi(s.Value)
		if err != nil {
			return fmt.Errorf("setting value must be an integer")
		}
		// 允许设为 0：0 表示该候选渠道内不进行 Key 级重试（只试一次，失败即换渠道）。
		if s.Key == SettingKeyRelayRetryCount && v < 0 {
			return fmt.Errorf("relay retry count must be greater than or equal to 0")
		}
		if s.Key == SettingKeyRelayRouteRetries && v < 1 {
			return fmt.Errorf("relay route retries must be greater than or equal to 1")
		}
		if s.Key == SettingKeyRelayFirstVisibleRecoveryTimeout && (v < 0 || v > 86400) {
			return fmt.Errorf("relay first-visible recovery timeout must be between 0 and 86400 seconds")
		}
		if (s.Key == SettingKeyRatelimitCooldown || s.Key == SettingKeyAuthErrorCooldown ||
			s.Key == SettingKeyServerErrorCooldown || s.Key == SettingKeyRelayMaxTotalAttempts ||
			s.Key == SettingKeyRelayLogContentKeepSizeMB || s.Key == SettingKeyRelayLogContentKeepPeriod) && v < 0 {
			return fmt.Errorf("setting value must be greater than or equal to 0")
		}
		if s.Key == SettingKeyRateLimitChannelThreshold && v < 1 {
			return fmt.Errorf("rate limit channel threshold must be greater than 0")
		}
		if s.Key == SettingKeyRateLimitChannelWindow && v < 1 {
			return fmt.Errorf("rate limit channel window must be greater than 0")
		}
		if s.Key == SettingKeyRateLimitChannelCooldown && v < 1 {
			return fmt.Errorf("rate limit channel cooldown must be greater than 0")
		}
		// 允许设为 0：0 表示不限制流会话总数（不推荐，最坏情况会吃光内存）。
		if s.Key == SettingKeyStreamSessionMaxSessions && v < 0 {
			return fmt.Errorf("stream session max sessions must be greater than or equal to 0")
		}
		// 0 = 关闭全局限速;负数非法。
		if (s.Key == SettingKeyGlobalRateLimitRPM || s.Key == SettingKeyGlobalMaxConcurrency) && v < 0 {
			return fmt.Errorf("global rate limit setting must be greater than or equal to 0")
		}
		if (s.Key == SettingKeyRateLimitHoldInterval || s.Key == SettingKeyRateLimitHoldMaxWait) && v < 1 {
			return fmt.Errorf("rate limit hold setting must be greater than 0")
		}
		if (s.Key == SettingKeyAutoStrategyMinSamples || s.Key == SettingKeyAutoStrategyTimeWindow || s.Key == SettingKeyAutoStrategySampleThreshold) && v < 1 {
			return fmt.Errorf("auto strategy setting must be greater than 0")
		}
		if s.Key == SettingKeyAutoStrategyLatencyWeight && (v < 0 || v > 100) {
			return fmt.Errorf("auto strategy latency weight must be between 0 and 100")
		}
		if (s.Key == SettingKeyAutoStrategyTTFTWeight || s.Key == SettingKeyAutoStrategyPriceWeight || s.Key == SettingKeyAutoStrategyExploreRate || s.Key == SettingKeyAutoStrategyBucketTolerance) && (v < 0 || v > 100) {
			return fmt.Errorf("auto strategy weight must be between 0 and 100")
		}
		// v2.9.0 软信号：罚分/上限/先验全部按 0-100 评分点表达（评分尺度 0-1）。
		if (s.Key == SettingKeyAutoSoftPenaltyFakeStream || s.Key == SettingKeyAutoSoftPenaltyEmptyOutput ||
			s.Key == SettingKeyAutoSoftPenaltyMissingTerminal || s.Key == SettingKeyAutoSoftPenaltyTruncated ||
			s.Key == SettingKeyAutoSoftPenaltyCap || s.Key == SettingKeyAutoSoftNeutralPrior ||
			s.Key == SettingKeyAutoDeadChannelPenalty) && (v < 0 || v > 100) {
			return fmt.Errorf("auto soft signal penalty must be between 0 and 100")
		}
		// 上下文预检告警阈值：占上限百分比，必须落在 (0,100]。
		if s.Key == SettingKeyRelayContextWarnThreshold && (v < 1 || v > 100) {
			return fmt.Errorf("relay context warn threshold must be between 1 and 100")
		}
		// 上限学习阈值：独立超限次数，至少 1 次。
		if s.Key == SettingKeyChannelModelLimitLearnThreshold && v < 1 {
			return fmt.Errorf("channel model limit learn threshold must be greater than 0")
		}
		if s.Key == SettingKeyAIRouteGroupID && v < 0 {
			return fmt.Errorf("ai route group id must be greater than or equal to 0")
		}
		if s.Key == SettingKeyAIRouteTimeoutSeconds && v < 1 {
			return fmt.Errorf("ai route timeout must be greater than 0")
		}
		if s.Key == SettingKeyAIRouteParallelism && v < 1 {
			return fmt.Errorf("ai route parallelism must be greater than 0")
		}
		if s.Key == SettingKeyAIRouteMaxModelsPerRequest && v < 1 {
			return fmt.Errorf("ai route max models per request must be greater than 0")
		}
		if s.Key == SettingKeyStatsTimezoneOffset && (v < -12 || v > 14) {
			return fmt.Errorf("stats timezone offset must be between -12 and 14")
		}
		switch s.Key {
		case SettingKeyJWTDefaultExpiryMinutes, SettingKeyJWTRememberMeExpiryDays,
			SettingKeyLoginRateLimitWindow, SettingKeyLoginRateLimitMaxFailed,
			SettingKeyStreamSessionTTLMinutes, SettingKeyStreamSessionMaxEvents, SettingKeyStreamSessionMaxBytesMB,
			SettingKeyFailureHintTTLUnauthorized, SettingKeyFailureHintTTLRateLimit, SettingKeyFailureHintTTLNetwork,
			SettingKeyModelInfoUpdateInterval, SettingKeySyncLLMInterval, SettingKeyStatsSaveInterval,
			SettingKeyKeyHealthCheckInterval, SettingKeyKeyHealthCheckFailThreshold, SettingKeyKeyHealthCheckNotifyCooldown:
			if v < 1 {
				return fmt.Errorf("setting value must be greater than 0")
			}
		}
		// 周期类设置换算成 time.Duration 时必须不能溢出（否则回绕成负数/极小值，
		// 周期任务行为不可预期）。上界 = MaxInt64 纳秒 / 单位纳秒。
		switch s.Key {
		case SettingKeyModelInfoUpdateInterval, SettingKeySyncLLMInterval:
			if int64(v) > math.MaxInt64/int64(time.Hour) {
				return fmt.Errorf("setting value is too large")
			}
		case SettingKeyStatsSaveInterval, SettingKeyKeyHealthCheckInterval:
			if int64(v) > math.MaxInt64/int64(time.Minute) {
				return fmt.Errorf("setting value is too large")
			}
		case SettingKeyKeyHealthCheckNotifyCooldown:
			if int64(v) > math.MaxInt64/int64(time.Second) {
				return fmt.Errorf("setting value is too large")
			}
		}
	case SettingKeyAnthropicAutoCachingEnabled, SettingKeyRelayLogKeepEnabled, SettingKeyRelayLogContentEnabled, SettingKeyStreamSessionReplayEnabled, SettingKeyModelNormalizeMarketDedupeDefault, SettingKeyRetryEmptyOutput, SettingKeyRetryTruncationEnabled, SettingKeyRobinActualContentExtractEnabled, SettingKeyRateLimitHoldEnabled, SettingKeyKeyHealthCheckEnabled, SettingKeyKeyHealthCheckNotifyEnabled, SettingKeyKeyHealthCheckRecoveryNotify, SettingKeyAutoSoftSignalsEnabled, SettingKeyRelayContextPrecheckEnabled, SettingKeyChannelModelLimitLearnEnabled:
		if s.Value != "true" && s.Value != "false" {
			return fmt.Errorf("setting value must be true or false")
		}
		return nil
	case SettingKeyReasoningBufferStrategy:
		if s.Value != "buffer" && s.Value != "immediate" {
			return fmt.Errorf("reasoning buffer strategy must be 'buffer' or 'immediate'")
		}
	case SettingKeyKeySelectionStrategy:
		if s.Value != "cost" && s.Value != "availability" && s.Value != "speed" && s.Value != "priority" {
			return fmt.Errorf("key selection strategy must be cost, availability, speed or priority")
		}
		return nil
	case SettingKeyRelayLogQueueDropPolicy:
		if s.Value != "disabled" && s.Value != "oldest" && s.Value != "newest" {
			return fmt.Errorf("relay log queue drop policy must be disabled, oldest or newest")
		}
		return nil
	case SettingKeyRelayLogMemoryLogMaxDimidiateTimes:
		// -1=关闭周期性 GC；其余必须是正整数（折半计数阈值）。
		if strings.TrimSpace(s.Value) == "-1" {
			return nil
		}
		v, err := strconv.Atoi(strings.TrimSpace(s.Value))
		if err != nil || v < 1 {
			return fmt.Errorf("relay log memory log max dimidiate times must be -1 or a positive integer")
		}
		return nil
	case SettingKeyCustomRetryableCodes:
		// 空串合法（=未配置，保持默认分类）。非空必须是逗号分隔的 100-599 状态码。
		if strings.TrimSpace(s.Value) == "" {
			return nil
		}
		for _, part := range strings.Split(s.Value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			code, err := strconv.Atoi(part)
			if err != nil || code < 100 || code > 599 {
				return fmt.Errorf("custom retryable codes must be comma-separated HTTP status codes (100-599)")
			}
		}
		return nil
	case SettingKeyCustomErrorRules:
		// 空串与空数组都合法（=未配置）。非空必须是 JSON 数组，元素结构由
		// relay.CustomErrorRule 定义；此处只做形状校验，语义校验归解析函数。
		if strings.TrimSpace(s.Value) == "" {
			return nil
		}
		var rules []map[string]any
		if err := json.Unmarshal([]byte(s.Value), &rules); err != nil {
			return fmt.Errorf("custom error rules must be a JSON array: %w", err)
		}
		if rules == nil {
			return fmt.Errorf("custom error rules must be a JSON array")
		}
		return nil
	case SettingKeyProxyURL, SettingKeyAIRouteBaseURL:
		if s.Value == "" {
			return nil
		}
		parsedURL, err := url.Parse(s.Value)
		if err != nil {
			if s.Key == SettingKeyAIRouteBaseURL {
				return fmt.Errorf("ai route base URL is invalid: %w", err)
			}
			return fmt.Errorf("proxy URL is invalid: %w", err)
		}
		if s.Key == SettingKeyAIRouteBaseURL {
			if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
				return fmt.Errorf("ai route base URL scheme must be http or https")
			}
			if parsedURL.Host == "" {
				return fmt.Errorf("ai route base URL must have a host")
			}
			return nil
		}

		validSchemes := map[string]bool{
			"http":   true,
			"https":  true,
			"socks":  true,
			"socks5": true,
			"ss":     true,
			"vmess":  true,
			"vless":  true,
			"trojan": true,
		}
		if !validSchemes[parsedURL.Scheme] {
			return fmt.Errorf("proxy URL scheme must be http, https, socks, socks5, ss, vmess, vless, or trojan")
		}
		if parsedURL.Host == "" {
			return fmt.Errorf("proxy URL must have a host")
		}
		return nil
	case SettingKeyPublicAPIBaseURL:
		if s.Value == "" {
			return nil
		}
		parsedURL, err := url.Parse(s.Value)
		if err != nil {
			return fmt.Errorf("public API base URL is invalid: %w", err)
		}
		if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
			return fmt.Errorf("public API base URL scheme must be http or https")
		}
		if parsedURL.Host == "" {
			return fmt.Errorf("public API base URL must have a host")
		}
		return nil
	case SettingKeyNavOrder, SettingKeyNavVisible,
		SettingKeyAnalyticsTabOrder, SettingKeyAnalyticsTabVisible,
		SettingKeyOpsTabOrder, SettingKeyOpsTabVisible:
		var navOrder []string
		if err := json.Unmarshal([]byte(s.Value), &navOrder); err != nil {
			return fmt.Errorf("nav setting must be a valid JSON array of strings")
		}
		return nil
	case SettingKeyAIRouteServices:
		return ValidateAIRouteServiceConfigs(s.Value)
	case SettingKeyWebDAVConfig:
		// 与专用保存端点（POST /api/v1/backup/webdav/config）对齐：interval_hours
		// 必须是 1..168 的整数，max_backups >= 1（专用端点把 <1 归一化为 10），
		// 其余字段仅做类型校验。用 typed struct 反序列化，非整数（如 1.5）直接失败。
		var cfg struct {
			Enabled       *bool   `json:"enabled"`
			BaseURL       *string `json:"base_url"`
			Username      *string `json:"username"`
			Password      *string `json:"password"`
			RemotePath    *string `json:"remote_path"`
			IntervalHours *int    `json:"interval_hours"`
			IncludeStats  *bool   `json:"include_stats"`
			IncludeLogs   *bool   `json:"include_logs"`
			MaxBackups    *int    `json:"max_backups"`
		}
		if err := json.Unmarshal([]byte(s.Value), &cfg); err != nil {
			return fmt.Errorf("webdav config is invalid: %v", err)
		}
		if cfg.IntervalHours == nil || *cfg.IntervalHours < 1 || *cfg.IntervalHours > 168 {
			return fmt.Errorf("webdav config interval_hours must be an integer between 1 and 168")
		}
		if cfg.MaxBackups != nil && *cfg.MaxBackups < 1 {
			return fmt.Errorf("webdav config max_backups must be greater than or equal to 1")
		}
		return nil
	case SettingKeyRequestFilterEnabled, SettingKeyGroupUpstreamMetaDisplayEnabled:
		if s.Value != "true" && s.Value != "false" {
			return fmt.Errorf("setting value must be true or false")
		}
		return nil
	case SettingKeyRequestFilterKeywords:
		var keywords []string
		if err := json.Unmarshal([]byte(s.Value), &keywords); err != nil || keywords == nil {
			return fmt.Errorf("request filter keywords must be a valid JSON array of strings")
		}
		for _, keyword := range keywords {
			if strings.TrimSpace(keyword) == "" {
				return fmt.Errorf("request filter keywords must not be empty or whitespace")
			}
		}
		return nil
	case SettingKeyLogExcludedGroups:
		var groups []string
		if err := json.Unmarshal([]byte(s.Value), &groups); err != nil {
			return fmt.Errorf("log excluded groups must be a valid JSON array of strings")
		}
		return nil
	case SettingKeyModelNormalizeRouterPrefixes, SettingKeyModelNormalizeFunctionalSuffixes:
		var items []string
		if err := json.Unmarshal([]byte(s.Value), &items); err != nil {
			return fmt.Errorf("model normalize rules must be a valid JSON array of strings")
		}
		return nil
	case SettingKeyModelNormalizeExplicitMappings:
		// 显式归一映射：[{ "variant": "...", "canonical": "..." }]。
		// 校验为对象数组且每条含非空 variant / canonical 字符串。
		var mappings []map[string]string
		if err := json.Unmarshal([]byte(s.Value), &mappings); err != nil {
			return fmt.Errorf("model normalize explicit mappings must be a valid JSON array of objects")
		}
		for _, m := range mappings {
			if strings.TrimSpace(m["variant"]) == "" || strings.TrimSpace(m["canonical"]) == "" {
				return fmt.Errorf("each explicit mapping must have non-empty variant and canonical")
			}
		}
		return nil
	case SettingKeyRequestFilterErrorMessage:
		return nil
	case SettingKeyLogLevel:
		switch s.Value {
		case "debug", "info", "warn", "error":
			return nil
		default:
			return fmt.Errorf("log level must be one of: debug, info, warn, error")
		}
	case SettingKeyTrustedProxies:
		// 空=不信任任何代理，*=信任所有。其余值按逗号分隔，每段必须是合法 CIDR 或 IP。
		raw := strings.TrimSpace(s.Value)
		if raw == "" || raw == "*" {
			return nil
		}
		for _, p := range strings.Split(raw, ",") {
			v := strings.TrimSpace(p)
			if v == "" {
				continue
			}
			if _, _, err := net.ParseCIDR(v); err == nil {
				continue
			}
			if ip := net.ParseIP(v); ip != nil {
				continue
			}
			return fmt.Errorf("trusted_proxies entry %q is not a valid CIDR or IP", v)
		}
		return nil
	}

	return nil
}
