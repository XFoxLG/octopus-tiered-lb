import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiClient, API_BASE_URL } from '../client';
import { REFETCH_INTERVAL_DEFAULT } from '../constants';
import { logger } from '@/lib/logger';
import { useAuthStore } from './user';

/**
 * Setting 数据
 */
export interface Setting {
    key: string;
    value: string;
}

export const SettingKey = {
    AnthropicAutoCachingEnabled: 'anthropic_auto_caching_enabled',
    ProxyURL: 'proxy_url',
    PublicAPIBaseURL: 'public_api_base_url',
    StatsSaveInterval: 'stats_save_interval',
    ModelInfoUpdateInterval: 'model_info_update_interval',
    SyncLLMInterval: 'sync_llm_interval',
    RelayLogKeepEnabled: 'relay_log_keep_enabled',
    RelayLogContentEnabled: 'relay_log_content_enabled',
    RelayLogQueueDropPolicy: 'relay_log_queue_drop_policy',
    StreamSessionReplayEnabled: 'stream_session_replay_enabled',
    RelayLogKeepPeriod: 'relay_log_keep_period',
    RelayLogKeepCount: 'relay_log_keep_count',
    RelayLogContentKeepSizeMB: 'relay_log_content_keep_size_mb',
    RelayLogContentKeepPeriod: 'relay_log_content_keep_period',
    CORSAllowOrigins: 'cors_allow_origins',
    RelayRetryCount: 'relay_retry_count',
    RelayRouteRetries: 'relay_route_retries',
    RatelimitCooldown: 'ratelimit_cooldown',
    AuthErrorCooldown: 'auth_error_cooldown',
    ServerErrorCooldown: 'server_error_cooldown',
    RateLimitChannelThreshold: 'rate_limit_channel_threshold',
    RateLimitChannelWindow: 'rate_limit_channel_window',
    RateLimitChannelCooldown: 'rate_limit_channel_cooldown',
    KeySelectionStrategy: 'key_selection_strategy',
    KeyHealthCheckEnabled: 'key_health_check_enabled',
    KeyHealthCheckInterval: 'key_health_check_interval',
    KeyHealthCheckFailThreshold: 'key_health_check_fail_threshold',
    KeyHealthCheckNotifyEnabled: 'key_health_check_notify_enabled',
    KeyHealthCheckRecoveryNotify: 'key_health_check_recovery_notify',
    KeyHealthCheckNotifyCooldown: 'key_health_check_notify_cooldown',
    RelayMaxTotalAttempts: 'relay_max_total_attempts',
    RetryEmptyOutput: 'retry_empty_output',
    RetryTruncationEnabled: 'retry_truncation_enabled',
    RobinActualContentExtractEnabled: 'robin_actual_content_extract_enabled',
    CustomRetryableCodes: 'custom_retryable_codes',
    CustomErrorRules: 'custom_error_rules',
    RelayLogMemoryLogMaxDimidiateTimes: 'relay_log_memory_log_max_dimidiate_times',
    RateLimitHoldEnabled: 'rate_limit_hold_enabled',
    RateLimitHoldInterval: 'rate_limit_hold_interval',
    RateLimitHoldMaxWait: 'rate_limit_hold_max_wait',
    ReasoningBufferStrategy: 'reasoning_buffer_strategy',
    CircuitBreakerThreshold: 'circuit_breaker_threshold',
    CircuitBreakerCooldown: 'circuit_breaker_cooldown',
    CircuitBreakerMaxCooldown: 'circuit_breaker_max_cooldown',
    CircuitBreakerHalfOpenProbeTimeout: 'circuit_breaker_half_open_probe_timeout',
    AutoStrategyMinSamples: 'auto_strategy_min_samples',
    AutoStrategyTimeWindow: 'auto_strategy_time_window',
    AutoStrategySampleThreshold: 'auto_strategy_sample_threshold',
    AutoStrategyLatencyWeight: 'auto_strategy_latency_weight',
    AutoStrategyTTFTWeight: 'auto_strategy_ttft_weight',
    AutoStrategyPriceWeight: 'auto_strategy_price_weight',
    AutoStrategyExploreRate: 'auto_strategy_explore_rate',
    AutoStrategyBucketTolerance: 'auto_strategy_bucket_tolerance',
    // v2.9.0 路由信号与上下文守卫设置
    AutoSoftSignalsEnabled: 'auto_soft_signals_enabled',
    AutoSoftPenaltyFakeStream: 'auto_soft_penalty_fake_stream',
    AutoSoftPenaltyEmptyOutput: 'auto_soft_penalty_empty_output',
    AutoSoftPenaltyMissingTerminal: 'auto_soft_penalty_missing_terminal',
    AutoSoftPenaltyTruncated: 'auto_soft_penalty_truncated',
    AutoSoftPenaltyCap: 'auto_soft_penalty_cap',
    AutoSoftNeutralPrior: 'auto_soft_neutral_prior',
    AutoDeadChannelPenalty: 'auto_dead_channel_penalty',
    RelayContextPrecheckEnabled: 'relay_context_precheck_enabled',
    RelayContextWarnThreshold: 'relay_context_warn_threshold',
    ChannelModelLimitLearnEnabled: 'channel_model_limit_learn_enabled',
    ChannelModelLimitLearnThreshold: 'channel_model_limit_learn_threshold',
    NavOrder: 'nav_order',
    NavVisible: 'nav_visible',
    AnalyticsTabOrder: 'analytics_tab_order',
    AnalyticsTabVisible: 'analytics_tab_visible',
    OpsTabOrder: 'ops_tab_order',
    OpsTabVisible: 'ops_tab_visible',
    AIRouteGroupID: 'ai_route_group_id',
    AIRouteBaseURL: 'ai_route_base_url',
    AIRouteAPIKey: 'ai_route_api_key',
    AIRouteModel: 'ai_route_model',
    AIRouteTimeoutSeconds: 'ai_route_timeout_seconds',
    AIRouteParallelism: 'ai_route_parallelism',
    AIRouteServices: 'ai_route_services',
    AIRouteMaxModelsPerRequest: 'ai_route_max_models_per_request',
    StatsTimezone: 'stats_timezone',
    StatsTimezoneOffset: 'stats_timezone_offset',
    JWTDefaultExpiryMinutes: 'jwt_default_expiry_minutes',
    JWTRememberMeExpiryDays: 'jwt_remember_me_expiry_days',
    LoginRateLimitWindow: 'login_rate_limit_window',
    LoginRateLimitMaxFailed: 'login_rate_limit_max_failed',
    StreamSessionTTLMinutes: 'stream_session_ttl_minutes',
    StreamSessionMaxEvents: 'stream_session_max_events',
    StreamSessionMaxBytesMB: 'stream_session_max_bytes_mb',
    StreamSessionMaxSessions: 'stream_session_max_sessions',
    FailureHintTTLUnauthorized: 'failure_hint_ttl_unauthorized',
    FailureHintTTLRateLimit: 'failure_hint_ttl_rate_limit',
    FailureHintTTLNetwork: 'failure_hint_ttl_network',
    WebDAVConfig: 'webdav_config',
    RequestFilterEnabled: 'request_filter_enabled',
    RequestFilterKeywords: 'request_filter_keywords',
    RequestFilterErrorMessage: 'request_filter_error_message',
    LogLevel: 'log_level',
    LogExcludedGroups: 'log_excluded_groups',
    ModelNormalizeRouterPrefixes: 'model_normalize_router_prefixes',
    ModelNormalizeFunctionalSuffixes: 'model_normalize_functional_suffixes',
    ModelNormalizeExplicitMappings: 'model_normalize_explicit_mappings',
    ModelNormalizeMarketDedupeDefault: 'model_normalize_market_dedupe_default',
    WebAuthnRPID: 'webauthn_rp_id',
    WebAuthnRPName: 'webauthn_rp_name',
    WebAuthnOrigins: 'webauthn_origins',
    TrustedProxies: 'trusted_proxies',
    GroupUpstreamMetaDisplayEnabled: 'group_upstream_meta_display_enabled',
    GlobalRateLimitRPM: 'global_rate_limit_rpm',
    GlobalMaxConcurrency: 'global_max_concurrency',
} as const;

