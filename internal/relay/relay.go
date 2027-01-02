package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/helper"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	ch "github.com/lingyuins/octopus/internal/op/channel"
	grp "github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/modelmapping"
	rl "github.com/lingyuins/octopus/internal/op/ratelimitstore"
	st "github.com/lingyuins/octopus/internal/op/stats"
	"github.com/lingyuins/octopus/internal/pkg/catietasks"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	"github.com/lingyuins/octopus/internal/relay/condition"
	"github.com/lingyuins/octopus/internal/server/resp"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
	inanthropic "github.com/lingyuins/octopus/internal/transformer/inbound/anthropic"
	inopenai "github.com/lingyuins/octopus/internal/transformer/inbound/openai"
	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/transformer/rewrite"
	"github.com/lingyuins/octopus/internal/utils/log"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

var errClientDisconnected = errors.New("client disconnected")

// streamInterruptionRenderer is intentionally optional. Each inbound protocol
// can supply its native streaming error frame without widening the shared
// transformer interface or forcing legacy adapters to implement new behavior.
type streamInterruptionRenderer interface {
	TransformStreamInterruption(context.Context, error) ([]byte, error)
}

func (ra *relayAttempt) renderStreamInterruption(ctx context.Context, streamErr error) []byte {
	streamErr = catietasks.ClientError(streamErr)
	if renderer, ok := ra.inAdapter.(streamInterruptionRenderer); ok {
		payload, err := renderer.TransformStreamInterruption(ctx, streamErr)
		if err == nil && len(payload) > 0 {
			return payload
		}
		if err != nil {
			log.Warnf("failed to render protocol-native stream interruption: %v", err)
		}
	}

	// Chat Completions has no standard error terminal after a stream has
	// started. Preserve its broad client compatibility with an SSE error event
	// and a conventional OpenAI-shaped error object rather than fabricating a
	// finish_reason or a successful [DONE] marker.
	payload, _ := jsonAPI.Marshal(map[string]any{
		"error": map[string]string{
			"message": streamErr.Error(),
			"type":    "api_error",
			"code":    "stream_interrupted",
		},
	})
	if code := catietasks.ErrorCode(streamErr); code != "" {
		payload, _ = jsonAPI.Marshal(map[string]any{"error": map[string]string{"message": streamErr.Error(), "type": "api_error", "code": code}})
	}
	return []byte("event: error\ndata: " + string(payload) + "\n\n")
}

func resolveRequestedUpstreamModel(requestModel string) (string, bool) {
	trimmed := strings.TrimSpace(requestModel)
	if trimmed == "" {
		return "", false
	}
	prefix, upstream, ok := strings.Cut(trimmed, "/")
	if !ok {
		return "", false
	}
	if !strings.EqualFold(strings.TrimSpace(prefix), "zen") {
		return "", false
	}
	upstream = strings.TrimSpace(upstream)
	if upstream == "" {
		return "", false
	}
	return upstream, true
}

func detectZenPreferredChannelTypes(requestModel string, isEmbeddingRequest bool) map[outbound.OutboundType]struct{} {
	upstreamModel, ok := resolveRequestedUpstreamModel(requestModel)
	if !ok {
		return nil
	}
	if isEmbeddingRequest {
		return map[outbound.OutboundType]struct{}{
			outbound.OutboundTypeOpenAIEmbedding: {},
		}
	}

	lowerModel := strings.ToLower(strings.TrimSpace(upstreamModel))
	switch {
	case strings.HasPrefix(lowerModel, "claude"):
		return map[outbound.OutboundType]struct{}{
			outbound.OutboundTypeAnthropic: {},
		}
	case strings.HasPrefix(lowerModel, "gemini"), strings.HasPrefix(lowerModel, "models/gemini"), strings.HasPrefix(lowerModel, "gemma"):
		return map[outbound.OutboundType]struct{}{
			outbound.OutboundTypeGemini: {},
		}
	case strings.HasPrefix(lowerModel, "gpt-"), strings.HasPrefix(lowerModel, "o1"), strings.HasPrefix(lowerModel, "o3"), strings.HasPrefix(lowerModel, "o4"), strings.HasPrefix(lowerModel, "text-embedding"), strings.HasPrefix(lowerModel, "text-moderation"):
		return map[outbound.OutboundType]struct{}{
			outbound.OutboundTypeOpenAIChat:     {},
			outbound.OutboundTypeOpenAIResponse: {},
			outbound.OutboundTypeVolcengine:     {},
			outbound.OutboundTypeMimo:           {},
		}
	default:
		return nil
	}
}

func outboundAttemptTypes(channelType outbound.OutboundType, request *model.InternalLLMRequest, outboundFormat, channelOverride string) []outbound.OutboundType {
	return outbound.ResolveAttemptTypesForChannel(channelType, request, outboundFormat, channelOverride)
}

// outboundAttemptTypesForChannel 是主转发路径使用的协议解析入口：在分组
// outbound_format 与旧渠道 override 之上，再叠加渠道自己声明的协议列表。
func outboundAttemptTypesForChannel(channelType outbound.OutboundType, request *model.InternalLLMRequest, groupOutboundFormat, channelOverride string, channelProtocols []string) []outbound.OutboundType {
	return outbound.ResolveAttemptTypesForChannelDeclared(channelType, request, groupOutboundFormat, channelOverride, channelProtocols)
}

func shouldTryAdapterFallback(result attemptResult, adapterIndex, attemptCount int) bool {
	if result.Success || result.Written || adapterIndex >= attemptCount-1 {
		return false
	}
	if errors.Is(result.Err, errFirstVisibleCandidateTimeout) || errors.Is(result.Err, errFirstVisibleOutputTimeout) {
		return false
	}
	// 只有路由级失败（换候选）才值得尝试另一种出站 adapter 格式。
	// 客户端错误 ScopeNone（如 context_length_exceeded 的 400）与 Key 级失败
	// ScopeSameChannel 都不该再换 adapter：前者必须立刻把上游错误体回给下游，
	// 后者换 adapter 只会用同一把 Key 多打一次，徒增延迟。
	return result.Decision.Scope == ScopeNextChannel
}

// modelUnavailableTargetKey scopes a deterministic model rejection to the actual
// configured target. ConnectionConfig endpoint IDs define target identity. Legacy
// channels instead resolve a protocol-specific base URL for each adapter.
func modelUnavailableTargetKey(channel *dbmodel.Channel, plan dbmodel.ConnectionPlan) string {
	if plan.Endpoint != nil {
		return "endpoint:" + plan.Endpoint.ID
	}
	protocol := outbound.EndpointProtocolForAdapter(plan.AdapterType)
	return "legacy:" + channel.GetNormalizedBaseUrlForProtocol(protocol)
}

func cooldownScopeForPlan(plan dbmodel.ConnectionPlan) string {
	if plan.Endpoint == nil {
		return ""
	}
	return plan.Endpoint.ID
}

func cooldownScopesForPlans(plans []dbmodel.ConnectionPlan) []string {
	if len(plans) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(plans))
	scopes := make([]string, 0, len(plans))
	for _, plan := range plans {
		scope := ""
		if plan.Endpoint != nil {
			scope = plan.Endpoint.ID
		}
		if _, exists := seen[scope]; exists {
			continue
		}
		seen[scope] = struct{}{}
		scopes = append(scopes, scope)
	}
	hasEndpointScope := false
	for _, scope := range scopes {
		if scope != "" {
			hasEndpointScope = true
			break
		}
	}
	if !hasEndpointScope {
		return nil
	}
	return scopes
}

