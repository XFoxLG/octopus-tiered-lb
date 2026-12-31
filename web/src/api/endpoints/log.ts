import type { NonChatMetrics, NonChatUsageSummary, NonChatUsageEvidence } from '../nonchat';
import type { ChannelEndpointTransport, ChannelProbeEvidence } from './channel';
import type { InfiniteData } from '@tanstack/react-query';
import { useInfiniteQuery, useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { apiClient, API_BASE_URL } from '../client';
import { HttpStatus, type ApiError } from '../types';
import { logger } from '@/lib/logger';
import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore } from 'react';
import { useAuthStore } from './user';
import { exactId, withExactId, compareExactIds } from '@/lib/exact-id';
import { mergeLogPages, mergeLogHead, mergeLiveRequest, visibleLiveRequests, withIdleDeadline } from '@/lib/log-stream-state';

const LOG_STREAM_HEARTBEAT_TIMEOUT_MS = 35_000;

/**
 * 尝试状态
 */
export type AttemptStatus = 'success' | 'failed' | 'cancelled' | 'circuit_break' | 'skipped';

/**
 * 单次渠道尝试信息
 */
export interface ChannelAttempt {
    channel_id: number;
    channel_key_id?: number;
    channel_name: string;
    model_name: string;
    adapter_type?: string;   // 适配器类型: response, chat, anthropic, gemini 等
    attempt_num: number;    // 第几次尝试
    status: AttemptStatus;
    http_status?: number;
    request_prepared?: boolean;
    send_started?: boolean;
    request_bytes?: number;
    request_complete?: boolean;
    response_received?: boolean;
    response_bytes?: number;
    response_complete?: boolean;
    duration: number;       // 耗时(毫秒)
    sticky?: boolean;
    msg?: string;
}

/**
 * 日志数据（列表条目，不含 request_content / response_content）
 */
export interface RelayLog extends NonChatMetrics {
	transport?: ChannelEndpointTransport;
    non_chat_usage?: NonChatUsageSummary;
    id: string | number;
    id_str?: string;
    trace_id?: string;
    time: number;                // 时间戳
    request_model_name: string;  // 请求模型名称
    request_api_key_id?: number;   // 请求使用的 API Key ID
    request_api_key_name?: string; // 请求使用的 API Key 名称
    client_ip?: string;          // 客户端 IP
    reported_client_ip?: string;         // 展示轨来源 IP（转发头解析，仅展示）
    reported_client_ip_source?: string;  // 来源头标注: cf-connecting-ip | x-forwarded-for | none
    user_agent?: string;         // 客户端自报 User-Agent（详情页展示来源）
    endpoint_type?: string;      // 命中的端点分类
    channel: number;             // 实际使用的渠道ID
    channel_name: string;        // 渠道名称
    actual_model_name: string;   // 实际使用模型名称
    upstream_model?: string;     // 上游响应自报模型（有则记；v2.9.0 一致性标记）
    input_tokens: number;        // 输入Token
    output_tokens: number;       // 输出Token
    input_tokens_est?: number;   // 输入 Token 估算（仅上游漏报时 >0；0/缺失=未估算，v2.8.13）
    output_tokens_est?: number;  // 输出 Token 估算（仅上游漏报时 >0；0/缺失=未估算，v2.8.13）
    image_count?: number;        // 客户端请求内的图片数量（0/缺失=无图；v2.8.14 含图标注）
    semantic_cache_hit?: boolean;// 语义缓存命中
    cache_read_tokens?: number;  // 提供方提示缓存命中 Token
    cache_write_tokens?: number;
    reasoning_effort?: string;   // 出站最终思考强度
    reasoning_tokens?: number;   // 上游返回的思考 Token（确定性）
    reasoning_chars?: number;    // 思考文本字符数（无官方 token 时的估算回退）
    usage_state?: string;        // 用量可信度标注（reported/成因），空=历史行无标注
    // Unix 毫秒；0/缺失表示该里程碑未被观测到（例如非流式请求）。
    upstream_first_visible_at?: number; // 收到上游首个可见内容的时刻
    client_first_flush_at?: number;     // 网关第一次成功 Write+Flush 给客户端的时刻
    ftut: number;                // 首字时间(毫秒)
    use_time: number;            // 总用时(毫秒)
    cost: number;                // 消耗费用
    billing_window?: string;     // 计费窗口（DeepSeek 峰谷: peak/offpeak，其余为空）
    http_status?: number;
    generation_outcome?: 'success' | 'failed' | 'not_started' | 'cache_hit' | 'session_replay' | 'unknown';
    upstream_outcome?: 'success' | 'failed' | 'none' | 'unknown';
    persistence_state?: 'pending' | 'ready' | 'unavailable';
    client_delivery_state?: 'writer_accepted' | 'partial' | 'not_started' | 'unknown';
    termination_cause?: string;
    provider_termination_reason?: string;
    client_write_bytes?: number;
    client_write_complete?: boolean;
    content_state?: RelayLogContentState;
    error: string;               // 错误信息
    attempts?: ChannelAttempt[]; // 所有尝试记录
    total_attempts?: number;     // 总尝试次数
    is_test?: boolean;           // 是否为测试请求日志（issue #82）
}