/**
 * 获取 Setting 列表 Hook
 * 
 * @example
 * const { data: settings, isLoading, error } = useSettingList();
 * 
 * if (isLoading) return <Loading />;
 * if (error) return <Error message={error.message} />;
 * 
 * settings?.forEach(setting => console.log(setting.key, setting.value));
 */
export function useSettingList() {
    return useQuery({
        queryKey: ['settings', 'list'],
        queryFn: async () => {
            return apiClient.get<Setting[]>('/api/v1/setting/list');
        },
        refetchInterval: REFETCH_INTERVAL_DEFAULT,
    });
}

/**
 * 设置 Setting Hook
 * 
 * @example
 * const setSetting = useSetSetting();
 * 
 * setSetting.mutate({
 *   key: 'theme',
 *   value: 'dark',
 * });
 */
export function useSetSetting() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: Setting) => {
            return apiClient.post<Setting>('/api/v1/setting/set', data);
        },
        onSuccess: (data) => {
            logger.log('Setting saved:', data.key);
            queryClient.invalidateQueries({ queryKey: ['settings', 'list'] });
        },
        onError: (error) => {
            logger.error('Setting 设置失败:', error);
        },
    });
}

/**
 * 数据库导入/导出
 */
export interface DBImportStep {
    table: string;
    mode: string;
    rows_affected: number;
    ok: boolean;
    error?: string;
}