func selectRelayCandidateKeyWithScopes(channel *dbmodel.Channel, iter *balancer.Iterator, failedKeyIDs []int, modelName string, ratelimitCooldown int, scopes []string) dbmodel.ChannelKey {
	if len(scopes) == 0 {
		return selectRelayCandidateKey(channel, iter, failedKeyIDs, modelName, ratelimitCooldown)
	}
	normalKey := balancer.SelectKeyForCooldownScopes(channel, failedKeyIDs, modelName, ratelimitCooldown, scopes...)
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
	preferredKey := balancer.SelectKeyForCooldownScopes(channel, excluded, modelName, ratelimitCooldown, scopes...)
	if preferredKey.ChannelKey == "" {
		return normalKey
	}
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
func isZenCandidateChannelAllowed(requestModel string, channelType outbound.OutboundType, isEmbeddingRequest bool) bool {
	preferred := detectZenPreferredChannelTypes(requestModel, isEmbeddingRequest)
	if len(preferred) == 0 {
		return true
	}
	_, ok := preferred[channelType]
	return ok
}

// Downstream rate limits are retired; channel admission remains per attempt.
func resolveCandidateModelName(requestModel string, item dbmodel.GroupItem) string {
	if upstreamModel, ok := resolveRequestedUpstreamModel(requestModel); ok {
		if strings.TrimSpace(item.ModelName) == "" || strings.EqualFold(strings.TrimSpace(item.ModelName), "zen") {
			return upstreamModel
		}
	}
	return item.ModelName
}

func apiKeyAllowsGroupCategory(allowedCategories string, groupCategory string) bool {
	allowedCategories = strings.TrimSpace(allowedCategories)
	if allowedCategories == "" {
		return true
	}
	category := strings.TrimSpace(groupCategory)
	if category == "" {
		return false
	}
	for _, allowed := range strings.Split(allowedCategories, ",") {
		if strings.EqualFold(strings.TrimSpace(allowed), category) {
			return true
		}
	}
	return false
}

// Handler 处理入站请求并转发到上游服务
func Handler(endpointType string, inboundType inbound.InboundType, c *gin.Context) {
	InflightInc()
	defer InflightDec()
	// 解析请求
	internalRequest, inAdapter, err := parseRequest(inboundType, c)
	if err != nil {
		return
	}
	// Parse model-name reasoning suffixes before model allowlist checks, deny
	// rules, and routing so every layer sees the authorized base model name.
	applyModelThinkingSuffixForEndpoint(endpointType, internalRequest)
	supportedModels := c.GetString("supported_models")
	if supportedModels != "" {
		supportedModelsArray := strings.Split(supportedModels, ",")
		for i := range supportedModelsArray {
			supportedModelsArray[i] = strings.TrimSpace(supportedModelsArray[i])
		}
		if !slices.Contains(supportedModelsArray, internalRequest.Model) {
			resp.Error(c, http.StatusBadRequest, "model not supported")
			return
		}
	}

	if rejectBlockedRequest(c, internalRequest) {
		return
	}

	requestModel := internalRequest.Model
	apiKeyID := c.GetInt("api_key_id")
	var streamSession *relayStreamSession
	var streamSessionOwned bool
	var lastErr error

	receivedAt := time.Now()
	if trace := relayRequestTraceFromContext(c); trace != nil {
		receivedAt = trace.startedAt
	}
	operationCtx, cancel := newRelayOperationContext(c.Request.Context())
	defer cancel()

	// 获取通道分组
	group, err := grp.GroupGetEnabledMapByEndpoint(endpointType, requestModel, operationCtx)
	directChannel := false
	if err != nil {
		// 指定渠道路由（XyzenSun direct-channel 移植）：分组不存在且模型含 `/` 时，
		// 按首个 `/` 切分为 channelName/modelName，构造虚拟单候选分组走主流程。
		// 分组优先：完整字符串能匹配分组时永远走分组，不进直连。
		virtualGroup, ok := resolveDirectChannelGroup(requestModel, endpointType)
		if !ok {
			lastErr = err
			log.Infof("model not found: model=%s endpoint_type=%s reason=%v", requestModel, endpointType, err)
			resp.Error(c, http.StatusNotFound, "model not found")
			return
		}
		group = virtualGroup
		directChannel = true
	}
	if !apiKeyAllowsGroupCategory(c.GetString("allowed_group_categories"), group.Category) {
		lastErr = fmt.Errorf("group category not allowed for api key: category=%s", group.Category)
		resp.Error(c, http.StatusBadRequest, "model not supported")
		return
	}
	operationCtx, budgetCancel, deadlineSource := withRelayRequestBudget(operationCtx, receivedAt, group.RequestTimeoutSeconds, c.GetInt("request_timeout_seconds"))
	defer budgetCancel()
	recoverySeconds, err := effectiveFirstVisibleRecoveryTimeout(group)
	if err != nil {
		log.Errorf("invalid first-visible recovery configuration: %v", err)
		resp.InternalError(c)
		return
	}
	if trace := relayRequestTraceFromContext(c); trace != nil {
		trace.setOperationDeadline(operationCtx, deadlineSource)
	}
	if err := operationCtx.Err(); err != nil {
		resp.Error(c, http.StatusGatewayTimeout, "relay operation timed out")
		return
	}

	// 检查条件路由：条件不匹配则跳过
	if group.Condition != "" {
		condCtx := condition.RequestContext{
			Model:    requestModel,
			APIKeyID: apiKeyID,
			Hour:     time.Now().UTC().Hour(),
		}
		if match, condErr := condition.Evaluate(group.Condition, condCtx); condErr != nil || !match {
			lastErr = fmt.Errorf("condition not met for group %s", group.Name)
			resp.Error(c, http.StatusNotFound, "model not found")
			return
		}
	}

	// Preflight and the first route round share one iterator. Creating it twice
	// advances RoundRobin twice and repeats Auto/Weighted sorting.
	routeModel := modelmapping.Resolve(operationCtx, requestModel, group.ID)
	iter := balancer.NewIterator(
		group,
		apiKeyID,
		routeModel,
		parseExcludedChannels(c.GetString("excluded_channels")),
		promptCacheKeyOf(internalRequest),
		internalRequest.ConversationID,
	)
	if iter.Len() == 0 {
		lastErr = errors.New("no available channel")
		resp.Error(c, http.StatusServiceUnavailable, "no available channel")
		return
	}

	previousWriter := c.Writer
	c.Set("relay_stream_error_renderer", inAdapter)
	writer := installRelayResponseWriter(c)
	defer func() {
		writer.close()
		c.Writer = previousWriter
	}()
	var stopKeepalive func()
	defer func() {
		if stopKeepalive != nil {
			stopKeepalive()
		}
	}()
	keepaliveStarted := false
	startKeepalive := func() bool {
		if keepaliveStarted {
			return true
		}
		enabled := internalRequest.Stream != nil && *internalRequest.Stream && group.StreamKeepaliveEnabled
		stop, started, keepaliveErr := startRelayStreamKeepalive(c, enabled, internalRequest.ConversationID)
		if keepaliveErr != nil {
			log.Warnf("stream keepalive initial write failed: %v", keepaliveErr)
			return false
		}
		if started {
			stopKeepalive = stop
			keepaliveStarted = true
		}
		return true
	}

	// Explicit replay is admitted only after authentication and routing preflight.
	// Ordinary requests keep the actual HTTP context for their entire lifecycle.
	if internalRequest.ResumeCursorPresent {
		if !internalRequest.ResumeCursorValid {
			resp.Error(c, http.StatusBadRequest, "invalid relay stream resume cursor")
			return
		}
		if !shouldUseRelayStreamSession(internalRequest) {
			resp.Error(c, http.StatusBadRequest, "stream resume requires a valid conversation_id")
			return
		}
	}
	if conversationID, sessionHash, ok := resolveRelayStreamSessionIdentity(endpointType, int(inboundType), apiKeyID, internalRequest); ok {
		var session *relayStreamSession
		var created bool
		var sessionErr error
		if internalRequest.ResumeCursorPresent {
			var found bool
			session, found = findRelayStreamSession(conversationID, apiKeyID, sessionHash)
			if !found {
				resp.Error(c, http.StatusConflict, "relay stream session not found for resume")
				return
			}
		} else {
			session, created, sessionErr = acquireRelayStreamSession(conversationID, apiKeyID, sessionHash)
		}
		if sessionErr != nil {
			resp.Error(c, http.StatusConflict, sessionErr.Error())
			return
		}
		streamSession, streamSessionOwned = session, created
		if !created {
			replayReq := &relayRequest{c: c, clientCtx: c.Request.Context(), operationCtx: operationCtx, internalRequest: internalRequest, apiKeyID: apiKeyID, requestModel: requestModel, streamSession: session, group: &group}
			serveRelayStreamSession(c, replayReq)
			if trace := relayRequestTraceFromContext(c); trace != nil {
				trace.stageRelayLog(dbmodel.RelayLog{Time: receivedAt.Unix(), RequestModelName: requestModel, RequestAPIKeyID: apiKeyID, ClientIP: c.ClientIP(), EndpointType: group.EndpointType, ActualModelName: requestModel, UseTime: int(time.Since(receivedAt).Milliseconds()), GenerationOutcome: dbmodel.RelayLogGenerationReplay, UpstreamOutcome: dbmodel.RelayLogUpstreamNone})
			}
			return
		}
		if !startKeepalive() {
			return
		}
		var replayCancel context.CancelCauseFunc
		var replayDeadlineCancel context.CancelFunc
		operationCtx, replayCancel, replayDeadlineCancel = newRelayReplayOperationContext(operationCtx)
		defer replayDeadlineCancel()
		defer replayCancel(nil)
		session.bindOperation(replayCancel)
		stopClientCancel := context.AfterFunc(c.Request.Context(), session.MarkClientGone)
		defer stopClientCancel()
		defer func() {
			if streamSessionOwned && !session.IsDone() {
				session.Finish(lastErr)
			}
		}()
	} else if internalRequest.ResumeCursorPresent {
		resp.Error(c, http.StatusBadRequest, "invalid relay stream resume identity")
		return
	}
	if !startKeepalive() {
		return
	}

	// 根据分组端点提供方做请求兼容改写
	internalRequest = rewriteConversationRequestByProvider(group, internalRequest)

	// 初始化 Metrics
	clientIP := c.ClientIP()
	reportedIP := reportedClientIPFromContext(c)
	userAgent := c.Request.UserAgent()
	metrics := NewRelayMetrics(apiKeyID, requestModel, endpointType, group.EndpointType, clientIP, userAgent, internalRequest)
	metrics.ReportedClientIP = reportedIP.IP
	metrics.ReportedClientIPSource = string(reportedIP.Source)
	metrics.SetRequestTrace(relayRequestTraceFromContext(c))
	metrics.OperationContext = operationCtx
	if trace := metrics.RequestTrace; trace != nil {
		trace.setOperationDeadline(operationCtx, deadlineSource)
	}

	// 请求级上下文
	req := &relayRequest{
		c:                    c,
		clientCtx:            c.Request.Context(),
		operationCtx:         operationCtx,
		inAdapter:            inAdapter,
		internalRequest:      internalRequest,
		metrics:              metrics,
		apiKeyID:             apiKeyID,
		requestModel:         requestModel,
		groupEndpointType:    group.EndpointType,
		group:                &group, // 传递分组对象用于策略读取
		iter:                 iter,
		streamSession:        streamSession,
		backgroundReplayUsed: new(atomic.Bool),
	}
	if isStreamingChatRequest(endpointType, internalRequest) && recoverySeconds > 0 {
		req.firstVisibleDeadline = newFirstVisibleRecovery(receivedAt, recoverySeconds)
	}

	maxRouteRetries := getMaxRouteRetries(&group)
	ratelimitCooldown := getRatelimitCooldown()
	maxTotalAttempts := getMaxTotalAttempts()
	if directChannel {
		// 指定渠道路由只尝试所指定渠道一次：无 Key 级重试、无路由轮次。
		maxRouteRetries = 1
		maxTotalAttempts = 1
	}

	// Diagnostic probe: requests that spend >5s between "received" and the
	// first upstream dispatch show up in the error log instead of silently
	// sitting in the live-request panel.
	reportRelayDispatchDelay(c, requestModel, endpointType)

	// Each request owns its generation, even for identical concurrent prompts.
	// executeRelay writes the response and metrics and owns the retry budget;
	// neither its result nor its errors may be replayed by a second execution.
	if err := executeRelay(req, group, requestModel, maxRouteRetries, ratelimitCooldown, maxTotalAttempts); err != nil {
		// Preserve the terminal failure for the stream-session owner. In
		// particular, a no-output retry sequence must finish the session with
		// its actual last error rather than the generic defer fallback.
		lastErr = err
		return
	}
	return
}

// attempt 统一管理一次通道尝试的完整生命周期
func (ra *relayAttempt) attempt() attemptResult {
	// Parsing belongs to the request; response IDs, terminal flags, and buffered
	// chunks belong to one attempt. A retry must not inherit discarded output.
	if adapter, supportsReset := ra.inAdapter.(interface{ ResetResponseState() }); supportsReset {
		adapter.ResetResponseState()
	}
	span := ra.iter.StartAttempt(ra.channel.ID, ra.usedKey.ID, ra.channel.Name, ra.internalRequest.Model)
	span.SetAdapterType(ra.adapterType.String())
	ra.logAttemptNumber = span.AttemptNumber()
	ra.metrics.liveAttempt(ra.channel.ID, ra.channel.Name, ra.internalRequest.Model, ra.logAttemptNumber)

	// 转发请求
	statusCode, fwdErr, selectedSpan := ra.forwardWithOptionalHedge(span)
	statusCode = providerHTTPStatusCode(statusCode, fwdErr)
	span = selectedSpan
	ra.metrics.SelectedAttempt = ra.logAttemptNumber
	if trace := ra.metrics.RequestTrace; trace != nil {
		trace.recordOutboundMaxTokens(ra.logAttemptNumber, ra.outboundBudget)
	}
	if fwdErr != nil && ra.streamSession == nil && isClientDisconnected(ra.clientCtx) {
		fwdErr = errClientDisconnected
	}

	// Client disconnected —— 不记失败统计、不记熔断、不写 failure hint。
	// 客户端是自己选择停止的，不是渠道出了问题。
	// 契约的执行机制：Decision 上的 SkipFailureAccounting 标记。
	// attempt() 本身不调 RecordFailure（熔断与 Auto 策略由调用方统一控制，
	// 避免 adapter 降级场景误熔断），因此这里必须把「不该计数」随 Decision
	// 一起传出去，由 executeRelay 的 shouldRecordChannelFailure 守卫落实。
	if errors.Is(fwdErr, errClientDisconnected) {
		span.End(dbmodel.AttemptCancelled, statusCode, "client disconnected")
		return attemptResult{
			Success:  false,
			Written:  ra.streamOutputWasCommitted(),
			Err:      fwdErr,
			Decision: RetryDecision{Scope: ScopeAbortAll, Reason: "client disconnected", Code: statusCode, SkipFailureAccounting: true},
		}
	}
	if errors.Is(fwdErr, errBackgroundReplayNoRetry) {
		written := ra.streamOutputWasCommitted()
		span.End(dbmodel.AttemptFailed, statusCode, "background-result replay failed; no additional generation")
		return attemptResult{
			Success: false,
			Written: written,
			Err:     fwdErr,
			Decision: RetryDecision{
				Scope:   ScopeAbortAll,
				Reason:  "same-endpoint background-result replay failed; do not generate again on another key or channel",
				Code:    statusCode,
				IsError: true,
			},
		}
	}

	// Catie Tasks bind one business request to one submitted task. The task
	// client performs bounded GET recovery itself, but no outer layer may retry
	// submission, rotate credentials, hedge, or replay into a second generation.
	if ra.taskState != nil && fwdErr != nil {
		written := ra.streamOutputWasCommitted()
		ra.collectResponse()
		span.End(dbmodel.AttemptFailed, statusCode, "Catie task request is not retried")
		return attemptResult{
			Success:  false,
			Written:  written,
			Err:      fwdErr,
			Decision: taskRetryDecision(statusCode, fwdErr, written),
		}
	}

	// 空输出重试（issue #106）：上游返回 200 但输出为空，换 Key 重试。
	// 不记录渠道失败统计/熔断（这不是渠道故障，只是模型偶尔返回空），
	// 但占用一次 Key 级重试名额，用完后换下一渠道。
	if errors.Is(fwdErr, errEmptyOutput) {
		span.End(dbmodel.AttemptFailed, statusCode, "empty output, retrying")
		return attemptResult{
			Success:  false,
			Written:  false,
			Err:      fwdErr,
			Decision: RetryDecision{Scope: ScopeSameChannel, Reason: "empty output, try another key", Code: statusCode, IsError: true},
		}
	}
	if errors.Is(fwdErr, errRobinInsufficientOutput) {
		written := ra.streamOutputWasCommitted()
		decision := robinInsufficientOutputDecision(written, isRetryEmptyOutputEnabled(), statusCode)
		span.End(dbmodel.AttemptFailed, statusCode, decision.Reason)
		return attemptResult{
			Success:  false,
			Written:  written,
			Err:      fwdErr,
			Decision: decision,
		}
	}

	// An accepted stream/nonstream token limit is a legal, protocol-complete
	// provider terminal. It is an incomplete generation, but not a channel
	// failure and not another retry: partial bytes and replay state stay intact.
	if termination, ok := terminalCauseFromError(fwdErr); ok && termination.Cause == model.TerminationCauseTokenLimit {
		ra.collectResponse()
		span.End(dbmodel.AttemptFailed, statusCode, "accepted token-limit terminal, no retry")
		return attemptResult{
			Success: false,
			Written: ra.streamOutputWasCommitted(),
			Err:     fwdErr,
			Decision: RetryDecision{
				Scope:                 ScopeNone,
				Reason:                "accepted token-limit terminal",
				Code:                  statusCode,
				IsError:               true,
				SkipFailureAccounting: true,
			},
		}
	}
	// 截断输出重试：非流式 200 但 finish_reason=length（被 max_tokens 掐断成半截）。
	// 与空输出同语义：不计渠道失败统计/熔断（内容质量问题而非渠道故障），
	// 占用一次 Key 级重试名额，用完后换下一渠道；受 maxTotalAttempts 预算保护。
	if errors.Is(fwdErr, errTruncatedOutput) {
		span.End(dbmodel.AttemptFailed, statusCode, "truncated output, retrying")
		return attemptResult{
			Success:  false,
			Written:  false,
			Err:      fwdErr,
			Decision: RetryDecision{Scope: ScopeSameChannel, Reason: "truncated output, try another key", Code: statusCode, IsError: true},
		}
	}

	// 检查是否已写入流式响应
	written := ra.streamOutputWasCommitted()
	termination, hasTerminal := terminalCauseFromError(fwdErr)
	deterministicFailure := hasTerminal && customErrorIsDeterministicFailure(termination)

	// 确定性失败豁免（Sub2API #3857 语义）：上游已声明这是确定性失败
	//（如 context_length_exceeded、content_filter、refusal），对同一请求重发
	//必然得到同一结果。直接终态，不进入默认分类，更不被自定义重试白名单覆盖。
	if deterministicFailure {
		ra.collectResponse()
		span.End(dbmodel.AttemptFailed, statusCode, "deterministic provider failure, no retry")
		return attemptResult{
			Success:  false,
			Written:  written,
			Err:      fwdErr,
			Decision: RetryDecision{Scope: ScopeNone, Reason: "deterministic provider failure, no retry", Code: statusCode, IsError: true, SkipFailureAccounting: true},
		}
	}

	// 使用错误分类驱动决策
	if errors.Is(fwdErr, errFirstVisibleCandidateTimeout) || errors.Is(fwdErr, errFirstVisibleOutputTimeout) {
		result := ra.firstVisibleTimeoutResult(statusCode, fwdErr)
		span.End(dbmodel.AttemptFailed, statusCode, result.Decision.Reason)
		return result
	}
	decision := ClassifyRelayError(statusCode, fwdErr, written)
	// 叠加渠道级错误策略与内置智能默认规则:公益站常把「模型别名不存在 / Key
	// 无该模型权限 / Key 无效」这类本可换渠道解决的失败包成 400,默认分类会直接
	// 终态透传给客户端造成中断。这里只在未写出响应时放宽为可重试,自愈优先。
	if !written {
		decision = applyErrorPolicy(decision, ra.channel, statusCode, extractUpstreamErrorDetail(fwdErr))
	}
	if decision.Scope == ScopeChannelCapacity {
		span.End(dbmodel.AttemptSkipped, statusCode, decision.Reason)
		return attemptResult{Err: fwdErr, Written: written, Decision: decision}
	}

	if !decision.SkipFailureAccounting {
		balancer.RecordKeyAvailability(ra.channel.ID, ra.usedKey.ID, ra.internalRequest.Model, statusCode, false)
	}

	if decision.Scope == ScopeNone && !decision.IsError {
		// ====== 成功 ======
		ra.collectResponse()
		ra.usedKey.TotalCost += ra.metrics.Stats.InputCost + ra.metrics.Stats.OutputCost
		ch.KeyUpdate(ra.usedKey)

		span.End(dbmodel.AttemptSuccess, statusCode, "")

		// Channel 维度统计
		attemptAccounting := ra.metrics.Stats
		if ra.internalRequest.EmbeddingInput != nil {
			// Non-chat quantities and usage belong to the business request, once.
			// Save also accounts for a completed upstream response whose downstream write failed.
			attemptAccounting = dbmodel.StatsMetrics{}
		}
		updateChannelSuccessStats(ra.channel.ID, span.Duration().Milliseconds(), attemptAccounting)
		st.ModelRecord(ra.channel.ID, ra.internalRequest.Model, dbmodel.StatsMetrics{
			WaitTime:       span.Duration().Milliseconds(),
			NonChatMetrics: attemptAccounting.NonChatMetrics,
			InputToken:     attemptAccounting.InputToken,
			OutputToken:    attemptAccounting.OutputToken,
			InputCost:      attemptAccounting.InputCost,
			OutputCost:     attemptAccounting.OutputCost,
			RequestSuccess: 1,
		})

		// 熔断器：记录成功
		balancer.RecordSuccess(ra.channel.ID, ra.usedKey.ID, ra.internalRequest.Model, ra.endpointScope)
		// Auto策略：记录成功
		balancer.RecordAutoSuccess(ra.channel.ID, ra.internalRequest.Model)
		// Auto策略：记录延迟（毫秒）
		balancer.RecordAutoLatency(ra.channel.ID, ra.internalRequest.Model, span.Duration().Milliseconds())
		// Auto策略：记录首 Token 延迟（TTFT，毫秒）。仅流式请求有 FirstTokenTime；
		// 非流式请求无首 token 概念，IsZero()==true 时自然跳过不记录（issue #183）。
		if !ra.metrics.FirstTokenTime.IsZero() {
			balancer.RecordAutoTTFT(ra.channel.ID, ra.internalRequest.Model, ra.metrics.FirstTokenTime.Sub(span.StartedAt()).Milliseconds())
		}
		// v2.9.0：成功响应上的软信号（假流式/空输出/截断/上游模型一致性）。
		// 只进 Auto 打分，不影响成功率、熔断与计费口径。
		recordSuccessSoftSignals(ra, span)
		// 可用度：成功加分（上限 100），仅 availability 策略生效。
		balancer.RecordKeyAvailability(ra.channel.ID, ra.usedKey.ID, ra.internalRequest.Model, statusCode, true)
		// 速度策略：记录 EMA 平滑 TPS（output_tokens / duration_seconds），仅 speed 策略生效。
		balancer.RecordKeySpeed(ra.channel.ID, ra.usedKey.ID, ra.internalRequest.Model, ra.metrics.Stats.OutputToken, span.Duration().Milliseconds())
		// 会话保持：更新粘性记录
		ra.updateSessionAffinity()

		return attemptResult{Success: true, Decision: decision}
	}

	// ====== 失败 ======
	ch.KeyUpdate(ra.usedKey)

	// 构造日志消息：决策摘要 + 上游原始错误（issue #93）。
	// fwdErr 形如 "upstream error: 429: {\"error\":...}"，已包含上游真实响应体，
	// 直接附在决策摘要后，便于在 relay log 中区分 429 的不同成因（资源耗尽 / RPM 限制等），
	// 而不是只看到笼统的 "rate limited, try another key"。
	msg := decision.String()
	if upstreamErr := extractUpstreamErrorDetail(fwdErr); upstreamErr != "" {
		msg = buildErrorMessage(msg, upstreamErr)
	}
	if ra.tryTotal > 1 {
		msg = buildAttemptMessage(ra.tryIndex, ra.tryTotal, msg)
	}
	span.End(dbmodel.AttemptFailed, statusCode, msg)

	// Channel 维度统计
	st.ChannelUpdate(ra.channel.ID, dbmodel.StatsMetrics{
		WaitTime:      span.Duration().Milliseconds(),
		RequestFailed: 1,
	})
	st.ModelRecord(ra.channel.ID, ra.internalRequest.Model, dbmodel.StatsMetrics{
		WaitTime:      span.Duration().Milliseconds(),
		RequestFailed: 1,
	})

	// 熔断器和 Auto 策略的记录由调用方（adapter fallback loop）控制，
	// 避免在 adapter 降级场景（如 Responses→Chat）中误触发熔断。

	if written {
		ra.collectResponse()
	}

	// 记录决策日志
	if decision.IsError {
		logRelayErrorfByContext(fwdErr, "[%s] channel %s adapter=%s attempt %d/%d failed: %s (decision: %s)",
			ra.internalRequest.RawAPIFormat, ra.channel.Name, ra.adapterType, ra.tryIndex, ra.tryTotal, fwdErr, decision.Scope.String())
	}

	return attemptResult{
		Success:  false,
		Written:  written,
		Err:      fmt.Errorf("channel %s adapter=%s attempt %d/%d: %w", ra.channel.Name, ra.adapterType, ra.tryIndex, ra.tryTotal, fwdErr),
		Decision: decision,
	}
}

func (ra *relayAttempt) firstVisibleTimeoutResult(statusCode int, err error) attemptResult {
	written := ra.streamOutputWasCommitted()
	if written {
		ra.collectResponse()
	}
	return attemptResult{
		Written:  written,
		Err:      err,
		Decision: ClassifyRelayError(statusCode, err, written),
	}
}

func (ra *relayAttempt) sessionAffinityModelName() string {
	if ra != nil && ra.iter != nil {
		return ra.iter.RequestModel()
	}
	if ra == nil || ra.relayRequest == nil {
		return ""
	}
	return ra.requestModel
}

func (ra *relayAttempt) updateSessionAffinity() {
	balancer.SetStickyFor(
		ra.apiKeyID,
		ra.sessionAffinityModelName(),
		promptCacheKeyOf(ra.internalRequest),
		ra.channel.ID,
		ra.usedKey.ID,
		ra.internalRequest.Model,
		ra.internalRequest.ConversationID,
	)
}

func robinInsufficientOutputDecision(written, retryEnabled bool, statusCode int) RetryDecision {
	switch {
	case written:
		return RetryDecision{
			Scope:   ScopeNone,
			Reason:  "empty internal tool envelope after output was committed",
			Code:    statusCode,
			IsError: true,
		}
	case !retryEnabled:
		return RetryDecision{
			Scope:   ScopeNone,
			Reason:  "empty internal tool envelope, retry disabled",
			Code:    statusCode,
			IsError: true,
		}
	default:
		return RetryDecision{
			Scope:   ScopeSameChannel,
			Reason:  "empty internal tool envelope, try another key",
			Code:    statusCode,
			IsError: true,
		}
	}
}

// parseRequest 解析并验证入站请求
func parseRequest(inboundType inbound.InboundType, c *gin.Context) (*model.InternalLLMRequest, model.Inbound, error) {
	body, err := readRelayRequestBody(c, getMaxRelayJSONBodyBytes())
	if err != nil {
		rejectRelayRequestBody(c, err)
		return nil, nil, err
	}

	inAdapter := inbound.Get(inboundType)
	if inAdapter == nil {
		resp.Error(c, http.StatusBadRequest, fmt.Sprintf("unsupported inbound type: %d", inboundType))
		return nil, nil, fmt.Errorf("unsupported inbound type: %d", inboundType)
	}
	internalRequest, err := inAdapter.TransformRequest(c.Request.Context(), body)
	if err != nil {
		resp.Error(c, http.StatusInternalServerError, err.Error())
		return nil, nil, err
	}

	// Pass through the original query parameters and request path
	internalRequest.Query = c.Request.URL.Query()
	internalRequest.RawPath = c.Request.URL.Path

	if err := internalRequest.Validate(); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return nil, nil, err
	}
	if err := model.ValidateClientReasoningControls(internalRequest); err != nil {
		resp.Error(c, http.StatusBadRequest, err.Error())
		return nil, nil, err
	}

	populateRelayRequestSessionFields(c, internalRequest, body)

	return internalRequest, inAdapter, nil
}

// forward 转发请求到上游服务
func providerHTTPStatusCode(statusCode int, err error) int {
	termination, ok := terminalCauseFromError(err)
	if ok && termination.UpstreamStreamError && termination.ProviderHTTPStatus != 0 {
		return termination.ProviderHTTPStatus
	}
	return statusCode
}

func recoveryProbeResult(statusCode int, err error) (int, bool) {
	termination, providerTerminal := terminalCauseFromError(err)
	statusCode = providerHTTPStatusCode(statusCode, err)
	succeeded := err == nil || (statusCode >= 200 && statusCode < 300 && providerTerminal && !termination.UpstreamStreamError)
	return statusCode, succeeded
}

