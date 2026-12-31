import test from 'node:test';
import assert from 'node:assert/strict';

import type { RelayLog, RelayLogDetail, RelayNetworkDiagnostics } from '@/api/endpoints/log';
import {
    formatJsonForCopy,
    formatLogDuration,
    formatLogTPS,
    isTaskTransport,
    isUpstreamModelMismatch,
    resolveEffectiveTokenCounts,
    reportedIPSourceToken,
    resolveFirstTokenMilestones,
    resolveLogDisplayFields,
    resolveLogInvestigationMarkers,
    resolveOutputPhaseDurationMs,
    resolveOutboundMaxTokens,
    resolveTokenLimitEvidence,
    resolveNonChatTokenDisplay,
    isReportedTokenUsage,
} from './display.ts';

test('embedding and rerank result bytes are not missing generated output tokens', () => {
    for (const endpoint of ['embeddings', 'rerank']) {
        const log = { endpoint_type: endpoint, input_tokens: 451, output_tokens: 0,
            usage_state: 'reported', client_write_bytes: 704350, ftut: 0, use_time: 3600 } as RelayLog;
        const markers = resolveLogInvestigationMarkers(log);
        assert.ok(!markers.includes('empty_output'));
        assert.ok(!markers.includes('output_uncounted'));
    }
});

test('non-chat output presence distinguishes input-only, explicit zero and old ambiguous rows', () => {
    for (const endpoint of ['embeddings', 'rerank']) {
        for (const state of ['reported_input_only', 'reported', undefined]) {
            assert.equal(resolveNonChatTokenDisplay({endpoint_type: endpoint, usage_state: state, output_tokens: 0}).outputUnspecified, true);
        }
        assert.equal(resolveNonChatTokenDisplay({endpoint_type: endpoint, usage_state: 'reported_full', output_tokens: 0}).outputUnspecified, false);
        assert.equal(resolveNonChatTokenDisplay({endpoint_type: endpoint, usage_state: 'reported', output_tokens: 3}).outputUnspecified, false);
    }
    assert.equal(resolveNonChatTokenDisplay({endpoint_type: 'chat', usage_state: 'reported', output_tokens: 0}).outputUnspecified, false);
    for (const state of ['reported', 'reported_full', 'reported_input_only']) assert.equal(isReportedTokenUsage(state), true);
    assert.equal(isReportedTokenUsage('not_reported'), false);
});

test('formatLogDuration renders a dash when the metric was not recorded', () => {
    assert.equal(formatLogDuration(0), '—');
    assert.equal(formatLogDuration(undefined), '—');
    assert.equal(formatLogDuration(null), '—');
    assert.equal(formatLogDuration(-1), '—');
});

test('formatLogDuration keeps millisecond and second rendering for recorded values', () => {
    assert.equal(formatLogDuration(850), '850ms');
    assert.equal(formatLogDuration(1500), '1.50s');
});

test('formatLogTPS marks estimated output-token throughput as approximate', () => {
    assert.equal(formatLogTPS(120, 1000, true), '≈120 tk/s');
    assert.equal(formatLogTPS(120, 1000, false), '120 tk/s');
});

test('formatLogTPS hides output throughput when output tokens or request time are missing', () => {
    assert.equal(formatLogTPS(0, 1000, true), '- tk/s');
    assert.equal(formatLogTPS(120, 0, true), '- tk/s');
});

test('isTaskTransport recognizes every built-in task transport', () => {
    for (const transport of ['catie_tasks', 'lupi_image_tasks', 'pipi_image_tasks', 'sub2api_image_tasks']) {
        assert.equal(isTaskTransport(transport), true, transport);
    }
    assert.equal(isTaskTransport('direct'), false);
    assert.equal(isTaskTransport('future_transport'), false);
    assert.equal(isTaskTransport(undefined), false);
});

test('resolveOutputPhaseDurationMs uses upstream output-to-terminal time for buffered logs', () => {
    const network: RelayNetworkDiagnostics = {
        first_effective_output_at: 2000,
        terminal_at: 10000,
    };
    const bufferedLog = {
        use_time: 10000,
        ftut: 9500,
        client_first_flush_at: 1_700_000_009_500,
        diagnostics: {version: 1, network},
    } as RelayLogDetail;

    const outputPhaseMs = resolveOutputPhaseDurationMs(bufferedLog.diagnostics?.network);
    assert.equal(outputPhaseMs, 8000);
    assert.equal(formatLogTPS(100, bufferedLog.use_time, true), '≈10.0 tk/s');
    assert.equal(formatLogTPS(100, outputPhaseMs, true), '≈12.5 tk/s');
});

test('resolveOutputPhaseDurationMs hides absent or invalid boundaries', () => {
    assert.equal(resolveOutputPhaseDurationMs(undefined), 0);
    assert.equal(resolveOutputPhaseDurationMs({first_effective_output_at: 2000}), 0);
    assert.equal(resolveOutputPhaseDurationMs({first_effective_output_at: 0, terminal_at: 10000}), 0);
    assert.equal(resolveOutputPhaseDurationMs({first_effective_output_at: 10000, terminal_at: 2000}), 0);
});

test('resolveFirstTokenMilestones converts absolute timestamps to request-relative values', () => {
    const milestones = resolveFirstTokenMilestones({
        time: 1_700_000_000,
        ftut: 0,
        upstream_first_visible_at: 1_700_000_000_000 + 1_200,
        client_first_flush_at: 1_700_000_000_000 + 1_500,
    });
    assert.equal(milestones.upstreamFirstVisibleMs, 1_200);
    assert.equal(milestones.clientFirstFlushMs, 1_500);
});