/**
 * 日志详情（包含 request_content 和 response_content）
 */
export type RelayLogContentState = 'pending' | 'ready' | 'expired' | 'unavailable' | 'disabled';

export type RelayLogBoundary = 'client_ingress' | 'upstream_request' | 'upstream_response' | 'client_egress';

export interface RelayLogContentRef {
    id: string | number;
    id_str?: string;
    relay_log_id: string | number;
    relay_log_id_str?: string;
    attempt_num: number;
    boundary: RelayLogBoundary;
    slot: number;
    kind: 'body' | 'attachment' | 'http_metadata' | 'normalized_response' | string;
    protocol?: string;
    field_name?: string;
    file_name?: string;
    content_type?: string;
    http_status?: number;
    state: RelayLogContentState;
    complete: boolean;
    captured_bytes: number;
    digest?: string;
    error?: string;
    created_at: number;
    text?: string;
    text_truncated?: boolean;
    text_deferred?: boolean;
    legacy?: 'request' | 'response';
}

export interface RelayLogContentPage {
    text: string;
    offset: number;
    next_offset: number;
    total_bytes: number;
    has_more: boolean;
}

function contentQuery(content: RelayLogContentRef): string {
    return content.legacy
        ? `log_id=${exactId(content.relay_log_id, content.relay_log_id_str)}&legacy=${content.legacy}`
        : `ref_id=${exactId(content.id, content.id_str)}`;
}

export function useRelayLogContentPage(content: RelayLogContentRef, offset: number) {
    return useQuery({
        queryKey: ['log-content-page', contentQuery(content), offset],
        queryFn: ({ signal }) => apiClient.get<RelayLogContentPage>(
            `/api/v1/log/content?${contentQuery(content)}&preview=true&offset=${offset}`,
            undefined, true, signal,
        ),
        // The viewer owns this page. Closing it releases text and aborts its read.
        gcTime: 0,
        staleTime: Infinity,
        retry: false,
        refetchOnWindowFocus: false,
    });
}

/**
 * 日志详情加载失败的原因。
 * - not_found: 后端返回 404，日志行已不存在（例如被清理或已被删除）。
 * - request_failed: 其它失败（网络、鉴权、5xx 等）。
 */
export interface LogDetailError {
    status?: number;
    reason: 'not_found' | 'request_failed';
    message?: string;
}

export interface LiveRequest {
    endpoint_type?: string;
    trace_id: string;
    instance_id: string;
    started_at: number;
    updated_at: number;
    state: 'received' | 'waiting' | 'attempt' | 'streaming' | 'completed' | 'recorded' | 'unavailable';
    request_model: string;
    actual_model: string;
    channel_id: number;
    channel_name: string;
    api_key_id: number;
    attempt: number;
    http_status: number;
    log_id?: string;
    sequence?: number;
    persistence_state?: string;
    client_write_bytes?: number;
    client_delivery_state?: string;
}

export interface RelayTaskDiagnostics {
    transport: string;
    submission_state?: string;
    status?: string;
    done: boolean;
    cursor?: number;
    poll_count?: number;
    query_retry_count?: number;
    cancel_state?: string;
    request_id?: string;
    cf_ray?: string;
    rndr_id?: string;
    started_at?: number;
    deadline_at?: number;
    submission_dispatch_at?: number;
    submission_headers_at?: number;
    first_chunk_at?: number;
    last_observed_at?: number;
    cancelled_at?: number;
    timed_out?: boolean;
    terminal_reported?: boolean;
}