func (ra *relayAttempt) forward() (statusCode int, resultErr error) {
	ctx := ra.operationCtx

	// 单次转发尝试超时（issue #122）：当分组配置了 attempt_time_out 时，
	// 为本次尝试创建带超时的派生上下文。超时后 context deadline exceeded
	// 被 isTimeoutError() 匹配，产生 ScopeNextChannel 决策。
	if ra.attemptTimeOutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(ra.attemptTimeOutSec)*time.Second)
		defer cancel()
	}
	requestForOutbound := ra.internalRequest
	if trace := relayRequestTraceFromContext(ra.c); trace != nil {
		trace.startDiagnosticAttempt(ra.logAttemptNumber, ra.channel.ID, ra.adapterType.String(), ctx)
	}
	defer func() {
		if trace := relayRequestTraceFromContext(ra.c); trace != nil {
			if ra.taskState != nil {
				trace.recordTaskSnapshot(ra.logAttemptNumber, ra.taskState.Snapshot())
			}
			trace.endDiagnosticAttempt(ra.logAttemptNumber, ctx, ra.streamSawExplicitTerminalEvent, ra.streamOutputTextPresent)
		}
	}()
	effectiveRewrite := (*rewrite.EffectiveConfig)(nil)
	// passthrough / raw（原始穿透）都要求原样转发客户端请求体，
	// 跳过 param_override 与改写引擎，避免请求体被二次加工。
	if ra.adapterType != outbound.OutboundTypePassthrough && ra.adapterType != outbound.OutboundTypeRaw {
		var err error
		requestForOutbound, effectiveRewrite, err = prepareInternalRequestForOutbound(ra.channel, ra.internalRequest, ra.groupEndpointType, ra.group)
		if err != nil {
			log.Warnf("failed to prepare outbound request data: %v", err)
			return 0, fmt.Errorf("failed to prepare outbound request data: %w", err)
		}
	}
	if ra.reasoningFallbackFromAttempt != 0 {
		requestForOutbound.ReasoningEffort = "high"
	}
	// The attempt-private request is the effective request for this route. Group
	// defaults, model rewrites and param overrides are applied to this clone.
	// Retries overwrite it with the latest prepared attempt; hedge lanes each own
	// a metrics snapshot and copy the selected lane back after coordination.
	ra.metrics.SetOutboundRequest(requestForOutbound)

	// 构建出站请求
	// 地址按本次尝试实际选中的 adapter 所属协议来挑选：多协议渠道可以把不同
	// 协议绑到不同 base URL（如火山方舟的 OpenAI 兼容在 /api/v3、Anthropic
	// 兼容在 /api/compatible）。未绑定协议或单地址渠道行为不变。
	plan, err := ra.channel.ConnectionPlanFor(ra.adapterType)
	if err != nil {
		return 0, err
	}
	ra.taskState = nil
	if plan.Endpoint != nil && plan.Endpoint.EffectiveTransport() == dbmodel.EndpointTransportCatieTasks {
		ra.taskState = catietasks.NewState()
	}
	scope := cooldownScopeForPlan(plan)
	ra.endpointScope = scope
	finishRecovery, allowed, recoveryErr := balancer.AcquireCooldownProbe(ctx, ra.channel.ID, ra.usedKey.ID, ra.internalRequest.Model, scope)
	if recoveryErr != nil {
		return 0, fmt.Errorf("%w: %v", errRecoveryProbeUnavailable, recoveryErr)
	}
	if !allowed {
		return 0, errRecoveryProbeUnavailable
	}
	stopRecoveryCancel := context.AfterFunc(ctx, func() { finishRecovery(false) })
	defer func() {
		stopRecoveryCancel()
		statusCode, recoverySucceeded := recoveryProbeResult(statusCode, resultErr)
		decision := ClassifyRelayError(statusCode, resultErr, false)
		if ra.taskState != nil && resultErr != nil {
			decision = taskRetryDecision(statusCode, resultErr, false)
		}
		if scope != "" || !(ra.protocolFallbackRemaining && decision.Scope == ScopeNextChannel) {
			recordUpstreamRecovery(ra.channel.ID, ra.usedKey.ID, ra.internalRequest.Model, decision, scope)
		}
		if trace := relayRequestTraceFromContext(ra.c); trace != nil {
			trace.recordUpstreamError(ra.logAttemptNumber, resultErr)
		}
		finishRecovery(recoverySucceeded)
	}()
	ra.networkObserver = nil
	defer func() {
		if ra.networkObserver == nil {
			return
		}
		if ctx.Err() != nil || (ra.taskState != nil && ra.taskState.Snapshot().CancelledAt != 0) {
			ra.networkObserver.Cancelled()
		}
		if trace := relayRequestTraceFromContext(ra.c); trace != nil {
			endpointID := ""
			if plan.Endpoint != nil {
				endpointID = plan.Endpoint.ID
			}
			trace.recordAttemptNetwork(ra.logAttemptNumber, ra.channel.ID, ra.adapterType.String(), ra.networkObserver.Snapshot(), endpointID, ra.internalRequest.Model, ra.usedKey.ID, ra.diagnosticHedgeLane)
		}
	}()
	outboundRequest, err := ra.channel.BuildConnectionRequest(ctx, plan, ra.outAdapter, requestForOutbound, ra.usedKey.ChannelKey)
	if err != nil {
		log.Warnf("failed to create request: %v", err)
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	if ra.reasoningFallbackURL != nil {
		pinnedURL := *ra.reasoningFallbackURL
		outboundRequest.URL = &pinnedURL
	}
	ra.outboundURL = outboundRequest.URL
	ra.outboundBudget = observeOutboundBudget(outboundRequest, requestForOutbound)
	ra.outboundBudget.ReasoningFallbackFromAttempt = ra.reasoningFallbackFromAttempt
	if trace := relayRequestTraceFromContext(ra.c); trace != nil {
		trace.recordOutboundMaxTokens(ra.logAttemptNumber, ra.outboundBudget)
	}

	// 复制请求头
	ra.copyHeaders(outboundRequest, effectiveRewrite)
	if plan.Endpoint != nil {
		ra.channel.ApplyConnectionHeaders(outboundRequest, plan, ra.usedKey.ChannelKey)
	}
	if trace := relayRequestTraceFromContext(ra.c); trace != nil {
		trace.wrapUpstreamRequest(ra.logAttemptNumber, ra.adapterType.String(), outboundRequest)
	}

	ra.configureBackgroundReplay(plan, outboundRequest)
	statusCode, err = ra.sendAndHandleRequest(ctx, outboundRequest)
	if !errors.Is(err, errBackgroundQueueNotice) {
		return statusCode, err
	}
	if isClientDisconnected(ra.clientCtx) {
		return statusCode, errClientDisconnected
	}
	replayRequest, replayErr := ra.newBackgroundReplayRequest(outboundRequest, ctx)
	if replayErr != nil {
		return ra.backgroundReplayFailure(statusCode, replayErr)
	}
	if trace := relayRequestTraceFromContext(ra.c); trace != nil {
		trace.recordBackgroundReplay(ra.logAttemptNumber)
	}
	ra.resetBackgroundReplayResponseState()
	replayStatus, replayErr := ra.sendAndHandleRequest(ctx, replayRequest)
	if replayErr != nil {
		return ra.backgroundReplayFailure(replayStatus, replayErr)
	}
	return replayStatus, nil
}

func (ra *relayAttempt) sendAndHandleRequest(ctx context.Context, outboundRequest *http.Request) (int, error) {
	response, dispatchGuard, err := ra.sendRequest(outboundRequest)
	if dispatchGuard != nil {
		defer dispatchGuard.Close()
	}
	if err != nil {
		if dispatchGuard != nil && (dispatchGuard.TimedOut() || (ra.firstVisibleTimeoutEnabled() && ra.firstVisibleRecoveryExpired())) {
			log.Warnf("first visible output timeout (%ds) while waiting for upstream response headers", ra.firstTokenTimeOutSec)
			return 0, ra.firstVisibleTimeoutError()
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		var upstream *upstreamHTTPError
		if errors.As(err, &upstream) {
			return upstream.statusCode, fmt.Errorf("failed to send request: %w", err)
		}
		return 0, fmt.Errorf("failed to send request: %w", err)
	}
	ctx = dispatchGuard.Context()
	defer response.Body.Close()
	stopBodyCancel := context.AfterFunc(ctx, func() { _ = response.Body.Close() })
	defer stopBodyCancel()
	if trace := relayRequestTraceFromContext(ra.c); trace != nil {
		trace.wrapUpstreamResponse(
			ra.logAttemptNumber,
			ra.adapterType.String(),
			response,
			ra.channel.RelayLogRawSSEUntil > time.Now().Unix(),
		)
	}

	statusCode, err := ra.handleForwardResponse(response)
	if err != nil {
		if ra.firstVisibleParent != nil && ra.firstVisibleParent.Err() != nil {
			return statusCode, ra.firstVisibleParent.Err()
		}
		return statusCode, err
	}
	if ra.internalRequest.Stream != nil && *ra.internalRequest.Stream {
		if err := ra.handleStreamResponse(ctx, response); err != nil {
			var upstream *upstreamHTTPError
			if errors.As(err, &upstream) {
				return upstream.statusCode, err
			}
			return response.StatusCode, err
		}
		return response.StatusCode, taskStreamCompletionError(ra.taskState)
	}
	if err := ra.handleResponse(ctx, response); err != nil {
		return response.StatusCode, err
	}
	return response.StatusCode, nil
}

func (ra *relayAttempt) handleForwardResponse(response *http.Response) (int, error) {
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return response.StatusCode, nil
	}
	if ra != nil && ra.firstVisibleTimeoutEnabled() {
		body, readErr := ra.readUpstreamErrorBody(response)
		if errors.Is(readErr, errFirstVisibleCandidateTimeout) || errors.Is(readErr, errFirstVisibleOutputTimeout) {
			return response.StatusCode, readErr
		}
		limitedBody := body
		if int64(len(limitedBody)) > maxErrorBodyBytes {
			limitedBody = limitedBody[:maxErrorBodyBytes]
			readErr = errors.New("upstream error response body too large")
		}
		return response.StatusCode, newUpstreamHTTPError(response, limitedBody, readErr)
	}
	return response.StatusCode, readUpstreamHTTPError(response, maxErrorBodyBytes)
}

func (ra *relayAttempt) readUpstreamErrorBody(response *http.Response) ([]byte, error) {
	if response == nil || response.Body == nil {
		return nil, errors.New("upstream response body is nil")
	}
	remaining, hasDeadline := ra.remainingFirstVisibleDeadline()
	if !hasDeadline {
		return io.ReadAll(io.LimitReader(response.Body, maxErrorBodyBytes+1))
	}
	if remaining <= 0 {
		_ = response.Body.Close()
		return nil, ra.firstVisibleTimeoutError()
	}
	var timedOut atomic.Bool
	timer := time.AfterFunc(remaining, func() {
		timedOut.Store(true)
		_ = response.Body.Close()
	})
	body, err := io.ReadAll(io.LimitReader(response.Body, maxErrorBodyBytes+1))
	timer.Stop()
	if err != nil && (timedOut.Load() || ra.firstVisibleDeadlineApplies(ra.firstVisibleParent)) {
		return body, ra.firstVisibleTimeoutError()
	}
	return body, err
}

func newUpstreamHTTPError(response *http.Response, body []byte, readErr error) error {
	now := time.Now()
	if int64(len(body)) > maxErrorBodyBytes {
		body = body[:maxErrorBodyBytes]
		readErr = errors.New("upstream error response body too large")
	}
	result := &upstreamHTTPError{
		statusCode:  response.StatusCode,
		body:        string(body),
		contentType: response.Header.Get("Content-Type"),
		retryAfter:  parseRetryAfterHeader(response.Header.Get("Retry-After"), now),
		receivedAt:  now,
		cause:       readErr,
	}
	if fields, ok := upstreamErrorFields(result); ok && fields.code == "model_cooldown" {
		var seconds int64
		if jsonAPI.Unmarshal(fields.resetSeconds, &seconds) == nil && seconds > 0 {
			result.retryAfter = max(result.retryAfter, retryAfterSeconds(seconds))
		}
	}
	return result
}

// upstreamErrorDetailPrefix 是 handleForwardResponse 生成的上游错误前缀。
const upstreamErrorDetailPrefix = "upstream error: "

// extractUpstreamErrorDetail 从 forward()/handleForwardResponse 产出的错误信息中
// 抽取上游真实错误（含状态码与响应体），用于 relay log 的 msg 字段，使 429 等错误能
// 原样展示上游响应，而不是只看到笼统的决策摘要（issue #93）。
//
// 错误形如 "upstream error: 429: {\"error\":...}"，这里返回 "429: {\"error\":...}"；
// 若外层再包了一层 channel/attempt 前缀，也会定位到 "upstream error: " 后截取。
// 非 HTTP 错误（如网络错误、transformer 错误）则直接返回错误文本本身。
func extractUpstreamErrorDetail(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if idx := strings.Index(s, upstreamErrorDetailPrefix); idx >= 0 {
		return s[idx+len(upstreamErrorDetailPrefix):]
	}
	return s
}

// clientErrorType 为非 JSON 上游错误体合成 OpenAI 兼容 envelope 时选择 type。
func clientErrorType(statusCode int) string {
	switch statusCode {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized, http.StatusForbidden:
		return "authentication_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		return "api_error"
	}
}

// writeClientTerminalError 在 ScopeNone 等「不再重试」的终态下，把上游错误尽量原样
// 回给下游客户端，而不是吞成管理端风格的 502 "upstream service unavailable"。
//
// 这样下游（如 omp/oh-my-pi）才能识别 context_length_exceeded / prompt is too long
// 等溢出信号并自动触发上下文压缩，而不是被网关伪装错误挡住。
//
// 策略：
//  1. statusCode>=400 且错误中带有上游 JSON body → 原样 HTTP 状态 + 原样 body；
//  2. 有上游纯文本 body → 包成 OpenAI 兼容 {"error":{...}}，状态码仍用上游；
//  3. 没有可用 body → 合成最小 OpenAI 兼容错误；
//  4. 非 HTTP 错误 / 无效状态 → 回退 BadGateway。
func writeClientTerminalError(c *gin.Context, channel *dbmodel.Channel, channelType outbound.OutboundType, statusCode int, err error) {
	if c == nil || relaySemanticWritten(c) {
		return
	}
	var modelUnavailableErr *modelTargetsUnavailableClientError
	modelUnavailable := errors.As(err, &modelUnavailableErr)
	if c.Writer.Written() {
		err = catietasks.ClientError(err)
		if adapter, exists := c.Get("relay_stream_error_renderer"); exists {
			if renderer, ok := adapter.(streamInterruptionRenderer); ok {
				payload, renderErr := renderer.TransformStreamInterruption(c.Request.Context(), err)
				if renderErr == nil && len(payload) > 0 {
					_, _ = c.Writer.Write(payload)
					_ = http.NewResponseController(c.Writer).Flush()
					return
				}
			}
		}
		errorType := clientErrorType(statusCode)
		var errorCode any = statusCode
		if modelUnavailable {
			errorType = "upstream_unavailable"
			errorCode = "upstream_model_unavailable"
		}
		payload, _ := jsonAPI.Marshal(map[string]any{"error": map[string]any{"message": err.Error(), "type": errorType, "code": errorCode}})
		_, _ = c.Writer.Write([]byte("event: error\ndata: " + string(payload) + "\n\n"))
		_ = http.NewResponseController(c.Writer).Flush()
		return
	}
	if modelUnavailable {
		c.AbortWithStatusJSON(statusCode, gin.H{"error": gin.H{
			"message": modelUnavailableErr.Error(),
			"type":    "upstream_unavailable",
			"code":    "upstream_model_unavailable",
		}})
		return
	}
	if termination, ok := terminalCauseFromError(err); ok && termination.Cause.IsProviderRefusal() {
		code := "content_filter"
		if termination.Cause == model.TerminationCauseRefusal {
			code = "refusal"
		}
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": termination.Detail, "type": "invalid_request_error", "code": code}})
		return
	}
	contentPolicyFailure := false
	if evidence := upstreamErrorEvidence(err); evidence != nil {
		contentPolicyFailure = evidence.Category == "content_policy" || evidence.Category == "misalignment_policy_violation"
	}
	if statusCode < 400 {
		if code := catietasks.ErrorCode(err); code != "" {
			c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": err.Error(), "type": "api_error", "code": code}})
			return
		}
		resp.BadGateway(c)
		return
	}
	if channel != nil && channel.EffectiveErrorPresentationMode() == dbmodel.ChannelErrorPresentationPassthrough &&
		!contentPolicyFailure &&
		classifyErrorForClient(statusCode, extractUpstreamErrorDetail(err)) != ErrorClassRequest {
		if upstream := upstreamHTTPErrorFromError(err); upstream != nil && upstream.statusCode >= 400 && upstream.cause == nil {
			c.Data(upstream.statusCode, upstream.contentType, []byte(upstream.body))
			c.Abort()
			return
		}
	}

	detail := extractUpstreamErrorDetail(err)
	bodyText := strings.TrimSpace(detail)
	if prefix := fmt.Sprintf("%d: ", statusCode); strings.HasPrefix(bodyText, prefix) {
		bodyText = strings.TrimSpace(bodyText[len(prefix):])
	}

	// 自定义错误透传规则（Sub2API 风格）：在原样透传之前查表。
	// 命中则按规则改写最终状态码与 message；未命中走下方默认透传逻辑。
	// 规则只改呈现，不改重试决策（决策已在 attempt() 中确定），也不伪造成功。
	// Channel-level message template wins over the global rules; it only rewrites
	// the message (status stays upstream) and skips caller-side deterministic
	// signals internally so downstream auto-compaction keeps working.
	if !contentPolicyFailure {
		if message, ok := applyChannelErrorMessageTemplate(channelErrorMessageTemplate(channel), statusCode, detail); ok {
			writeCustomErrorPresentation(c, statusCode, message)
			return
		}

		if rule := matchCustomErrorRule(getCustomErrorRules(), channelType, statusCode, detail); rule != nil {
			if outStatus, outMessage, ok := resolveCustomErrorPresentation(rule, statusCode, detail); ok {
				writeCustomErrorPresentation(c, outStatus, outMessage)
				return
			}
		}
	}

	if bodyText != "" && bodyText != "response body too large" {
		body := []byte(bodyText)
		if jsonAPI.Valid(body) {
			c.Data(statusCode, "application/json", body)
			c.Abort()
			return
		}
		if payload, mErr := jsonAPI.Marshal(map[string]any{
			"error": map[string]any{
				"message": bodyText,
				"type":    clientErrorType(statusCode),
				"code":    "",
				"param":   "",
			},
		}); mErr == nil {
			c.Data(statusCode, "application/json", payload)
			c.Abort()
			return
		}
	}

	// 上游没有可用正文时的兜底文案:按面向下游的三级分级给出更友好的提示。
	// 有正文的上游错误在上方已原样透传,可识别信号(context_length_exceeded 等)
	// 不会被这一步覆盖。
	message := clientErrorMessageForClass(classifyErrorForClient(statusCode, detail), statusCode)
	if payload, mErr := jsonAPI.Marshal(map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    clientErrorType(statusCode),
			"code":    "",
			"param":   "",
		},
	}); mErr == nil {
		c.Data(statusCode, "application/json", payload)
		c.Abort()
		return
	}
	resp.Error(c, statusCode, message)
}

func upstreamHTTPErrorFromError(err error) *upstreamHTTPError {
	var upstreamErr *upstreamHTTPError
	if !errors.As(err, &upstreamErr) || upstreamErr == nil {
		return nil
	}
	return upstreamErr
}

// copyHeaders 复制请求头，过滤 hop-by-hop 头
func (ra *relayAttempt) copyHeaders(outboundRequest *http.Request, effectiveRewrite *rewrite.EffectiveConfig) {
	for key, values := range ra.c.Request.Header {
		if hopByHopHeaders[strings.ToLower(key)] {
			continue
		}
		for _, value := range values {
			outboundRequest.Header.Set(key, value)
		}
	}
	if len(ra.channel.CustomHeader) > 0 {
		for _, header := range ra.channel.CustomHeader {
			outboundRequest.Header.Set(header.HeaderKey, header.HeaderValue)
		}
	}

	// 分组级自定义请求头（XyzenSun 移植）：只补客户端与渠道均未设置的键，
	// 同名时渠道覆盖分组（渠道头已在上方先应用）。
	if ra.group != nil {
		for _, header := range ra.group.CustomHeader {
			if strings.TrimSpace(header.HeaderKey) == "" {
				continue
			}
			if _, exists := outboundRequest.Header[http.CanonicalHeaderKey(header.HeaderKey)]; exists {
				continue
			}
			outboundRequest.Header.Set(header.HeaderKey, header.HeaderValue)
		}
	}

	if effectiveRewrite != nil && len(effectiveRewrite.ExtraHeaders) > 0 {
		for key, value := range effectiveRewrite.ExtraHeaders {
			outboundRequest.Header.Set(key, value)
		}
	}
}