test('resolveFirstTokenMilestones hides unobserved or invalid milestones', () => {
    const unobserved = resolveFirstTokenMilestones({ time: 1_700_000_000, ftut: 0 });
    assert.equal(unobserved.upstreamFirstVisibleMs, 0);
    assert.equal(unobserved.clientFirstFlushMs, 0);

    // Timestamps before the request start (clock skew / zeroed columns) are
    // not rendered as negative durations.
    const skewed = resolveFirstTokenMilestones({
        time: 1_700_000_000,
        ftut: 0,
        upstream_first_visible_at: 1_700_000_000_000 - 500,
        client_first_flush_at: 0,
    });
    assert.equal(skewed.upstreamFirstVisibleMs, 0);
    assert.equal(skewed.clientFirstFlushMs, 0);
});

test('resolveFirstTokenMilestones anchors to ftut so values cannot exceed the total duration', () => {
    // 线上实测样本：log.time 秒级截断导致「上游首字 10.16s > 总耗时 9.83s」。
    // ftut 与 client_first_flush_at 是同一时间戳，必须严格一致。
    const milestones = resolveFirstTokenMilestones({
        time: 1_700_000_000,
        ftut: 9_580,
        upstream_first_visible_at: 1_700_000_000_000 + 10_160,
        client_first_flush_at: 1_700_000_000_000 + 10_160,
    });
    assert.equal(milestones.clientFirstFlushMs, 9_580);
    assert.equal(milestones.upstreamFirstVisibleMs, 9_580);
});

test('resolveFirstTokenMilestones keeps the exact upstream lead over client flush', () => {
    // 上游首个可见内容比客户端写出早 1.16s → 上游首字 = ftut − 1.16s。
    const milestones = resolveFirstTokenMilestones({
        time: 1_700_000_000,
        ftut: 9_580,
        upstream_first_visible_at: 1_700_000_000_000 + 9_000,
        client_first_flush_at: 1_700_000_000_000 + 10_160,
    });
    assert.equal(milestones.clientFirstFlushMs, 9_580);
    assert.equal(milestones.upstreamFirstVisibleMs, 8_420);
});


function buildLog(overrides: Partial<RelayLog> = {}): RelayLog {
    return {
        id: 1,
        time: 0,
        request_model_name: 'deepseek-v4-pro-max',
        request_api_key_name: '',
        endpoint_type: '',
        channel: 0,
        channel_name: '',
        actual_model_name: '',
        input_tokens: 0,
        output_tokens: 0,
        ftut: 0,
        use_time: 0,
        cost: 0,
        error: '',
        attempts: [],
        total_attempts: 0,
        ...overrides,
    };
}

test('source IP prefers reported metadata while keeping legacy address fallback', () => {
    const log = buildLog({
        client_ip: '127.0.0.1',
        reported_client_ip: '203.0.113.7',
        reported_client_ip_source: 'cf-connecting-ip',
    });
    const reported = resolveLogDisplayFields(log);
    assert.equal(reported.clientIP, '203.0.113.7');
    assert.equal(reported.reportedClientIPSource, 'cf-connecting-ip');

    const legacy = resolveLogDisplayFields(buildLog({ client_ip: '198.51.100.9' }));
    assert.equal(legacy.clientIP, '198.51.100.9');
    assert.equal(legacy.reportedClientIPSource, '');
});

test('source IP and header label both follow the loaded detail', () => {
    const log = buildLog({
        client_ip: '127.0.0.1',
        reported_client_ip: '203.0.113.7',
        reported_client_ip_source: 'cf-connecting-ip',
    });
    const detail: RelayLogDetail = {
        ...log,
        reported_client_ip: '198.51.100.9',
        reported_client_ip_source: 'x-forwarded-for',
        request_content: '',
        response_content: '',
    };
    const result = resolveLogDisplayFields(log, detail);
    assert.equal(result.clientIP, '198.51.100.9');
    assert.equal(result.reportedClientIPSource, 'x-forwarded-for');
});

test('missing reported address never labels a direct address as forwarded', () => {
    const result = resolveLogDisplayFields(buildLog({
        client_ip: '127.0.0.1',
        reported_client_ip: '  ',
        reported_client_ip_source: 'cf-connecting-ip',
    }));
    assert.equal(result.clientIP, '127.0.0.1');
    assert.equal(result.reportedClientIPSource, '');
});

test('resolveLogDisplayFields infers deepseek endpoint and uses attempt channel fallback', () => {
    const log = buildLog({
        attempts: [
            {
                channel_id: 12,
                channel_name: 'DeepSeek Channel',
                model_name: 'deepseek-v4-pro-max',
                attempt_num: 1,
                status: 'success',
                duration: 10,
            },
        ],
    });

    const result = resolveLogDisplayFields(log);
    assert.equal(result.endpointType, 'deepseek');
    assert.equal(result.channelName, 'DeepSeek Channel');
    assert.equal(result.actualModelName, 'deepseek-v4-pro-max');
});