export interface RelayNetworkDiagnostics {
    timing_source?: 'direct' | 'task_submission';
    preparation_at?: number;
    dispatch_at?: number;
    dns_start_at?: number;
    dns_end_at?: number;
    dial_start_at?: number;
    dial_end_at?: number;
    tls_start_at?: number;
    tls_end_at?: number;
    connection_reused?: boolean;
    header_first_byte_at?: number;
    response_headers_at?: number;
    first_body_byte_at?: number;
    first_reasoning_at?: number;
    first_effective_output_at?: number;
    terminal_at?: number;
    cancelled_at?: number;
    request_id?: string;
    cf_ray?: string;
    rndr_id?: string;
}

export interface RelayLogDetail extends RelayLog {
    request_content_truncated?: boolean;
    response_content_truncated?: boolean;
    diagnostics?: {
        non_chat_usage?: NonChatUsageEvidence;
        version: number;
        request_id?: string;
        instance_id?: string;
        received_at?: number;
        deadline_at?: number;
        deadline_source?: string;
        cancelled_at?: number;
        cancel_reason?: string;
        terminal_at?: number;
        terminal_source?: string;
        outbound_max_tokens?: number;
        outbound_max_tokens_source?: string;
        outbound_max_tokens_field?: string;
        outbound_max_tokens_adjusted?: boolean;
        outbound_budget_state?: 'set' | 'not_set' | 'unknown';
        selected_attempt?: number;
        first_write_at?: number;
        network?: RelayNetworkDiagnostics;
        probe?: ChannelProbeEvidence;
        robin_envelope_kind?: string;
        robin_envelope_reason?: string;
        writer_accepted_bytes?: number;
        semantic_bytes?: number;
        control_bytes?: number;
        keepalive_pings?: number;
        first_keepalive_at?: number;
        last_keepalive_at?: number;
        last_keepalive_phase?: string;
        reasoning_buffer_strategy?: string;
        reasoning_buffer_applied?: boolean;
        reasoning_chunks_received?: number;
        reasoning_content_bytes?: number;
        reasoning_chunks_buffered?: number;
        reasoning_frame_bytes?: number;
        reasoning_chunks_flushed?: number;
        reasoning_buffer_overflows?: number;
        reasoning_buffer_dropped_bytes?: number;
        first_reasoning_at?: number;
        last_reasoning_at?: number;
        reasoning_buffer_flush_at?: number;
        output_text_present?: boolean;
        visible_chunks?: number;
        visible_content_bytes?: number;
        tool_delta_count?: number;
        persistence_state?: string;
        routing_conflicts?: string[];
        task?: RelayTaskDiagnostics;
        attempts?: Array<{
            attempt: number;
            channel_id?: number;
            protocol?: string;
            endpoint_id?: string;
            model?: string;
            key_id?: number;
            hedge_lane?: string;
            network?: RelayNetworkDiagnostics;
            started_at?: number;
            ended_at?: number;
            deadline_at?: number;
            terminal_source?: string;
            cancel_reason?: string;
			upstream_error?: {
				status_code: number;
				code?: string;
				type?: string;
				category?: string;
				source: string;
				recovery_at?: number;
			};
            outbound_max_tokens?: number;
            outbound_max_tokens_source?: string;
            outbound_max_tokens_field?: string;
            outbound_max_tokens_adjusted?: boolean;
            outbound_budget_state?: 'set' | 'not_set' | 'unknown';
            output_text_present?: boolean;
            robin_envelope_kind?: string;
            robin_envelope_reason?: string;
            task?: RelayTaskDiagnostics;
        }>;
    };
    request_content?: string;
    response_content?: string;
    client_write_error?: string;
    content_unavailable_error?: string;
    contents?: RelayLogContentRef[];
}

export interface RelayLogHealth {
    pending_records: number;
    pending_content_bytes: number;
    oldest_pending_age_seconds: number;
    dropped_records: number;
    dropped_notifications: number;
    unavailable_content_bundles: number;
    persistence_failures: number;
    last_persistence_failure_at?: number;
    last_persistence_error?: string;
    content_logical_bytes: number;
    content_physical_bytes?: number;
    content_physical_available: boolean;
    content_budget_bytes: number;
}

