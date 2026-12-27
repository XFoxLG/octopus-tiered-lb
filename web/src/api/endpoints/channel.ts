import { totalAccountedTokens } from '../nonchat';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiClient } from '../client';
import { REFETCH_INTERVAL_DEFAULT } from '../constants';
import { logger } from '@/lib/logger';
import { formatCount, formatMoney, formatTime } from '@/lib/utils';
import { StatsChannel, type StatsMetricsFormatted } from './stats';
import { type GroupTestProgress } from './group';
import type { RelayNetworkDiagnostics, RelayTaskDiagnostics } from './log';
import type { ProxyMode } from './proxy-pool';

/**
 * 渠道代理模式（渠道无上级实体，不支持 inherit）
 */
export type ChannelProxyMode = Exclude<ProxyMode, 'inherit'>;
/**
 * 渠道类型枚举
 */
export enum ChannelType {
    OpenAIChat = 0,
    OpenAIResponse = 1,
    Anthropic = 2,
    Gemini = 3,
    Volcengine = 4,
    OpenAIEmbedding = 5,
    MiMoChat = 6,
    Cloudflare = 7,
}

/**
 * 自动分组类型枚举
 */
export enum AutoGroupType {
    None = 0,   // 不自动分组
    Fuzzy = 1,  // 模糊匹配
    Exact = 2,  // 准确匹配
    Regex = 3,  // 正则匹配
}

export enum RequestRewriteProfile {
    Preserve = 'preserve',
    OpenAIChatCompat = 'openai_chat_compat',
}

export enum RequestRewriteHeaderProfile {
    None = '',
    Codex = 'codex',
}

export enum ToolRoleStrategy {
    Keep = 'keep',
    StringifyToUser = 'stringify_to_user',
}

export enum SystemMessageStrategy {
    Keep = 'keep',
    Merge = 'merge',
}

export type RequestRewriteConfig = {
    enabled: boolean;
    profile?: RequestRewriteProfile | null;
    tool_role_strategy?: ToolRoleStrategy | null;
    system_message_strategy?: SystemMessageStrategy | null;
    header_profile?: RequestRewriteHeaderProfile | '' | null;
};

export type BaseUrl = {
    url: string;
    delay: number;
    suffix_mode?: 'auto' | 'openai_compat' | 'anthropic' | 'gemini' | 'volcengine' | 'custom' | '';
    /**
     * 这条地址服务于哪种上游协议。多协议渠道可把不同协议绑到不同地址
     * （如火山方舟：OpenAI 兼容在 /api/v3、Anthropic 兼容在 /api/compatible）。
     * 留空 = 通用地址，兼容单地址渠道。
     */
    protocol?: UpstreamProtocol | '';
};

/**
 * 渠道级上游协议。与后端 model.UpstreamProtocol 保持同一套词汇。
 * 顺序即优先级，由用户在渠道表单里拖拽决定。
 */
export type UpstreamProtocol =
    | 'chat'
    | 'responses'
    | 'messages'
    | 'chat_only'
    | 'responses_only'
    | 'messages_only'
    | 'passthrough'
    | 'raw';

/** 协议下拉/拖拽的展示顺序，与后端 upstreamProtocolOrder 对齐。 */
export const UPSTREAM_PROTOCOL_OPTIONS: readonly UpstreamProtocol[] = [
    'chat',
    'responses',
    'messages',
    'chat_only',
    'responses_only',
    'messages_only',
    'passthrough',
    'raw',
] as const;

/** 渠道级推理缓冲策略；空串 = 跟随分组。 */
export type ChannelReasoningBufferStrategy = '' | 'buffer' | 'immediate';
export type ChannelErrorPresentationMode = 'gateway' | 'passthrough';

export type CustomHeader = {
    header_key: string;
    header_value: string;
};