// sendRequest 发送 HTTP 请求
func (ra *relayAttempt) sendRequest(req *http.Request) (*http.Response, *firstVisibleDispatchGuard, error) {
	// SSRF 防护（issue #219）：校验最终出站 URL 并把安全 IP 钉入 context，
	// 杜绝 DNS rebinding。relay 主链路的渠道/号池 Base URL 在此前未经校验，
	// editor 可借此打云元数据端点等内网地址。
	dispatchGuard := ra.withFirstVisibleDeadline(req.Context(), ra.firstTokenTimeOutSec)
	req = req.WithContext(dispatchGuard.Context())
	source := "direct"
	if ra.taskState != nil {
		source = "task_submission"
	}
	ra.networkObserver = dbmodel.NewRelayNetworkObserver(source)
	req = req.WithContext(ra.networkObserver.Context(req.Context()))
	if ra.taskState == nil {
		safeCtx, err := xurl.AssertSafeRequestWithPin(req)
		if err != nil {
			log.Warnf("ssrf check failed for %s: %v", req.URL.Redacted(), err)
			return nil, dispatchGuard, fmt.Errorf("upstream url is not allowed: %w", err)
		}
		req = req.WithContext(safeCtx)
	}

	httpClient, err2 := helper.ChannelHttpClient(ra.channel)
	if err2 != nil {
		log.Warnf("failed to get http client: %v", err2)
		return nil, dispatchGuard, err2
	}

	// This is the actual dispatch boundary: routing, rewriting, serialization and
	// SSRF validation have completed. The guard uses a stoppable timer rather than
	// attaching a permanent deadline to the request context, so a visible answer
	// arriving before the deadline does not cut the long stream off later.
	if ra.firstVisibleTimeoutEnabled() {
		ra.setKeepalivePhase(relayKeepalivePhaseHeaderWait)
	}
	markDispatch := func() {
		ra.networkObserver.Dispatch()
		if trace := relayRequestTraceFromContext(ra.c); trace != nil {
			trace.markUpstreamSendStarted(ra.logAttemptNumber)
		}
	}

	if ra.internalRequest.IsEmbeddingRequest() {
		req = model.StartNonChatTiming(req)
	}
	var response *http.Response
	var err error
	if ra.taskState != nil {
		stream := ra.internalRequest.Stream != nil && *ra.internalRequest.Stream
		response, err = catietasks.Do(req.Context(), httpClient, req, catietasks.Config{Stream: stream, OnSubmissionStart: markDispatch, OnSubmissionHeaders: ra.networkObserver.Headers}, ra.taskState)
	} else {
		markDispatch()
		response, err = httpClient.Do(req)
		if err == nil {
			ra.networkObserver.Headers()
		}
	}
	if err != nil {
		logRelayErrorfByContext(err, "failed to send request: %v", err)
		return nil, dispatchGuard, taskResponseError(err)
	}
	ra.networkObserver.ObserveHeaders(response.Header)
	response.Body = ra.networkObserver.Body(response.Body)
	model.AttachNonChatTiming(response, req)
	dispatchGuard.ResponseHeadersReceived()

	return response, dispatchGuard, nil
}

// readStreamMismatchBody preserves candidate and recovery deadlines
// after response headers have arrived. A non-SSE Content-Type is invalid for a
// stream request, but a peer can still send headers and then leave the body
// blocked forever. Closing the body from the watchdog unblocks the read.
func (ra *relayAttempt) readStreamMismatchBody(body io.ReadCloser) ([]byte, error) {
	if body == nil {
		return nil, errors.New("upstream response body is nil")
	}
	limited := io.LimitReader(body, 16*1024)
	remaining, ok := ra.remainingFirstVisibleDeadline()
	if !ok {
		return io.ReadAll(limited)
	}
	if remaining <= 0 {
		_ = body.Close()
		return nil, ra.firstVisibleTimeoutError()
	}

	var timedOut atomic.Bool
	timer := time.AfterFunc(remaining, func() {
		timedOut.Store(true)
		_ = body.Close()
	})
	data, readErr := io.ReadAll(limited)
	timer.Stop()
	if readErr != nil && (timedOut.Load() || (ra.firstVisibleParent != nil && ra.firstVisibleDeadlineApplies(ra.firstVisibleParent))) {
		log.Warnf("first visible output timeout (%ds) after upstream sent a non-SSE response body", ra.firstTokenTimeOutSec)
		return data, ra.firstVisibleTimeoutError()
	}
	return data, readErr
}