/**
 * 日志列表查询参数
 */
export interface LogListParams {
    page?: number;
    page_size?: number;
    start_time?: number;
    end_time?: number;
    model?: string;
    models?: string[];
    channel_id?: number;
    api_key_id?: number;
    endpoint_type?: string;
    status?: 'success' | 'error';
}

/**
 * 日志筛选条件（前端用）
 */
export interface LogFilter {
    model?: string;
    // 指定一个或多个模型名做精确匹配（不区分大小写），命中
    // request_model_name 或 actual_model_name 任一即通过。与 model 模糊
    // 匹配为 OR 关系（issue #117）。
    models?: string[];
    channel_id?: number;
    api_key_id?: number;
    endpoint_type?: string;
    status?: 'success' | 'error';
    start_time?: number;
    end_time?: number;
    // 是否"穿透"到单次尝试维度：按渠道A 筛选时也能命中"在A 失败、重试到B 成功"
    // 的请求。后端在指定 channel_id 且未显式传 include_attempts 时默认开启。
    include_attempts?: boolean;
    // 测试日志过滤：undefined=全部, true=仅测试, false=仅非测试（issue #82）
    is_test?: boolean;
    // 含图过滤：undefined=全部, true=仅含图, false=仅无图（v2.8.14）
    has_image?: boolean;
}

/**
 * 清空日志 Hook
 * 
 * @example
 * const clearLogs = useClearLogs();
 * 
 * clearLogs.mutate();
 */
export function useClearLogs() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async () => {
            return apiClient.delete<null>('/api/v1/log/clear');
        },
        onSuccess: () => {
            logger.log('日志清空成功');
            queryClient.invalidateQueries({ queryKey: ['logs'] });
        },
        onError: (error) => {
            logger.error('日志清空失败:', error);
        },
    });
}

/**
 * 清空日志请求/响应内容大字段 Hook
 *
 * 清空所有历史日志的 request_content / response_content 大字段，
 * 保留全部元数据（token、cost、渠道、时间等）。
 *
 * @example
 * const clearLogContents = useClearLogContents();
 *
 * clearLogContents.mutate();
 */
export function useClearLogContents() {
    const queryClient = useQueryClient();

    return useMutation({
        mutationFn: async () => {
            return apiClient.delete<null>('/api/v1/log/clear-contents');
        },
        onSuccess: () => {
            logger.log('日志内容清空成功');
            queryClient.invalidateQueries({ queryKey: ['logs'] });
        },
        onError: (error) => {
            logger.error('日志内容清空失败:', error);
        },
    });
}

export function useLogHealth() {
    return useQuery({
        queryKey: ['logs', 'health'],
        queryFn: () => apiClient.get<RelayLogHealth>('/api/v1/log/health'),
        refetchInterval: 15_000,
    });
}

export function useDownloadRelayLogContent() {
    return useMutation({
        mutationFn: async (content: RelayLogContentRef) => {
            const token = useAuthStore.getState().token;
            if (!token) throw new Error('Not authenticated');

            const response = await fetch(`${API_BASE_URL}/api/v1/log/content?${contentQuery(content)}`, {
                headers: { Authorization: `Bearer ${token}` },
            });
            if (!response.ok) {
                const responseText = await response.text();
                throw new Error(responseText || `Content download failed: ${response.status}`);
            }

            const blob = await response.blob();
            const objectURL = URL.createObjectURL(blob);
            const fallbackName = `relay-log-${content.relay_log_id}-${content.boundary}-${content.id}`;
            try {
                const anchor = document.createElement('a');
                anchor.href = objectURL;
                anchor.download = content.file_name || fallbackName;
                document.body.appendChild(anchor);
                anchor.click();
                anchor.remove();
            } finally {
                URL.revokeObjectURL(objectURL);
            }
        },
        onError: (error) => {
            logger.error('下载日志内容失败:', error);
        },
    });
}

const logsInfiniteQueryKey = (pageSize: number, filter: LogFilter) => ['logs', 'infinite', pageSize, filter] as const;