test('resolveLogDisplayFields prefers detail payload over list payload', () => {
    const log = buildLog({
        endpoint_type: '',
        channel_name: '',
        actual_model_name: '',
    });
    const detail: RelayLogDetail = {
        ...log,
        endpoint_type: 'deepseek',
        channel_name: 'Relay Channel',
        actual_model_name: 'deepseek-v4-pro-max',
        request_content: '{}',
        response_content: '{}',
    };

    const result = resolveLogDisplayFields(log, detail);
    assert.equal(result.endpointType, 'deepseek');
    assert.equal(result.channelName, 'Relay Channel');
    assert.equal(result.actualModelName, 'deepseek-v4-pro-max');
});

test('resolveLogDisplayFields falls back to channel id mapping when channel names are empty', () => {
    const log = buildLog({
        channel: 42,
        channel_name: '',
        attempts: [
            {
                channel_id: 42,
                channel_name: '',
                model_name: 'deepseek-v4-pro-max',
                attempt_num: 1,
                status: 'success',
                duration: 10,
            },
        ],
    });

    const result = resolveLogDisplayFields(log, null, new Map([[42, 'DeepSeek Fallback Channel']]));
    assert.equal(result.channelId, 42);
    assert.equal(result.channelName, 'DeepSeek Fallback Channel');
});

test('resolveLogDisplayFields falls back to channel id label when no channel name sources exist', () => {
    const log = buildLog({
        channel: 77,
        channel_name: '',
        attempts: [
            {
                channel_id: 77,
                channel_name: '',
                model_name: 'gpt-4o-mini',
                attempt_num: 1,
                status: 'success',
                duration: 10,
            },
        ],
    });

    const result = resolveLogDisplayFields(log);
    assert.equal(result.channelId, 77);
    // 渠道已删除/无名字时，不再暴露内部字面量 token，落到空串由外层显示占位。
    assert.equal(result.channelName, '');
});

test('resolveLogDisplayFields falls back to chat when only generic chat models exist', () => {
    const log = buildLog({
        request_model_name: 'gpt-4o-mini',
        actual_model_name: 'gpt-4o-mini',
    });

    const result = resolveLogDisplayFields(log);
    assert.equal(result.endpointType, 'chat');
});

test('resolveLogDisplayFields exposes cache read tokens from detail or list payload', () => {
    const log = buildLog({
        cache_read_tokens: 120,
        cache_write_tokens: 60,
    });

    const fromList = resolveLogDisplayFields(log);
    assert.equal(fromList.cacheReadTokens, 120);
    assert.equal(fromList.cacheWriteTokens, 60);

    const detail: RelayLogDetail = {
        ...log,
        cache_read_tokens: 240,
        cache_write_tokens: 0,
        request_content: '{}',
        response_content: '{}',
    };
    const fromDetail = resolveLogDisplayFields(log, detail);
    assert.equal(fromDetail.cacheReadTokens, 240);
    assert.equal(fromDetail.cacheWriteTokens, 0);
    assert.equal(resolveLogDisplayFields(buildLog()).cacheWriteTokens, 0);
});

test('resolveLogDisplayFields exposes semantic cache hit flag from detail or list payload', () => {
    const log = buildLog({
        semantic_cache_hit: true,
    });

    const fromList = resolveLogDisplayFields(log);
    assert.equal(fromList.semanticCacheHit, true);

    const detail: RelayLogDetail = {
        ...log,
        semantic_cache_hit: false,
        request_content: '{}',
        response_content: '{}',
    };
    const fromDetail = resolveLogDisplayFields(log, detail);
    assert.equal(fromDetail.semanticCacheHit, false);
});

test('resolveLogDisplayFields infers MiMo Chat request type label', () => {
    const log = buildLog({
        request_model_name: 'mimo-v2.5-pro',
        actual_model_name: 'mimo-v2.5-pro',
    });

    const result = resolveLogDisplayFields(log);
    assert.equal(result.requestTypeKey, 'mimoChat');
});

test('resolveLogDisplayFields infers streaming chat request type label from request content', () => {
    const log = buildLog({
        request_model_name: 'gpt-4o-mini',
        actual_model_name: 'gpt-4o-mini',
    });
    const detail: RelayLogDetail = {
        ...log,
        request_content: '{"stream":true}',
        response_content: '{}',
    };

    const result = resolveLogDisplayFields(log, detail);
    assert.equal(result.requestTypeKey, 'streamingChat');
});

test('resolveLogDisplayFields infers embedding request type label', () => {
    const log = buildLog({
        endpoint_type: 'embeddings',
        request_model_name: 'text-embedding-3-small',
        actual_model_name: 'text-embedding-3-small',
    });

    const result = resolveLogDisplayFields(log);
    assert.equal(result.requestTypeKey, 'embedding');
});

test('resolveLogDisplayFields returns empty request type key for endpoints without a dedicated label', () => {
    const log = buildLog({
        endpoint_type: 'rerank',
        request_model_name: 'bge-reranker-v2-m3',
        actual_model_name: 'bge-reranker-v2-m3',
    });

    const result = resolveLogDisplayFields(log);
    assert.equal(result.requestTypeKey, '');
    assert.equal(result.endpointType, 'rerank');
});

test('formatJsonForCopy pretty-prints minified JSON with two-space indent', () => {
    const result = formatJsonForCopy('{"role":"system","content":"hi"}');
    assert.equal(result, '{\n  "role": "system",\n  "content": "hi"\n}');
});