export type EndpointProtocol = 'chat' | 'responses' | 'messages' | 'gemini' | 'embeddings' | 'cloudflare' | 'volcengine' | 'codex';
/** Connection-only protocol: rerank uses an exact endpoint and is not part of LLM probe protocol naming. */
export type ChannelEndpointProtocol = EndpointProtocol | 'rerank' | 'image_generation' | 'image_edit';
export type ChannelEndpointTransport = 'direct' | 'catie_tasks' | 'lupi_image_tasks' | 'pipi_image_tasks' | 'sub2api_image_tasks';
export type ChannelEndpoint = {
    id: string;
    protocol: ChannelEndpointProtocol;
    url: string;
    url_mode: 'base' | 'full';
    auth: 'default' | 'bearer' | 'api_key' | 'x_api_key' | 'google' | 'none' | 'legacy';
    compatibility?: '' | 'legacy' | 'mimo' | 'legacy_mimo';
    forward_mode?: '' | 'convert' | 'passthrough' | 'raw';
    transport?: ChannelEndpointTransport;
    task_api_url?: string;
    background_replay?: boolean;
    headers?: CustomHeader[];
};
export type ChannelEndpointConnectivity = {
    endpoint_id: string;
    observed_at: number;
    elapsed_ms: number;
    status_code?: number;
    error_code?: 'timeout' | 'network_error' | 'unsafe_endpoint' | 'request_error';
};
export type ChannelEndpointRequestObservation = {
    endpoint_id: string;
    protocol?: string;
    model?: string;
    attempt: number;
    started_at?: number;
    ended_at?: number;
    http_status?: number;
    status?: string;
    terminal_source?: string;
    error_code?: string;
    network?: RelayNetworkDiagnostics;
};
export type ChannelEndpointDiagnostics = {
    connectivity: ChannelEndpointConnectivity[];
    recent_requests: ChannelEndpointRequestObservation[];
};

export function useChannelConnectionDiagnostics(channelId: number | undefined, enabled = true) {
    return useQuery({
        queryKey: ['channel', channelId, 'connection-diagnostics'],
        queryFn: async ({ signal }) => {
            if (!channelId) return { connectivity: [], recent_requests: [] } satisfies ChannelEndpointDiagnostics;
            return apiClient.get<ChannelEndpointDiagnostics>(
                `/api/v1/channel/${channelId}/connection-diagnostics`,
                undefined,
                true,
                signal,
            );
        },
        enabled: enabled && Boolean(channelId),
        staleTime: 5_000,
        refetchInterval: enabled ? 30_000 : false,
        retry: false,
    });
}
export type ConnectionConfig = {
    version: 1 | 2 | 3;
    selection: 'same_protocol' | 'configured';
    endpoints: ChannelEndpoint[];
    catalog: { endpoint_id?: string; format: 'manual' | 'openai' | 'anthropic' | 'gemini' | 'cloudflare'; url?: string };
};
export type ConnectionMigrationPreview = {
    config?: ConnectionConfig;
    automatic: boolean;
    reason?: string;
    groups?: { name: string; outbound_format: string; endpoint_type: string }[];
};
export function useChannelConnectionPreview(id?: number) {
    return useQuery({
        queryKey: ['channel', 'connection-preview', id],
        enabled: !!id,
        staleTime: 0,
        retry: false,
        meta: { skipGlobalErrorHandler: true },
        queryFn: ({ signal }) => {
            // 预览只是打开编辑表单时的只读辅助，不能拖住表单，也不能重复弹全局错误。
            const timeoutSignal = AbortSignal.timeout(10_000);
            const requestSignal = signal ? AbortSignal.any([signal, timeoutSignal]) : timeoutSignal;
            return apiClient.get<ConnectionMigrationPreview>(`/api/v1/channel/${id}/connection-preview`, undefined, true, requestSignal);
        },
    });
}

export type ChannelKey = {
    id: number;
    channel_id: number;
    enabled: boolean;
    channel_key: string;
    status_code: number;
    last_use_time_stamp: number;
    total_cost: number;
    priority: number;
    remark: string;
    supported_models?: string;
};

export type ChannelGroup = {
    id: number;
    name: string;
    is_default: boolean;
    created_at: number;
    updated_at: number;
};

export type ChannelBatchGroupResult = {
    success_ids: number[];
    failed_items: Array<{ id: number; message: string }>;
};

/**
 * 渠道完整数据（与后端 model.Channel 对齐；数组字段在前端保证为 []）
 */