// handleStreamResponse 处理流式响应
func (ra *relayAttempt) handleStreamResponse(ctx context.Context, response *http.Response) (retErr error) {
	if ra.firstVisibleTimeoutEnabled() && ra.firstVisibleCandidateDeadline.IsZero() && ra.firstTokenTimeOutSec > 0 {
		ra.firstVisibleCandidateDeadline = time.Now().Add(time.Duration(ra.firstTokenTimeOutSec) * time.Second)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var lastEventIndex, lastEventBytes int64
	failureStage, failureKind := "", ""
	markStreamFailure := func(stage, kind string) {
		failureStage, failureKind = stage, kind
	}
	defer func() {
		if retErr == nil {
			return
		}
		if failureKind == "" {
			switch {
			case errors.Is(retErr, errFirstVisibleOutputTimeout):
				failureStage, failureKind = "deadline", "first_visible_timeout"
			case errors.Is(retErr, errStreamIdleTimeout):
				failureStage, failureKind = "deadline", "stream_idle_timeout"
			case errors.Is(retErr, errMissingStreamTerminal):
				failureStage, failureKind = "terminal", "missing_terminal"
			case errors.Is(retErr, errProviderTerminalFailure):
				failureStage, failureKind = "terminal", "provider_failure"
			case errors.Is(retErr, errClientDisconnected):
				failureStage, failureKind = "client", "cancelled"
			case errors.Is(retErr, context.DeadlineExceeded):
				failureStage, failureKind = "deadline", "operation_timeout"
			case errors.Is(retErr, context.Canceled):
				failureStage, failureKind = "operation", "cancelled"
			}
		}
		if failureKind != "" && ra.metrics != nil && ra.metrics.RequestTrace != nil {
			ra.metrics.RequestTrace.recordStreamFailure(ra.logAttemptNumber, failureStage, failureKind, lastEventIndex, lastEventBytes)
		}
	}()
	// Canceling the reader goroutine alone cannot unblock a pending Body.Read.
	defer response.Body.Close()
	hasDownstreamOutput := false // Payload committed to a client or replay session.
	if ra.streamSession != nil && ra.canPassthroughStream() {
		ra.streamSession.mu.Lock()
		ra.streamSession.preserveWire = true
		ra.streamSession.mu.Unlock()
	}

	// 安全网：确保 stream session 在所有退出路径上都被关闭，
	// 避免外层 defer 产生 "relay stream ended without a terminal result"。
	defer func() {
		if ra.streamSession != nil && !ra.streamSession.IsDone() {
			// Empty output and missing-terminal failures before any downstream
			// bytes are retryable. Keep the session open so the next key/channel
			// attempt can continue the same client-visible stream instead of
			// closing it before the retry loop runs.
			if retErr != nil && !hasDownstreamOutput && !ra.streamOutputWasCommitted() {
				return
			}
			ra.streamSession.Finish(retErr)
		}
	}()

	if ct := response.Header.Get("Content-Type"); ct != "" && !strings.Contains(strings.ToLower(ct), "text/event-stream") {
		ra.setKeepalivePhase(relayKeepalivePhaseBodyWait)
		body, readErr := ra.readStreamMismatchBody(response.Body)
		if errors.Is(readErr, errFirstVisibleOutputTimeout) {
			return readErr
		}
		if readErr != nil {
			return fmt.Errorf("failed to read non-SSE stream response: %w", readErr)
		}
		if isExplicitAnswerNotice(string(body)) {
			return providerTerminalFailureError(answerNoticeTermination())
		}
		return fmt.Errorf("upstream returned non-SSE content-type %q for stream request: %s", ct, string(body))
	}

	previousContentType := ra.c.Writer.Header().Get("Content-Type")
	defer func() {
		// A failed, uncommitted stream may become a normal JSON error response.
		// Leaving the SSE header in place makes clients parse that error as SSE.
		if retErr != nil && !ra.streamOutputWasCommitted() {
			ra.c.Header("Content-Type", previousContentType)
		}
	}()

	// 设置 SSE 响应头
	ra.setKeepalivePhase(relayKeepalivePhaseBodyWait)
	ra.c.Header("Content-Type", "text/event-stream")
	ra.c.Header("Cache-Control", "no-cache, no-transform")
	ra.c.Header("Connection", "keep-alive")
	ra.c.Header("X-Accel-Buffering", "no")
	ra.c.Writer.Header().Del("ETag")
	if ra.internalRequest.ConversationID != "" {
		ra.c.Header("X-Conversation-ID", ra.internalRequest.ConversationID)
	}

	firstVisibleOutputPending := true
	hasVisibleContent := false // 是否已产生可见内容（issue #155 流式空输出检测）
	// sawDoneMarker 记录是否已收到上游的 SSE 终止标记 `data: [DONE]`。
	// 不在收到标记的当场 return：[DONE] 本身仍需要走完正常的 chunk 处理，
	// 因为入站适配器会把它渲染成客户端协议对应的终止帧（openai: `data: [DONE]\n\n`），
	// 直接 return 会吞掉客户端期待的流终止帧。收尾由下一轮循环顶部的
	// sawDoneMarker 分支完成。
	sawDoneMarker := false
	// Confirmed Chat finish chunks precede an optional usage-only tail. A stop
	// attached to continued content is only a hint and must not arm this timer.
	var terminalTailTimer *time.Timer
	var terminalTailC <-chan time.Time
	defer func() {
		if terminalTailTimer != nil {
			terminalTailTimer.Stop()
		}
	}()
	strategy := getReasoningBufferStrategy(ra.channel, ra.group)
	shouldBuffer := (strategy == "buffer") // buffer=暂存; immediate=立即发送
	if ra.canPassthroughStream() {
		shouldBuffer = false
	}
	if ra.metrics != nil && ra.metrics.RequestTrace != nil {
		ra.metrics.RequestTrace.recordReasoningBufferStrategy(strategy, shouldBuffer)
	}
	var reasoningBuffer [][]byte // 暂存仅含 reasoning 的 chunk，待可见内容到达后 flush
	var reasoningBufferBytes int // reasoningBuffer 累计字节数，用于软上限判定（见 maxReasoningBufferBytes）
	var reasoningBufferChunks int
	var reasoningBufferReasoningBytes int
	recordReasoningBufferFlush := func() {
		if ra.metrics != nil && ra.metrics.RequestTrace != nil && reasoningBufferChunks > 0 {
			ra.metrics.RequestTrace.recordReasoningBufferFlush(reasoningBufferChunks)
		}
		reasoningBufferChunks = 0
		reasoningBufferReasoningBytes = 0
	}
	clientDone := ra.clientCtx.Done()
	clientDisconnected := false
	clientDisconnectLogged := false
	markClientDisconnected := func() {
		if clientDisconnected {
			return
		}
		clientDisconnected = true
		clientDone = nil
		if ra.streamSession == nil {
			return
		}
		// 启动断连宽限计时。带 stream session 时循环会继续读上游（以支持断线
		// 重连重放），这段时间里会话既不是 done、也无法被驱逐，其缓冲会一直占
		// 着内存。宽限期到后由下面的 clientGoneTicker 强制收尾（issue #196）。
		ra.streamSession.MarkClientGone()
	}
	logClientDisconnected := func() {
		if !clientDisconnected || clientDisconnectLogged {
			return
		}
		clientDisconnectLogged = true
		log.Warnf(clientDisconnectedLogMessage)
	}
	markStreamOutputCommitted := func() {
		hasDownstreamOutput = true
		ra.markStreamOutputCommitted()
	}
	streamOutputWasCommitted := func() bool {
		return hasDownstreamOutput || ra.streamOutputWasCommitted()
	}
	streamFailureEventWritten := false
	emitStreamInterruption := func(streamErr error, force bool) {
		if !force && !streamOutputWasCommitted() {
			return
		}
		if streamFailureEventWritten {
			return
		}

		ra.hedgeVisibleChunk = false
		payload := ra.renderStreamInterruption(ctx, streamErr)
		if ra.streamSession != nil {
			sessionEvents := ra.streamSession.AddPayload(payload)
			// A replayable native error event is the terminal state. Finish with
			// nil so reconnectors do not receive the same error twice through
			// serveRelayStreamSession's generic session-error fallback.
			markStreamOutputCommitted()
			streamFailureEventWritten = true
			if !clientDisconnected {
				for _, event := range sessionEvents {
					if _, err := ra.c.Writer.Write(ra.streamSession.formatEvent(event)); err != nil {
						markClientDisconnected()
						logClientDisconnected()
						break
					}
					if err := http.NewResponseController(ra.c.Writer).Flush(); err != nil {
						markClientDisconnected()
						logClientDisconnected()
						break
					}
				}
			}
			ra.streamSession.Finish(nil)
			return
		}

		if !clientDisconnected {
			if _, err := ra.c.Writer.Write(payload); err != nil {
				markClientDisconnected()
				logClientDisconnected()
			} else {
				if err := http.NewResponseController(ra.c.Writer).Flush(); err != nil {
					markClientDisconnected()
					logClientDisconnected()
				}
			}
		}
		// A forced error without a writable client is still terminal for this
		// request; do not replay the original generation against another route.
		markStreamOutputCommitted()
		streamFailureEventWritten = true
	}

	type sseReadResult struct {
		data            string
		frame           []byte
		err             error
		eventIndex      int64
		frameTerminated bool
	}
	results := make(chan sseReadResult, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Errorf("SSE reader panic recovered: %v", r)
			}
		}()
		defer close(results)
		scanner := rawSSEScanner(response.Body)
		var eventIndex int64
		for scanner.Scan() {
			eventIndex++
			frame := append([]byte(nil), scanner.Bytes()...)
			select {
			case results <- sseReadResult{data: rawSSEData(frame), frame: frame, eventIndex: eventIndex, frameTerminated: rawSSEFrameTerminated(frame)}:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case results <- sseReadResult{err: err}:
			case <-ctx.Done():
			}
		}

	}()

	var firstVisibleOutputTimer *time.Timer
	var firstVisibleOutputC <-chan time.Time
	if firstVisibleDelay, enabled := ra.remainingFirstVisibleDeadline(); firstVisibleOutputPending && enabled {
		firstVisibleOutputTimer = time.NewTimer(firstVisibleDelay)
		firstVisibleOutputC = firstVisibleOutputTimer.C
		defer func() {
			if firstVisibleOutputTimer != nil {
				firstVisibleOutputTimer.Stop()
			}
		}()
	}

	stopFirstVisibleOutputTimer := func() {
		if firstVisibleOutputTimer == nil {
			return
		}
		if !firstVisibleOutputTimer.Stop() {
			select {
			case <-firstVisibleOutputTimer.C:
			default:
			}
		}
		firstVisibleOutputTimer = nil
		firstVisibleOutputC = nil
	}
	finishRecoveryAfterDelivery := func() {
		ra.finishFirstVisibleRecovery()
		if firstVisibleOutputPending {
			stopFirstVisibleOutputTimer()
			if delay, enabled := ra.remainingFirstVisibleDeadline(); enabled {
				firstVisibleOutputTimer = time.NewTimer(delay)
				firstVisibleOutputC = firstVisibleOutputTimer.C
			}
		}
	}
	firstVisibleOutputTimeoutError := func() error {
		logClientDisconnected()
		log.Warnf("first visible output timeout (%ds), ending attempt", ra.firstTokenTimeOutSec)
		if err := response.Body.Close(); err != nil {
			log.Warnf("failed to close response body on first visible output timeout: %v", err)
		}
		timeoutErr := ra.firstVisibleTimeoutError()
		if streamOutputWasCommitted() {
			emitStreamInterruption(timeoutErr, false)
		}
		return timeoutErr
	}

	streamIdleTimeoutSeconds := 0
	groupStreamIdleTimeout := 0
	if ra.group != nil {
		groupStreamIdleTimeout = ra.group.StreamIdleTimeout
	}
	// 渠道级覆盖优先于分组：-1 跟随分组，0 显式关闭，>0 秒数。
	if resolved := ra.channel.EffectiveStreamIdleTimeout(groupStreamIdleTimeout); resolved > 0 {
		streamIdleTimeoutSeconds = resolved
	}
	var streamIdleTimer *time.Timer
	var streamIdleC <-chan time.Time
	startStreamIdleTimer := func() {
		if streamIdleTimeoutSeconds <= 0 || streamIdleTimer != nil {
			return
		}
		streamIdleTimer = time.NewTimer(time.Duration(streamIdleTimeoutSeconds) * time.Second)
		streamIdleC = streamIdleTimer.C
	}
	resetStreamIdleTimer := func() {
		if streamIdleTimer == nil {
			return
		}
		if !streamIdleTimer.Stop() {
			select {
			case <-streamIdleTimer.C:
			default:
			}
		}
		streamIdleTimer.Reset(time.Duration(streamIdleTimeoutSeconds) * time.Second)
		streamIdleC = streamIdleTimer.C
	}
	defer func() {
		if streamIdleTimer != nil {
			streamIdleTimer.Stop()
		}
	}()

	// 客户端断连后的宽限期检查。仅在存在 stream session 时有意义：没有 session
	// 的请求在客户端断连时会直接返回。周期远小于宽限期，保证及时收尾。
	var clientGoneTicker *time.Ticker
	var clientGoneC <-chan time.Time
	if ra.streamSession != nil {
		clientGoneTicker = time.NewTicker(relayStreamClientGoneCheckInterval)
		clientGoneC = clientGoneTicker.C
		defer clientGoneTicker.Stop()
	}

	noticeBuffer := &answerNoticeBuffer{}
	backgroundBuffer := &backgroundQueueBuffer{}
	var noticeTimer *time.Timer
	var noticeTimerC <-chan time.Time
	defer func() {
		if noticeTimer != nil {
			noticeTimer.Stop()
		}
	}()
	flushNotice := func() {
		if noticeTimer != nil {
			noticeTimer.Stop()
		}
		noticeTimerC = nil
		if len(noticeBuffer.payloads) == 0 {
			return
		}
		recordReasoningBufferFlush()
		writeReasoningBuffer(ra, reasoningBuffer, &clientDisconnected, markClientDisconnected, logClientDisconnected)
		reasoningBuffer, reasoningBufferBytes = nil, 0
		ra.hedgeVisibleChunk = true
		writeReasoningBuffer(ra, noticeBuffer.payloads, &clientDisconnected, markClientDisconnected, logClientDisconnected)
		if !clientDisconnected {
			ra.metrics.SetClientFirstFlushTime(time.Now())
		}
		noticeBuffer.payloads, noticeBuffer.bytes, noticeBuffer.released = nil, 0, true
		hasVisibleContent = true
		hasDownstreamOutput = ra.streamOutputWasCommitted()
	}
	flushBackground := func() {
		if len(backgroundBuffer.payloads) == 0 {
			return
		}
		bufferedText := backgroundBuffer.text
		ra.hedgeVisibleChunk = true
		writeReasoningBuffer(ra, backgroundBuffer.payloads, &clientDisconnected, markClientDisconnected, logClientDisconnected)
		if !clientDisconnected {
			ra.metrics.SetClientFirstFlushTime(time.Now())
		}
		backgroundBuffer.payloads, backgroundBuffer.bytes, backgroundBuffer.released = nil, 0, true
		backgroundBuffer.text = ""
		if strings.TrimSpace(bufferedText) != "" {
			hasVisibleContent = true
			if writer, ok := ra.c.Writer.(*relayResponseWriter); ok {
				writer.markVisible()
			}
		}
		hasDownstreamOutput = ra.streamOutputWasCommitted()
	}
	blockNotice := func() error {
		ra.streamTermination = answerNoticeTermination()
		ra.streamTermination.ProviderReason = ra.streamFinishReason
		blockedErr := providerTerminalFailureError(ra.streamTermination)
		ra.collectResponse()
		if ra.metrics.InternalResponse != nil {
			ra.metrics.InternalResponse.Termination = ra.streamTermination
		}
		noticeBuffer.payloads = nil
		reasoningBuffer = nil
		emitStreamInterruption(blockedErr, false)
		return blockedErr
	}
	finishAcceptedTerminal := func() error {
		if noticeBuffer.blocked() {
			return blockNotice()
		}
		if backgroundBuffer.matches() {
			backgroundNoticeErr := ra.backgroundQueueNoticeError(backgroundBuffer.text)
			backgroundBuffer.payloads = nil
			backgroundBuffer.bytes = 0
			backgroundBuffer.text = ""
			reasoningBuffer = nil
			reasoningBufferBytes = 0
			return backgroundNoticeErr
		}
		flushBackground()
		flushNotice()
		// A provider refusal, prompt block, pause_turn, content policy error, or context exhaustion
		// must be delivered as-is rather than retried with the identical
		// request. Other empty buffered streams remain eligible for the
		// existing no-output retry policy.
		acceptedTokenLimit := ra.streamTermination.Cause == model.TerminationCauseTokenLimit
		canReplayEmptyOutput := !acceptedTokenLimit && !ra.streamTermination.NoRetry && (!ra.streamTermination.HasCause() ||
			(!ra.streamTermination.Cause.IsProviderFailure() &&
				ra.streamTermination.Cause.AllowsIdenticalReplay() &&
				!ra.streamTermination.Cause.IsProviderRefusal()))
		if ra.taskState != nil {
			canReplayEmptyOutput = false
		}
		if isRetryEmptyOutputEnabled() && shouldBuffer && !hasVisibleContent && canReplayEmptyOutput && !ra.inlineReasoningExtracted && !ra.streamImageCallResult {
			log.Infof("channel %s returned empty stream (no visible content), will retry", ra.channel.Name)
			return errEmptyOutput
		}

		// When a terminal response is intentionally empty or empty-retry is
		// disabled, flush its buffered protocol frames. Otherwise strict
		// clients would receive neither the terminal event nor an error.
		if !hasVisibleContent && len(reasoningBuffer) > 0 {
			recordReasoningBufferFlush()
			writeReasoningBuffer(ra, reasoningBuffer, &clientDisconnected, markClientDisconnected, logClientDisconnected)
		}
		reasoningBuffer = nil
		reasoningBufferBytes = 0
		if payload, err := ra.flushChatFinishHints(ctx); err != nil {
			return err
		} else if len(payload) > 0 {
			writeReasoningBuffer(ra, [][]byte{payload}, &clientDisconnected, markClientDisconnected, logClientDisconnected)
		}
		ra.collectResponse()
		if ra.metrics != nil {
			if termination, refused := responseRefusal(ra.metrics.InternalResponse); refused {
				ra.streamTermination = termination
				recordResponseRefusal(ra.metrics.InternalResponse, termination)
				ra.metrics.SetInternalResponse(ra.metrics.InternalResponse, ra.internalRequest.Model)
			}
		}
		// Chat and Anthropic Messages adapters finalize their wire streams from a
		// terminal marker. Synthesize that internal marker when the provider
		// ended cleanly without sending Chat's [DONE].
		if !sawDoneMarker && !ra.canPassthroughStream() {
			switch ra.inAdapter.(type) {
			case *inopenai.ChatInbound, *inanthropic.MessagesInbound:
				payload, err := ra.inAdapter.TransformStream(ctx, &model.InternalLLMResponse{Object: "[DONE]", SawTerminalEvent: true})
				if err != nil {
					return err
				}
				writeReasoningBuffer(ra, [][]byte{payload}, &clientDisconnected, markClientDisconnected, logClientDisconnected)
			}
		}
		if clientDisconnected && ra.streamSession == nil {
			return errClientDisconnected
		}

		if ra.streamSession != nil {
			ra.streamSession.Finish(nil)
		}
		log.Infof("stream end")

		// 内容已写给客户端后才发现 token limit：协议上不可重试
		//（客户端已收到半截）。仅记录可观测日志。
		if hasVisibleContent && ra.streamTermination.Cause == model.TerminationCauseTokenLimit {
			log.Warnf("channel %s stream truncated by max_tokens with partial content already delivered; not retryable mid-stream", ra.channel.Name)
		}
		if !shouldBuffer && !hasVisibleContent {
			log.Warnf("channel %s returned empty stream (immediate strategy, no retry)", ra.channel.Name)
		}
		if !ra.canPassthroughStream() && ra.streamOutputTextPresent == nil {
			present := false
			ra.streamOutputTextPresent = &present
		}
		if ra.streamTermination.Cause.IsProviderRefusal() ||
			(!ra.canPassthroughStream() && acceptedTokenLimit) {
			ra.collectResponse()
			return providerTerminalFailureError(ra.streamTermination)
		}
		return nil
	}

	for {
		// 上游已发出 [DONE] 且该标记已经过本轮正常 chunk 处理写入客户端：主动收尾，
		// 不再阻塞等 EOF。
		// 动机（对齐上游 23fbd527，补上实测等价性缺口）：部分上游（及中间代理）
		// 发完 [DONE] 后并不关闭连接，继续等 EOF 会一直阻塞到客户端/中间层先超时
		// 断开，被记成 client disconnected —— 把一个本来成功的响应变成失败日志，
		// 并让请求 goroutine 与上游连接悬空。
		// 与 EOF 收尾共用 finishAcceptedTerminal（见其定义处注释），两条路径语义一致：
		// 空输出重试（issue #106/#155）、reasoningBuffer 释放、stream session Finish
		// 都不因终止方式不同而产生分叉。
		if sawDoneMarker || (ra.streamSawExplicitTerminalEvent && !ra.hasUnfinishedObservedStreamChoices()) {
			return finishAcceptedTerminal()
		}
		var (
			r                                 sseReadResult
			ok                                bool
			firstVisibleOutputDeadlineReached bool
		)

		select {
		case <-terminalTailC:
			// Continued content already read by the upstream reader wins over the
			// tail timer, just as it does over the idle/first-visible watchdogs.
			select {
			case r, ok = <-results:
			default:
				return finishAcceptedTerminal()
			}
		case <-noticeTimerC:
			flushNotice()
			if clientDisconnected && ra.streamSession == nil {
				return errClientDisconnected
			}
			continue
		case <-ctx.Done():
			if ra.streamSession == nil && isClientDisconnected(ra.clientCtx) {
				return errClientDisconnected
			}
			if ra.streamSawTerminalEvent && !ra.hasUnfinishedObservedStreamChoices() && !ra.streamTermination.Cause.IsProviderFailure() {
				return finishAcceptedTerminal()
			}
			if ra.firstVisibleDeadlineApplies(ctx) && (firstVisibleOutputPending || ra.firstVisibleRecoveryExpired()) {
				return firstVisibleOutputTimeoutError()
			}
			interruptedErr := fmt.Errorf("stream interrupted: %w", ctx.Err())
			emitStreamInterruption(interruptedErr, false)
			return interruptedErr
		case <-clientDone:
			if ra.streamSession == nil {
				log.Infof("client disconnected, stopping stream")
				return errClientDisconnected
			}
			markClientDisconnected()
			continue
		case <-clientGoneC:
			// 客户端已断连且上游在宽限期内仍未结束：强制结束会话并停止读取上游，
			// 避免断连会话的 replay 缓冲长期占用内存（issue #196 的 OOM 主因）。
			if !clientDisconnected {
				continue
			}
			// 重连的读取者接入时 Subscribe 会清掉宽限计时；它再次离开后这里负责
			// 重新起表。原请求的 clientCtx 早已 Done，无法再次触发 clientDone 分支，
			// 因此以「当前是否有订阅者」作为客户端是否在读的判据。
			if ra.streamSession.HasSubscribers() {
				continue
			}
			ra.streamSession.MarkClientGone()
			if !ra.streamSession.ClientGoneGraceExceeded() {
				continue
			}
			logClientDisconnected()
			log.Warnf("client gone and upstream still streaming after %s, closing stream session to release buffer",
				relayStreamClientGoneGrace)
			if err := response.Body.Close(); err != nil {
				log.Warnf("failed to close response body on client-gone grace timeout: %v", err)
			}
			ra.streamSession.Finish(errRelayStreamClientGone)
			return errClientDisconnected
		case <-firstVisibleOutputC:
			// A response frame queued at the deadline wins over the timeout. This
			// prevents discarding a visible token that the SSE reader already read.
			select {
			case r, ok = <-results:
				firstVisibleOutputDeadlineReached = true
			default:
				return firstVisibleOutputTimeoutError()
			}
		case <-streamIdleC:
			// Prefer an already-read upstream frame so it can reset the watchdog
			// before treating the stream as idle at the exact timeout boundary.
			select {
			case r, ok = <-results:
			default:
				idleErr := fmt.Errorf("%w (%ds)", errStreamIdleTimeout, streamIdleTimeoutSeconds)
				log.Warnf("stream idle timeout (%ds) after visible output, ending stream", streamIdleTimeoutSeconds)
				if err := response.Body.Close(); err != nil {
					log.Warnf("failed to close response body on stream idle timeout: %v", err)
				}
				emitStreamInterruption(idleErr, false)
				return idleErr
			}
		case r, ok = <-results:
		}

		if r.eventIndex > 0 {
			lastEventIndex = r.eventIndex
			lastEventBytes = int64(len(r.frame))
			if !r.frameTerminated && ra.metrics != nil && ra.metrics.RequestTrace != nil {
				ra.metrics.RequestTrace.recordIncompleteStreamEvent(ra.logAttemptNumber, r.eventIndex, lastEventBytes)
			}
		}

		if !ok {
			// results channel 被 SSE reader goroutine 关闭。
			// 需要区分正常结束（上游 EOF）和异常中断（ctx 取消/超时）。
			if ctxErr := ctx.Err(); ctxErr != nil {
				if ra.streamSession == nil && isClientDisconnected(ra.clientCtx) {
					return errClientDisconnected
				}
				if ra.streamSawTerminalEvent && !ra.hasUnfinishedObservedStreamChoices() && !ra.streamTermination.Cause.IsProviderFailure() {
					return finishAcceptedTerminal()
				}
				if ra.firstVisibleDeadlineApplies(ctx) && (firstVisibleOutputPending || ra.firstVisibleRecoveryExpired()) {
					return firstVisibleOutputTimeoutError()
				}
				interruptedErr := fmt.Errorf("stream interrupted: %w", ctxErr)
				emitStreamInterruption(interruptedErr, false)
				return interruptedErr
			}
			logClientDisconnected()
			// EOF confirms a final content-bearing stop hint; a timeout or read
			// failure above does not. Keep incomplete choices on the error path.
			if ra.hasCompleteChatFinishHints() {
				ra.recordStreamTermination(ra.chatFinishHintsTerminal())
			}

			// A clean HTTP EOF without any formal provider terminal marker is
			// not a successful completion. It is safe to retry only before any
			// response has been committed to this client or replay session.
			if !ra.streamSawTerminalEvent || ra.hasUnfinishedObservedStreamChoices() {
				log.Warnf("channel %s stream ended without a terminal event", ra.channel.Name)
				emitStreamInterruption(errMissingStreamTerminal, false)
				return errMissingStreamTerminal
			}
			if ra.streamTermination.Cause.IsProviderFailure() {
				providerErr := providerTerminalFailureError(ra.streamTermination)
				if len(reasoningBuffer) > 0 {
					recordReasoningBufferFlush()
					writeReasoningBuffer(ra, reasoningBuffer, &clientDisconnected, markClientDisconnected, logClientDisconnected)
					reasoningBuffer = nil
					reasoningBufferBytes = 0
					if ra.streamOutputWasCommitted() {
						hasDownstreamOutput = true
					}
				}
				if streamOutputWasCommitted() {
					// A protocol-native terminal failure was already delivered by
					// the inbound adapter. Reconnectors replay that frame rather
					// than receiving an additional synthetic error event.
					if ra.streamSession != nil {
						ra.streamSession.Finish(nil)
					}
				} else {
					emitStreamInterruption(providerErr, true)
				}
				return providerErr
			}

			return finishAcceptedTerminal()
		}
		if r.err != nil {
			if ra.firstVisibleDeadlineApplies(ctx) && (firstVisibleOutputPending || ra.firstVisibleRecoveryExpired()) {
				return firstVisibleOutputTimeoutError()
			}
			if ra.streamSawTerminalEvent && !ra.hasUnfinishedObservedStreamChoices() && !ra.streamTermination.Cause.IsProviderFailure() {
				// Once a provider terminal state has already been accepted, a
				// later socket error cannot rewrite that completed/policy outcome
				// into a second client-visible failure.
				log.Warnf("channel %s stream read failed after terminal event: %v", ra.channel.Name, r.err)
				return finishAcceptedTerminal()
			}
			logClientDisconnected()
			readFailureKind := "read_error"
			if errors.Is(r.err, io.ErrUnexpectedEOF) {
				readFailureKind = "unexpected_eof"
			}
			markStreamFailure("upstream_read", readFailureKind)
			logRelayErrorfByContext(r.err, "failed to read event: %v", r.err)
			readErr := taskResponseError(fmt.Errorf("failed to read stream event: %w", r.err))
			emitStreamInterruption(readErr, false)
			return readErr
		}
		resetStreamIdleTimer()

		var data []byte
		var chunkHasVisible bool
		var err error
		ra.streamChunkReasoningBytes, ra.streamChunkStructural, ra.streamChunkControl = 0, false, false
		ra.streamChunkReplayEligible = false
		if !rawSSEHasData(r.frame) {
			data = r.frame
			ra.streamChunkControl = true
		} else {
			data, chunkHasVisible, err = ra.transformStreamData(ctx, r.data)
			if ra.canPassthroughStream() {
				data = r.frame
				// Raw forwarding is byte preserving even for unknown extension
				// frames; missing terminal evidence remains diagnostic at EOF.
				err = nil
			}
		}
		if err != nil {
			if errors.Is(err, errMissingStreamTerminal) {
				markStreamFailure("terminal", "missing_terminal")
			} else if errors.Is(err, io.ErrUnexpectedEOF) {
				markStreamFailure("transform_event", "unexpected_eof")
			} else {
				markStreamFailure("transform_event", "invalid_event")
			}
			transformErr := fmt.Errorf("failed to transform stream event: %w", err)
			emitStreamInterruption(transformErr, false)
			return transformErr
		}
		backgroundQueueHeld := false
		if ra.backgroundReplayEnabled && !ra.canPassthroughStream() && ra.streamChunkReplayEligible &&
			!ra.streamChunkControl && ra.streamChunkReasoningBytes == 0 {
			var bufferErr error
			backgroundQueueHeld, bufferErr = backgroundBuffer.observe(ra.streamAnswerText, ra.streamAnswerBypass, data)
			if bufferErr != nil {
				return bufferErr
			}
		}
		if terminalTailTimer != nil && (!ra.streamSawTerminalEvent || ra.hasUnfinishedObservedStreamChoices()) {
			if !terminalTailTimer.Stop() {
				select {
				case <-terminalTailTimer.C:
				default:
				}
			}
			terminalTailTimer, terminalTailC = nil, nil
		}
		if !ra.canPassthroughStream() && ra.adapterEndpointProtocol() == "chat" && ra.streamSawTerminalEvent && !ra.hasUnfinishedObservedStreamChoices() && terminalTailTimer == nil {
			terminalTailTimer = time.NewTimer(2 * time.Second)
			terminalTailC = terminalTailTimer.C
		}
		// 上游流终止标记：记下但不在这里 return。[DONE] 仍要走完下方正常的
		// chunk 写入（buffer flush / stream session AddPayload / Write+Flush），
		// 收尾由下一轮循环顶部的 sawDoneMarker 分支完成。
		// 故意放在 transformStreamData 的错误处理之后：[DONE] chunk 上的真实
		// 转换错误仍应优先返回，不该被终止标记掩盖。
		if isSSEDoneMarker(r.data) {
			sawDoneMarker = true
		}
		if firstVisibleOutputDeadlineReached && (!chunkHasVisible || backgroundQueueHeld || len(data) == 0) {
			// A declared terminal response (for example, a prompt block) is a
			// valid no-output outcome. Metadata without a terminal declaration is
			// not: the visible-output deadline still applies.
			if ra.streamSawTerminalEvent && !ra.hasUnfinishedObservedStreamChoices() {
				firstVisibleOutputPending = false
				stopFirstVisibleOutputTimer()
			} else {
				return firstVisibleOutputTimeoutError()
			}
		}
		terminalProviderFailure := ra.streamTermination.Cause.IsProviderFailure()
		if len(data) == 0 {
			if terminalProviderFailure {
				providerErr := providerTerminalFailureError(ra.streamTermination)
				emitStreamInterruption(providerErr, true)
				return providerErr
			}
			continue
		}
		if chunkHasVisible && !backgroundQueueHeld && firstVisibleOutputPending {
			ra.metrics.SetUpstreamFirstVisibleTime(time.Now())
			firstVisibleOutputPending = false
			stopFirstVisibleOutputTimer()
			startStreamIdleTimer()
		}
		if sseCommentOnly(data) || ra.streamChunkControl {
			ra.hedgeVisibleChunk = false
			if !clientDisconnected {
				if _, writeErr := ra.c.Writer.Write(data); writeErr != nil {
					markClientDisconnected()
					return errClientDisconnected
				}
				if flushErr := http.NewResponseController(ra.c.Writer).Flush(); flushErr != nil {
					markClientDisconnected()
					return errClientDisconnected
				}
			}
			continue
		}
		shouldHoldNotice := false
		if !ra.canPassthroughStream() {
			shouldHoldNotice = noticeBuffer.observe(ra.streamAnswerText, ra.streamAnswerBypass)
		}
		if ra.streamSawTerminalEvent && !ra.hasUnfinishedObservedStreamChoices() && noticeBuffer.blocked() {
			return blockNotice()
		}
		if backgroundQueueHeld {
			continue
		}
		flushBackground()
		if shouldHoldNotice && noticeBuffer.bytes+len(data) <= answerNoticeLimit {
			noticeBuffer.payloads = append(noticeBuffer.payloads, data)
			noticeBuffer.bytes += len(data)
			if noticeTimer == nil {
				noticeTimer = time.NewTimer(time.Second)
				noticeTimerC = noticeTimer.C
			}
			continue
		}
		if noticeBuffer.bytes+len(data) > answerNoticeLimit {
			noticeBuffer.released = true
		}
		flushNotice()

		// issue #155：根据策略决定是否缓冲 reasoning chunks。
		// buffer 策略：暂存到 buffer，待可见内容到达后统一 flush（安全重试但 CF 可能超时）
		// immediate 策略：立即发送所有 chunks（实时体验但空输出不可重试）
		if !ra.canPassthroughStream() && !chunkHasVisible && !hasVisibleContent && !terminalProviderFailure &&
			!ra.streamOutputWasCommitted() &&
			(ra.streamChunkStructural || (shouldBuffer && (ra.streamChunkReasoningBytes > 0 || ra.streamSawTerminalEvent))) {
			// 软上限：累计字节超过 maxReasoningBufferBytes 时丢弃当前 buffer，避免
			// 长 reasoning-only 流内存无界增长。丢弃而非 flush 以保持空输出重试安全性
			// （hasVisibleContent 保持 false，仍可重试）。8 MiB reasoning-only 已属异常。
			if reasoningBufferBytes >= maxReasoningBufferBytes {
				if ra.metrics != nil && ra.metrics.RequestTrace != nil {
					ra.metrics.RequestTrace.recordReasoningBufferOverflow(reasoningBufferChunks, reasoningBufferReasoningBytes)
				}
				reasoningBuffer = nil
				reasoningBufferBytes = 0
				reasoningBufferChunks = 0
				reasoningBufferReasoningBytes = 0
			}
			reasoningBuffer = append(reasoningBuffer, data)
			reasoningBufferBytes += len(data)
			if ra.streamChunkReasoningBytes > 0 {
				if ra.metrics != nil && ra.metrics.RequestTrace != nil {
					ra.metrics.RequestTrace.recordReasoningBuffered(len(data))
				}
				reasoningBufferChunks++
				reasoningBufferReasoningBytes += len(data)
			}
			continue
		}

		// 同协议直通：上游适配器已按原格式解析，出站直通透传。字节不再二次序列化，
		// 直接把原 SSE data 封装写回客户端；visible/状态记录仍复用原有 chunk 解析。

		// 可见内容到达，先 flush 暂存的 reasoning buffer
		if len(reasoningBuffer) > 0 {
			recordReasoningBufferFlush()
			writeReasoningBuffer(ra, reasoningBuffer, &clientDisconnected, markClientDisconnected, logClientDisconnected)
			if clientDisconnected && ra.streamSession == nil {
				return errClientDisconnected
			}
			if ra.streamOutputWasCommitted() {
				hasDownstreamOutput = true
			}
			reasoningBuffer = nil
			reasoningBufferBytes = 0
		}
		if chunkHasVisible {
			hasVisibleContent = true
			if writer, ok := ra.c.Writer.(*relayResponseWriter); ok {
				writer.markVisible()
			}
		}

		ra.hedgeVisibleChunk = chunkHasVisible
		if ra.streamSession != nil {
			sessionEvents := ra.streamSession.AddPayload(data)
			if len(sessionEvents) > 0 {
				markStreamOutputCommitted()
				if chunkHasVisible || ra.streamChunkReasoningBytes > 0 {
					finishRecoveryAfterDelivery()
				}
			}
			if clientDisconnected {
				logClientDisconnected()
			} else {
				for _, event := range sessionEvents {
					if _, err := ra.c.Writer.Write(ra.streamSession.formatEvent(event)); err != nil {
						markClientDisconnected()
						logClientDisconnected()
						break
					}
					if flushErr := http.NewResponseController(ra.c.Writer).Flush(); flushErr != nil {
						markClientDisconnected()
						logClientDisconnected()
						break
					}
					if chunkHasVisible {
						ra.metrics.SetClientFirstFlushTime(time.Now())
					}
				}
			}
			if terminalProviderFailure {
				// The inbound adapter already emitted its protocol-compatible
				// terminal failure. Finish the replay session without appending a
				// second generic error event, but return an error for health/stats.
				ra.streamSession.Finish(nil)
				return providerTerminalFailureError(ra.streamTermination)
			}
			continue
		}

		if clientDisconnected {
			logClientDisconnected()
			continue
		}
		if _, err := ra.c.Writer.Write(data); err != nil {
			markClientDisconnected()
			logClientDisconnected()
			return errClientDisconnected
		}
		if !sseCommentOnly(data) {
			markStreamOutputCommitted()
		}
		if flushErr := http.NewResponseController(ra.c.Writer).Flush(); flushErr != nil {
			markClientDisconnected()
			logClientDisconnected()
			return errClientDisconnected
		}
		if chunkHasVisible || ra.streamChunkReasoningBytes > 0 {
			finishRecoveryAfterDelivery()
		}
		if chunkHasVisible {
			ra.metrics.SetClientFirstFlushTime(time.Now())
		}
		if terminalProviderFailure {
			return providerTerminalFailureError(ra.streamTermination)
		}
	}
}

