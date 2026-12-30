package helper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/pkg/catietasks"
	transmodel "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

// capabilityProbeTimeout 是单项能力探测的超时预算。比协议层略长，因为
// 工具调用与结构化输出都要等模型真的生成一轮内容。
const capabilityProbeTimeout = 25 * time.Second

// capabilityProbeMaxBody 是单次探测读回的响应体上限。探测只需要判断结构，
// 不需要完整正文；设上限避免上游返回超大响应时把内存吃满。
const capabilityProbeMaxBody = 64 * 1024

// capabilityProbeMaxDetail 是落库的脱敏回显片段上限。
const capabilityProbeMaxDetail = capabilityProbeMaxBody

const capabilityProbeMaxSummary = 512

// capabilityProbeSemaphore 限制并发探测数。公益站普遍对并发敏感，
// 串行执行比"快"更重要。
var capabilityProbeSemaphore = make(chan struct{}, 1)

// probeHTTPStatusVerdict 把上游 HTTP 状态码映射成判定结论。
//
// 关键区分：
//   - 404 / 405：上游明确表示"没有这个端点" → Unsupported（正常状态，不算故障）；
//   - 401 / 403：凭据或权限问题 → Fail（是真实结论，但通常归因于 Key 而非协议）；
//   - 429 / 5xx / 408：限流或上游临时故障 → Unknown（绝不写入配置）。
func probeHTTPStatusVerdict(statusCode int) appmodel.ProbeVerdict {
	switch {
	case statusCode >= 200 && statusCode < 300:
		return appmodel.ProbeVerdictPass
	case statusCode == http.StatusNotFound || statusCode == http.StatusMethodNotAllowed:
		return appmodel.ProbeVerdictUnsupported
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return appmodel.ProbeVerdictFail
	case statusCode == http.StatusTooManyRequests,
		statusCode == http.StatusRequestTimeout,
		statusCode == http.StatusBadGateway,
		statusCode == http.StatusServiceUnavailable,
		statusCode == http.StatusGatewayTimeout,
		statusCode >= 500:
		return appmodel.ProbeVerdictUnknown
	case statusCode >= 400 && statusCode < 500:
		// 其余 4xx：上游明确拒绝了这个请求。多为"该模型不支持该参数"，
		// 但也不能一概而论（可能是请求体格式不被接受），保守判 Fail 而非 Unsupported。
		return appmodel.ProbeVerdictFail
	default:
		return appmodel.ProbeVerdictUnknown
	}
}

// probeUnsupportedKeywordPatterns 是"上游明确说不支持"的关键词表（小写子串）。
// 命中即判 Unsupported 而不是 Fail —— 这类信息对用户是有价值的配置结论，
// 不该被淹没在"失败"里。
var probeUnsupportedKeywordPatterns = []string{
	"not supported",
	"unsupported",
	"does not support",
	"doesn't support",
	"not implemented",
	"unknown parameter",
	"unrecognized request argument",
	"invalid parameter: tools",
	"不支持",
	"未实现",
	"不兼容",
}

// probeAuthKeywordPatterns 是凭据/权限类关键词，命中即判 Fail（真实结论）。
var probeAuthKeywordPatterns = []string{
	"invalid api key",
	"api key not valid",
	"incorrect api key",
	"unauthorized",
	"authentication",
	"permission denied",
	"insufficient permission",
	"无效的",
	"密钥",
	"未授权",
}

// probeRateLimitKeywordPatterns 是限流类关键词，命中即判 Unknown。
var probeRateLimitKeywordPatterns = []string{
	"rate limit",
	"rate_limit",
	"too many requests",
	"quota exceeded",
	"insufficient quota",
	"requests per minute",
	"tokens per minute",
	"限流",
	"请求数限制",
	"配额",
}

// classifyProbeBody 在 HTTP 状态码之外，用响应体关键词进一步细分判定。
// 返回 ok=false 表示关键词没有给出更精确的结论，调用方应沿用状态码判定。
func classifyProbeBody(body string) (appmodel.ProbeVerdict, bool) {
	lower := strings.ToLower(body)
	if lower == "" {
		return "", false
	}
	for _, pattern := range probeRateLimitKeywordPatterns {
		if strings.Contains(lower, pattern) {
			return appmodel.ProbeVerdictUnknown, true
		}
	}
	for _, pattern := range probeAuthKeywordPatterns {
		if strings.Contains(lower, pattern) {
			return appmodel.ProbeVerdictFail, true
		}
	}
	for _, pattern := range probeUnsupportedKeywordPatterns {
		if strings.Contains(lower, pattern) {
			return appmodel.ProbeVerdictUnsupported, true
		}
	}
	return "", false
}

// redactProbeDetail 在落库前抹掉可能的密钥泄漏。
//
// 探测回显直接来自上游，可能包含请求头回显或调试信息。这里抹掉显式凭据及其 JSON、URL 编码形式，
// 清理常见 API token，再限制长度。
func redactProbeDetail(body string, secrets ...string) string {
	variants := make([]string, 0, len(secrets)*4)
	for _, secret := range secrets {
		variants = append(variants, probeCredentialVariants(secret)...)
	}
	sort.Slice(variants, func(i, j int) bool {
		return len(variants[i]) > len(variants[j])
	})
	replacementPairs := make([]string, 0, len(variants)*2)
	seen := make(map[string]struct{}, len(variants))
	for _, variant := range variants {
		if _, exists := seen[variant]; exists {
			continue
		}
		seen[variant] = struct{}{}
		replacementPairs = append(replacementPairs, variant, "[redacted]")
	}
	redacted := body
	if len(replacementPairs) > 0 {
		redacted = strings.NewReplacer(replacementPairs...).Replace(body)
	}
	redacted = redactBearerTokens(redacted)
	redacted = strings.TrimSpace(redacted)
	return truncateProbeText(redacted, capabilityProbeMaxDetail)
}