export interface DBImportResult {
    rows_affected: Record<string, number>;
    progress: DBImportStep[];
    warnings?: string[];
    channel_mappings?: DBChannelMapping[];
}

export interface DBChannelMapping {
    source_channel_id: number;
    target_channel_id: number;
    channel_uid?: string;
    reason: string;
}

export interface DBImportPreview {
    version: number;
    mode: 'incremental' | 'full';
    channel_mappings?: DBChannelMapping[];
    sections?: string[];
}

export type DBChannelMappingInput = Record<string, number>;

export interface DBExportOptions {
    include_logs?: boolean;
    include_stats?: boolean;
}

type ApiResponse<T> = {
    code?: number;
    message?: string;
    data?: T;
};

function isRecord(value: unknown): value is Record<string, unknown> {
    return typeof value === 'object' && value !== null;
}

function isPositiveInteger(value: unknown): value is number {
    return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

export function serializeChannelMapping(mapping?: DBChannelMappingInput): string | undefined {
    if (mapping === undefined) return undefined;
    if (!isRecord(mapping) || Array.isArray(mapping)) {
        throw new Error('channel_mapping must be a JSON object');
    }

    const normalized: DBChannelMappingInput = {};
    for (const [source, target] of Object.entries(mapping)) {
        if (!/^[1-9]\d*$/.test(source) || !Number.isSafeInteger(Number(source))) {
            throw new Error(`channel_mapping source ID must be a positive integer: ${source}`);
        }
        if (!isPositiveInteger(target)) {
            throw new Error(`channel_mapping target ID must be a positive integer for source ${source}`);
        }
        normalized[source] = target;
    }
    return JSON.stringify(normalized);
}

function getMessageField(value: unknown): string | undefined {
    if (!isRecord(value)) return undefined;
    const msg = value.message;
    return typeof msg === 'string' ? msg : undefined;
}

function getDataField<T>(value: unknown): T | undefined {
    if (!isRecord(value)) return undefined;
    return (value as ApiResponse<T>).data;
}

function getAuthHeader(): string {
    const token = useAuthStore.getState().token;
    if (!token) throw new Error('Not authenticated');
    return `Bearer ${token}`;
}

function parseFilename(contentDisposition: string | null): string | null {
    if (!contentDisposition) return null;
    const match = contentDisposition.match(/filename="([^"]+)"/i);
    return match?.[1] ?? null;
}

function exportFallbackFilename() {
    const d = new Date();
    const pad = (n: number) => String(n).padStart(2, '0');
    const ts = `${d.getFullYear()}${pad(d.getMonth() + 1)}${pad(d.getDate())}${pad(d.getHours())}${pad(d.getMinutes())}${pad(d.getSeconds())}`;
    return `octopus-export-${ts}.json`;
}

async function downloadBlob(blob: Blob, filename: string) {
    const url = URL.createObjectURL(blob);
    try {
        const a = document.createElement('a');
        a.href = url;
        a.download = filename;
        document.body.appendChild(a);
        a.click();
        a.remove();
    } finally {
        URL.revokeObjectURL(url);
    }
}

/**
 * 导出数据库（下载 JSON 文件）
 *
 * 本接口直接返回原始 JSON 文件流（Content-Disposition: attachment），
 * 不使用管理端标准 {code, message, data} envelope，因此用原生 fetch + blob
 * 消费，不走 apiClient.get<T> 的 handleResponse 自动解包。
 */
export function useExportDB() {
    return useMutation({
        mutationFn: async (options: DBExportOptions = {}) => {
            const params = new URLSearchParams();
            params.set('include_logs', String(!!options.include_logs));
            params.set('include_stats', String(!!options.include_stats));

            // 下载型接口不使用标准 envelope——直接 fetch + blob，不经过 apiClient
            const res = await fetch(`${API_BASE_URL}/api/v1/setting/export?${params.toString()}`, {
                method: 'GET',
                headers: {
                    Authorization: getAuthHeader(),
                },
            });

            if (!res.ok) {
                const text = await res.text();
                throw new Error(text || res.statusText);
            }

            // 响应体是原始 JSON dump 文件，按 blob 消费触发浏览器下载
            const blob = await res.blob();
            const filename = parseFilename(res.headers.get('content-disposition')) || exportFallbackFilename();
            await downloadBlob(blob, filename);
            return { filename };
        },
        onError: (error) => {
            logger.error('导出数据库失败:', error);
        },
    });
}

/**
 * 导入数据库（上传 JSON 文件，支持增量/完整导入）
 */