export type Channel = {
    connection_config?: ConnectionConfig;
    id: number;
    /** 不可变稳定身份，由服务端生成；创建/更新请求不可写入。 */
    channel_uid?: string;
    name: string;
    group_id: number;
    type: ChannelType;
    enabled: boolean;
    base_urls: BaseUrl[];
    keys: ChannelKey[];
    model: string;
    custom_model: string;
    proxy_mode: ChannelProxyMode;
    proxy_config_id?: number | null;
    proxy: boolean;
    auto_sync: boolean;
    anthropic_auto_caching_enabled?: boolean;
    /** 开启后，模型自动同步会逐 key 抓取其支持的模型并回填到每个 key 的 supported_models */
    auto_sync_key_models?: boolean;
    auto_group: AutoGroupType;
    skip_model_test: boolean;
    disposable: boolean;
    expire_at?: string | null;
    key_selection_strategy: string;
    custom_header: CustomHeader[];
    param_override?: string | null;
    outbound_format_override?: string;
    /** 渠道声明的上游协议（有序）。空数组 = 沿用分组 outbound_format。 */
    upstream_protocols?: UpstreamProtocol[];
    /**
     * 渠道级超时覆盖（秒）。0 = 跟随分组（默认，也是 Go 零值）；
     * -1 = 显式关闭该看门狗；>0 = 秒数。
     */
    first_token_time_out?: number;
    attempt_time_out?: number;
    stream_idle_timeout?: number;
    /** 渠道级推理缓冲策略；空串 = 跟随分组。 */
    reasoning_buffer_strategy?: ChannelReasoningBufferStrategy;
    channel_proxy?: string | null;
    request_rewrite?: RequestRewriteConfig | null;
    relay_log_raw_sse_until?: number;
    match_regex?: string | null;
    key_health_passed?: boolean | null;
    key_health_all_failed?: boolean | null;
    key_health_at?: number;
    max_concurrency?: number;
    rpm_limit?: number;
    retryable_status_codes?: string;
    retryable_keywords?: string;
    non_retryable_status_codes?: string;
    error_message_template?: string;
    error_presentation_mode?: ChannelErrorPresentationMode;
    stats?: StatsChannel;
};

// Internal type: backend may return null for slice fields; normalize to [] in select()
type ChannelServer = Omit<Channel, 'base_urls' | 'custom_header' | 'keys'> & {
    base_urls: BaseUrl[] | null;
    custom_header: CustomHeader[] | null;
    keys: ChannelKey[] | null;
};

/**
 * 创建渠道请求：必填字段 + 可选字段
 */
export type CreateChannelRequest = {
    connection_config?: ConnectionConfig;
    name: string;
    group_id?: number;
    type: ChannelType;
    enabled?: boolean;
    base_urls: BaseUrl[];
    keys: Array<Pick<ChannelKey, 'enabled' | 'channel_key' | 'priority' | 'remark' | 'supported_models'>>;
    model: string;
    custom_model?: string;
    proxy_mode?: ChannelProxyMode;
    proxy_config_id?: number | null;
    proxy?: boolean;
    auto_sync?: boolean;
    anthropic_auto_caching_enabled?: boolean;
    auto_sync_key_models?: boolean;
    skip_model_test?: boolean;
    disposable?: boolean;
    expire_at?: string | null;
    key_selection_strategy?: string;
    auto_group?: AutoGroupType;
    custom_header?: CustomHeader[];
    channel_proxy?: string | null;
    param_override?: string | null;
    outbound_format_override?: string;
    upstream_protocols?: UpstreamProtocol[];
    first_token_time_out?: number;
    attempt_time_out?: number;
    stream_idle_timeout?: number;
    reasoning_buffer_strategy?: ChannelReasoningBufferStrategy;
    request_rewrite?: RequestRewriteConfig;
    relay_log_raw_sse_until?: number;
    match_regex?: string | null;
    max_concurrency?: number;
    rpm_limit?: number;
    retryable_status_codes?: string;
    retryable_keywords?: string;
    non_retryable_status_codes?: string;
    error_message_template?: string;
    error_presentation_mode?: ChannelErrorPresentationMode;
};

/**
 * 更新渠道请求：id + 可选字段 + keys diff
 */