async function fetchLogsPage(pageSize: number, filter: LogFilter, page: number, signal?: AbortSignal): Promise<RelayLog[]> {
    const params = new URLSearchParams();
    params.set('page', String(page));
    params.set('page_size', String(pageSize));
    if (filter.model) params.set('model', filter.model);
    if (filter.models && filter.models.length > 0) {
        params.set('models', filter.models.join(','));
    }
    if (filter.channel_id != null) params.set('channel_id', String(filter.channel_id));
    if (filter.api_key_id != null) params.set('api_key_id', String(filter.api_key_id));
    if (filter.endpoint_type) params.set('endpoint_type', filter.endpoint_type);
    if (filter.status) params.set('status', filter.status);
    if (filter.start_time != null) params.set('start_time', String(filter.start_time));
    if (filter.end_time != null) params.set('end_time', String(filter.end_time));
    if (filter.include_attempts != null) params.set('include_attempts', String(filter.include_attempts));
    if (filter.is_test != null) params.set('is_test', String(filter.is_test));
    if (filter.has_image != null) params.set('has_image', String(filter.has_image));
    const result = await apiClient.get<RelayLog[] | null>(`/api/v1/log/list?${params.toString()}`, undefined, true, signal);
    return (result ?? []).map(withExactId);
}

export const DEFAULT_LOG_PAGE_SIZE = 10;

const logRefreshState = new Map<number, boolean>();
const logRefreshListeners = new Set<() => void>();

function setLogRefreshState(pageSize: number, isRefreshing: boolean) {
    if (logRefreshState.get(pageSize) === isRefreshing) return;
    logRefreshState.set(pageSize, isRefreshing);
    logRefreshListeners.forEach((listener) => listener());
}

function subscribeLogRefresh(listener: () => void) {
    logRefreshListeners.add(listener);
    return () => {
        logRefreshListeners.delete(listener);
    };
}

/**
 * 日志管理 Hook
 * 整合初始加载、SSE 实时推送、滚动加载更多
 * 
 * @example
 * const { logs, isConnected, hasMore, isLoadingMore, loadMore, clear } = useLogs();
 * 
 * // logs 自动包含历史日志和实时日志，按时间倒序
 * logs.forEach(log => console.log(log.request_model_name));
 * 
 * // 滚动到底部时加载更多
 * if (hasMore && !isLoadingMore) loadMore();
 */