// writeReasoningBuffer flushes buffered reasoning-only chunks to the client.
// Used when visible content finally arrives (or a provider terminal arrives) to
// release the reasoning that was buffered for retry-safety (issue #155).
func writeReasoningBuffer(ra *relayAttempt, buffer [][]byte, clientDisconnected *bool,
	markClientDisconnected func(), logClientDisconnected func()) {
	visible := ra.hedgeVisibleChunk
	defer func() { ra.hedgeVisibleChunk = visible }()
	for _, data := range buffer {
		if ra.streamSession != nil {
			sessionEvents := ra.streamSession.AddPayload(data)
			if len(sessionEvents) > 0 {
				ra.markStreamOutputCommitted()
				if !ra.streamChunkControl && !sseCommentOnly(data) && (ra.hedgeVisibleChunk || ra.streamChunkReasoningBytes > 0) {
					ra.finishFirstVisibleRecovery()
				}
			}
			if *clientDisconnected {
				// Keep buffered terminal/reasoning events replayable even when the
				// original connection disappeared before they could be written.
				logClientDisconnected()
				continue
			}
			for _, event := range sessionEvents {
				if _, err := ra.c.Writer.Write(ra.streamSession.formatEvent(event)); err != nil {
					markClientDisconnected()
					logClientDisconnected()
					// The payload is already safely stored in the session. Continue
					// with later buffered payloads so a reconnect can replay every
					// reasoning frame after this connection failure.
					break
				}
				if flushErr := http.NewResponseController(ra.c.Writer).Flush(); flushErr != nil {
					markClientDisconnected()
					logClientDisconnected()
					break
				}
			}
			continue
		}
		if *clientDisconnected {
			logClientDisconnected()
			return
		}
		if _, err := ra.c.Writer.Write(data); err != nil {
			markClientDisconnected()
			logClientDisconnected()
			return
		}
		ra.markStreamOutputCommitted()
		if flushErr := http.NewResponseController(ra.c.Writer).Flush(); flushErr != nil {
			markClientDisconnected()
			logClientDisconnected()
			return
		}
		if !ra.streamChunkControl && !sseCommentOnly(data) && (ra.hedgeVisibleChunk || ra.streamChunkReasoningBytes > 0) {
			ra.finishFirstVisibleRecovery()
		}
	}
}

// transformStreamData 转换流式数据，返回转换后的 SSE 字节、该 chunk 是否包含可见内容、以及错误。
// hasVisibleContent 用于流式空输出检测：仅含 reasoning 的 chunk 不算可见内容（issue #155）。
func (ra *relayAttempt) transformStreamData(ctx context.Context, data string) ([]byte, bool, error) {
	ra.streamAnswerText, ra.streamAnswerBypass = "", false
	internalStream, err := ra.outAdapter.TransformStream(ctx, []byte(data))
	if err != nil {
		logRelayErrorfByContext(err, "failed to transform stream: %v", err)
		return nil, false, err
	}
	if internalStream == nil {
		var event struct {
			Type string `json:"type"`
		}
		if jsonAPI.Unmarshal([]byte(data), &event) == nil && event.Type == "ping" {
			ra.streamChunkControl = true
			return []byte(": upstream ping\n\n"), false, nil
		}
		return nil, false, nil
	}
	if err := ra.applyRobinEnvelopePolicyToStreamChunk(internalStream); err != nil {
		return nil, false, err
	}
	var finishPayload []byte
	if ra.adapterEndpointProtocol() == "chat" && (internalStream.Object == "[DONE]" || (internalStream.Usage != nil && len(internalStream.Choices) == 0 && ra.hasCompleteChatFinishHints())) {
		finishPayload, err = ra.flushChatFinishHints(ctx)
		if err != nil {
			return nil, false, err
		}
	}
	if !ra.canPassthroughStream() && ra.adapterEndpointProtocol() == "chat" {
		if internalStream.Object == "[DONE]" && len(ra.streamFinishedChoiceIndexes) > 0 && ra.hasUnfinishedObservedStreamChoices() {
			return nil, false, errMissingStreamTerminal
		}
		for i := range internalStream.Choices {
			choice := &internalStream.Choices[i]
			if _, finished := ra.streamFinishedChoiceIndexes[choice.Index]; finished && !chatChoiceHasContentDelta(*choice) {
				// A repeated empty finish chunk can carry new usage, but must not
				// finish the same choice a second time downstream.
				choice.FinishReason = nil
				choice.Termination = model.TerminationMetadata{}
			}
		}
	}
	internalStream = ra.deferChatFinishHints(internalStream)

	if !ra.canPassthroughStream() {
		ra.extractLeadingInlineReasoningStream(internalStream)
	}
	for _, choice := range internalStream.Choices {
		if choice.Delta != nil {
			for _, image := range choice.Delta.ImageGenerationCalls {
				if image.IsTerminal() {
					ra.streamImageCallResult = true
				}
			}
		}
	}
	hasVisible := streamChunkHasEffectiveOutput(internalStream)
	_, chatInbound := ra.inAdapter.(*inopenai.ChatInbound)
	chatImagePreviewHidden := chatInbound && !ra.canPassthroughStream()
	if chatImagePreviewHidden {
		// Chat does not render image previews. Only bytes it can actually deliver
		// may satisfy the first-visible deadline or select the hedge winner.
		hasVisible = streamChunkHasOutput(internalStream, false)
	}
	ra.streamChunkControl = streamChunkIsEmptyControl(internalStream)
	ra.streamChunkStructural = streamChunkStructure(internalStream)
	if chatImagePreviewHidden && !hasVisible && streamChunkHasEffectiveOutput(internalStream) && streamChunkReasoningBytes(internalStream) == 0 {
		ra.streamChunkStructural = true
	}
	ra.streamAnswerText, ra.streamAnswerBypass = answerText(internalStream, true)
	reasoningBytes := streamChunkReasoningBytes(internalStream)
	ra.streamChunkReasoningBytes = reasoningBytes
	ra.streamChunkReplayEligible = streamChunkCanBeBackgroundNotice(internalStream)
	queueNoticePrefix := ra.observeBackgroundQueuePrefix(
		ra.streamAnswerText,
		ra.streamAnswerBypass,
		ra.streamChunkReplayEligible && reasoningBytes == 0,
	)
	if ra.networkObserver != nil {
		ra.networkObserver.EffectiveOutput(reasoningBytes > 0, hasVisible && !queueNoticePrefix, false)
	}
	if hasVisible && !queueNoticePrefix {
		ra.setKeepalivePhase(relayKeepalivePhaseBodyWait)
	} else if reasoningBytes > 0 {
		ra.setKeepalivePhase(relayKeepalivePhaseReasoningWait)
	}
	if ra.metrics != nil && ra.metrics.RequestTrace != nil {
		visibleBytes := 0
		if !queueNoticePrefix {
			visibleBytes = streamChunkVisibleBytes(internalStream)
		}
		ra.metrics.RequestTrace.recordStreamChunk(
			ra.logAttemptNumber,
			reasoningBytes,
			hasVisible && !queueNoticePrefix,
			visibleBytes,
			func() int {
				if queueNoticePrefix {
					return 0
				}
				return streamChunkToolDeltaCount(internalStream)
			}(),
		)
	}

	ra.recordStreamTermination(internalStream)
	if !queueNoticePrefix {
		ra.observeOutputText(streamChunkVisibleBytes(internalStream) > 0)
	}
	if termination, providerFailure := responseProviderFailure(internalStream); providerFailure &&
		ra.adapterType == outbound.OutboundTypeAnthropic && termination.UpstreamStreamError &&
		!termination.NoRetry && !ra.canPassthroughStream() && !ra.streamOutputWasCommitted() {
		// A provider can send an error event after HTTP 200. When no semantic
		// frame has reached the client or replay session, let the normal route
		// loop recover before the inbound adapter renders a terminal error.
		return nil, false, providerTerminalFailureError(termination)
	}
	if ra.canPassthroughStream() {
		// Aggregation is observational; the inbound renderer cannot rewrite raw frames.
		_, _ = ra.inAdapter.TransformStream(ctx, internalStream)
		return nil, hasVisible, nil
	}
	if ra.adapterEndpointProtocol() == "messages" {
		// message_delta carries stop metadata but does not complete the native
		// message. Defer the converted terminal until message_stop also arrives.
		copy := *internalStream
		copy.Choices = append([]model.Choice(nil), internalStream.Choices...)
		if !internalStream.SawTerminalEvent {
			for i := range copy.Choices {
				copy.Choices[i].FinishReason = nil
				copy.Choices[i].Termination = model.TerminationMetadata{}
			}
		} else if len(copy.Choices) == 0 && ra.streamTermination.HasCause() {
			copy.Termination = ra.streamTermination
		}
		internalStream = &copy
	}

	inStream, err := ra.inAdapter.TransformStream(ctx, internalStream)
	if err != nil {
		logRelayErrorfByContext(err, "failed to transform stream: %v", err)
		return nil, false, err
	}

	if termination, blocked := responseContentBlock(internalStream); blocked {
		ra.collectResponse()
		// A normalized content_filter terminal is already a legal SSE frame
		// in the client protocol (Chat finish_reason, Responses incomplete,
		// or Anthropic refusal/message_stop). Preserve that converted frame;
		// finishAcceptedTerminal turns the observed terminal into a typed
		// generation failure without appending a second generic error.
		if termination.Cause.IsProviderRefusal() {
			return append(finishPayload, inStream...), hasVisible, nil
		}
		return nil, false, providerTerminalFailureError(termination)
	}
	if termination, refused := responseRefusal(internalStream); refused {
		ra.streamTermination = termination
		recordResponseRefusal(internalStream, termination)
		return append(finishPayload, inStream...), hasVisible, nil
	}
	if ra.streamChunkControl {
		return []byte(": upstream control\n\n"), false, nil
	}
	return append(finishPayload, inStream...), hasVisible, nil
}

func (ra *relayAttempt) recordStreamTermination(internalStream *model.InternalLLMResponse) {
	if internalStream == nil {
		return
	}

	if internalStream.Object == "[DONE]" || (internalStream.SawTerminalEvent && len(internalStream.Choices) == 0) {
		ra.streamSawTerminalEvent = true
		ra.streamSawExplicitTerminalEvent = true
	}
	if internalStream.Termination.HasCause() &&
		(!ra.streamStickyProviderRefusal || internalStream.Termination.Cause.IsProviderRefusal()) &&
		(!ra.streamStickyTokenLimit || tokenLimitStickyAllowsReplacement(internalStream.Termination.Cause)) {
		ra.streamSawTerminalEvent = true
		ra.streamSawExplicitTerminalEvent = true
		ra.streamTermination = internalStream.Termination
		ra.streamStickyProviderRefusal = internalStream.Termination.Cause.IsProviderRefusal()
		ra.streamStickyTokenLimit = internalStream.Termination.Cause == model.TerminationCauseTokenLimit
	}

	for _, choice := range internalStream.Choices {
		if ra.streamObservedChoiceIndexes == nil {
			ra.streamObservedChoiceIndexes = make(map[int]struct{})
		}
		ra.streamObservedChoiceIndexes[choice.Index] = struct{}{}

		if choice.FinishReason != nil && strings.TrimSpace(*choice.FinishReason) != "" {
			ra.streamFinishReason = strings.TrimSpace(*choice.FinishReason)
			// Messages stop_reason only finishes a choice; message_stop is the
			// required stream-wide terminal event.
			if ra.adapterEndpointProtocol() != "messages" {
				ra.streamSawTerminalEvent = true
			}
			if ra.streamFinishedChoiceIndexes == nil {
				ra.streamFinishedChoiceIndexes = make(map[int]struct{})
			}
			ra.streamFinishedChoiceIndexes[choice.Index] = struct{}{}
		}

		// Per-choice termination metadata only proves stream completion when it
		// arrived on a terminal chunk. A function-call delta, for example, is not
		// permission to close the whole stream early.
		if choice.Termination.HasCause() && (internalStream.SawTerminalEvent || choice.FinishReason != nil) &&
			(!ra.streamStickyProviderRefusal || choice.Termination.Cause.IsProviderRefusal()) &&
			(!ra.streamStickyTokenLimit || tokenLimitStickyAllowsReplacement(choice.Termination.Cause)) {
			ra.streamTermination = choice.Termination
			ra.streamStickyProviderRefusal = choice.Termination.Cause.IsProviderRefusal()
			ra.streamStickyTokenLimit = choice.Termination.Cause == model.TerminationCauseTokenLimit
		}
		if choice.FinishReason != nil && strings.TrimSpace(*choice.FinishReason) != "" {
			termination := terminationForChoice(choice)
			if termination.Cause == model.TerminationCauseContentFilter || !ra.streamTermination.HasCause() ||
				(termination.Cause == model.TerminationCauseTokenLimit && !ra.streamStickyProviderRefusal) {
				ra.streamTermination = termination
				ra.streamStickyProviderRefusal = termination.Cause == model.TerminationCauseContentFilter
				ra.streamStickyTokenLimit = termination.Cause == model.TerminationCauseTokenLimit
			}
		}
	}
	if internalStream.SawTerminalEvent && ra.adapterEndpointProtocol() == "gemini" && !ra.hasUnfinishedObservedStreamChoices() {
		ra.streamSawExplicitTerminalEvent = true
	}
	if ra.adapterEndpointProtocol() == "chat" && internalStream.Usage != nil && len(internalStream.Choices) == 0 && ra.streamSawTerminalEvent && !ra.hasUnfinishedObservedStreamChoices() {
		ra.streamSawExplicitTerminalEvent = true
	}
	if ra.networkObserver != nil {
		ra.networkObserver.EffectiveOutput(false, false, ra.streamSawTerminalEvent && !ra.hasUnfinishedObservedStreamChoices())
	}
	if ra.streamSawExplicitTerminalEvent {
		ra.observeOutputText(false)
	}
}

func (ra *relayAttempt) hasUnfinishedObservedStreamChoices() bool {
	if len(ra.streamObservedChoiceIndexes) == 0 {
		return false
	}

	if ra.adapterEndpointProtocol() == "chat" && ra.relayRequest != nil && ra.internalRequest != nil {
		var request struct {
			N int `json:"n"`
		}
		if len(ra.internalRequest.RawRequest) > 0 {
			_ = jsonAPI.Unmarshal(ra.internalRequest.RawRequest, &request)
		}
		if request.N > len(ra.streamObservedChoiceIndexes) {
			return true
		}
	}

	for choiceIndex := range ra.streamObservedChoiceIndexes {
		if _, finished := ra.streamFinishedChoiceIndexes[choiceIndex]; !finished {
			return true
		}
	}
	return false
}

// tokenLimitStickyAllowsReplacement keeps a completed choice's normal stop,
// stop sequence, or tool-call terminal from erasing another choice's token-limit
// aggregate. Provider failures and refusals still take precedence because they
// carry stronger policy semantics than a budget cutoff.
func tokenLimitStickyAllowsReplacement(cause model.TerminationCause) bool {
	switch cause {
	case model.TerminationCauseComplete,
		model.TerminationCauseStopSequence,
		model.TerminationCauseToolCall:
		return false
	default:
		return true
	}
}