export type UpdateChannelRequest = {
    connection_config?: ConnectionConfig;
    id: number;
    name?: string;
    group_id?: number;
    type?: ChannelType;
    enabled?: boolean;
    base_urls?: BaseUrl[];
    model?: string;
    custom_model?: string;
    proxy_mode?: ChannelProxyMode;
    proxy_config_id?: number | null;
    proxy?: boolean;
    auto_sync?: boolean;
    anthropic_auto_caching_enabled?: boolean;
    auto_sync_key_models?: boolean;
    key_selection_strategy?: string;
    skip_model_test?: boolean;
    disposable?: boolean;
    expire_at?: string | null;
    auto_group?: AutoGroupType;
    custom_header?: CustomHeader[];
    channel_proxy?: string | null;
    param_override?: string | null;
    outbound_format_override?: string;
    upstream_protocols?: UpstreamProtocol[];
    first_token_time_out?: number;
    attempt_time_out?: number;
    stream_idle_timeout?: number;
    reasoning_buffer_strategy?: ChannelReasoningBufferStrategy;
    request_rewrite?: RequestRewriteConfig;
    relay_log_raw_sse_until?: number;
    match_regex?: string | null;
    max_concurrency?: number;
    rpm_limit?: number;
    retryable_status_codes?: string;
    retryable_keywords?: string;
    non_retryable_status_codes?: string;
    error_message_template?: string;
    error_presentation_mode?: ChannelErrorPresentationMode;
    // keys diff
    keys_to_add?: Array<Pick<ChannelKey, 'enabled' | 'channel_key' | 'priority' | 'remark' | 'supported_models'>>;
    keys_to_update?: Array<{ id: number; enabled?: boolean; channel_key?: string; priority?: number; remark?: string; supported_models?: string }>;
    keys_to_delete?: number[];
};

export type FetchModelRequest = {
    connection_config?: ConnectionConfig;
    type: ChannelType;
    base_urls: BaseUrl[];
    // id / remark 为可选：按 key 抓取时一并上传，后端在结果的 key_id / key_remark 里原样回传，
    // 供前端把抓取结果精确回填到对应表单 key（参见 key-model-fill.ts）。
    keys: Array<Pick<ChannelKey, 'enabled' | 'channel_key'> & { id?: number; remark?: string }>;
    proxy_mode?: ChannelProxyMode;
    proxy_config_id?: number | null;
    proxy?: boolean;
    channel_proxy?: string | null;
    match_regex?: string | null;
    custom_header?: CustomHeader[];
};

export type TestChannelResult = {
    endpoint_id?: string;
    protocol?: EndpointProtocol;
    model_name?: string;
    base_url: string;
    key_remark?: string;
    key_masked?: string;
    status_code: number;
    passed: boolean;
    latency_ms: number;
    message?: string;
    response_body?: string;
};

export type TestChannelSummary = {
    passed: boolean;
    results: TestChannelResult[];
};

export type KeyModelResult = {
    /** 对应 channel_keys.id；未保存的新 key 可能为 0 或缺省 */
    key_id?: number;
    key_remark?: string;
    key_masked?: string;
    models: string[];
    status_code: number;
    passed: boolean;
    message?: string;
};

export type FetchModelsPerKeyResponse = {
    results: KeyModelResult[];
    all_models: string[];
};

/**
 * 获取渠道列表 Hook
 *
 * @example
 * const { data: channels, isLoading, error } = useChannelList();
 *
 * if (isLoading) return <Loading />;
 * if (error) return <Error message={error.message} />;
 *
 * channels?.forEach(channel => console.log(channel.raw.name));
 */
export function useChannelList() {
    return useQuery({
        queryKey: ['channels', 'list'],
        queryFn: async () => {
            return apiClient.get<ChannelServer[]>('/api/v1/channel/list');
        },
        select: (data) => data.map((item) => ({
            raw: ({
                ...item,
                base_urls: item.base_urls ?? [],
                custom_header: item.custom_header ?? [],
                keys: item.keys ?? [],
            }) satisfies Channel,
            formatted: {
                non_chat: item.stats,
                input_token: formatCount(item.stats?.input_token ?? 0),
                output_token: formatCount(item.stats?.output_token ?? 0),
                total_token: formatCount(totalAccountedTokens(item.stats)),
                input_cost: formatMoney(item.stats?.input_cost ?? 0),
                output_cost: formatMoney(item.stats?.output_cost ?? 0),
                total_cost: formatMoney((item.stats?.input_cost ?? 0) + (item.stats?.output_cost ?? 0)),
                request_success: formatCount(item.stats?.request_success ?? 0),
                request_failed: formatCount(item.stats?.request_failed ?? 0),
                wait_time: formatTime(item.stats?.wait_time ?? 0),
                latency_p50: formatTime(item.stats?.latency_p50 ?? 0),
                latency_p95: formatTime(item.stats?.latency_p95 ?? 0),
                latency_p99: formatTime(item.stats?.latency_p99 ?? 0),
                ftut_avg: formatTime(item.stats?.ftut_avg ?? 0),
                ftut_p50: formatTime(item.stats?.ftut_p50 ?? 0),
                ftut_p95: formatTime(item.stats?.ftut_p95 ?? 0),
                ftut_p99: formatTime(item.stats?.ftut_p99 ?? 0),
                histogram_lt_100: formatCount(item.stats?.histogram_lt_100 ?? 0),
                histogram_100_500: formatCount(item.stats?.histogram_100_500 ?? 0),
                histogram_500_1k: formatCount(item.stats?.histogram_500_1k ?? 0),
                histogram_1k_5k: formatCount(item.stats?.histogram_1k_5k ?? 0),
                histogram_gt_5k: formatCount(item.stats?.histogram_gt_5k ?? 0),
                request_count: formatCount((item.stats?.request_success ?? 0) + (item.stats?.request_failed ?? 0)),
            }
        })) as Array<{ raw: Channel; formatted: StatsMetricsFormatted }>,
        refetchInterval: REFETCH_INTERVAL_DEFAULT,
    });
}