test('formatJsonForCopy preserves already-formatted JSON semantics', () => {
    const result = formatJsonForCopy('{\n  "a": 1\n}');
    assert.deepEqual(JSON.parse(result), { a: 1 });
});

test('formatJsonForCopy returns non-JSON content unchanged', () => {
    const raw = 'not json { broken';
    assert.equal(formatJsonForCopy(raw), raw);
});

test('formatJsonForCopy returns empty string for empty or missing input', () => {
    assert.equal(formatJsonForCopy(''), '');
    assert.equal(formatJsonForCopy(undefined), '');
    assert.equal(formatJsonForCopy(null), '');
});




test('resolveLogDisplayFields prefers successful attempt adapter_type as outbound protocol', () => {
    const log = buildLog({
        attempts: [
            {
                channel_id: 1,
                channel_name: 'A',
                model_name: 'gpt-5.5',
                adapter_type: 'chat',
                attempt_num: 1,
                status: 'failed',
                duration: 5,
            },
            {
                channel_id: 2,
                channel_name: 'B',
                model_name: 'gpt-5.5',
                adapter_type: 'response',
                attempt_num: 2,
                status: 'success',
                duration: 8,
            },
        ],
    });
    const result = resolveLogDisplayFields(log);
    assert.equal(result.outboundAdapterType, 'response');
});

test('resolveLogDisplayFields falls back to last non-empty adapter_type when no success', () => {
    const log = buildLog({
        attempts: [
            {
                channel_id: 1,
                channel_name: 'A',
                model_name: 'claude',
                adapter_type: 'anthropic',
                attempt_num: 1,
                status: 'failed',
                duration: 5,
            },
            {
                channel_id: 2,
                channel_name: 'B',
                model_name: 'claude',
                adapter_type: '',
                attempt_num: 2,
                status: 'failed',
                duration: 5,
            },
        ],
    });
    const result = resolveLogDisplayFields(log);
    assert.equal(result.outboundAdapterType, 'anthropic');
});

test('reportedIPSourceToken maps display-track headers to badge tokens', () => {
    assert.equal(reportedIPSourceToken('cf-connecting-ip'), 'cf');
    assert.equal(reportedIPSourceToken('true-client-ip'), 'tru');
    assert.equal(reportedIPSourceToken('x-forwarded-for'), 'xff');
    assert.equal(reportedIPSourceToken(' True-Client-IP '), 'tru');
    assert.equal(reportedIPSourceToken('none'), '');
    assert.equal(reportedIPSourceToken(''), '');
    assert.equal(reportedIPSourceToken(undefined), '');
    assert.equal(reportedIPSourceToken(null), '');
});

test('resolveLogDisplayFields separates a real client IP from the Render proxy fallback', () => {
    const reported = resolveLogDisplayFields(buildLog({
        client_ip: '10.0.0.5',
        reported_client_ip: '198.51.100.20',
        reported_client_ip_source: 'true-client-ip',
    }));
    assert.equal(reported.hasReportedClientIP, true);
    assert.equal(reported.clientIP, '198.51.100.20');
    assert.equal(reported.rawClientIP, '10.0.0.5');
    assert.equal(reportedIPSourceToken(reported.reportedClientIPSource), 'tru');

    const proxyFallback = resolveLogDisplayFields(buildLog({ client_ip: '10.0.0.5', reported_client_ip: '' }));
    assert.equal(proxyFallback.hasReportedClientIP, false);
    assert.equal(proxyFallback.clientIP, '10.0.0.5');
    assert.equal(proxyFallback.rawClientIP, '10.0.0.5');
    assert.equal(proxyFallback.reportedClientIPSource, '');
});

test('resolveLogInvestigationMarkers flags fake-streaming bursts on long requests', () => {
    // GG 假流式-cache：首字占满单次时长（260.112s / 260.379s，输出 18447 token）
    const fakeCache = resolveLogInvestigationMarkers({
        ftut: 260112,
        use_time: 260379,
        output_tokens: 18447,
        usage_state: 'reported',
        provider_termination_reason: 'complete',
    });
    assert.deepEqual(fakeCache, ['suspect_fake_stream']);

    // 旧 GG 变体：首字 205.3s / 总 509.4s（占比 40.3%，走次判定）
    const legacyVariant = resolveLogInvestigationMarkers({
        ftut: 205299,
        use_time: 509415,
        output_tokens: 23002,
        usage_state: 'reported',
        provider_termination_reason: '',
    });
    assert.deepEqual(legacyVariant, ['suspect_fake_stream']);

    // 尾部突发：首字占比不高，但首字后 82ms 内灌入 10957 token（13.3 万 tok/s）
    const tailBurst = resolveLogInvestigationMarkers({
        ftut: 244183,
        use_time: 244265,
        output_tokens: 10957,
        usage_state: 'reported',
        provider_termination_reason: '',
    });
    assert.deepEqual(tailBurst, ['suspect_fake_stream']);
});

test('resolveLogInvestigationMarkers distinguishes reported reasoning latency from fake streaming', () => {
    const reasoningHeavy = resolveLogInvestigationMarkers({
        ftut: 107804,
        use_time: 111204,
        output_tokens: 15812,
        reasoning_tokens: 15152,
        usage_state: 'reported',
        provider_termination_reason: 'stop',
    });
    assert.deepEqual(reasoningHeavy, ['reasoning_latency_heavy']);
});