export function useImportDB() {
    return useMutation({
        mutationFn: async ({ file, mode, channelMapping }: {
            file: File;
            mode: 'incremental' | 'full';
            channelMapping?: DBChannelMappingInput;
        }) => {
            const form = new FormData();
            form.append('file', file);

            const params = new URLSearchParams();
            params.set('mode', mode);
            const serializedMapping = serializeChannelMapping(channelMapping);
            if (serializedMapping !== undefined) params.set('channel_mapping', serializedMapping);

            const res = await fetch(`${API_BASE_URL}/api/v1/setting/import?${params.toString()}`, {
                method: 'POST',
                headers: {
                    Authorization: getAuthHeader(),
                },
                body: form,
            });

            const contentType = res.headers.get('content-type') || '';
            const isJson = contentType.includes('application/json');
            const data = isJson ? await res.json() : await res.text();

            if (!res.ok) {
                const message = getMessageField(data) ?? (typeof data === 'string' ? data : res.statusText);
                throw new Error(message);
            }

            const nested = getDataField<DBImportResult>(data);
            return nested ?? (data as DBImportResult);
        },
        onError: (error) => {
            logger.error('导入数据库失败:', error);
        },
    });
}

/**
 * 导入预检（v6）：只解析 sections 清单和通道 UID 映射，不写数据库。
 */
export function usePreviewImportDB() {
    return useMutation({
        mutationFn: async ({ file, mode, channelMapping }: {
            file: File;
            mode: 'incremental' | 'full';
            channelMapping?: DBChannelMappingInput;
        }) => {
            const form = new FormData();
            form.append('file', file);

            const params = new URLSearchParams();
            params.set('mode', mode);
            params.set('preview', 'true');
            const serializedMapping = serializeChannelMapping(channelMapping);
            if (serializedMapping !== undefined) params.set('channel_mapping', serializedMapping);

            const res = await fetch(`${API_BASE_URL}/api/v1/setting/import?${params.toString()}`, {
                method: 'POST',
                headers: {
                    Authorization: getAuthHeader(),
                },
                body: form,
            });

            const contentType = res.headers.get('content-type') || '';
            const isJson = contentType.includes('application/json');
            const data = isJson ? await res.json() : await res.text();

            if (!res.ok) {
                const message = getMessageField(data) ?? (typeof data === 'string' ? data : res.statusText);
                throw new Error(message);
            }

            const nested = getDataField<DBImportPreview>(data);
            return nested ?? (data as DBImportPreview);
        },
        onError: (error) => {
            logger.error('导入预检失败:', error);
        },
    });
}

export interface CacheRedisTuning {
    pool_size: number;
    dial_timeout: string;
    read_timeout: string;
}

// Read responses deliberately contain no credentials or certificate paths.
export interface CacheRedisSummary extends CacheRedisTuning {
    addr: string;
    db: number;
    tls: boolean;
}

export interface CacheRedisConfig extends Partial<CacheRedisTuning> {
    addr: string;
    password?: string;
    username?: string;
    db?: number;
    tls?: boolean;
    ca_file?: string;
}

export interface CacheConfig {
    type: '' | 'redis';
    redis: CacheRedisSummary;
    has_saved_connection: boolean;
    has_password: boolean;
    config_source: 'file' | 'environment' | 'deployment' | 'database';
    runtime_backend: 'memory' | 'redis';
    runtime_healthy: boolean;
    runtime_tls: boolean;
    restart_needed: boolean;
    reconnecting: boolean;
}

export interface CacheConfigRequest {
    type: '' | 'redis';
    // Omit redis to keep the stored connection, including its secret fields.
    redis?: CacheRedisConfig;
    tuning?: CacheRedisTuning;
}

export interface CacheConfigResult {
    type: string;
    restart_needed: boolean;
}

/** Read sanitized configuration metadata and the active runtime separately. */
export function useGetCacheConfig() {
    return useQuery({
        queryKey: ['settings', 'cache-config'],
        queryFn: async () => {
            return apiClient.get<CacheConfig>('/api/v1/setting/cache/config');
        },
    });
}

/** Parse on the server without connecting, writing, or activating a backend. */
export function usePreviewCacheConfig() {
    return useMutation({
        mutationFn: async (data: CacheConfigRequest) => {
            return apiClient.post<CacheRedisSummary>('/api/v1/setting/cache/preview', data);
        },
        gcTime: 0,
    });
}

/** PING a temporary connection without saving or changing the active backend. */
export function useTestCacheConnection() {
    return useMutation({
        mutationFn: async (data: CacheConfigRequest) => {
            return apiClient.post<boolean>('/api/v1/setting/cache/test', data);
        },
        gcTime: 0,
    });
}

/** Save to the service database or local file; activation requires a restart. */
export function useSaveCacheConfig() {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: async (data: CacheConfigRequest) => {
            return apiClient.post<CacheConfigResult>('/api/v1/setting/cache/save', data);
        },
        onSuccess: () => queryClient.invalidateQueries({ queryKey: ['settings', 'cache-config'] }),
        gcTime: 0,
    });
}