/**
 * 创建渠道 Hook
 * 
 * @example
 * const createChannel = useCreateChannel();
 * 
 * createChannel.mutate({
 *   name: 'OpenAI',
 *   type: ChannelType.OpenAIChat,
 *   base_urls: [{ url: 'https://api.openai.com', delay: 0 }],
 *   keys: [{ enabled: true, channel_key: 'sk-xxx' }],
 *   model: 'gpt-4',
 * });
 */
export function useCreateChannel() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: CreateChannelRequest) => {
            return apiClient.post<ChannelServer>('/api/v1/channel/create', data);
        },
        onSuccess: (data) => {
            logger.log('渠道创建成功:', data);
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'market'] });
        },
        onError: (error) => {
            logger.error('渠道创建失败:', error);
        },
    });
}

export function useChannelGroupList() {
    return useQuery({
        queryKey: ['channel-groups', 'list'],
        queryFn: async () => {
            return apiClient.get<ChannelGroup[]>('/api/v1/channel/group/list');
        },
    });
}

export function useCreateChannelGroup() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: { name: string }) => {
            return apiClient.post<ChannelGroup>('/api/v1/channel/group/create', data);
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ['channel-groups', 'list'] });
        },
    });
}

export function useUpdateChannelGroup() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: { id: number; name: string }) => {
            return apiClient.post<ChannelGroup>('/api/v1/channel/group/update', data);
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ['channel-groups', 'list'] });
        },
    });
}

export function useDeleteChannelGroup() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (id: number) => {
            return apiClient.delete<null>(`/api/v1/channel/group/delete/${id}`);
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ['channel-groups', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
        },
    });
}

/**
 * 更新渠道 Hook
 * 
 * @example
 * const updateChannel = useUpdateChannel();
 * 
 * updateChannel.mutate({
 *   id: 1,
 *   name: 'OpenAI Updated',
 *   type: ChannelType.OpenAIChat,
 *   enabled: true,
 *   base_urls: [{ url: 'https://api.openai.com', delay: 0 }],
 *   keys_to_add: [{ enabled: true, channel_key: 'sk-xxx' }],
 *   model: 'gpt-4-turbo',
 *   proxy: false,
 * });
 */
export function useUpdateChannel() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: UpdateChannelRequest) => {
            return apiClient.post<ChannelServer>('/api/v1/channel/update', data);
        },
        onSuccess: (data) => {
            logger.log('渠道更新成功:', data);
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'market'] });
        },
        onError: (error) => {
            logger.error('渠道更新失败:', error);
        },
    });
}

/**
 * 删除渠道 Hook
 * 
 * @example
 * const deleteChannel = useDeleteChannel();
 * 
 * deleteChannel.mutate(1); // 删除 ID 为 1 的渠道
 */
export function useDeleteChannel() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (id: number) => {
            return apiClient.delete<null>(`/api/v1/channel/delete/${id}`);
        },
        onSuccess: () => {
            logger.log('渠道删除成功');
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'market'] });
        },
        onError: (error) => {
            logger.error('渠道删除失败:', error);
        },
    });
}

/**
 * 批量设置渠道分组 Hook
 *
 * 将选中的多个渠道统一移动到同一个目标分组（覆盖原有分组）。
 *
 * @example
 * const batchSetGroup = useBatchSetChannelGroup();
 * batchSetGroup.mutate({ ids: [1, 2, 3], group_id: 5 });
 */
export function useBatchSetChannelGroup() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: { ids: number[]; group_id: number }) => {
            return apiClient.post<ChannelBatchGroupResult>('/api/v1/channel/batch-group', data);
        },
        onSuccess: () => {
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['channel-groups', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'market'] });
        },
        onError: (error) => {
            logger.error('渠道批量分组失败:', error);
        },
    });
}