// handleResponse 处理非流式响应
func (ra *relayAttempt) handleResponse(ctx context.Context, response *http.Response) error {
	if strings.HasPrefix(strings.ToLower(response.Header.Get("Content-Type")), "text/plain") {
		prefix, readErr := io.ReadAll(io.LimitReader(response.Body, answerNoticeLimit+1))
		if readErr != nil {
			return readErr
		}
		if isExplicitAnswerNotice(string(prefix)) {
			return providerTerminalFailureError(answerNoticeTermination())
		}
		response.Body = &prefixResponseBody{Reader: io.MultiReader(bytes.NewReader(prefix), response.Body), Closer: response.Body}
	}
	internalResponse, err := ra.outAdapter.TransformResponse(ctx, response)
	if err != nil {
		logRelayErrorfByContext(err, "failed to transform response: %v", err)
		return fmt.Errorf("failed to transform outbound response: %w", err)
	}
	text, bypass := answerText(internalResponse, false)
	backgroundNotice := !bypass && ra.backgroundReplayEnabled && isOdyfreeBackgroundQueueNotice(text)
	if ra.networkObserver != nil {
		// A buffered JSON response exposes content only after parsing. Usage and
		// successful HTTP headers alone are not output or protocol completion.
		visible, reasoning := false, false
		terminal := internalResponse.Termination.HasCause()
		for _, choice := range internalResponse.Choices {
			terminal = terminal || choice.FinishReason != nil || choice.Termination.HasCause()
			if msg := choice.Message; msg != nil {
				reasoning = reasoning || msg.GetReasoningContent() != ""
				copy := &model.InternalLLMResponse{Choices: []model.Choice{{Delta: msg}}}
				visible = visible || streamChunkHasEffectiveOutput(copy)
			}
		}
		ra.networkObserver.EffectiveOutput(reasoning, visible && !backgroundNotice, terminal)
	}

	applyReasoningExhaustedHeader(ra.c, internalResponse)
	inlineReasoningExtracted := extractLeadingInlineReasoning(internalResponse)
	if termination, blocked := responseContentBlock(internalResponse); blocked {
		ra.metrics.SetInternalResponse(internalResponse, ra.internalRequest.Model)
		return providerTerminalFailureError(termination)
	}
	if termination, refused := responseRefusal(internalResponse); refused {
		recordResponseRefusal(internalResponse, termination)
		ra.metrics.SetInternalResponse(internalResponse, ra.internalRequest.Model)
		inResponse, err := ra.inAdapter.TransformResponse(ctx, internalResponse)
		if err != nil {
			logRelayErrorfByContext(err, "failed to transform refusal response: %v", err)
			return fmt.Errorf("failed to transform refusal response: %w", err)
		}
		ra.c.Data(http.StatusOK, "application/json", inResponse)
		return providerTerminalFailureError(termination)
	}
	if backgroundNotice {
		return ra.backgroundQueueNoticeError(text)
	}
	if !bypass && isExplicitAnswerNotice(text) {
		termination := answerNoticeTermination()
		termination.ProviderReason = internalResponse.Termination.ProviderReason
		if termination.ProviderReason == "" && len(internalResponse.Choices) > 0 {
			termination.ProviderReason = terminationForChoice(internalResponse.Choices[0]).ProviderReason
		}
		internalResponse.Termination = termination
		ra.metrics.SetInternalResponse(internalResponse, ra.internalRequest.Model)
		return providerTerminalFailureError(internalResponse.Termination)
	}
	if err := ra.applyRobinEnvelopePolicyToResponse(internalResponse); err != nil {
		ra.metrics.SetInternalResponse(internalResponse, ra.internalRequest.Model)
		return err
	}

	// 空输出检测（issue #106/#155）：上游返回 200 但无可见内容。
	// 不依赖 CompletionTokens 判断——推理模型可能 CompletionTokens > 0 但无可见内容。
	if isRetryEmptyOutputEnabled() && isEmptyOutputResponse(internalResponse) && !inlineReasoningExtracted {
		log.Infof("channel %s returned empty output (no visible content), will retry", ra.channel.Name)
		return errEmptyOutput
	}
	// 截断检测：上游返回 200 且有内容，但 finish_reason=length（被 max_tokens 掐断）。
	// 与空输出互斥（先判空再判截断），仅缓冲可重试场景生效——此处为非流式，天然未写客户端。
	if isRetryTruncationEnabled() && isTruncatedOutput(internalResponse) {
		log.Infof("channel %s returned truncated output (finish_reason=length), will retry", ra.channel.Name)
		return errTruncatedOutput
	}

	inResponse, err := ra.inAdapter.TransformResponse(ctx, internalResponse)
	if err != nil {
		logRelayErrorfByContext(err, "failed to transform response: %v", err)
		return fmt.Errorf("failed to transform inbound response: %w", err)
	}
	if termination, providerFailure := responseProviderFailure(internalResponse); providerFailure {
		// The wire body remains protocol-compatible (for example, a Responses
		// object with status=failed or a Chat completion with length). Returning
		// an internal error afterwards prevents relay health, metrics, and cache
		// layers from treating that provider-declared failure as success.
		ra.c.Data(http.StatusOK, "application/json", inResponse)
		return providerTerminalFailureError(termination)
	}
	ra.c.Data(http.StatusOK, "application/json", inResponse)
	if termination, limited := responseTokenLimit(internalResponse); limited {
		// A 200 length/max_tokens body is a legal provider terminal. Deliver it,
		// but do not report an incomplete generation as channel or cache success.
		ra.collectResponse()
		return providerTerminalFailureError(termination)
	}
	return nil
}

func applyReasoningExhaustedHeader(c *gin.Context, resp *model.InternalLLMResponse) {
	if c == nil || !isReasoningExhaustedResponse(resp) {
		return
	}
	c.Header("X-Reasoning-Exhausted", "true")
}

func isReasoningExhaustedResponse(resp *model.InternalLLMResponse) bool {
	if resp == nil || resp.Usage == nil || len(resp.Choices) == 0 {
		return false
	}
	if resp.Usage.CompletionTokensDetails == nil || resp.Usage.CompletionTokensDetails.ReasoningTokens <= 0 {
		return false
	}
	for _, choice := range resp.Choices {
		if choice.Message == nil {
			continue
		}
		if choice.Message.Content.Content != nil && strings.TrimSpace(*choice.Message.Content.Content) != "" {
			return false
		}
		if len(choice.Message.Content.MultipleContent) > 0 || len(choice.Message.ToolCalls) > 0 {
			return false
		}
	}
	return true
}

// collectResponse 收集响应信息
func (ra *relayAttempt) collectResponse() {
	internalResponse, err := ra.inAdapter.GetInternalResponse(ra.operationCtx)
	if err != nil || internalResponse == nil {
		return
	}

	ra.metrics.SetInternalResponse(internalResponse, ra.internalRequest.Model)
}

func rewriteConversationRequestByProvider(group dbmodel.Group, req *model.InternalLLMRequest) *model.InternalLLMRequest {
	if req == nil {
		return req
	}
	endpointType := dbmodel.NormalizeEndpointType(group.EndpointType)
	provider := strings.ToLower(strings.TrimSpace(group.EndpointProvider))
	if provider == "" || provider == "auto" {
		return req
	}
	if endpointType == dbmodel.EndpointTypeAll {
		return req
	}
	if endpointType != dbmodel.EndpointTypeChat {
		return req
	}

	// Provider rewrite config: which non-standard message fields to strip.
	// Some providers (e.g. standard OpenAI) reject reasoning_content / reasoning_signature fields.
	type providerRewrite struct {
		stripReasoning          bool
		stripReasoningSignature bool
	}
	providers := map[string]providerRewrite{
		"openai":   {stripReasoning: true, stripReasoningSignature: true},
		"deepseek": {stripReasoning: true, stripReasoningSignature: false},
		"mimo":     {stripReasoning: false, stripReasoningSignature: true},
	}
	cfg, ok := providers[provider]
	if !ok {
		return req
	}

	cloned := *req
	if len(req.Messages) > 0 {
		cloned.Messages = make([]model.Message, len(req.Messages))
		for i, msg := range req.Messages {
			cloned.Messages[i] = msg
			if cfg.stripReasoning {
				cloned.Messages[i].Reasoning = nil
			}
			if cfg.stripReasoningSignature {
				cloned.Messages[i].ReasoningSignature = nil
			}
		}
	}
	return &cloned
}

// isClientDisconnected reports whether the client has disconnected.
func isClientDisconnected(clientCtx context.Context) bool {
	select {
	case <-clientCtx.Done():
		return true
	default:
		return false
	}
}

// handleClientDisconnect is a shared handler for client-disconnect checks
// inside the executeRelay retry loops. It saves metrics and returns the error.
func handleClientDisconnect(req *relayRequest, allAttempts []dbmodel.ChannelAttempt) error {
	log.Infof("client disconnected, stopping relay retry loop")
	req.metrics.Save(false, errClientDisconnected, allAttempts)
	return errClientDisconnected
}