test('resolveLogInvestigationMarkers leaves real streaming logs unmarked', () => {
    // New Cross 真流式：首字 19.5s / 总 90.7s（21.5%），尾部速率 ~99 tok/s
    const realStream = resolveLogInvestigationMarkers({
        ftut: 19538,
        use_time: 90709,
        output_tokens: 7012,
        usage_state: 'reported',
        provider_termination_reason: 'complete',
    });
    assert.deepEqual(realStream, []);

    // 短请求：9.584s / 9.828s（占比 97.5% 但总时长 < 60s，不标记）
    const shortRequest = resolveLogInvestigationMarkers({
        ftut: 9584,
        use_time: 9828,
        output_tokens: 69,
        usage_state: 'reported',
        provider_termination_reason: 'stop',
    });
    assert.deepEqual(shortRequest, []);

    // 非流式请求：ftut=0
    const nonStreaming = resolveLogInvestigationMarkers({
        ftut: 0,
        use_time: 2200,
        output_tokens: 120,
        usage_state: 'reported',
        provider_termination_reason: 'stop',
    });
    assert.deepEqual(nonStreaming, []);
});

test('resolveLogInvestigationMarkers ignores retry-chain time before the first visible token', () => {
    // 10/14 16:14:02（yuecheng）：前 5 次尝试失败共 102s，第 6 次 23.8s 正常流式；
    // 未扣除重试耗时会把首字占比抬到 89% 造成误报。
    const retriedRealStream = resolveLogInvestigationMarkers({
        ftut: 111960,
        use_time: 125815,
        output_tokens: 314,
        usage_state: 'reported',
        provider_termination_reason: '',
        termination_cause: '',
        attempts: [
            { attempt_num: 1, channel_id: 97, channel_name: 'GG', model_name: '假流式-a', status: 'failed', duration: 183 },
            { attempt_num: 2, channel_id: 97, channel_name: 'GG', model_name: '假流式-a', status: 'failed', duration: 190 },
            { attempt_num: 3, channel_id: 289, channel_name: 'Bosco', model_name: 'gemini-3.1-pro', status: 'failed', duration: 101482 },
            { attempt_num: 4, channel_id: 97, channel_name: 'GG', model_name: '抗截断-a', status: 'failed', duration: 73 },
            { attempt_num: 5, channel_id: 97, channel_name: 'GG', model_name: '抗截断-a', status: 'failed', duration: 68 },
            { attempt_num: 6, channel_id: 51, channel_name: 'yuecheng', model_name: 'gemini-3.1-pro', status: 'success', duration: 23804 },
        ],
    });
    assert.deepEqual(retriedRealStream, []);

    // 10/14 02:10:02（GG，20K 长输出）：4 次失败共 186s，最后一次 230.5s 真流式。
    const longOutputAfterRetries = resolveLogInvestigationMarkers({
        ftut: 247533,
        use_time: 456899,
        output_tokens: 20263,
        usage_state: 'reported',
        provider_termination_reason: '',
        termination_cause: '',
        attempts: [
            { attempt_num: 1, channel_id: 335, channel_name: 'wududu', model_name: 'gemini-3.1-pro-low', status: 'skipped', duration: 0 },
            { attempt_num: 2, channel_id: 97, channel_name: 'GG', model_name: 'gemini-3.1-pro-preview-cache', status: 'failed', duration: 69330 },
            { attempt_num: 3, channel_id: 97, channel_name: 'GG', model_name: 'gemini-3.1-pro-preview-cache', status: 'failed', duration: 34138 },
            { attempt_num: 4, channel_id: 97, channel_name: 'GG', model_name: 'gemini-3.1-pro-preview-cache', status: 'failed', duration: 47109 },
            { attempt_num: 5, channel_id: 97, channel_name: 'GG', model_name: 'gemini-3.1-pro-preview-cache', status: 'failed', duration: 35722 },
            { attempt_num: 6, channel_id: 97, channel_name: 'GG', model_name: 'gemini-3.1-pro-preview-cache', status: 'success', duration: 230510 },
        ],
    });
    assert.deepEqual(longOutputAfterRetries, []);

    // 对照组：失败重试之后仍是一次「临近结束才集中输出」的真伪流式，扣除后依旧成立。
    const dumpAfterRetries = resolveLogInvestigationMarkers({
        ftut: 200000,
        use_time: 200300,
        output_tokens: 10000,
        usage_state: 'reported',
        provider_termination_reason: '',
        termination_cause: '',
        attempts: [
            { attempt_num: 1, channel_id: 9, channel_name: 'dead', model_name: 'x', status: 'failed', duration: 100000 },
            { attempt_num: 2, channel_id: 97, channel_name: 'GG', model_name: '假流式-x', status: 'success', duration: 100300 },
        ],
    });
    assert.deepEqual(dumpAfterRetries, ['suspect_fake_stream']);

    // 边界：单次尝试、内容临近结束才到达（尝试时长恰好 ≤ 首字）时，产出内容的那次
    // 尝试不能被当成「首字之前的尝试」扣掉，否则真伪流式会被漏标。
    const dumpAtAttemptBoundary = resolveLogInvestigationMarkers({
        ftut: 60100,
        use_time: 60200,
        output_tokens: 100,
        usage_state: 'reported',
        provider_termination_reason: '',
        termination_cause: '',
        attempts: [
            { attempt_num: 1, channel_id: 335, channel_name: 'wududu', model_name: 'grok-4.2', status: 'success', duration: 60000 },
        ],
    });
    assert.deepEqual(dumpAtAttemptBoundary, ['suspect_fake_stream']);

    // 真实样本（01:27:46 wududu grok-4.2）：首字 5.697s / 总 5.785s，661 token 在
    // 88ms 内到达；短请求仍按尾部突发命中，不因扣除逻辑而失效。
    const shortDump = resolveLogInvestigationMarkers({
        ftut: 5697,
        use_time: 5785,
        output_tokens: 661,
        usage_state: 'reported',
        provider_termination_reason: '',
        termination_cause: '',
        attempts: [
            { attempt_num: 1, channel_id: 335, channel_name: 'wududu', model_name: 'grok-4.2', status: 'success', duration: 5573 },
        ],
    });
    assert.deepEqual(shortDump, ['suspect_fake_stream']);
});