/**
 * 启用/禁用渠道 Hook
 * 
 * @example
 * const enableChannel = useEnableChannel();
 * 
 * enableChannel.mutate({ id: 1, enabled: true }); // 启用 ID 为 1 的渠道
 * enableChannel.mutate({ id: 1, enabled: false }); // 禁用 ID 为 1 的渠道
 */
export function useEnableChannel() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async (data: { id: number; enabled: boolean }) => {
            return apiClient.post<null>('/api/v1/channel/enable', data);
        },
        onSuccess: () => {
            logger.log('渠道状态更新成功');
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'market'] });
        },
        onError: (error) => {
            logger.error('渠道状态更新失败:', error);
        },
    });
}

/**
 * 获取渠道模型列表 Hook
 * 
 * @example
 * const fetchModel = useFetchModel();
 * 
 * fetchModel.mutate({
 *   type: ChannelType.OpenAIChat,
 *   base_urls: [{ url: 'https://api.openai.com', delay: 0 }],
 *   keys: [{ enabled: true, channel_key: 'sk-xxx' }],
 *   proxy: false,
 * });
 * 
 * // 在 onSuccess 中获取模型列表
 * fetchModel.data // ['gpt-4', 'gpt-3.5-turbo', ...]
 */
export function useFetchModel() {
    return useMutation({
        mutationFn: async (data: FetchModelRequest) => {
            return apiClient.post<string[]>('/api/v1/channel/fetch-model', data);
        },
        onSuccess: (data) => {
            logger.log('模型列表获取成功:', data);
        },
        onError: (error) => {
            logger.error('模型列表获取失败:', error);
        },
    });
}

/**
 * 按 key 逐个拉取模型列表 Hook。
 * 后端路由: POST /api/v1/channel/fetch-models-per-key
 * 返回每个 key 的模型列表和所有模型的并集。
 *
 * @example
 * const fetchModelsPerKey = useFetchModelsPerKey();
 * fetchModelsPerKey.mutate({
 *   type: ChannelType.OpenAIChat,
 *   base_urls: [{ url: 'https://api.openai.com', delay: 0 }],
 *   keys: [{ enabled: true, channel_key: 'sk-xxx' }],
 * });
 * // fetchModelsPerKey.data.results[0] -> { key_masked: 'sk-o...0001', models: [...], passed: true }
 * // fetchModelsPerKey.data.all_models -> ['gpt-4o', 'gpt-4.1', ...]
 */
export function useFetchModelsPerKey() {
    return useMutation({
        mutationFn: async (data: FetchModelRequest) => {
            return apiClient.post<FetchModelsPerKeyResponse>('/api/v1/channel/fetch-models-per-key', data);
        },
        onSuccess: (data) => {
            logger.log('按 key 模型列表获取成功:', data);
        },
        onError: (error) => {
            logger.error('按 key 模型列表获取失败:', error);
        },
    });
}

/**
 * 渠道能力探测（手动触发，无后台定时）。
 *
 * 后端路由：
 *   POST /api/v1/channel/:id/probe           跑一次探测（协议层 + 能力层）
 *   POST /api/v1/channel/:id/probe/apply     把某次结果应用回渠道（只加不减）
 *   GET  /api/v1/channel/:id/probe/history   探测历史
 *   GET  /api/v1/channel/:id/capabilities    渠道×模型能力结论
 */

/** 单项探测判定。只有 pass / unsupported 会被允许写入配置。 */
export type ProbeVerdict = 'pass' | 'fail' | 'unsupported' | 'unknown';

export type ProbeKind = 'protocol' | 'capability';

export type ChannelProbeEvidence = {
    source?: 'saved' | 'draft';
    configuration_fingerprint?: string;
    transport?: string;
    endpoint_id?: string;
    endpoint_url?: string;
    protocol?: ChannelEndpointProtocol;
    model?: string;
    key_scope?: string;
    key_id?: number;
    network?: RelayNetworkDiagnostics;
    request_stream?: boolean;
    request_budget_ms?: number;
    request_started_at?: string;
    request_start_to_dispatch_ms?: number;
    response_headers_ms?: number;
    first_body_byte_ms?: number;
    first_effective_output_ms?: number;
    response_complete_ms?: number;
    terminal_ms?: number;
    effective_event_count?: number;
    response_bytes?: number;
    terminal_observed?: boolean;
    terminal_kind?: string;
    generation_state?: 'completed' | 'content_filter' | 'length' | 'incomplete' | 'failed' | 'unknown';
    done_observed?: boolean;
    finish_reasons?: Record<string, string>;
    chat_expected_choices?: number;
    chat_completed_choices?: number;
    read_state?: string;
    parse_state?: string;
    response_truncated?: boolean;
    task?: RelayTaskDiagnostics;
};