export function useLogs(options: { pageSize?: number; filter?: LogFilter; active?: boolean } = {}) {
    const { pageSize = DEFAULT_LOG_PAGE_SIZE, filter = {}, active = true } = options;
    const token = useAuthStore((state) => state.token);

    const [isConnected, setIsConnected] = useState(false);
	const [liveRequests, setLiveRequests] = useState<LiveRequest[]>([]);
    const [error, setError] = useState<Error | null>(null);
    const abortRef = useRef<AbortController | null>(null);

    const queryClient = useQueryClient();

    // Stable filter reference to avoid unnecessary re-renders
    // eslint-disable-next-line react-hooks/exhaustive-deps
    const stableFilter = useMemo(() => filter, [
        filter.model,
        filter.models,
        filter.channel_id,
        filter.api_key_id,
        filter.endpoint_type,
        filter.status,
        filter.start_time,
        filter.end_time,
        filter.include_attempts,
        filter.is_test,
        filter.has_image,
    ]);

    const { refresh, isRefreshing } = useLogRefresh(pageSize, stableFilter);

    const logsQuery = useInfiniteQuery({
        queryKey: logsInfiniteQueryKey(pageSize, stableFilter),
        initialPageParam: 1,
        enabled: active,
        queryFn: async ({ pageParam, signal }) => {
            return fetchLogsPage(pageSize, stableFilter, pageParam, signal);
        },
        getNextPageParam: (lastPage, allPages) => {
            if (!lastPage || lastPage.length < pageSize) return undefined;
            return allPages.length + 1;
        },
        staleTime: Infinity,
        // filter 切换后旧 key 尽快回收，避免多份分页缓存常驻。
        gcTime: 5 * 60_000,
    });

    // filter/pageSize 变化时清掉其它 logs infinite 缓存，只保留当前 key。
    useEffect(() => {
        const activeKey = logsInfiniteQueryKey(pageSize, stableFilter);
        const activeSerialized = JSON.stringify(activeKey);
        queryClient.removeQueries({
            queryKey: ['logs', 'infinite'],
            predicate: (query) => JSON.stringify(query.queryKey) !== activeSerialized,
        });
    }, [pageSize, stableFilter, queryClient]);

    const logs = useMemo(() => {
        const pages = logsQuery.data?.pages ?? [];
        const seen = new Set<string | number>();
        const merged: RelayLog[] = [];

        for (const page of pages) {
            for (const log of page) {
                if (seen.has(log.id)) continue;
                seen.add(log.id);
                merged.push(log);
            }
        }

        merged.sort((a, b) => b.time - a.time || compareExactIds(b.id, a.id));
        return merged;
    }, [logsQuery.data]);

    const loadMore = useCallback(async () => {
        if (!active || !logsQuery.hasNextPage) return;
        if (logsQuery.isFetchingNextPage) return;

        try {
            await logsQuery.fetchNextPage();
        } catch (e) {
            logger.error('加载更多日志失败:', e);
        }
    }, [active, logsQuery]);

    useEffect(() => {
        if (!active) {
            void queryClient.cancelQueries({ queryKey: logsInfiniteQueryKey(pageSize, stableFilter), exact: true });
            void queryClient.cancelQueries({ queryKey: ['logs', 'head', pageSize, stableFilter], exact: true });
            return;
        }
        let cancelled = false;
        let retryTimer: number | null = null;
        let retryAttempt = 0;
		let refreshTimer: number | null = null;
		const scheduleRefresh = () => {
			if (cancelled || refreshTimer !== null) return;
			refreshTimer = window.setTimeout(() => {
				refreshTimer = null;
				if (!cancelled) void refresh().catch(() => {});
			}, 500);
		};

        const waitForRetry = (delayMs: number) =>
            new Promise<void>((resolve) => {
                retryTimer = window.setTimeout(() => {
                    retryTimer = null;
                    resolve();
                }, delayMs);
            });

        const hasActiveFilter = !!(stableFilter.model || (stableFilter.models && stableFilter.models.length > 0) || stableFilter.channel_id != null || stableFilter.api_key_id != null || stableFilter.endpoint_type || stableFilter.status || stableFilter.start_time != null || stableFilter.end_time != null || stableFilter.include_attempts != null || stableFilter.is_test != null || stableFilter.has_image != null);

        const mergeIncomingLog = (log: RelayLog) => {
            // Let the server apply the full filter (including attempts and exclusions).
            if (hasActiveFilter) { scheduleRefresh(); return; }
            queryClient.setQueryData(
                logsInfiniteQueryKey(pageSize, stableFilter),
                (old: InfiniteData<RelayLog[], number> | undefined) => {
                    if (!old) {
                        return { pages: [[log]], pageParams: [1] };
                    }

                    return { ...old, pages: mergeLogPages(old.pages, log) };
                }
            );
        };

        const connect = async () => {
            if (!token) {
                setIsConnected(false);
                setError(new Error('Not authenticated, cannot establish log stream'));
                return;
            }

            while (!cancelled) {
                const controller = new AbortController();
                try {
                    abortRef.current = controller;

                    const response = await fetch(`${API_BASE_URL}/api/v1/log/stream?version=2`, {
                        method: 'GET',
                        headers: {
                            Authorization: `Bearer ${token}`,
                        },
                        signal: controller.signal,
                    });
                    if (cancelled) return;
                    if (!response.ok) {
                        throw new Error(`Log stream connection failed: ${response.status}`);
                    }
                    if (!response.body) {
                        throw new Error('Log stream response is empty');
                    }

                    retryAttempt = 0;
                    setIsConnected(true);
                    setError(null);
					scheduleRefresh();

                    const reader = response.body.getReader();
                    const decoder = new TextDecoder();
                    let buffer = '';

                    const handleEvent = (chunk: string) => {
                        const lines = chunk.split('\n');
                        const dataLines: string[] = [];
                        for (const line of lines) {
                            if (line.startsWith('data:')) {
                                dataLines.push(line.slice(5).trimStart());
                            }
                        }
                        if (dataLines.length === 0) return;

                        try {
                            const payload = JSON.parse(dataLines.join('\n'));
                            const event = lines.find(line => line.startsWith('event:'))?.slice(6).trim();
                            if (event === 'requests') {
                                setLiveRequests((payload as LiveRequest[]).slice(0, 256));
                                return;
                            }
                            if (event === 'request') {
                                const incoming = payload as LiveRequest;
                                setLiveRequests(previous => mergeLiveRequest(previous, incoming));
                                if (incoming.persistence_state === 'stored' || incoming.state === 'recorded') scheduleRefresh();
                                return;
                            }
                            const log = withExactId(payload as RelayLog);
                            if (log.trace_id) setLiveRequests(previous => previous.map(item => item.trace_id === log.trace_id ? { ...item, state: 'completed', persistence_state: 'stored' } : item));
                            mergeIncomingLog(log);
                        } catch (e) {
                            logger.error('解析日志数据失败:', e);
                        }
                    };

                    while (!cancelled) {
                        const { value, done } = await withIdleDeadline(
                            reader.read(),
                            LOG_STREAM_HEARTBEAT_TIMEOUT_MS,
                            () => controller.abort(),
                        );
                        if (done) break;
                        buffer += decoder.decode(value, { stream: true });

                        let boundary = buffer.indexOf('\n\n');
                        while (boundary >= 0) {
                            const eventChunk = buffer.slice(0, boundary);
                            buffer = buffer.slice(boundary + 2);
                            handleEvent(eventChunk);
                            boundary = buffer.indexOf('\n\n');
                        }
                    }

                    if (cancelled) return;

                    setIsConnected(false);
                    setLiveRequests([]);
                    setError(new Error('Log stream disconnected, reconnecting...'));
                    logger.warn('日志流连接已断开，准备重连');
                } catch (e) {
                    if (cancelled) return;
                    if (e instanceof Error && e.name === 'AbortError') {
                        return;
                    }

                    setIsConnected(false);
                    setLiveRequests([]);
                    setError(e instanceof Error ? e : new Error('Log stream connection failed'));
                    logger.warn('日志流连接失败，准备重连:', e);
                } finally {
                    if (abortRef.current === controller) abortRef.current = null;
                }

                const delayMs = Math.min(1000 * 2 ** retryAttempt, 10000);
                retryAttempt += 1;
                await waitForRetry(delayMs);
            }
        };

        connect();

        return () => {
            cancelled = true;
            if (retryTimer !== null) {
                window.clearTimeout(retryTimer);
            }
			if (refreshTimer !== null) window.clearTimeout(refreshTimer);
            abortRef.current?.abort();
            abortRef.current = null;
            setIsConnected(false);
            setLiveRequests([]);
        };
    }, [active, pageSize, stableFilter, queryClient, token, refresh]);

	useEffect(() => {
		if (!active || isConnected || !token) return;
		const timer = window.setInterval(() => {
			if (document.visibilityState === 'visible') void refresh().catch(() => {});
		}, 15_000);
		return () => window.clearInterval(timer);
	}, [active, isConnected, token, refresh]);

    const clear = useCallback(() => {
        queryClient.removeQueries({ queryKey: logsInfiniteQueryKey(pageSize, stableFilter) });
    }, [pageSize, stableFilter, queryClient]);

    return {
        logs,
        liveRequests: visibleLiveRequests(liveRequests, isConnected).filter(entry => {
            if (['completed', 'recorded', 'unavailable'].includes(entry.state)) return false;
            if (logs.some(log => log.trace_id === entry.trace_id)) return false;
            // has_image 同样排除实时条目：LiveRequest 不携带图片计数，无法判定。
            if (stableFilter.status || stableFilter.is_test === true || stableFilter.has_image != null) return false;
            if (stableFilter.endpoint_type && stableFilter.endpoint_type !== entry.endpoint_type) return false;
            if (stableFilter.channel_id != null && entry.channel_id !== stableFilter.channel_id) return false;
            if (stableFilter.api_key_id != null && entry.api_key_id !== stableFilter.api_key_id) return false;
            if (stableFilter.start_time != null && entry.started_at < stableFilter.start_time * 1000) return false;
            if (stableFilter.end_time != null && entry.started_at > stableFilter.end_time * 1000) return false;
            const names = [entry.request_model.toLowerCase(), entry.actual_model.toLowerCase()];
            const fuzzy = stableFilter.model && names.some(name => name.includes(stableFilter.model!.toLowerCase()));
            const exact = stableFilter.models?.some(model => names.includes(model.toLowerCase()));
            return !(stableFilter.model || stableFilter.models?.length) || !!(fuzzy || exact);
        }),
        isConnected,
        error,
        hasMore: !!logsQuery.hasNextPage,
        isLoading: logsQuery.isLoading,
        isLoadingMore: logsQuery.isFetchingNextPage,
        isRefreshing: isRefreshing || logsQuery.isRefetching,
        loadMore,
        refresh,
        clear,
    };
}