test('resolveLogInvestigationMarkers separates uncounted output from truly empty output', () => {
    // 烁-gemini「回答 OK 却自报 completion=0」：已写出 567 字节 → 输出量未计，不再冒充空输出。
    const uncounted = resolveLogInvestigationMarkers({
        ftut: 4335,
        use_time: 4483,
        output_tokens: 0,
        usage_state: 'reported',
        provider_termination_reason: 'STOP',
        termination_cause: 'complete',
        client_write_bytes: 567,
    });
    assert.deepEqual(uncounted, ['output_uncounted']);

    // 后端权威成因（empty_output）优先，即使有字节写出也按空输出标注。
    const backendEmpty = resolveLogInvestigationMarkers({
        ftut: 800,
        use_time: 1500,
        output_tokens: 0,
        usage_state: 'empty_output',
        provider_termination_reason: '',
        termination_cause: '',
        client_write_bytes: 120,
    });
    assert.deepEqual(backendEmpty, ['empty_output']);

    // 历史行缺 client_write_bytes 时保持旧行为，不猜测。
    const legacyNoBytes = resolveLogInvestigationMarkers({
        ftut: 0,
        use_time: 3000,
        output_tokens: 0,
        usage_state: 'reported',
        provider_termination_reason: '',
        termination_cause: '',
    });
    assert.deepEqual(legacyNoBytes, ['empty_output']);
});

test('resolveEffectiveTokenCounts prefers estimates when the upstream omitted usage', () => {
    // v2.8.13：上游只漏报输出方向（烁-gemini 自报 completion=0，实际写出 567B）→ 输出取估算值。
    const estimatedOutput = resolveEffectiveTokenCounts({
        input_tokens: 1159,
        output_tokens: 0,
        output_tokens_est: 14813,
    });
    assert.equal(estimatedOutput.inputTokens, 1159);
    assert.equal(estimatedOutput.outputTokens, 14813);
    assert.equal(estimatedOutput.totalTokens, 15972);
    assert.equal(estimatedOutput.inputEstimated, false);
    assert.equal(estimatedOutput.outputEstimated, true);
    assert.equal(estimatedOutput.estimated, true);

    // 双向估算（not_reported 且正文齐全）。
    const bothEstimated = resolveEffectiveTokenCounts({
        input_tokens: 0,
        output_tokens: 0,
        input_tokens_est: 106138,
        output_tokens_est: 22000,
    });
    assert.equal(bothEstimated.inputTokens, 106138);
    assert.equal(bothEstimated.outputTokens, 22000);
    assert.equal(bothEstimated.totalTokens, 128138);
    assert.equal(bothEstimated.inputEstimated, true);
    assert.equal(bothEstimated.outputEstimated, true);
    assert.equal(bothEstimated.estimated, true);
});

test('resolveEffectiveTokenCounts falls back to reported values without estimates', () => {
    // 正常上报（est 缺失）：完全按上报值显示，不出现 ≈。
    const reportedOnly = resolveEffectiveTokenCounts({
        input_tokens: 110410,
        output_tokens: 69,
    });
    assert.equal(reportedOnly.inputTokens, 110410);
    assert.equal(reportedOnly.outputTokens, 69);
    assert.equal(reportedOnly.totalTokens, 110479);
    assert.equal(reportedOnly.inputEstimated, false);
    assert.equal(reportedOnly.outputEstimated, false);
    assert.equal(reportedOnly.estimated, false);

    // est=0 表示「未估算」，不是「估算为 0」，必须回退上报值。
    const zeroEst = resolveEffectiveTokenCounts({
        input_tokens: 100,
        output_tokens: 50,
        input_tokens_est: 0,
        output_tokens_est: 0,
    });
    assert.equal(zeroEst.inputTokens, 100);
    assert.equal(zeroEst.outputTokens, 50);
    assert.equal(zeroEst.totalTokens, 150);
    assert.equal(zeroEst.estimated, false);
});