export type ChannelProbeResult = {
    endpoint_id?: string;
    /** Actual protocol for a new run; older history may not contain it. */
    protocol?: EndpointProtocol;
    id: number;
    run_id: number;
    channel_id: number;
    model_name: string;
    kind: ProbeKind;
    item: string;
    verdict: ProbeVerdict;
    status_code?: number;
    latency_ms?: number;
    summary?: string;
    /** 已脱敏的上游回显片段；绝不包含密钥。 */
    detail?: string;
    /** Optional observations for rows created after evidence migration 084. */
    evidence?: ChannelProbeEvidence;
    created_at?: string;
};

export type ChannelProbeRun = {
    id: number;
    channel_id: number;
    model_name: string;
    key_id: number;
    started_at: string;
    ended_at: string;
    summary?: string;
    applied: boolean;
    applied_at?: string;
    created_at?: string;
    results?: ChannelProbeResult[];
};

export type ChannelProbeApplyResult = {
    added_protocols: string[];
    capabilities: number;
};

export type ChannelModelCapability = {
    id: number;
    channel_id: number;
    /** 稳定渠道身份；旧孤儿证据可能带 legacy-channel-<id> 前缀。 */
    channel_uid?: string;
    /** 为空表示旧式渠道范围，而不是猜出来的 endpoint。 */
    endpoint_id?: string;
    /** 为空表示历史记录没有实际协议证据。 */
    protocol?: string;
    model_name: string;
    capability: 'tool_calling' | 'structured_output' | 'web_search' | 'streaming';
    supported: boolean;
    source: string;
    probe_key_id: number;
    configuration_fingerprint?: string;
    stale: boolean;
    stale_at?: string;
    stale_reason?: string;
    probed_at: string;
    updated_at: string;
};

export type StartChannelProbeRequest = {
    model_name: string;
    /** 指定用哪个 Key（下标）；负值或省略 = 由后端挑一个可用 Key。 */
    key_index?: number;
    /** 显式确认"即使渠道标记了禁止测活也要探测"。 */
    allow_skip_model_test?: boolean;
};

export function useChannelProbe() {
    return useMutation({
        mutationFn: async ({ channelId, request, signal }: { channelId: number; request: StartChannelProbeRequest; signal?: AbortSignal }) => {
            return apiClient.post<ChannelProbeRun>(`/api/v1/channel/${channelId}/probe`, request, undefined, true, signal);
        },
        onError: (error) => {
            logger.error('渠道能力探测失败:', error);
        },
    });
}

export function useApplyChannelProbe() {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: async ({ channelId, runId }: { channelId: number; runId: number }) => {
            return apiClient.post<ChannelProbeApplyResult>(`/api/v1/channel/${channelId}/probe/apply`, { run_id: runId });
        },
        onSuccess: () => {
            // 应用会改写渠道协议声明与能力表，两处缓存都要失效，
            // 否则界面会继续显示旧配置，用户以为没生效。
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['channel'] });
        },
        onError: (error) => {
            logger.error('应用探测结果失败:', error);
        },
    });
}

export function useChannelProbeHistory(channelId: number | undefined, enabled = true) {
    return useQuery({
        queryKey: ['channel', channelId, 'probe-history'],
        queryFn: async () => {
            if (!channelId) return [] as ChannelProbeRun[];
            return apiClient.get<ChannelProbeRun[]>(`/api/v1/channel/${channelId}/probe/history`);
        },
        enabled: enabled && Boolean(channelId),
    });
}

export function useChannelCapabilities(channelId: number | undefined, modelName?: string, enabled = true, includeStale = false) {
    return useQuery({
        queryKey: ['channel', channelId, 'capabilities', modelName ?? '', includeStale],
        queryFn: async () => {
            if (!channelId) return [] as ChannelModelCapability[];
            const params = new URLSearchParams();
            if (modelName) params.set('model', modelName);
            if (includeStale) params.set('include_stale', 'true');
            const query = params.toString();
            const suffix = query ? `?${query}` : '';
            return apiClient.get<ChannelModelCapability[]>(`/api/v1/channel/${channelId}/capabilities${suffix}`);
        },
        enabled: enabled && Boolean(channelId),
    });
}