export function useLogRefresh(pageSize = DEFAULT_LOG_PAGE_SIZE, filter: LogFilter = {}) {
    const queryClient = useQueryClient();
    const isRefreshing = useSyncExternalStore(
        subscribeLogRefresh,
        () => logRefreshState.get(pageSize) ?? false,
        () => false,
    );

    const refresh = useCallback(async () => {
        setLogRefreshState(pageSize, true);
        try {
            // A live refresh requests only the newest page, regardless of loaded history.
            // fetchQuery coalesces concurrent refreshes for this filter.
            const previous = queryClient.getQueryData<InfiniteData<RelayLog[], number>>(logsInfiniteQueryKey(pageSize, filter));
            const previousIds = new Set(previous?.pages.flat().map(log => log.id));
            const incoming = await queryClient.fetchQuery({
                queryKey: ['logs', 'head', pageSize, filter],
                queryFn: ({ signal }) => fetchLogsPage(pageSize, filter, 1, signal),
                staleTime: 0,
            });
            queryClient.setQueryData<InfiniteData<RelayLog[], number>>(
                logsInfiniteQueryKey(pageSize, filter),
                old => old
                    ? { ...old, pages: mergeLogHead(old.pages, incoming, previousIds) }
                    : { pages: [incoming], pageParams: [1] },
            );
        } catch (e) {
            logger.error('手动刷新日志失败:', e);
            throw e;
        } finally {
            setLogRefreshState(pageSize, false);
        }
    }, [pageSize, filter, queryClient]);

    return { isRefreshing, refresh };
}