test('resolveLogInvestigationMarkers suppresses uncounted-output markers once estimates exist', () => {
    // v2.8.13：网关已按可见正文给出 ≈N 估算（output_tokens_est>0）时，「输出量未计」不再成立。
    const estimated = resolveLogInvestigationMarkers({
        ftut: 4335,
        use_time: 4483,
        output_tokens: 0,
        output_tokens_est: 14813,
        usage_state: 'reported',
        provider_termination_reason: 'STOP',
        termination_cause: 'complete',
        client_write_bytes: 567,
    });
    assert.deepEqual(estimated, []);

    // 有估算但历史行缺 client_write_bytes 时，也不落回「空输出」。
    const estimatedNoBytes = resolveLogInvestigationMarkers({
        ftut: 0,
        use_time: 3000,
        output_tokens: 0,
        output_tokens_est: 1200,
        usage_state: 'reported',
        provider_termination_reason: '',
        termination_cause: '',
    });
    assert.deepEqual(estimatedNoBytes, []);

    // 其余标记判据不变：not_reported 样本即使有估算，仍保留「未回报用量」标记。
    const notReported = resolveLogInvestigationMarkers({
        ftut: 1200,
        use_time: 3400,
        output_tokens: 0,
        output_tokens_est: 800,
        usage_state: 'not_reported',
        provider_termination_reason: '',
        termination_cause: '',
    });
    assert.deepEqual(notReported, ['usage_not_reported']);
});

test('resolveLogInvestigationMarkers maps usage_state causes to markers', () => {
    const build = (usageState: string, extra: Partial<Parameters<typeof resolveLogInvestigationMarkers>[0]> = {}) =>
        resolveLogInvestigationMarkers({
            ftut: 1200,
            use_time: 3400,
            output_tokens: 40,
            usage_state: usageState,
            provider_termination_reason: 'stop',
            ...extra,
        });

    assert.deepEqual(build('missing_terminal'), ['stream_interrupted']);
    assert.deepEqual(build('empty_output'), ['empty_output']);
    assert.deepEqual(build('client_disconnected'), ['client_interrupted']);
    assert.deepEqual(build('not_reported'), ['usage_not_reported']);
    assert.deepEqual(build('reported'), []);
    // 空 usage_state（历史行）不猜测成因
    assert.deepEqual(build(''), []);

    // 长度截断：上游终止原因 length / max_tokens（大小写不敏感）
    assert.deepEqual(
        build('reported', { provider_termination_reason: 'length' }),
        ['length_truncated'],
    );
    assert.deepEqual(
        build('reported', { provider_termination_reason: 'MAX_TOKENS' }),
        ['length_truncated'],
    );
});

test('resolveTokenLimitEvidence only trusts recorded termination evidence', () => {
    assert.deepEqual(
        resolveTokenLimitEvidence({ termination_cause: 'TOKEN_LIMIT', provider_termination_reason: '' }),
        { isTokenLimitTerminated: true, evidence: 'token_limit' },
    );
    assert.deepEqual(
        resolveTokenLimitEvidence({ termination_cause: '', provider_termination_reason: 'LENGTH' }),
        { isTokenLimitTerminated: true, evidence: 'provider_length' },
    );
    assert.deepEqual(
        resolveTokenLimitEvidence({ termination_cause: '', provider_termination_reason: 'MAX_TOKENS' }),
        { isTokenLimitTerminated: true, evidence: 'provider_length' },
    );
    assert.deepEqual(
        resolveTokenLimitEvidence({ termination_cause: '', provider_termination_reason: 'stop' }),
        { isTokenLimitTerminated: false, evidence: 'unknown' },
    );
    assert.deepEqual(
        resolveTokenLimitEvidence({ termination_cause: 'content_filter', provider_termination_reason: 'stop' }),
        { isTokenLimitTerminated: false, evidence: 'unknown' },
    );
});

test('resolveLogInvestigationMarkers treats token limit as length without inferring empty output', () => {
    // 规范化 token_limit：0 token / 0 字节不是反证，也不能再叠加空输出。
    const zeroBodyTokenLimit = resolveLogInvestigationMarkers({
        ftut: 0,
        use_time: 1_200,
        output_tokens: 0,
        usage_state: 'reported',
        provider_termination_reason: '',
        termination_cause: 'token_limit',
        client_write_bytes: 0,
    });
    assert.deepEqual(zeroBodyTokenLimit, ['length_truncated']);

    // 历史行没有规范化 token_limit 时，仍只认明确的 provider length / max_tokens。
    const historicalProviderLength = resolveLogInvestigationMarkers({
        ftut: 0,
        use_time: 1_200,
        output_tokens: 0,
        usage_state: 'reported',
        provider_termination_reason: 'MAX_TOKENS',
        termination_cause: '',
        client_write_bytes: 0,
    });
    assert.deepEqual(historicalProviderLength, ['length_truncated']);

    // 输出上限是独立成因轴；用量等其他轴不被遮蔽。
    const tokenLimitWithOtherAxis = resolveLogInvestigationMarkers({
        ftut: 0,
        use_time: 1_200,
        output_tokens: 0,
        usage_state: 'not_reported',
        provider_termination_reason: '',
        termination_cause: 'token_limit',
    });
    assert.deepEqual(tokenLimitWithOtherAxis, ['length_truncated', 'usage_not_reported']);
});