export function useTestChannel() {
    return useMutation({
        mutationFn: async (data: CreateChannelRequest | UpdateChannelRequest | FetchModelRequest) => {
            return apiClient.post<TestChannelSummary>('/api/v1/channel/test', data);
        },
        onSuccess: (data) => {
            logger.log('渠道测试成功:', data);
        },
        onError: (error) => {
            logger.error('渠道测试失败:', error);
        },
    });
}

/**
 * 检查指定渠道当前已保存的全部 key 的连通性 Hook。
 * 后端按该渠道的 base_urls × keys 组合逐一探测，返回与 /test 相同的汇总结构。
 * summary.passed === false 表示没有任何可用组合（全部 key 都不可用）。
 *
 * @example
 * const checkKeys = useCheckChannelKeys();
 * const summary = await checkKeys.mutateAsync({ id: channelId });
 * if (!summary.passed) { // 提示可删除该渠道 }
 */
export function useCheckChannelKeys() {
    return useMutation({
        // signal：关闭测试弹窗时中止在途检查（后端只读探测，可安全取消）。
        mutationFn: async ({ id, signal }: { id: number; signal?: AbortSignal }) => {
            return apiClient.post<TestChannelSummary>(`/api/v1/channel/check-keys/${id}`, undefined, undefined, true, signal);
        },
        onError: (error) => {
            logger.error('渠道 key 检查失败:', error);
        },
    });
}

/**
 * 单独测试某渠道中某模型的请求参数。
 *
 * 后端复用分组探测管道，对指定的 (channel, model, endpoint_type) 组合发起一次真实的
 * chat/embedding 探测请求（最多重试 3 次）。异步执行，立即返回进度 ID，
 * 调用方通过 useGroupTestProgress(progress.id) 轮询结果。
 *
 * endpoint_type 推荐按渠道类型传入：OpenAIEmbedding 渠道传 "embeddings"，
 * 其余聊天类渠道传 "*"（all）。
 */
export type ChannelModelTestRequest = {
    channel_id: number;
    model_name: string;
    endpoint_type: string;
};

/**
 * 测试指定渠道的指定模型 Hook。
 *
 * 后端路由: POST /api/v1/channel/test-model
 *
 * @example
 * const testChannelModel = useTestChannelModel();
 * const progress = await testChannelModel.mutateAsync({
 *   channel_id: 1,
 *   model_name: 'gpt-4o',
 *   endpoint_type: '*',
 * });
 * // 用 useGroupTestProgress(progress.id) 轮询进度
 */
export function useTestChannelModel() {
    return useMutation({
        mutationFn: async (data: ChannelModelTestRequest) => {
            return apiClient.post<GroupTestProgress>('/api/v1/channel/test-model', data);
        },
        onSuccess: (data) => {
            logger.log('渠道模型测试已启动:', data);
        },
        onError: (error) => {
            logger.error('渠道模型测试启动失败:', error);
        },
    });
}

/**
 * 获取渠道最后同步时间 Hook
 *
 * @example
 * const lastSyncTime = useLastSyncTime();
 *
 * if (lastSyncTime) {
 *   console.log('最后同步时间:', new Date(lastSyncTime).toLocaleString());
 * }
 */
export function useLastSyncTime() {
    return useQuery({
        queryKey: ['channels', 'last-sync-time'],
        queryFn: async () => {
            return apiClient.get<string>('/api/v1/channel/last-sync-time');
        },
        refetchInterval: REFETCH_INTERVAL_DEFAULT,
    });
}
/**
 * 同步渠道 Hook
 * 
 * @example
 * const syncChannel = useSyncChannel();
 * 
 * syncChannel.mutate();
 */
export function useSyncChannel() {
    const queryClient = useQueryClient();
    return useMutation({
        mutationFn: async () => {
            return apiClient.post<null>('/api/v1/channel/sync');
        },
        onSuccess: () => {
            logger.log('渠道同步成功');
            queryClient.invalidateQueries({ queryKey: ['channels', 'list'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'channel'] });
            queryClient.invalidateQueries({ queryKey: ['models', 'market'] });
            queryClient.invalidateQueries({ queryKey: ['channels', 'last-sync-time'] });
        },
        onError: (error) => {
            logger.error('渠道同步失败:', error);
        },
    });
}