/**
 * 日志详情 Hook
 * 按需加载单条日志的 request_content 和 response_content
 *
 * @example
 * const { detail, isLoading, fetchDetail } = useLogDetail();
 * await fetchDetail(logId);
 */
export function useLogDetail() {
    const [detail, setDetail] = useState<RelayLogDetail | null>(null);
    const [isLoading, setIsLoading] = useState(false);
    // 保存失败原因。以前这里 catch 后只 setDetail(null)，界面永远只显示一句
    // 「无法读取日志详情」，分不清「日志已被清理」和「请求真的失败」。
    const [error, setError] = useState<LogDetailError | null>(null);
    const currentRequest = useRef<AbortController | null>(null);
    useEffect(() => () => currentRequest.current?.abort(), []);

    const fetchDetail = useCallback(async (id: string | number) => {
        currentRequest.current?.abort();
        const controller = new AbortController();
        currentRequest.current = controller;
        setDetail(null);
        setIsLoading(true);
        setError(null);
        try {
            const result = await apiClient.get<RelayLogDetail | null>(`/api/v1/log/detail?id=${exactId(id)}&preview=true`, undefined, true, controller.signal);
            if (controller.signal.aborted) return;
            setDetail(result ? withExactId(result) : null);
        } catch (e) {
            if (controller.signal.aborted) return;
            logger.error('获取日志详情失败:', e);
            const status = typeof (e as ApiError | undefined)?.code === 'number' ? (e as ApiError).code : undefined;
            setError({
                status,
                reason: status === HttpStatus.NOT_FOUND ? 'not_found' : 'request_failed',
                message: e instanceof Error ? e.message : undefined,
            });
            setDetail(null);
        } finally {
            if (!controller.signal.aborted) setIsLoading(false);
        }
    }, []);

    const reset = useCallback(() => {
        currentRequest.current?.abort();
        currentRequest.current = null;
        setIsLoading(false);
        setDetail(null);
        setError(null);
    }, []);

    return { detail, error, isLoading, fetchDetail, reset };
}