func executeRelay(req *relayRequest, group dbmodel.Group, requestModel string, maxRouteRetries int, ratelimitCooldown int, maxTotalAttempts int) error {
	var allAttempts []dbmodel.ChannelAttempt
	var lastErr error
	var lastUpstreamErr *upstreamHTTPError
	var lastFailureChannel *dbmodel.Channel
	modelUnavailableFailures := 0
	onlyModelUnavailableFailures := true
	coolingCandidates := make(recoveryCandidates)
	completedCandidateScan := false
	requestRejectedTargets := make(map[string]bool)
	attemptNumberBase := 0
	rateLimitHoldCfg := getRateLimitHoldConfig()

	// 三种预算分离（修复 issue #95 -> #192 回归）。逻辑封装在 relayBudget，见 budget.go：
	// 预算1 真实转发（跳过/熔断不消耗，健康渠道不被跳过墙挡住）、预算2 零进展快速失败、
	// 预算3 日志明细上限（由 Iterator.maxSkipAttemptRecords 约束，与本预算解耦）。
	budget := newRelayBudget(maxTotalAttempts)

	// 应用全局模型映射表（Phase 7）
	requestModel = modelmapping.Resolve(req.operationCtx, requestModel, group.ID)

	// v2.9.0：请求级上下文预检（每请求只估算一次输入 token；开关/阈值读 settings）。
	contextPrecheck := prepareContextPrecheck(req)

	for routeRound := 1; routeRound <= maxRouteRetries; routeRound++ {
		if req.clientCancelled() {
			return handleClientDisconnect(req, allAttempts)
		}
		if err := req.operationCtx.Err(); err != nil {
			lastErr = err
			logRelayErrorfByContext(err, "relay operation ended before request completed: %v", err)
			goto exhausted
		}

		// 零进展快速失败（预算2）：上一轮完整跑完但零真实转发，所有渠道当前不可用。
		// shouldFastFail 读上一轮状态，必须在 markRoundStart 重置 roundAppended 之前调用——
		// 原实现「先重置后检查」使该条件恒为 false，零进展时仍空转 maxRouteRetries 轮。
		if budget.shouldFastFail(routeRound) {
			log.Warnf("[%s] all channels unavailable (no real progress in round R%d), failing fast: model=%s, forwarded=%d, decisions=%d, last_error=%v",
				req.internalRequest.RawAPIFormat, routeRound-1, requestModel, budget.forwardedBase, len(allAttempts), lastErr)
			goto exhausted
		}
		budget.markRoundStart()

		routeIter := req.iter
		if routeRound != 1 || routeIter == nil {
			routeIter = balancer.NewIterator(
				group,
				req.apiKeyID,
				requestModel,
				parseExcludedChannels(req.c.GetString("excluded_channels")),
				promptCacheKeyOf(req.internalRequest),
				req.internalRequest.ConversationID,
			)
		}
		routeIter.SetAttemptNumberBase(attemptNumberBase)
		req.iter = routeIter

		for routeIter.Next() {
			if budget.reachedMaxForwarded(routeIter) {
				lastErr = fmt.Errorf("reached relay max total attempts: %d", maxTotalAttempts)
				goto exhausted
			}
			if req.clientCancelled() {
				return handleClientDisconnect(req, append(allAttempts, routeIter.Attempts()...))
			}
			if err := req.operationCtx.Err(); err != nil {
				lastErr = err
				logRelayErrorfByContext(err, "relay operation ended before request completed: %v", err)
				goto exhausted
			}

			item := routeIter.Item()
			channel, err := ch.Get(item.ChannelID, req.operationCtx)
			if err != nil {
				log.Warnf("failed to get channel %d: %v", item.ChannelID, err)
				routeIter.Skip(item.ChannelID, 0, buildChannelName(item.ChannelID), fmt.Sprintf("channel not found: %v", err))
				// v2.9.0 候选闸门：全候选被排除时把最后一条原因带进 exhausted
				// （日志/metrics 可见；对客户端仍是通用 502，不泄漏内部细节）。
				lastErr = fmt.Errorf("channel %d not found: %v", item.ChannelID, err)
				continue
			}
			if !channel.Enabled {
				routeIter.Skip(channel.ID, 0, channel.Name, "channel disabled")
				lastErr = fmt.Errorf("channel %s disabled", channel.Name)
				continue
			}

			// Apply global model mapping before resolving to upstream model
			mappedModel := modelmapping.Resolve(req.operationCtx, requestModel, group.ID)

			resolvedModelName := resolveCandidateModelName(mappedModel, item)
			if strings.TrimSpace(resolvedModelName) == "" {
				routeIter.Skip(channel.ID, 0, channel.Name, "resolved upstream model is empty")
				lastErr = fmt.Errorf("channel %s resolved upstream model is empty", channel.Name)
				continue
			}

			// v2.9.0：渠道×模型上下文上限预检。已知上限且估算输入超限 → 直接排除
			// 候选（决策原因标注 capability: context_over_limit）；接近上限（≥阈值，
			// 默认 90%）照常路由，但每请求写一条 warning 便于调查「为什么被掐」。
			if over, limit, source, warn := contextPrecheck.evaluate(channel.ID, resolvedModelName); over {
				routeIter.Skip(channel.ID, 0, channel.Name, fmt.Sprintf(
					"capability: context_over_limit (est=%d limit=%d source=%s)", contextPrecheck.estimatedInput, limit, source))
				lastErr = fmt.Errorf("channel %s context limit exceeded: estimated input %d > %d", channel.Name, contextPrecheck.estimatedInput, limit)
				continue
			} else if warn && !contextPrecheck.warned {
				contextPrecheck.warned = true
				writeRelayErrorLog(nil, relayErrorLogLevelWarning, fmt.Sprintf(
					"context precheck near limit: channel_id=%d model=%s est=%d limit=%d source=%s",
					channel.ID, resolvedModelName, contextPrecheck.estimatedInput, limit, source))
			}

			plans, conflicts := channel.ResolveRelayConnectionPlans(req.internalRequest, group.OutboundFormat, group.ForwardMode)
			if trace := relayRequestTraceFromContext(req.c); trace != nil {
				trace.recordRoutingConflicts(conflicts)
			}
			attemptTypes := make([]outbound.OutboundType, len(plans))
			for i, plan := range plans {
				attemptTypes[i] = plan.AdapterType
			}
			if len(attemptTypes) == 0 || outbound.Get(attemptTypes[0]) == nil {
				routeIter.Skip(channel.ID, 0, channel.Name, fmt.Sprintf("unsupported channel type: %d", channel.Type))
				lastErr = fmt.Errorf("channel %s unsupported channel type: %d", channel.Name, channel.Type)
				continue
			}
			if channel.ConnectionConfig == nil && req.internalRequest.IsEmbeddingRequest() && !outbound.IsEmbeddingChannelType(channel.Type) {
				routeIter.Skip(channel.ID, 0, channel.Name, "channel type not compatible with embedding request")
				lastErr = fmt.Errorf("channel %s type not compatible with embedding request", channel.Name)
				continue
			}
			if channel.ConnectionConfig == nil && req.internalRequest.IsChatRequest() && !outbound.IsChatChannelType(channel.Type) {
				routeIter.Skip(channel.ID, 0, channel.Name, "channel type not compatible with chat request")
				lastErr = fmt.Errorf("channel %s type not compatible with chat request", channel.Name)
				continue
			}
			if channel.ConnectionConfig == nil && !isZenCandidateChannelAllowed(requestModel, channel.Type, req.internalRequest.IsEmbeddingRequest()) {
				routeIter.Skip(channel.ID, 0, channel.Name, "channel type not preferred for zen model prefix")
				lastErr = fmt.Errorf("channel %s type not preferred for zen model prefix", channel.Name)
				continue
			}
			cooldownScopes := cooldownScopesForPlans(plans)
			coolingCandidates.observe(channel, resolvedModelName, cooldownScopes...)
			if rateLimited, remaining := balancer.IsChannelRateLimitedForScopes(channel.ID, resolvedModelName, cooldownScopes...); rateLimited {
				message := "channel rate limit active"
				if remaining > 0 {
					message = fmt.Sprintf("channel rate limit active, remaining cooldown: %ds", int(remaining.Seconds()))
				}
				routeIter.Skip(channel.ID, 0, channel.Name, message)
				lastErr = fmt.Errorf("channel %s is temporarily rate limited", channel.Name)
				continue
			}
			// 渠道级 RPM（阶段1）：按候选选中消耗 1 个 token（与 API key 级 RPM 语义一致，
			// 计数路由而非 upstream 尝试数），超限时跳过换下一个候选渠道。
			if channel.RPMLimit > 0 {
				if allowed, retryAfter := rl.CheckChannelRPM(channel.ID, resolvedModelName, channel.RPMLimit); !allowed {
					message := "channel rpm limit reached"
					if wait := retryAfter - int(time.Now().Unix()); wait > 0 {
						message = fmt.Sprintf("channel rpm limit reached, retry after: %ds", wait)
					}
					routeIter.Skip(channel.ID, 0, channel.Name, message)
					lastErr = fmt.Errorf("channel %s rpm limit reached", channel.Name)
					continue
				}
			}
			// 渠道并发上限（阶段1）候选级快速检查（非阻塞）：满员时跳过该渠道换下一个，
			// 留下干净跳过记录。真正的占用在 attempt 级原子执行（adapter 循环内），
			// 候选检查与占用之间的竞态由 attempt 级兜底。
			if channel.MaxConcurrency > 0 {
				if inFlight := rl.InFlightChannel(channel.ID); inFlight >= channel.MaxConcurrency {
					routeIter.Skip(channel.ID, 0, channel.Name,
						fmt.Sprintf("channel concurrency limit reached (%d/%d)", inFlight, channel.MaxConcurrency))
					lastErr = fmt.Errorf("channel %s concurrency limit reached", channel.Name)
					continue
				}
			}

			req.internalRequest.Model = resolvedModelName
			// Key 级重试预算按候选条目计算（阶段2）：条目覆盖 > 渠道覆盖 >
			// 分组 > 全局。每个候选的预算独立——条目 A 配了 0（不重试）不影响
			// 条目 B 的重试次数。directChannel 场景在 Handler 已把 maxRouteRetries
			// 钳为 1，这里仍按候选计算（虚拟单候选分组的渠道覆盖同样生效）。
			maxKeyRetriesPerRoute := getMaxAttemptsPerCandidate(channel, &group, &item)
			var failedKeyIDs []int
			rateLimitHoldWaited := time.Duration(0)
		keyRetryLoop:
			for keyRound := 1; keyRound <= maxKeyRetriesPerRoute; keyRound++ {
				if budget.reachedMaxForwarded(routeIter) {
					lastErr = fmt.Errorf("reached relay max total attempts: %d", maxTotalAttempts)
					goto exhausted
				}
				if req.clientCancelled() {
					return handleClientDisconnect(req, append(allAttempts, routeIter.Attempts()...))
				}
				if err := req.operationCtx.Err(); err != nil {
					lastErr = err
					logRelayErrorfByContext(err, "relay operation ended: %v", err)
					goto exhausted
				}

				var usedKey dbmodel.ChannelKey
				{
					// keyRound == 1 但 failedKeyIDs 非空 = 失败提示/熔断跳过后的重选
					// （跳过分支 keyRound-- 不消耗配额）。此时必须走排除路径：
					// 无排除的选 key 是确定性的，会选回刚被跳过的同一个 key，
					// 造成「跳过 → 重选同 key → 再跳过」的死循环，attempts 记录
					// 无限增长（issue #192，实测单条 relay log 440 万条记录）。
					if keyRound == 1 && len(failedKeyIDs) == 0 {
						usedKey = selectRelayCandidateKeyWithScopes(channel, routeIter, failedKeyIDs, resolvedModelName, ratelimitCooldown, cooldownScopes)
					} else if len(cooldownScopes) > 0 {
						usedKey = balancer.SelectKeyForCooldownScopes(channel, failedKeyIDs, resolvedModelName, ratelimitCooldown, cooldownScopes...)
					} else {
						usedKey, _ = PrepareCandidateForRetry(channel, failedKeyIDs, routeIter, ratelimitCooldown, resolvedModelName)
					}
				}
				if usedKey.ChannelKey == "" {
					// When the key loop exits via break without forwarding
					// (e.g. all keys in rate-limit cooldown), record a skip so the
					// relay log captures the channel info and reason. Without this,
					// single-channel groups return 502 with empty channel name.
					if keyRound == 1 {
						routeIter.Skip(channel.ID, usedKey.ID, channel.Name, "no available key (all keys in cooldown or disabled)")
						lastErr = fmt.Errorf("channel %s: no available key (all keys in cooldown or disabled)", channel.Name)
					}
					break
				}
				if requestRejectedTargets[recoveryTargetKey(channel.ID, usedKey.ID, resolvedModelName)] {
					failedKeyIDs = append(failedKeyIDs, usedKey.ID)
					routeIter.Skip(channel.ID, usedKey.ID, channel.Name, "request-specific upstream rejection already observed")
					keyRound--
					continue
				}
				if len(cooldownScopes) == 0 {
					if hint, ok := globalFailureHintCache.get(channel.ID, usedKey.ID, resolvedModelName); ok {
						failedKeyIDs = append(failedKeyIDs, usedKey.ID)
						routeIter.Skip(channel.ID, usedKey.ID, channel.Name, failureHintSkipReason(hint))
						keyRound--
						continue
					}
					if routeIter.SkipCircuitBreak(channel.ID, usedKey.ID, channel.Name, resolvedModelName) {
						failedKeyIDs = append(failedKeyIDs, usedKey.ID)
						keyRound--
						continue
					}
				}

				log.Infof("request model %s, mode: %d, channel: %s (%s) model: %s key_id: %d (route R%d, key %d/%d, sticky=%t)",
					requestModel, group.Mode, channel.Name, channel.Type, resolvedModelName, usedKey.ID,
					routeRound, keyRound, maxKeyRetriesPerRoute, routeIter.IsSticky())

				var result attemptResult
				var lastCooldownScope string
				rejectedEndpointIDs := make(map[string]struct{})
				for adapterIndex, attemptType := range attemptTypes {
					plan := plans[adapterIndex]
					scope := cooldownScopeForPlan(plan)
					targetKey := modelUnavailableTargetKey(channel, plan)
					if _, rejected := rejectedEndpointIDs[targetKey]; rejected {
						continue
					}
					if len(cooldownScopes) > 0 {
						if hint, ok := globalFailureHintCache.get(channel.ID, usedKey.ID, resolvedModelName, scope); ok {
							routeIter.Skip(channel.ID, usedKey.ID, channel.Name, failureHintSkipReason(hint))
							if result.Err == nil {
								result = attemptResult{Err: errRecoveryProbeUnavailable, Decision: ClassifyRelayError(0, errRecoveryProbeUnavailable, false), EndpointScope: scope}
							}
							continue
						}
						if routeIter.SkipCircuitBreak(channel.ID, usedKey.ID, channel.Name, resolvedModelName, scope) {
							if result.Err == nil {
								result = attemptResult{Err: errRecoveryProbeUnavailable, Decision: ClassifyRelayError(0, errRecoveryProbeUnavailable, false), EndpointScope: scope}
							}
							continue
						}
						channelCooling, _ := balancer.IsChannelRateLimited(channel.ID, resolvedModelName, scope)
						if channelCooling || balancer.IsKeyOnCooldownScoped(channel.ID, usedKey.ID, resolvedModelName, scope) {
							routeIter.Skip(channel.ID, usedKey.ID, channel.Name, fmt.Sprintf("endpoint %s is cooling down", scope))
							if result.Err == nil {
								result = attemptResult{Err: errRecoveryProbeUnavailable, Decision: ClassifyRelayError(0, errRecoveryProbeUnavailable, false), EndpointScope: scope}
							}
							continue
						}
					}
					// Protocol fallback is another real HTTP request, not a free retry.
					if budget.reachedMaxForwarded(routeIter) {
						lastErr = fmt.Errorf("reached relay max total attempts: %d", maxTotalAttempts)
						goto exhausted
					}
					if req.clientCancelled() {
						return handleClientDisconnect(req, append(allAttempts, routeIter.Attempts()...))
					}
					if err := req.operationCtx.Err(); err != nil {
						lastErr = err
						goto exhausted
					}
					if firstVisibleRecoveryAppliesToPlan(req, plan) && req.firstVisibleRecoveryExpired() {
						lastErr = errFirstVisibleOutputTimeout
						goto exhausted
					}
					outAdapter := plan.Adapter()
					if outAdapter == nil {
						continue
					}
					var reasoningFallbackFromAttempt int
					var reasoningFallbackURL *url.URL
					for thinkingAttempt := 0; thinkingAttempt < 2; thinkingAttempt++ {
						ra := &relayAttempt{
							relayRequest:                 req,
							outAdapter:                   outAdapter,
							adapterType:                  attemptType,
							channel:                      channel.WithConnectionPlan(plan),
							usedKey:                      usedKey,
							endpointScope:                scope,
							firstTokenTimeOutSec:         channel.EffectiveFirstTokenTimeOut(group.FirstTokenTimeOut),
							attemptTimeOutSec:            channel.EffectiveAttemptTimeOut(group.AttemptTimeOut),
							tryIndex:                     keyRound,
							tryTotal:                     maxKeyRetriesPerRoute,
							protocolFallbackRemaining:    adapterIndex < len(attemptTypes)-1 && (maxTotalAttempts <= 0 || budget.forwardedBase+routeIter.ForwardedAttempts()+1 < maxTotalAttempts),
							reasoningFallbackFromAttempt: reasoningFallbackFromAttempt,
							reasoningFallbackURL:         reasoningFallbackURL,
						}

						// 渠道并发上限（阶段1）attempt 级原子占用：真实转发前占名额，
						// attempt 结束（无论成败）后立刻释放——获取/释放之间没有任何提前
						// 退出路径，配对绝对成立（候选循环内 goto/return 退出点众多，
						// 候选级获取+逐点释放必漏，泄漏的名额会让渠道假性满员）。
						// 占用失败 = 候选检查后名额刚被并发请求抢走的竞态：不算渠道故障，
						// 走容量专用决策换下一个候选。
						if channel.MaxConcurrency > 0 && !rl.AcquireChannelSlot(channel.ID, channel.MaxConcurrency) {
							log.Warnf("channel %s concurrency limit reached (%d), skip to next candidate",
								channel.Name, channel.MaxConcurrency)
							result = attemptResult{
								Success:  false,
								Written:  false,
								Err:      fmt.Errorf("channel %s concurrency limit reached", channel.Name),
								Decision: RetryDecision{Scope: ScopeChannelCapacity, Reason: "channel concurrency limit"},
							}
							break
						}
						req.hedgeRemaining = maxTotalAttempts - budget.forwardedBase - routeIter.ForwardedAttempts()
						result = ra.attempt()
						result.EndpointScope = ra.endpointScope
						lastCooldownScope = ra.endpointScope
						if channel.MaxConcurrency > 0 {
							rl.ReleaseChannelSlot(channel.ID)
						}
						if ra.hedgeWinnerIsBackup {
							winnerPlan, _ := ra.channel.ConnectionPlanFor(ra.adapterType)
							lastCooldownScope = cooldownScopeForPlan(winnerPlan)
							result.EndpointScope = lastCooldownScope
							channel = ra.channel
							usedKey = ra.usedKey
							resolvedModelName = ra.internalRequest.Model
						}
						if budget.reachedMaxForwarded(routeIter) || req.clientCancelled() || req.operationCtx.Err() != nil || !ra.canRetryGeminiThinkingHigh(result) {
							break
						}
						log.Infof("channel %s adapter=%s rejected thinking level %s; retrying the same target once with high", ra.channel.Name, ra.adapterType, ra.outboundBudget.ReasoningEffort)
						plan, _ = ra.channel.ConnectionPlanFor(ra.adapterType)
						outAdapter = plan.Adapter()
						attemptType = ra.adapterType
						reasoningFallbackFromAttempt = ra.logAttemptNumber
						reasoningFallbackURL = ra.outboundURL
					}
					if result.Success {
						if adapterIndex > 0 {
							log.Infof("[%s] adapter fallback succeeded on channel %s: %s → %s",
								req.internalRequest.RawAPIFormat, channel.Name, attemptTypes[0], attemptType)
						}
						break
					}
					if result.Decision.UpstreamError != nil && result.Decision.UpstreamError.Category == "model_unavailable" {
						rejectedEndpointIDs[modelUnavailableTargetKey(channel, plan)] = struct{}{}
						continue
					}
					if plan.Endpoint != nil && !result.Success && !result.Written &&
						((result.Decision.Scope == ScopeSameChannel && balancer.IsKeyOnCooldownScoped(channel.ID, usedKey.ID, resolvedModelName, lastCooldownScope)) || errors.Is(result.Err, errRecoveryProbeUnavailable)) {
						continue
					}
					if !shouldTryAdapterFallback(result, adapterIndex, len(attemptTypes)) {
						break
					}
					log.Infof("[%s] %s adapter failed on channel %s, falling back to %s: %v",
						req.internalRequest.RawAPIFormat, attemptType, channel.Name, attemptTypes[adapterIndex+1], result.Err)
				}
				if errors.Is(result.Err, errRecoveryProbeUnavailable) && !result.Written {
					failedKeyIDs = append(failedKeyIDs, usedKey.ID)
					keyRound--
					continue
				}
				currentAttempts := append(allAttempts, req.iter.Attempts()...)
				if result.Success {
					// 离群窗口：记录成功样本（与熔断器同级证据）。
					balancer.OutlierReport(channel.ID, true, result.Decision.Code, time.Now())
					req.metrics.Save(true, nil, currentAttempts)
					return nil
				}
				lastFailureChannel = channel
				if upstreamErr := upstreamHTTPErrorFromError(result.Err); upstreamErr != nil && upstreamErr.statusCode >= 400 && upstreamErr.cause == nil {
					lastUpstreamErr = upstreamErr
				}
				// 渠道并发满（竞态兜底）：非渠道故障，不记失败统计/熔断/失败提示，
				// 不进下方 switch（default 会把它当终止错误回 502）。换下一个候选渠道。
				if result.Decision.Scope == ScopeChannelCapacity {
					lastErr = result.Err
					break keyRetryLoop
				}

				// Cancellation is a request outcome, not a channel-health failure.
				if errors.Is(result.Err, errClientDisconnected) {
					req.metrics.Save(false, result.Err, currentAttempts)
					return result.Err
				}
				if err := req.operationCtx.Err(); err != nil {
					lastErr = err
					goto exhausted
				}

				if result.Decision.UpstreamError != nil && result.Decision.UpstreamError.Category == "model_unavailable" {
					modelUnavailableFailures++
				} else {
					onlyModelUnavailableFailures = false
				}
				if requestSpecificRecoveryFailure(result.Decision) {
					requestRejectedTargets[recoveryTargetKey(channel.ID, usedKey.ID, resolvedModelName)] = true
				}
				if shouldRecordChannelFailure(result.Decision) {
					balancer.RecordFailure(channel.ID, usedKey.ID, resolvedModelName, result.EndpointScope)
					balancer.RecordAutoFailure(channel.ID, resolvedModelName)
					// 离群窗口：记录失败样本（与熔断器同级，避免 adapter 降级误触发）。
					balancer.OutlierReport(channel.ID, false, result.Decision.Code, time.Now())
				}

				// v2.9.0：上游流缺终止事件在现有语义里走 ScopeSameChannel、不计入
				// 渠道失败统计（shouldRecordChannelFailure 只认 NextChannel/AbortAll），
				// 这里单独留痕，否则这类「假成功」对 Auto 完全不可见。
				if isMissingTerminalError(result.Err) {
					recordMissingTerminalSoftSignal(channel.ID, resolvedModelName, result.Err)
				}

				// hold 路径：本轮 429 会立刻再试同一渠道，不写 failure hint / 不记 failedKey，
				// 并清掉 attempt() 里刚写入的 key 冷却，避免间隔到期后仍被挡住。
				holdingRateLimit := shouldHoldOnRateLimit(rateLimitHoldCfg, result.Decision)
				if !holdingRateLimit && !result.Decision.SkipFailureAccounting {
					recordFailureHint(channel.ID, usedKey.ID, resolvedModelName, result.Decision, result.Err, ratelimitCooldown, result.EndpointScope)
				}
				switch result.Decision.Scope {
				case ScopeNone:
					lastErr = result.Err
					// v2.9.0：确定性 400（上下文超限）→ 累计「渠道×模型」上限学习证据；
					// 同一目标累计 2 次独立超限后写入 learned 上限（manual 永不被覆盖）。
					maybeRecordContextOverflow(req.operationCtx, contextPrecheck, channel.ID, resolvedModelName, result.Decision.Code, result.Err)
					req.metrics.Save(false, lastErr, currentAttempts)
					// 400 类客户端错误不再重试，把上游错误体原样回给下游，
					// 避免吞成 502 导致客户端无法识别 context_length_exceeded。
					writeClientTerminalError(req.c, channel, channel.Type, result.Decision.Code, result.Err)
					return result.Err
				case ScopeAbortAll:
					lastErr = result.Err
					if errors.Is(result.Err, errBackgroundReplayNoRetry) {
						req.metrics.Save(false, result.Err, currentAttempts)
						writeClientTerminalError(req.c, channel, channel.Type, result.Decision.Code, result.Err)
						return result.Err
					}
					// A first-visible timeout exhausts the request-wide deadline,
					// but operationCtx itself remains live. Use the common
					// terminal path so we neither walk every remaining candidate
					// with an already-expired dispatch deadline nor omit the
					// downstream terminal error when no semantic output was sent.
					if errors.Is(result.Err, errFirstVisibleOutputTimeout) {
						goto exhausted
					}
					req.metrics.Save(false, result.Err, currentAttempts)
					return result.Err
				case ScopeSameChannel:
					lastErr = result.Err
					failedKeyIDs = append(failedKeyIDs, usedKey.ID)
					if result.Decision.Code == http.StatusTooManyRequests {
						if channelRateLimited, _ := balancer.IsChannelRateLimitedForScopes(channel.ID, resolvedModelName, cooldownScopes...); channelRateLimited {
							break keyRetryLoop
						}
						// Rotate through every currently eligible key before waiting. This
						// avoids holding a healthy multi-key channel on one exhausted key.
						if balancer.SelectKeyForCooldownScopes(channel, failedKeyIDs, resolvedModelName, ratelimitCooldown, cooldownScopes...).ChannelKey != "" {
							continue
						}
					}
					// 可选：429 时在当前渠道内延时重试，而不是立刻换 Key/渠道。
					// 默认关闭，保持历史「马上 failover」行为。
					if shouldHoldOnRateLimit(rateLimitHoldCfg, result.Decision) {
						if blocked, remaining := balancer.KeyCooldownRemaining(channel.ID, usedKey.ID, resolvedModelName, lastCooldownScope); blocked {
							if remaining <= 0 {
								break keyRetryLoop
							}
							result.Decision.RetryAfter = max(result.Decision.RetryAfter, remaining)
						}
						if budget.reachedMaxForwarded(routeIter) {
							goto exhausted
						}
						if waitFor, canWait := rateLimitHoldWaitDuration(rateLimitHoldCfg, result.Decision, rateLimitHoldWaited); canWait {
							req.setKeepalivePhase(relayKeepalivePhaseRetryWait)
							holdCtx, cancelHold := context.WithCancel(req.operationCtx)
							clientContext := req.clientCtx
							if clientContext == nil {
								clientContext = req.operationCtx
							}
							stopClientCancellation := context.AfterFunc(clientContext, cancelHold)
							var recoveryTimer *time.Timer
							if req.firstVisibleRecoveryEnabled() {
								if deadline := req.recoveryDeadline(); !deadline.IsZero() {
									recoveryTimer = time.AfterFunc(time.Until(deadline), cancelHold)
								}
							}
							waitCompleted := waitRateLimitHoldFor(holdCtx, rateLimitHoldCfg, channel.Name, rateLimitHoldWaited, waitFor)
							if recoveryTimer != nil {
								recoveryTimer.Stop()
							}
							stopClientCancellation()
							cancelHold()
							if !waitCompleted {
								if req.clientCancelled() {
									return handleClientDisconnect(req, currentAttempts)
								}
								lastErr = req.operationCtx.Err()
								if lastErr == nil && req.firstVisibleRecoveryEnabled() && req.firstVisibleRecoveryExpired() {
									lastErr = errFirstVisibleOutputTimeout
								}
								goto exhausted
							}
							// Cooldown expiry and its single recovery probe remain authoritative.
							// The held key is eligible again after the wait; keep other
							// failed keys excluded but remove this key from the retry set.
							failedKeyIDs = failedKeyIDs[:len(failedKeyIDs)-1]
							rateLimitHoldWaited += waitFor
							if rateLimitHoldWaited > rateLimitHoldCfg.MaxWait {
								rateLimitHoldWaited = rateLimitHoldCfg.MaxWait
							}
							// 不消耗 keyRound 配额：这是时间维度的坚持，不是换 Key。
							keyRound--
							continue
						}
						// 等待预算耗尽：结束本渠道，转下一渠道。
						break keyRetryLoop
					}
				case ScopeNextChannel:
					lastErr = result.Err
					failedKeyIDs = append(failedKeyIDs, usedKey.ID)
					break keyRetryLoop
				default:
					lastErr = result.Err
					req.metrics.Save(false, lastErr, currentAttempts)
					resp.BadGateway(req.c)
					return result.Err
				}
			}
		}
		// 轮次正常结束：把本轮迭代器的全部决策记录累加到 allAttempts（用于日志/metrics），
		// 并把本轮真实转发次数累加到 forwardedBase，供下一轮的最大总尝试次数检查。
		allAttempts = append(allAttempts, routeIter.Attempts()...)
		attemptNumberBase = routeIter.LastAttemptNumber()
		budget.markRoundEnd(routeIter)
		completedCandidateScan = true
		if until := coolingCandidates.earliestRecovery(requestRejectedTargets); !until.IsZero() {
			lastErr = &candidatesCoolingError{until}
			goto exhausted
		}
	}

exhausted:
	// 若 exhausted 由轮次中途触发（达到最大总尝试次数），当前迭代器的决策记录尚未累加，
	// 这里补齐最新的记录，保证 relay log 能完整展示冷却/熔断跳过与真实失败的链路
	// （见 issue #95 改动2/6）。正常结束的轮次已通过上方累加语句并入，不重复追加。
	if !budget.roundCompleted() && req.iter != nil {
		allAttempts = append(allAttempts, req.iter.Attempts()...)
	}
	if until := coolingCandidates.earliestRecovery(requestRejectedTargets); completedCandidateScan && !until.IsZero() && req.operationCtx.Err() == nil && !errors.Is(lastErr, errFirstVisibleOutputTimeout) {
		lastErr = &candidatesCoolingError{until}
	}
	req.metrics.Save(false, lastErr, allAttempts)
	log.Warnf("[%s] all channels exhausted: model=%s, attempts=%d, last_error=%v",
		req.internalRequest.RawAPIFormat, requestModel, len(allAttempts), lastErr)
	// 对外返回通用文案，避免把上游内部错误体（可能含上游实现细节）回显给客户端；
	// 完整错误已写入上方日志与 relay_log。
	if !relaySemanticWritten(req.c) {
		var cooling *candidatesCoolingError
		if errors.As(lastErr, &cooling) {
			writeCandidatesCooling(req.c, cooling)
		} else if errors.Is(req.operationCtx.Err(), context.DeadlineExceeded) {
			writeClientTerminalError(req.c, nil, outbound.OutboundTypeOpenAIChat, http.StatusGatewayTimeout, errors.New("relay operation timed out"))
		} else if errors.Is(lastErr, errFirstVisibleOutputTimeout) && !errors.Is(lastErr, errFirstVisibleCandidateTimeout) {
			writeClientTerminalError(req.c, nil, outbound.OutboundTypeOpenAIChat, http.StatusGatewayTimeout, errors.New("relay first-visible recovery timed out"))
		} else if modelUnavailableFailures > 0 && onlyModelUnavailableFailures {
			writeClientTerminalError(req.c, nil, outbound.OutboundTypeOpenAIChat, http.StatusServiceUnavailable, &modelTargetsUnavailableClientError{})
		} else if lastFailureChannel != nil && lastUpstreamErr != nil &&
			upstreamHTTPErrorFromError(lastErr) == lastUpstreamErr &&
			lastFailureChannel.EffectiveErrorPresentationMode() == dbmodel.ChannelErrorPresentationPassthrough {
			writeClientTerminalError(req.c, lastFailureChannel, lastFailureChannel.Type, lastUpstreamErr.statusCode, lastUpstreamErr)
		} else {
			// 走到这里说明所有候选渠道都已尝试且失败(自愈未成功)。按三级分级
			// 的「全部渠道不可用」给出面向下游的友好文案;具体上游错误已入日志。
			writeClientTerminalError(req.c, nil, outbound.OutboundTypeOpenAIChat, http.StatusBadGateway,
				errors.New(clientErrorMessageForClass(ErrorClassUnavailable, http.StatusBadGateway)))
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("all channels failed")
}