test('resolveOutboundMaxTokens preserves zero and maps known provenance', () => {
    const diagnostics = {
        version: 1,
        outbound_max_tokens: 0,
        outbound_max_tokens_source: ' client:max_tokens ',
        outbound_max_tokens_adjusted: true,
        attempts: [
            {
                attempt: 2,
                outbound_max_tokens: 2_048,
                outbound_max_tokens_source: 'override:channel:max_tokens',
                outbound_max_tokens_adjusted: false,
            },
            {
                attempt: 3,
                outbound_max_tokens_source: 'not-a-known-source',
            },
        ],
    } satisfies NonNullable<RelayLogDetail['diagnostics']>;
    const result = resolveOutboundMaxTokens(diagnostics);

    assert.equal(result.value, 0);
    assert.equal(result.source, 'client:max_tokens');
    assert.equal(result.sourceToken, 'clientMaxTokens');
    assert.equal(result.adjusted, true);
    assert.deepEqual(result.attempts, [
        {
            attempt: 2,
            value: 2_048,
            source: 'override:channel:max_tokens',
            sourceToken: 'channelMaxTokens',
            adjusted: false,
        },
        {
            attempt: 3,
            value: null,
            source: 'not-a-known-source',
            sourceToken: null,
            adjusted: false,
        },
    ]);

    const unknownBudget = resolveOutboundMaxTokens({
        version: 1,
        outbound_max_tokens: 4_096,
        outbound_max_tokens_source: '  unknown-source  ',
    });
    assert.equal(unknownBudget.value, 4_096);
    assert.equal(unknownBudget.source, 'unknown-source');
    assert.equal(unknownBudget.sourceToken, null);
    assert.equal(resolveOutboundMaxTokens(undefined).value, null);
});

test('resolveLogInvestigationMarkers flags trusted zero-output successes as empty output', () => {
    // 烁-gemini 早停样本（13:07:25）：成功、用量可信但输出 0 token
    const zeroOutput = resolveLogInvestigationMarkers({
        ftut: 9171,
        use_time: 14252,
        output_tokens: 0,
        usage_state: 'reported',
        provider_termination_reason: 'complete',
        termination_cause: 'complete',
    });
    assert.deepEqual(zeroOutput, ['empty_output']);

    // 上游拦截（内容过滤）的零输出有明确解释，不标空输出
    const filtered = resolveLogInvestigationMarkers({
        ftut: 800,
        use_time: 1500,
        output_tokens: 0,
        usage_state: 'reported',
        provider_termination_reason: 'content_filter',
        termination_cause: 'content_filter',
    });
    assert.deepEqual(filtered, []);

    // 客户端中断导致的零输出只标客户端中断
    const disconnected = resolveLogInvestigationMarkers({
        ftut: 0,
        use_time: 309702,
        output_tokens: 0,
        usage_state: 'client_disconnected',
        provider_termination_reason: '',
        termination_cause: '',
    });
    assert.deepEqual(disconnected, ['client_interrupted']);

    // 历史行（无 usage_state）不猜测
    const legacy = resolveLogInvestigationMarkers({
        ftut: 0,
        use_time: 126257,
        output_tokens: 0,
        usage_state: '',
        provider_termination_reason: '',
        termination_cause: '',
    });
    assert.deepEqual(legacy, []);
});

test('resolveLogInvestigationMarkers stacks independent markers', () => {
    // 合成叠加用例：伪流式指纹（首字 110.7s / 总 112.9s）+ 客户端断开成因
    const stacked = resolveLogInvestigationMarkers({
        ftut: 110709,
        use_time: 112930,
        output_tokens: 234,
        usage_state: 'client_disconnected',
        provider_termination_reason: '',
    });
    assert.deepEqual(stacked, ['suspect_fake_stream', 'client_interrupted']);
});

test('isUpstreamModelMismatch tolerates vendor prefixes, case and missing reports', () => {
    // 与后端 upstreamModelConsistency 同判据：大小写、供应商前缀不算不一致。
    assert.equal(isUpstreamModelMismatch('gemini-3.1-pro', 'gemini-3.1-pro'), false);
    assert.equal(isUpstreamModelMismatch('Gemini-3.1-Pro', 'gemini-3.1-pro'), false);
    assert.equal(isUpstreamModelMismatch('google/gemini-3.1-pro', 'gemini-3.1-pro'), false);
    assert.equal(isUpstreamModelMismatch('gemini-3.1-pro', 'google/gemini-3.1-pro'), false);
    // 真不一致：中转层换了模型。
    assert.equal(isUpstreamModelMismatch('gpt-4o', 'gemini-3.1-pro'), true);
    // 未回报（空/缺省）不标记。
    assert.equal(isUpstreamModelMismatch('', 'gemini-3.1-pro'), false);
    assert.equal(isUpstreamModelMismatch(undefined, 'gemini-3.1-pro'), false);
    assert.equal(isUpstreamModelMismatch('gemini-3.1-pro', ''), false);
});

test('resolveLogInvestigationMarkers flags upstream model mismatch', () => {
    const mismatched = resolveLogInvestigationMarkers({
        ftut: 500,
        use_time: 2000,
        output_tokens: 120,
        usage_state: 'reported',
        provider_termination_reason: '',
        upstream_model: 'gpt-4o',
        actual_model_name: 'gemini-3.1-pro',
    });
    assert.ok(mismatched.includes('model_mismatch'));

    // 一致（含 vendor 前缀）或未回报时不产生标记。
    const consistent = resolveLogInvestigationMarkers({
        ftut: 500,
        use_time: 2000,
        output_tokens: 120,
        usage_state: 'reported',
        provider_termination_reason: '',
        upstream_model: 'google/gemini-3.1-pro',
        actual_model_name: 'gemini-3.1-pro',
    });
    assert.equal(consistent.includes('model_mismatch'), false);

    const unreported = resolveLogInvestigationMarkers({
        ftut: 500,
        use_time: 2000,
        output_tokens: 120,
        usage_state: 'reported',
        provider_termination_reason: '',
    });
    assert.equal(unreported.includes('model_mismatch'), false);
});