// redactBearerTokens 抹掉文本里形如 "sk-xxxxx" 的密钥片段。
var probeBearerTokenPattern = regexp.MustCompile(`(?i)\bBearer[ \t]+[A-Za-z0-9._~+/-]+=*`)
var probeSKTokenPattern = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{9,}`)

func redactBearerTokens(text string) string {
	text = probeBearerTokenPattern.ReplaceAllString(text, "Bearer [redacted-token]")
	return probeSKTokenPattern.ReplaceAllString(text, "[redacted-key]")
}

// truncateProbeText preserves UTF-8 and marks bounded diagnostic fragments.
func truncateProbeText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	end := limit - len("…")
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "…"
}

// probeKeyScope 是本次探测使用的渠道 Key 的审计标识。
//
// 只保留下标与 Key ID 范围，**绝不携带 Key 本身**：落库的
// ChannelProbeResult.KeyScope 就是它的字符串形式。
// Index < 0 表示调用方不知道位置（例如临时构造的 Key）。
type probeKeyScope struct {
	Index int
	KeyID int
	NoKey bool
}

func (s probeKeyScope) String() string {
	if s.NoKey {
		return "none"
	}
	parts := make([]string, 0, 2)
	if s.Index >= 0 {
		parts = append(parts, fmt.Sprintf("key_index:%d", s.Index))
	}
	if s.KeyID > 0 {
		parts = append(parts, fmt.Sprintf("key_id:%d", s.KeyID))
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, ",")
}

// probeRequestOutcome 是单次 HTTP 探测的统一结果。
//
// 除判定结论外，它还携带「这次到底怎么发的」：实际协议、接口、去掉凭据的地址、
// Key 范围、stream/budget 与请求体指纹。这些字段直接落库（迁移 082），
// 让两次对照可以证明端点/协议/模型/Key/正文/stream/budget 一致。
type probeRequestOutcome struct {
	Protocol           string
	EndpointID         string
	EndpointURL        string
	KeyScope           string
	RequestStream      *bool
	RequestBudgetMS    *int64
	RequestFingerprint string
	StatusCode         int
	Body               string
	ResponseTruncated  bool
	Verdict            appmodel.ProbeVerdict
	LatencyMS          int64
	Summary            string
	Evidence           *appmodel.ChannelProbeEvidence
	Signals            capabilityResponseSignals
	SignalsCollected   bool
}

// probeRequestFingerprintMaxBody 是指纹覆盖的正文上限。超过上限就不给指纹，
// 而不是拿一个被截断的 hash 冒充完整请求体（对照结论必须是可复现的）。
const probeRequestFingerprintMaxBody = 1 << 20

// probeFingerprint 计算方法 + 路径 + 正文的 SHA-256。刻意不含 URL query 与任何
// header：Gemini legacy 把 Key 放在 `?key=`，header 里也总有 Authorization。
func probeFingerprint(req *http.Request, body []byte) string {
	if req == nil {
		return ""
	}
	path := ""
	if req.URL != nil {
		path = req.URL.EscapedPath()
	}
	digest := sha256.New()
	digest.Write([]byte(req.Method))
	digest.Write([]byte{'\n'})
	digest.Write([]byte(path))
	digest.Write([]byte{'\n'})
	digest.Write(body)
	return hex.EncodeToString(digest.Sum(nil))
}

// captureProbeRequestBody 读出请求体用于指纹，再把正文原样放回，调用方仍能正常发送。
// 第二个返回值为 false 表示正文读取失败或超出指纹上限（此时不产生指纹）。
func captureProbeRequestBody(req *http.Request) ([]byte, bool) {
	if req == nil || req.Body == nil {
		return nil, true
	}
	original := req.Body
	head, err := io.ReadAll(io.LimitReader(original, probeRequestFingerprintMaxBody+1))
	if err != nil {
		// 读取中断：把已读到的部分与剩余流拼回去，绝不丢字节。
		req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head), original))
		req.ContentLength = -1
		req.GetBody = nil
		return nil, false
	}
	if len(head) > probeRequestFingerprintMaxBody {
		req.Body = io.NopCloser(io.MultiReader(bytes.NewReader(head), original))
		return nil, false
	}
	req.Body = io.NopCloser(bytes.NewReader(head))
	req.ContentLength = int64(len(head))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(head)), nil }
	return head, true
}

// auditProbeEndpointURL 把实际请求地址压成可落库的形式：去掉 userinfo 与 query
// （凭据可能藏在两者里），并按当前 Key 再做一次脱敏兜底。
func auditProbeEndpointURL(u *url.URL, key string) string {
	if u == nil {
		return ""
	}
	sanitized := *u
	sanitized.User = nil
	sanitized.RawQuery = ""
	sanitized.ForceQuery = false
	sanitized.Fragment = ""
	sanitized.RawFragment = ""
	return truncateProbeText(redactProbeDetail(sanitized.String(), key), 512)
}

// sendProbeRequest 用给定 adapter 发一次真实探测请求，并把结果归一成判定结论。
//
// adapterType 只用于挑选 base URL（多协议渠道可为不同协议绑不同地址）。
// 返回的 outcome 一定非 nil；调用方据此决定是否写入配置。
func sendProbeRequest(
	ctx context.Context,
	channel *appmodel.Channel,
	key string,
	scope probeKeyScope,
	adapterType outbound.OutboundType,
	request *transmodel.InternalLLMRequest,
	capability ...string,
) *probeRequestOutcome {
	outcome := &probeRequestOutcome{
		Verdict:  appmodel.ProbeVerdictUnknown,
		KeyScope: scope.String(),
		Evidence: &appmodel.ChannelProbeEvidence{
			Transport:  "direct",
			KeyScope:   scope.String(),
			KeyID:      scope.KeyID,
			ReadState:  "not_started",
			ParseState: "not_read",
		},
	}
	if channel != nil {
		if channel.ID > 0 {
			outcome.Evidence.Source = "saved"
		} else {
			outcome.Evidence.Source = "draft"
		}
	}
	budgetMS := capabilityProbeTimeout.Milliseconds()
	outcome.RequestBudgetMS = &budgetMS
	outcome.Evidence.RequestBudgetMS = &budgetMS
	if request != nil && request.Stream != nil {
		stream := *request.Stream
		outcome.RequestStream = &stream
		outcome.Evidence.RequestStream = &stream
	}
	if channel == nil {
		outcome.Summary = "channel is nil"
		return outcome
	}
	plan, planErr := channel.ConnectionPlanFor(adapterType)
	if planErr != nil {
		outcome.Summary = planErr.Error()
		return outcome
	}
	if plan.Endpoint != nil {
		outcome.Protocol = plan.Endpoint.Protocol
		outcome.EndpointID = plan.Endpoint.ID
		if plan.Endpoint.EffectiveTransport() != appmodel.EndpointTransportDirect {
			outcome.Evidence.Transport = plan.Endpoint.EffectiveTransport()
		}
	} else {
		outcome.Protocol = probeProtocolForAdapter(plan.AdapterType)
	}
	outcome.Evidence.Protocol = outcome.Protocol
	outcome.Evidence.EndpointID = outcome.EndpointID
	if request != nil {
		outcome.Evidence.Model = request.Model
	}
	adapter := plan.Adapter()
	if adapter == nil {
		outcome.Summary = fmt.Sprintf("unsupported adapter type: %d", adapterType)
		return outcome
	}

	startedAt := time.Now()
	outcome.Evidence.RequestStartedAt = startedAt
	timeoutCtx, timeoutCancel := context.WithTimeout(ctx, capabilityProbeTimeout)
	probeCtx, requestCancel := context.WithCancel(timeoutCtx)
	defer timeoutCancel()
	defer requestCancel()
	if deadline, ok := timeoutCtx.Deadline(); ok {
		budgetMS = min(budgetMS, max(0, deadline.Sub(startedAt).Milliseconds()))
	}

	request, err := prepareConnectionProbeRequest(probeCtx, channel, plan, request, key)
	if err != nil {
		outcome.Summary = err.Error()
		return outcome
	}
	httpRequest, err := channel.BuildConnectionRequest(probeCtx, plan, adapter, request, strings.TrimSpace(key))
	if err != nil {
		outcome.Summary = fmt.Sprintf("failed to build probe request: %v", err)
		return outcome
	}
	if len(capability) > 0 && capability[0] == appmodel.ProbeItemWebSearch {
		if adapterType != outbound.OutboundTypeOpenAIResponse && adapterType != outbound.OutboundTypeGemini {
			outcome.Verdict = appmodel.ProbeVerdictUnknown
			outcome.Summary = "No native search probe is implemented for this protocol; upstream support was not tested"
			return outcome
		}
		var body map[string]any
		if err := json.NewDecoder(httpRequest.Body).Decode(&body); err != nil {
			outcome.Summary = "Could not build native search probe"
			return outcome
		}
		_ = httpRequest.Body.Close()
		if adapterType == outbound.OutboundTypeGemini {
			body["tools"] = []any{map[string]any{"google_search": map[string]any{}}}
		} else {
			body["tools"] = []any{map[string]any{"type": "web_search"}}
			body["tool_choice"] = map[string]any{"type": "web_search"}
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			outcome.Summary = "Could not encode native search probe"
			return outcome
		}
		httpRequest.Body = io.NopCloser(bytes.NewReader(encoded))
		httpRequest.ContentLength = int64(len(encoded))
		httpRequest.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(encoded)), nil }
	}
	channel.ApplyConnectionHeaders(httpRequest, plan, strings.TrimSpace(key))
	// 记录「这次实际打向哪里、发的什么正文」——地址与指纹都不含凭据。
	outcome.EndpointURL = auditProbeEndpointURL(httpRequest.URL, key)
	outcome.Evidence.EndpointURL = outcome.EndpointURL
	expectedChoices := 1
	if body, ok := captureProbeRequestBody(httpRequest); ok {
		outcome.RequestFingerprint = probeFingerprint(httpRequest, body)
		expectedChoices, err = probeExpectedChoices(body, outcome.Protocol)
		if err != nil {
			outcome.Summary = err.Error()
			return outcome
		}
	} else {
		outcome.Summary = "Could not observe the complete serialized probe request"
		return outcome
	}
	outcome.Evidence.ConfigurationFingerprint = probeConfigurationFingerprint(
		channel,
		plan,
		outcome.RequestFingerprint,
		request.Model,
		outcome.RequestStream,
		outcome.RequestBudgetMS,
	)

	httpClient, err := ChannelHttpClient(channel)
	if err != nil {
		outcome.Summary = fmt.Sprintf("failed to build http client: %v", err)
		return outcome
	}
	httpClient = instrumentSystemProbeClient(httpClient, *channel, systemProbeSource(ctx))

	stream := request != nil && request.Stream != nil && *request.Stream
	response, taskState, network, err := doProbeTransport(probeCtx, httpClient, httpRequest, plan, stream, outcome.Evidence)
	defer func() {
		if probeCtx.Err() != nil && outcome.Evidence.ReadState != "tail_window_expired" {
			network.Cancelled()
		}
		outcome.Evidence.Network = network.Snapshot()
	}()
	applyTaskProbeEvidence(outcome.Evidence, taskState)
	defer applyTaskProbeEvidence(outcome.Evidence, taskState)
	outcome.LatencyMS = time.Since(startedAt).Milliseconds()
	if err != nil {
		// 网络错误/超时：证据不足，绝不据此改写配置。
		outcome.Verdict = appmodel.ProbeVerdictUnknown
		outcome.Summary = truncateProbeSummary(err.Error())
		var taskError *catietasks.ResponseError
		if errors.As(err, &taskError) {
			outcome.StatusCode = taskError.StatusCode
			outcome.Body = string(taskError.Body)
		}
		outcome.Evidence.ReadState = "not_started"
		outcome.Evidence.ParseState = "not_read"
		return outcome
	}
	defer response.Body.Close()
	timedBody := &probeTimedReader{body: response.Body, startedAt: startedAt, evidence: outcome.Evidence}

	outcome.StatusCode = response.StatusCode
	outcome.Summary = response.Status
	outcome.Verdict = probeHTTPStatusVerdict(response.StatusCode)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		initialVerdict := outcome.Verdict
		rawBody, readErr := io.ReadAll(io.LimitReader(timedBody, capabilityProbeMaxBody+1))
		oversized := len(rawBody) > capabilityProbeMaxBody
		if oversized {
			rawBody = rawBody[:capabilityProbeMaxBody]
			outcome.ResponseTruncated = true
			outcome.Evidence.ResponseTruncated = true
		}
		outcome.Evidence.ParseState = probeParseState(rawBody)
		if readErr == nil || errors.Is(readErr, io.EOF) {
			outcome.Evidence.ReadState = "complete"
			markProbeResponseComplete(outcome.Evidence, startedAt)
		} else {
			outcome.Evidence.ReadState = "error"
		}
		if readErr == nil && !oversized {
			outcome.Body = string(rawBody)
			if initialVerdict != appmodel.ProbeVerdictUnknown {
				if bodyVerdict, ok := classifyProbeBody(outcome.Body); ok {
					outcome.Verdict = bodyVerdict
				}
			}
		}
		return outcome
	}

	isStreamingProbe := len(capability) > 0 && capability[0] == appmodel.ProbeItemStreaming
	if isStreamingProbe {
		rawBody, signals, readErr, truncated := readProbeStreamBody(
			response.Body,
			startedAt,
			outcome.Protocol,
			requestCancel,
			outcome.Evidence,
			expectedChoices,
			network,
		)
		outcome.Body = string(rawBody)
		outcome.Signals = signals
		outcome.SignalsCollected = true
		outcome.ResponseTruncated = truncated
		if truncated {
			outcome.Summary = "Stream probe reached the response size limit before evidence was conclusive"
			outcome.Verdict = appmodel.ProbeVerdictUnknown
			return outcome
		}
		if readErr != nil {
			outcome.Verdict = appmodel.ProbeVerdictUnknown
			outcome.Summary = "Stream response ended before evidence was conclusive"
			return outcome
		}
		if taskState != nil {
			if err := taskState.StreamCompletionError(); err != nil {
				outcome.Verdict = appmodel.ProbeVerdictUnknown
				outcome.Summary = err.Error()
				return outcome
			}
		}
		if signals.TerminalComplete(outcome.Protocol) {
			outcome.Summary = "Received a complete streamed protocol terminal"
		} else {
			outcome.Verdict = appmodel.ProbeVerdictUnknown
			outcome.Summary = "Visible streamed output arrived without a complete protocol terminal"
		}
		return outcome
	}

	rawBody, readErr := io.ReadAll(io.LimitReader(timedBody, capabilityProbeMaxBody+1))
	oversized := len(rawBody) > capabilityProbeMaxBody
	if oversized {
		rawBody = rawBody[:capabilityProbeMaxBody]
		outcome.ResponseTruncated = true
		outcome.Evidence.ResponseTruncated = true
	}
	outcome.Body = string(rawBody)
	if readErr != nil || oversized {
		outcome.ResponseTruncated = true
		outcome.Evidence.ResponseTruncated = true
		outcome.Evidence.ReadState = "error"
		outcome.Evidence.ParseState = probeParseState(rawBody)
		outcome.Summary = "Incomplete or oversized probe response"
		return outcome
	}
	outcome.Evidence.ReadState = "complete"
	markProbeResponseComplete(outcome.Evidence, startedAt)
	outcome.Evidence.ParseState = probeParseState(rawBody)
	outcome.Signals = collectCapabilitySignals(outcome.Body)
	outcome.SignalsCollected = true
	network.EffectiveOutput(outcome.Signals.HasReasoning, outcome.Signals.HasEffectiveOutput(), false)
	if outcome.Signals.HasEffectiveOutput() {
		completed := time.Since(startedAt).Milliseconds()
		outcome.Evidence.FirstEffectiveOutputMS = &completed
	}
	decodedResponse := *response
	decodedResponse.Body = io.NopCloser(bytes.NewReader(rawBody))
	decoded, decodeErr := adapter.TransformResponse(probeCtx, &decodedResponse)
	if decodeErr != nil || decoded == nil || decoded.Error != nil || (len(decoded.Choices) == 0 && len(decoded.EmbeddingData) == 0) {
		outcome.Verdict = appmodel.ProbeVerdictUnknown
		outcome.Summary = "Upstream did not return a valid generation response"
		return outcome
	}
	if len(decoded.Choices) > 0 {
		termination, complete := probeDecodedTermination(decoded, outcome.Protocol, expectedChoices)
		outcome.Evidence.TerminalObserved = complete
		outcome.Evidence.TerminalKind = termination.ProviderReason
		outcome.Signals.Termination = termination
		if complete {
			network.EffectiveOutput(outcome.Signals.HasReasoning, outcome.Signals.HasEffectiveOutput(), true)
			elapsed := time.Since(startedAt).Milliseconds()
			outcome.Evidence.TerminalMS = &elapsed
		}
		if !complete || termination.Cause.IsIncomplete() || termination.Cause.IsProviderRefusal() || termination.Cause.IsProviderFailure() {
			outcome.Verdict = appmodel.ProbeVerdictUnknown
			outcome.Evidence.GenerationState = "unknown"
			if complete {
				outcome.Evidence.GenerationState = string(termination.Cause)
			}
			outcome.Summary = "Upstream did not confirm a complete normal generation terminal"
			return outcome
		}
		outcome.Evidence.GenerationState = "completed"
	}
	return outcome
}

func probeDecodedTermination(response *transmodel.InternalLLMResponse, protocol string, expected int) (transmodel.TerminationMetadata, bool) {
	termination := response.Termination
	complete := true
	if protocol == "chat" || protocol == "gemini" {
		complete = len(response.Choices) == expected
	}
	seen := make(map[int]bool, len(response.Choices))
	for _, choice := range response.Choices {
		if protocol == "chat" || protocol == "gemini" {
			if choice.Index < 0 || choice.Index >= expected || seen[choice.Index] {
				complete = false
			}
			seen[choice.Index] = true
		}
		decoded := choice.Termination
		if !decoded.HasCause() && choice.FinishReason != nil {
			decoded = transmodel.TerminationFromOpenAICompatFinishReason(choice.FinishReason)
		}
		if !decoded.HasCause() && (protocol == "chat" || protocol == "gemini") {
			complete = false
		}
		termination = transmodel.MergeTermination(termination, decoded)
	}
	return termination, complete && termination.HasCause()
}

func truncateProbeSummary(text string) string {
	trimmed := strings.TrimSpace(text)
	return truncateProbeText(trimmed, capabilityProbeMaxSummary)
}

// ===== 协议层探测 =====

// protocolProbeTarget 描述"用什么 adapter、发什么请求"去验证一条协议。
type protocolProbeTarget struct {
	Item        string
	Protocol    appmodel.UpstreamProtocol
	AdapterType outbound.OutboundType
	Request     *transmodel.InternalLLMRequest
}

// buildProtocolProbeTargets 构造协议层的探测目标列表。
//
// 对原生协议渠道（Gemini / Anthropic / 火山等）只探测它自己的原生协议：
// 拿一个 OpenAI 形状的请求去打原生端点永远是失败的，探了也没有信息量。
func buildProtocolProbeTargets(channelType outbound.OutboundType, modelName string) []protocolProbeTarget {
	stream := false
	chatRequest := func() *transmodel.InternalLLMRequest {
		return &transmodel.InternalLLMRequest{
			Model:        modelName,
			RawAPIFormat: transmodel.APIFormatOpenAIChatCompletion,
			Messages: []transmodel.Message{{
				Role:    "user",
				Content: transmodel.MessageContent{Content: stringPtr("hi")},
			}},
			Stream: &stream,
		}
	}
	responsesRequest := func() *transmodel.InternalLLMRequest {
		return &transmodel.InternalLLMRequest{
			Model:        modelName,
			RawAPIFormat: transmodel.APIFormatOpenAIResponse,
			Messages: []transmodel.Message{{
				Role:    "user",
				Content: transmodel.MessageContent{Content: stringPtr("hi")},
			}},
			Stream: &stream,
		}
	}
	messagesRequest := func() *transmodel.InternalLLMRequest {
		return &transmodel.InternalLLMRequest{
			Model:        modelName,
			RawAPIFormat: transmodel.APIFormatAnthropicMessage,
			Messages: []transmodel.Message{{
				Role:    "user",
				Content: transmodel.MessageContent{Content: stringPtr("hi")},
			}},
			Stream: &stream,
		}
	}

	switch channelType {
	case outbound.OutboundTypeGemini:
		return []protocolProbeTarget{{
			Item:        appmodel.ProbeItemProtocolGemini,
			Protocol:    appmodel.UpstreamProtocolMessages,
			AdapterType: outbound.OutboundTypeGemini,
			Request:     chatRequest(),
		}}
	case outbound.OutboundTypeAnthropic:
		return []protocolProbeTarget{{
			Item:        appmodel.ProbeItemProtocolMessages,
			Protocol:    appmodel.UpstreamProtocolMessagesOnly,
			AdapterType: outbound.OutboundTypeAnthropic,
			Request:     messagesRequest(),
		}}
	case outbound.OutboundTypeVolcengine:
		return []protocolProbeTarget{{
			Item:        appmodel.ProbeItemProtocolResponses,
			Protocol:    appmodel.UpstreamProtocolResponsesOnly,
			AdapterType: outbound.OutboundTypeVolcengine,
			Request:     responsesRequest(),
		}}
	case outbound.OutboundTypeCloudflare:
		return []protocolProbeTarget{{
			Item:        appmodel.ProbeItemProtocolChat,
			Protocol:    appmodel.UpstreamProtocolChatOnly,
			AdapterType: outbound.OutboundTypeCloudflare,
			Request:     chatRequest(),
		}}
	default:
		// OpenAI 兼容渠道：三种协议各试一次，让用户看到"这个站到底吃哪几种"。
		return []protocolProbeTarget{
			{
				Item:        appmodel.ProbeItemProtocolChat,
				Protocol:    appmodel.UpstreamProtocolChatOnly,
				AdapterType: outbound.OutboundTypeOpenAIChat,
				Request:     chatRequest(),
			},
			{
				Item:        appmodel.ProbeItemProtocolResponses,
				Protocol:    appmodel.UpstreamProtocolResponsesOnly,
				AdapterType: outbound.OutboundTypeOpenAIResponse,
				Request:     responsesRequest(),
			},
			{
				Item:        appmodel.ProbeItemProtocolMessages,
				Protocol:    appmodel.UpstreamProtocolMessagesOnly,
				AdapterType: outbound.OutboundTypeAnthropic,
				Request:     messagesRequest(),
			},
		}
	}
}

// ===== 能力层探测 =====

// buildCapabilityProbeRequest 构造一项能力探测的请求体。
//
// 各项的判据与参考实现（all-api-hub 的 5 项探测）对齐：
//   - text_generation 要求模型回 "OK"；
//   - tool_calling 用 required 逼出一次工具调用；
//   - structured_output 要求返回符合 JSON Schema 的对象 {"ok":true}；
//   - web_search 让模型走一次联网检索；
//   - models 走 /models 列表，不需要真实生成。
func buildCapabilityProbeRequest(item, modelName string) (*transmodel.InternalLLMRequest, error) {
	stream := false
	switch item {
	case appmodel.ProbeItemTextGeneration:
		return &transmodel.InternalLLMRequest{
			Model:        modelName,
			RawAPIFormat: transmodel.APIFormatOpenAIChatCompletion,
			Messages: []transmodel.Message{{
				Role:    "user",
				Content: transmodel.MessageContent{Content: stringPtr("Reply with exactly: OK")},
			}},
			Stream: &stream,
		}, nil
	case appmodel.ProbeItemToolCalling:
		required := "required"
		return &transmodel.InternalLLMRequest{
			Model:        modelName,
			RawAPIFormat: transmodel.APIFormatOpenAIChatCompletion,
			Messages: []transmodel.Message{{
				Role:    "user",
				Content: transmodel.MessageContent{Content: stringPtr("Call the verify_tool tool once.")},
			}},
			Tools: []transmodel.Tool{{
				Type: "function",
				Function: transmodel.Function{
					Name:        "verify_tool",
					Description: "Return a timestamp string.",
					Parameters:  []byte(`{"type":"object","properties":{}}`),
				},
			}},
			ToolChoice: &transmodel.ToolChoice{ToolChoice: &required},
			Stream:     &stream,
		}, nil
	case appmodel.ProbeItemStructuredOutput:
		strict := true
		responseFormat := &transmodel.ResponseFormat{
			Type: "json_schema",
			JSONSchema: &transmodel.ResponseFormatJSONSchema{
				Name:   "verify_schema",
				Strict: &strict,
				Schema: []byte(`{"type":"object","properties":{"ok":{"type":"boolean","const":true}},"required":["ok"],"additionalProperties":false}`),
			},
		}
		return &transmodel.InternalLLMRequest{
			Model:          modelName,
			RawAPIFormat:   transmodel.APIFormatOpenAIChatCompletion,
			Messages:       []transmodel.Message{{Role: "user", Content: transmodel.MessageContent{Content: stringPtr(`Return a JSON object with shape { "ok": true }.`)}}},
			ResponseFormat: responseFormat,
			Stream:         &stream,
		}, nil
	case appmodel.ProbeItemWebSearch:
		// 联网搜索没有跨厂商统一的请求形状：OpenAI 侧是内建 web_search 工具，
		// Google 侧是 grounding。这里用"要求模型检索一条近期新闻"作为通用探针，
		// 出站时补原生搜索工具，判据是响应里出现可识别的检索证据；
		// 普通正文不算搜索通过（见 judgeCapabilityResponse）。
		return &transmodel.InternalLLMRequest{
			Model:        modelName,
			RawAPIFormat: transmodel.APIFormatOpenAIChatCompletion,
			Messages: []transmodel.Message{{
				Role:    "user",
				Content: transmodel.MessageContent{Content: stringPtr("Search the web and tell me one recent AI headline.")},
			}},
			Stream: &stream,
		}, nil
	case appmodel.ProbeItemStreaming:
		streaming := true
		return &transmodel.InternalLLMRequest{
			Model:        modelName,
			RawAPIFormat: transmodel.APIFormatOpenAIChatCompletion,
			Messages: []transmodel.Message{{
				Role:    "user",
				Content: transmodel.MessageContent{Content: stringPtr("Reply with one short visible sentence.")},
			}},
			Stream: &streaming,
		}, nil
	default:
		return nil, fmt.Errorf("unknown capability probe item: %s", item)
	}
}

// capabilityResponseSignals 是从响应体里提取的判定信号。
type capabilityResponseSignals struct {
	HasToolCall       bool
	HasToolOutput     bool
	HasReasoning      bool
	HasStructuredOK   bool
	HasSearchTrace    bool
	HasVisibleText    bool
	RefusalDetected   bool
	HasStreamEnvelope bool
	HasStreamTerminal bool
	HasStreamFailure  bool
	HasStreamDone     bool
	HasFinishReason   bool

	StreamTerminalKind  string
	FinishReasons       map[string]string
	GeminiFinishReasons map[int]string
	ChatChoiceCount     int
	InvalidChoiceIndex  bool
	Termination         transmodel.TerminationMetadata
}

// collectCapabilitySignals reads answer envelopes, never metadata or echoed requests.
// A tool probe must call the requested verify_tool with parseable arguments.
// Structured output must be the answer itself, with no Markdown fence, extra
// property, or surrounding prose.
func collectCapabilitySignals(rawBody string) capabilityResponseSignals {
	signals := capabilityResponseSignals{ChatChoiceCount: 1}
	var root map[string]any
	if json.Unmarshal([]byte(rawBody), &root) == nil {
		if len(root) == 1 && root["ok"] == true {
			signals.HasStructuredOK = true
		}
		collectProbeEnvelope(root, &signals)
	}
	// A streaming request must return SSE data events, not the same complete
	// JSON body used by the non-streaming probe.
	for _, payload := range probeSSEDataPayloads(rawBody) {
		signals.HasStreamEnvelope = true
		var event map[string]any
		if json.Unmarshal([]byte(payload), &event) == nil {
			collectProbeEnvelope(event, &signals)
			collectProbeStreamTerminal(event, &signals)
		}
	}
	if strings.Contains(strings.ReplaceAll(rawBody, "\r\n", "\n"), "data: [DONE]") {
		signals.HasStreamEnvelope = true
		signals.HasStreamDone = true
		signals.HasStreamTerminal = true
	}
	return signals
}

func collectProbeStreamTerminal(root map[string]any, signals *capabilityResponseSignals) {
	if eventType, _ := root["type"].(string); eventType != "" {
		switch eventType {
		case "response.completed":
			signals.HasStreamTerminal = true
			signals.StreamTerminalKind = eventType
			status := "completed"
			signals.Termination = transmodel.MergeTermination(signals.Termination, transmodel.TerminationFromResponsesStatus(&status, "", ""))
		case "response.failed", "response.incomplete", "response.error", "error":
			signals.HasStreamTerminal = true
			signals.HasStreamFailure = true
			signals.StreamTerminalKind = eventType
			status := "failed"
			if eventType == "response.incomplete" {
				status = "incomplete"
			}
			reason := ""
			if response, ok := root["response"].(map[string]any); ok {
				if details, ok := response["incomplete_details"].(map[string]any); ok {
					reason, _ = details["reason"].(string)
				}
			}
			signals.Termination = transmodel.MergeTermination(signals.Termination, transmodel.TerminationFromResponsesStatus(&status, reason, ""))
		case "message_delta":
			if delta, ok := root["delta"].(map[string]any); ok {
				if reason, ok := delta["stop_reason"].(string); ok && reason != "" {
					sequence, _ := delta["stop_sequence"].(string)
					signals.Termination = transmodel.MergeTermination(signals.Termination, transmodel.TerminationFromAnthropicStopReason(&reason, &sequence))
				}
			}
		case "message_stop":
			signals.HasStreamTerminal = true
			signals.StreamTerminalKind = eventType
		}
	}
	if choices, ok := root["choices"].([]any); ok {
		for _, rawChoice := range choices {
			choice, _ := rawChoice.(map[string]any)
			choiceIndex, valid := probeResponseChoiceIndex(choice["index"], signals.ChatChoiceCount)
			if !valid {
				signals.InvalidChoiceIndex = true
				continue
			}
			if reason, _ := choice["finish_reason"].(string); strings.TrimSpace(reason) != "" {
				signals.HasFinishReason = true
				index := strconv.Itoa(choiceIndex)
				if signals.FinishReasons == nil {
					signals.FinishReasons = make(map[string]string)
				}
				previous := signals.FinishReasons[index]
				termination := transmodel.TerminationFromOpenAICompatFinishReason(&reason)
				merged := transmodel.MergeTermination(transmodel.TerminationFromOpenAICompatFinishReason(probeReasonPointer(previous)), termination)
				signals.FinishReasons[index] = merged.ProviderReason
				signals.Termination = transmodel.MergeTermination(signals.Termination, termination)
			}
		}
	}
	if candidates, ok := root["candidates"].([]any); ok {
		for _, rawCandidate := range candidates {
			candidate, _ := rawCandidate.(map[string]any)
			index, valid := probeResponseChoiceIndex(candidate["index"], signals.ChatChoiceCount)
			if !valid {
				signals.InvalidChoiceIndex = true
				continue
			}
			if reason, _ := candidate["finishReason"].(string); strings.TrimSpace(reason) != "" {
				termination, terminal := transmodel.TerminationFromGeminiFinishReason(reason)
				if !terminal {
					continue
				}
				signals.HasStreamTerminal = true
				signals.StreamTerminalKind = "finish_reason"
				if signals.GeminiFinishReasons == nil {
					signals.GeminiFinishReasons = make(map[int]string)
				}
				previous, _ := transmodel.TerminationFromGeminiFinishReason(signals.GeminiFinishReasons[index])
				signals.GeminiFinishReasons[index] = transmodel.MergeTermination(previous, termination).ProviderReason
				signals.Termination = transmodel.MergeTermination(signals.Termination, termination)
			}
		}
	}
}

func probeReasonPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func probeSSEDataPayloads(rawBody string) []string {
	normalized := strings.ReplaceAll(rawBody, "\r\n", "\n")
	blocks := strings.Split(normalized, "\n\n")
	payloads := make([]string, 0, len(blocks))
	for _, block := range blocks {
		lines := strings.Split(block, "\n")
		data := make([]string, 0, len(lines))
		for _, line := range lines {
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			value := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if value != "" && value != "[DONE]" {
				data = append(data, value)
			}
		}
		if len(data) > 0 {
			payloads = append(payloads, strings.Join(data, "\n"))
		}
	}
	return payloads
}

func collectProbeEnvelope(root map[string]any, signals *capabilityResponseSignals) {
	collectProbeOutputKinds(root, signals)
	if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
		for _, rawChoice := range choices {
			choice, ok := rawChoice.(map[string]any)
			if !ok {
				continue
			}
			if message, ok := choice["message"].(map[string]any); ok {
				collectProbeAnswer(message, signals)
				collectProbeTools(message["tool_calls"], signals)
				if call, ok := message["function_call"].(map[string]any); ok {
					collectProbeTool(call, signals)
				}
			}
			if delta, ok := choice["delta"].(map[string]any); ok {
				collectProbeAnswer(delta, signals)
			}
		}
	}
	if eventType, _ := root["type"].(string); eventType == "response.output_text.delta" {
		if text, ok := root["delta"].(string); ok {
			collectProbeText(text, signals)
		}
	}
	if eventType, _ := root["type"].(string); eventType == "content_block_delta" {
		if delta, ok := root["delta"].(map[string]any); ok {
			if text, ok := delta["text"].(string); ok {
				collectProbeText(text, signals)
			}
		}
	}
	if output, ok := root["output"].([]any); ok {
		for _, entry := range output {
			if item, ok := entry.(map[string]any); ok {
				switch item["type"] {
				case "message":
					collectProbeAnswer(item, signals)
				case "function_call":
					collectProbeTool(item, signals)
				case "web_search_call":
					signals.HasSearchTrace = true
				}
			}
		}
	}
	if _, ok := root["content"]; ok {
		collectProbeAnswer(root, signals)
	}
	if candidates, ok := root["candidates"].([]any); ok && len(candidates) > 0 {
		if candidate, ok := candidates[0].(map[string]any); ok {
			if content, ok := candidate["content"].(map[string]any); ok {
				collectProbeAnswer(map[string]any{"content": content["parts"]}, signals)
			}
			signals.HasSearchTrace = signals.HasSearchTrace || !isEmptyJSONValue(candidate["groundingMetadata"])
			if reason, ok := candidate["finishReason"].(string); ok && (reason == "SAFETY" || reason == "PROHIBITED_CONTENT" || reason == "BLOCKLIST") {
				signals.RefusalDetected = true
			}
		}
	}
	if feedback, ok := root["promptFeedback"].(map[string]any); ok && !isEmptyJSONValue(feedback["blockReason"]) {
		signals.RefusalDetected = true
	}
	if root["stop_reason"] == "refusal" {
		signals.RefusalDetected = true
	}
	signals.HasSearchTrace = signals.HasSearchTrace || !isEmptyJSONValue(root["citations"])
	if text, ok := root["output_text"].(string); ok {
		collectProbeText(text, signals)
	}
	if result, ok := root["result"].(map[string]any); ok {
		if text, ok := result["response"].(string); ok {
			collectProbeText(text, signals)
		}
		if _, ok := result["choices"]; ok {
			collectProbeEnvelope(result, signals)
		}
	}
}

// Timing observes real tool deltas regardless of the name used by the separate
// verify_tool capability judge. A start event with no arguments is structural.
func collectProbeOutputKinds(root map[string]any, signals *capabilityResponseSignals) {
	if choices, ok := root["choices"].([]any); ok {
		for _, item := range choices {
			choice, _ := item.(map[string]any)
			for _, field := range []string{"delta", "message"} {
				message, _ := choice[field].(map[string]any)
				for _, name := range []string{"reasoning", "reasoning_content"} {
					if text, _ := message[name].(string); text != "" {
						signals.HasReasoning = true
					}
				}
				if tools, ok := message["tool_calls"].([]any); ok {
					for _, raw := range tools {
						tool, _ := raw.(map[string]any)
						fn, _ := tool["function"].(map[string]any)
						if args, _ := fn["arguments"].(string); args != "" {
							signals.HasToolOutput = true
						}
					}
				}
			}
		}
	}
	if delta, ok := root["delta"].(map[string]any); ok {
		if delta["type"] == "input_json_delta" {
			if text, _ := delta["partial_json"].(string); text != "" {
				signals.HasToolOutput = true
			}
		}
		if delta["type"] == "thinking_delta" {
			if text, _ := delta["thinking"].(string); text != "" {
				signals.HasReasoning = true
			}
		}
	}
	if root["type"] == "response.function_call_arguments.delta" {
		if args, _ := root["delta"].(string); args != "" {
			signals.HasToolOutput = true
		}
	}
	if root["type"] == "response.reasoning_summary_text.delta" {
		if text, _ := root["delta"].(string); text != "" {
			signals.HasReasoning = true
		}
	}
	if candidates, ok := root["candidates"].([]any); ok {
		for _, raw := range candidates {
			candidate, _ := raw.(map[string]any)
			content, _ := candidate["content"].(map[string]any)
			parts, _ := content["parts"].([]any)
			for _, raw := range parts {
				part, _ := raw.(map[string]any)
				if part["thought"] == true {
					if text, _ := part["text"].(string); text != "" {
						signals.HasReasoning = true
					}
				}
				if call, ok := part["functionCall"].(map[string]any); ok && !isEmptyJSONValue(call["args"]) {
					signals.HasToolOutput = true
				}
			}
		}
	}
}

func probeResponseChoiceIndex(value any, expected int) (int, bool) {
	if value == nil {
		return 0, expected <= 1
	}
	number, ok := value.(float64)
	if !ok || number < 0 || number >= float64(expected) || number != float64(int(number)) {
		return 0, false
	}
	return int(number), true
}

func probeExpectedChoices(serialized []byte, protocol string) (int, error) {
	var body struct {
		N                *int `json:"n"`
		GenerationConfig struct {
			CandidateCount *int `json:"candidateCount"`
		} `json:"generationConfig"`
	}
	if err := json.Unmarshal(serialized, &body); err != nil {
		return 0, fmt.Errorf("invalid serialized probe choice count: %w", err)
	}
	count := body.N
	if protocol == "gemini" {
		count = body.GenerationConfig.CandidateCount
	}
	if count == nil {
		return 1, nil
	}
	if *count < 1 {
		return 0, fmt.Errorf("invalid serialized probe choice count: %d", *count)
	}
	return *count, nil
}

func collectProbeAnswer(message map[string]any, signals *capabilityResponseSignals) {
	if refusal, ok := message["refusal"].(string); ok && strings.TrimSpace(refusal) != "" {
		signals.RefusalDetected = true
	}
	if text, ok := message["content"].(string); ok {
		collectProbeText(text, signals)
		return
	}
	parts, _ := message["content"].([]any)
	var text strings.Builder
	for _, value := range parts {
		part, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if part["type"] == "refusal" {
			signals.RefusalDetected = true
		}
		if refusal, ok := part["refusal"].(string); ok && strings.TrimSpace(refusal) != "" {
			signals.RefusalDetected = true
		}
		// Thinking blocks are not the generated answer.
		if part["thought"] == true {
			continue
		}
		if part["type"] == nil || part["type"] == "text" || part["type"] == "output_text" {
			if value, ok := part["text"].(string); ok {
				text.WriteString(value)
			}
		}
		if part["type"] == "tool_use" {
			collectProbeTool(part, signals)
		}
		if call, ok := part["functionCall"].(map[string]any); ok {
			collectProbeTool(call, signals)
		}
		if !isEmptyJSONValue(part["annotations"]) {
			signals.HasSearchTrace = true
		}
	}
	collectProbeText(text.String(), signals)
}

func collectProbeText(text string, signals *capabilityResponseSignals) {
	if strings.TrimSpace(text) == "" {
		return
	}
	signals.HasVisibleText = true
	var object map[string]any
	if json.Unmarshal([]byte(text), &object) == nil && len(object) == 1 && object["ok"] == true {
		signals.HasStructuredOK = true
	}
}

func collectProbeTools(value any, signals *capabilityResponseSignals) {
	calls, _ := value.([]any)
	for _, value := range calls {
		call, ok := value.(map[string]any)
		if !ok {
			continue
		}
		if function, ok := call["function"].(map[string]any); ok {
			collectProbeTool(function, signals)
		}
	}
}

// collectProbeTool 只在工具名与参数都成立时记为一次有效工具调用。
//
// 名称必须是探测要求的那一个；参数必须是可解析的 JSON 对象。各家字段名不同
// （OpenAI 用 arguments，Anthropic 用 input，Gemini 用 args）。探测 schema 没有
// 任何必填属性，所以空对象（或空字符串）算符合；参数缺失、不是对象、解析失败
// 都不构成「工具调用可用」的证据。
func collectProbeTool(call map[string]any, signals *capabilityResponseSignals) {
	if call["name"] != "verify_tool" {
		return
	}
	if _, ok := probeToolArguments(call); !ok {
		return
	}
	signals.HasToolCall = true
}

func probeToolArguments(call map[string]any) (map[string]any, bool) {
	value, ok := call["arguments"]
	if !ok {
		value, ok = call["input"]
	}
	if !ok {
		value, ok = call["args"]
	}
	if !ok {
		return nil, false
	}
	switch typed := value.(type) {
	case map[string]any:
		return typed, true
	case string:
		if strings.TrimSpace(typed) == "" {
			// 无参工具被序列化成空字符串：等价于空对象，仍符合探测 schema。
			return map[string]any{}, true
		}
		var object map[string]any
		if json.Unmarshal([]byte(typed), &object) != nil || object == nil {
			return nil, false
		}
		return object, true
	default:
		return nil, false
	}
}
func isEmptyJSONValue(value any) bool {
	switch typed := value.(type) {
	case nil:
		return true
	case []any:
		return len(typed) == 0
	case map[string]any:
		return len(typed) == 0
	case string:
		return strings.TrimSpace(typed) == ""
	default:
		return false
	}
}

// judgeCapabilityResponse 把能力项 + HTTP 结果 + 响应信号归一成最终判定。
//
// 这一层只处理"HTTP 通过了但内容不合格"的情况：HTTP 未通过时沿用状态码判定，
// 因为那时响应体里通常没有可信的能力信息。
func judgeCapabilityResponse(item string, outcome *probeRequestOutcome) appmodel.ProbeVerdict {
	if outcome == nil {
		return appmodel.ProbeVerdictUnknown
	}
	if outcome.Verdict != appmodel.ProbeVerdictPass {
		if outcome.StatusCode >= 400 && strings.TrimSpace(outcome.Body) != "" {
			outcome.Summary = outcome.Summary + ": " + outcome.Body
		}
		return outcome.Verdict
	}
	signals := outcome.Signals
	if !outcome.SignalsCollected {
		signals = collectCapabilitySignals(outcome.Body)
	}
	if signals.RefusalDetected {
		outcome.Summary = "Upstream refused this probe; capability support remains unverified"
		return appmodel.ProbeVerdictUnknown
	}
	switch item {
	case appmodel.ProbeItemTextGeneration:
		// 只要拿到可见正文就算通过；具体文案不强制（不同上游会加前后缀、
		// 或把 "OK" 包在 markdown 里，强制相等会把可用渠道误判为失败）。
		if signals.HasVisibleText {
			outcome.Summary = "Received visible answer text"
			return appmodel.ProbeVerdictPass
		}
		outcome.Summary = "No visible answer text was returned"
		return appmodel.ProbeVerdictFail
	case appmodel.ProbeItemToolCalling:
		if signals.HasToolCall {
			outcome.Summary = "Received a verify_tool call"
			return appmodel.ProbeVerdictPass
		}
		outcome.Summary = "verify_tool was not called; this probe did not verify tool support"
		return appmodel.ProbeVerdictFail
	case appmodel.ProbeItemStructuredOutput:
		if signals.HasStructuredOK {
			outcome.Summary = "Answer matches the requested JSON object {ok:true}"
			return appmodel.ProbeVerdictPass
		}
		outcome.Summary = "Expected a plain JSON object {ok:true}; Markdown fences, extra fields, or prose do not satisfy this probe"
		return appmodel.ProbeVerdictFail
	case appmodel.ProbeItemWebSearch:
		if signals.HasSearchTrace {
			outcome.Summary = "Received native search evidence"
			return appmodel.ProbeVerdictPass
		}
		outcome.Summary = "No native search evidence was returned; search support remains unverified"
		// 没有检索痕迹但有正文：模型可能只是"凭记忆回答"。
		// 这种证据不足以判定支持，也不足以判定不支持 → Unknown（不写入）。
		return appmodel.ProbeVerdictUnknown
	case appmodel.ProbeItemStreaming:
		if signals.HasStreamFailure {
			outcome.Summary = "The response stream ended with a protocol failure"
			return appmodel.ProbeVerdictUnknown
		}
		terminal := signals.TerminalComplete(outcome.Protocol)
		if signals.HasStreamEnvelope && signals.HasVisibleText && terminal {
			if state := signals.GenerationState(outcome.Protocol); state != "completed" {
				outcome.Summary = "The stream reached a valid but incomplete generation terminal (" + state + ")"
				return appmodel.ProbeVerdictUnknown
			}
			outcome.Summary = "Received visible streaming output with a protocol terminal"
			return appmodel.ProbeVerdictPass
		}
		if outcome.ResponseTruncated {
			outcome.Summary = "The stream ended before a complete answer could be verified"
			return appmodel.ProbeVerdictUnknown
		}
		if signals.HasStreamEnvelope && signals.HasVisibleText {
			outcome.Summary = "Visible streamed output arrived without a complete protocol terminal"
			return appmodel.ProbeVerdictUnknown
		}
		if signals.HasStreamEnvelope {
			outcome.Summary = "The response stream contained no visible answer text; support remains unverified"
			return appmodel.ProbeVerdictUnknown
		}
		outcome.Summary = "The stream request returned no SSE answer evidence; compatibility remains unverified"
		return appmodel.ProbeVerdictUnknown
	default:
		return outcome.Verdict
	}
}

// buildCapabilityProbeAdapter 选出承载某一项能力探测的 adapter。
// 能力项一律走各协议中最"通用"的那个：OpenAI 兼容渠道用 Chat Completions，
// 原生渠道用它自己的原生 adapter。
func buildCapabilityProbeAdapter(channelType outbound.OutboundType) outbound.OutboundType {
	switch channelType {
	case outbound.OutboundTypeAnthropic:
		return outbound.OutboundTypeAnthropic
	case outbound.OutboundTypeGemini:
		return outbound.OutboundTypeGemini
	case outbound.OutboundTypeVolcengine:
		return outbound.OutboundTypeVolcengine
	case outbound.OutboundTypeCloudflare:
		return outbound.OutboundTypeCloudflare
	default:
		return outbound.OutboundTypeOpenAIChat
	}
}

// capabilityProbeSupportedForChannel 报告某项能力探测对该渠道类型是否有意义。
// 没有实现原生探针时只记录 Unknown，不把探针缺失写成上游不支持。
func capabilityProbeSupportedForChannel(item string, channelType outbound.OutboundType) bool {
	if !outbound.IsChatChannelType(channelType) {
		return false
	}
	if item == appmodel.ProbeItemWebSearch && channelType == outbound.OutboundTypeAnthropic {
		return false
	}
	return true
}
