package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/conf"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/pkg/catietasks"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

// maxSSEEventSize 定义 SSE 事件的最大大小。
// 对于图像生成模型（如 gemini-3-pro-image-preview），返回的 base64 编码图像数据
// 可能非常大（高分辨率图像可能超过 10MB），因此需要设置足够大的缓冲区。
// 默认 32MB，可通过环境变量 OCTOPUS_RELAY_MAX_SSE_EVENT_SIZE 覆盖。
var maxSSEEventSize = 32 * 1024 * 1024

// maxReasoningBufferBytes 是 buffer 策略下暂存的 reasoning-only chunk 累计字节软上限。
// reasoning-only 流（无可见内容到达）下，chunk 持续追加到 reasoningBuffer 且仅在可见
// 内容到达或响应过滤拦截时 flush，长流会让缓冲无界增长（内存峰值）。达到软上限时
// 直接丢弃当前 buffer 并重置计数（不向客户端 flush，以保持空输出重试安全性）。
// 8 MiB 足够正常 reasoning 输出，与 stream session maxBytes（4 MiB）同量级但留余量。
const maxReasoningBufferBytes = 8 * 1024 * 1024

const (
	defaultMaxRetryPerCandidate = 3
	defaultMaxRouteRetries      = 2
	defaultRatelimitCooldown    = 300
	// defaultMaxTotalAttempts 限制真实转发尝试，包含协议回退；冷却/熔断跳过不计入。
	// relay_max_total_attempts 未设置或为 0 时使用此值。日志明细另有条数限制，
	// 所有候选都被跳过时由 relayBudget 的零进展检查快速结束。
	defaultMaxTotalAttempts = 64
	maxErrorBodyBytes       = 64 << 10 // 64 KiB — upstream error responses should be concise
)

var (
	errEmptyOutput                  = errors.New("upstream returned empty output (no visible content)")
	errRobinInsufficientOutput      = errors.New("upstream returned an empty internal Robin tool envelope")
	errTruncatedOutput              = errors.New("upstream returned truncated output (finish_reason=length)")
	errMissingStreamTerminal        = errors.New("upstream stream ended without a terminal event")
	errProviderTerminalFailure      = errors.New("upstream provider reported a terminal failure")
	errFirstVisibleOutputTimeout    = errors.New("upstream stream did not produce visible output before timeout")
	errFirstVisibleCandidateTimeout = errors.New("candidate first-visible output timeout")
	errStreamIdleTimeout            = errors.New("upstream stream became idle after visible output")
)

func init() {
	if raw := strings.TrimSpace(os.Getenv(strings.ToUpper(conf.APP_NAME) + "_RELAY_MAX_SSE_EVENT_SIZE")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			maxSSEEventSize = v
		}
	}
}

// getMaxRetryPerCandidate 返回单个候选渠道的 Key 级重试次数（阶段2）。
// 覆盖优先级：渠道 RelayRetryCountOverride > 分组 RelayRetryCount > 全局设置。
// 语义：0 = 不重试（只尝试 1 次）；N = 最多重试 N 次（共 N+1 次尝试）。
// 渠道/分组未配置（-1）或读取失败时回退下一层；全局读取失败回退默认值。
func getMaxRetryPerCandidate(channel *dbmodel.Channel, group *dbmodel.Group) int {
	if channel != nil && channel.RelayRetryCountOverride >= 0 {
		return channel.RelayRetryCountOverride
	}
	if group != nil && group.RelayRetryCount >= 0 {
		return group.RelayRetryCount
	}
	v, err := setting.GetInt(dbmodel.SettingKeyRelayRetryCount)
	// 允许设为 0：此时 maxAttemptsPerCandidate = 1，Key 循环只跑一次，
	// 失败直接跳到下一个渠道。负数或读取失败才回退默认值（见 issue #95）。
	if err != nil || v < 0 {
		return defaultMaxRetryPerCandidate
	}
	return v
}

// getMaxAttemptsPerCandidate 返回单个候选条目的总尝试次数（Key 循环轮数）。
// 覆盖优先级：条目 RelayRetryCountOverride > 渠道 RelayRetryCountOverride >
// 分组 RelayRetryCount > 全局设置。条目级用 nil/NULL 表"跟随"（与渠道级
// -1 哨兵不同）；条目值 >= 0 时生效，0 = 只尝试 1 次不重试。
func getMaxAttemptsPerCandidate(channel *dbmodel.Channel, group *dbmodel.Group, item *dbmodel.GroupItem) int {
	if item != nil && item.RelayRetryCountOverride != nil && *item.RelayRetryCountOverride >= 0 {
		return *item.RelayRetryCountOverride + 1
	}
	return getMaxRetryPerCandidate(channel, group) + 1
}

// getMaxRouteRetries 返回路由轮次（阶段2）。分组 RelayRouteRetries >= 1 时
// 优先于全局设置；-1 或未配置时跟随全局；全局读取失败回退默认值。
func getMaxRouteRetries(group *dbmodel.Group) int {
	if group != nil && group.RelayRouteRetries >= 1 {
		return group.RelayRouteRetries
	}
	v, err := setting.GetInt(dbmodel.SettingKeyRelayRouteRetries)
	if err != nil || v < 1 {
		return defaultMaxRouteRetries
	}
	return v
}

func getRatelimitCooldown() int {
	v, err := setting.GetInt(dbmodel.SettingKeyRatelimitCooldown)
	if err != nil || v < 0 {
		return defaultRatelimitCooldown
	}
	return v
}

func getMaxTotalAttempts() int {
	v, err := setting.GetInt(dbmodel.SettingKeyRelayMaxTotalAttempts)
	// 0 以及读取失败/负数都回退到默认上限（issue #192）：所有渠道不可用时，
	// 若按「0 = 不限制」处理会无限膨胀 attempts，单条 relay_log 可达数百 MB。
	if err != nil || v <= 0 {
		return defaultMaxTotalAttempts
	}
	return v
}

// isRetryEmptyOutputEnabled 返回是否启用空输出重试。
// 当上游返回 200 但输出为空（无可见内容：无文本、无工具调用、无多模态、无音频）时自动重试。
// 适用于流式与非流式。issue #155：推理模型消耗大量 reasoning tokens 但不产生可见内容时也应重试。
func isRetryEmptyOutputEnabled() bool {
	v, err := setting.GetBool(dbmodel.SettingKeyRetryEmptyOutput)
	if err != nil {
		return true // 默认启用
	}
	return v
}

// isRetryTruncationEnabled 返回是否启用截断重试（默认关闭）。
// 当上游返回 200 且 finish_reason=length/max_tokens（回复被 token 上限掐断成半截）时
// 换 Key/渠道重发。截断是内容质量问题而非渠道故障，与空输出重试同路径但独立开关：
// 正常写满 max_tokens 的场景（如超长摘要）不该被误伤，故默认关闭按需开启。
func isRetryTruncationEnabled() bool {
	v, err := setting.GetBool(dbmodel.SettingKeyRetryTruncationEnabled)
	if err != nil {
		return false // 默认关闭
	}
	return v
}

// isRobinActualContentExtractEnabled enables a narrowly validated conversion
// from Catiecli/Robin's nonstandard actual_content tool envelope to visible
// assistant text. The default is intentionally false.
func isRobinActualContentExtractEnabled() bool {
	v, err := setting.GetBool(dbmodel.SettingKeyRobinActualContentExtractEnabled)
	if err != nil {
		return false
	}
	return v
}

// getReasoningBufferStrategy 返回有效的推理缓冲策略：
// 1. 渠道级 coverage.ReasoningBufferStrategy（非空时，channel 参数传入）
// 2. 分组的 reasoning_buffer_strategy（非空时）
// 3. 全局设置 reasoning_buffer_strategy
// 4. 最终默认 "buffer"（兼容旧行为）
// 返回 "buffer" 或 "immediate"。
//
// channel 可以是 nil（例如没有渠道上下文的老调用点），此时行为与从前一致。
func getReasoningBufferStrategy(channel *dbmodel.Channel, group *dbmodel.Group) string {
	if channel != nil {
		if strategy := channel.EffectiveReasoningBufferStrategy(); strategy != "" {
			return strategy
		}
	}
	if group != nil && group.ReasoningBufferStrategy != "" {
		strategy := strings.TrimSpace(group.ReasoningBufferStrategy)
		if strategy == "buffer" || strategy == "immediate" {
			return strategy
		}
	}
	v, err := setting.GetString(dbmodel.SettingKeyReasoningBufferStrategy)
	if err == nil {
		strategy := strings.TrimSpace(v)
		if strategy == "buffer" || strategy == "immediate" {
			return strategy
		}
	}
	return "buffer" // 默认缓冲策略，保持向后兼容
}

// messageHasVisibleContent 检查 Message 是否包含可见内容（文本、多模态、工具调用、音频）。
// reasoning_content / reasoning 不算可见内容（issue #155）。
func messageHasVisibleContent(msg *model.Message) bool {
	if msg == nil {
		return false
	}
	if msg.Content.Content != nil && strings.TrimSpace(*msg.Content.Content) != "" {
		return true
	}
	if msg.Refusal != "" {
		return true
	}
	if len(msg.Content.MultipleContent) > 0 {
		return true
	}
	if len(msg.ToolCalls) > 0 {
		return true
	}
	if msg.Audio != nil {
		return true
	}
	return false
}

// terminationForChoice returns provider-decoded metadata when available and
// otherwise derives only the standard OpenAI-shaped fallback. This lets relay
// policy make safe decisions for both upgraded adapters and legacy channels.
func terminationForChoice(choice model.Choice) model.TerminationMetadata {
	if choice.Termination.HasCause() {
		return choice.Termination
	}
	return model.TerminationFromOpenAICompatFinishReason(choice.FinishReason)
}

func responseHasProviderRefusal(resp *model.InternalLLMResponse) bool {
	if resp == nil {
		return false
	}
	if resp.Termination.Cause.IsProviderRefusal() {
		return true
	}
	for _, choice := range resp.Choices {
		if terminationForChoice(choice).Cause.IsProviderRefusal() {
			return true
		}
	}
	return false
}

func responseProviderFailure(resp *model.InternalLLMResponse) (model.TerminationMetadata, bool) {
	if resp == nil {
		return model.TerminationMetadata{}, false
	}
	if resp.Termination.Cause.IsProviderFailure() {
		return resp.Termination, true
	}
	for _, choice := range resp.Choices {
		termination := terminationForChoice(choice)
		if termination.Cause.IsProviderFailure() {
			return termination, true
		}
	}
	return model.TerminationMetadata{}, false
}

// isEmptyOutputResponse 判断非流式响应是否为"空输出"：
// 所有 Choices 的 Message 均无可见内容（无文本、无工具调用、无多模态、无音频）。
// 不依赖 CompletionTokens 判断——推理模型可能消耗大量 reasoning tokens
// 但 CompletionTokens > 0 却不产生任何可见内容（issue #155）。
func isEmptyOutputResponse(resp *model.InternalLLMResponse) bool {
	if resp == nil {
		return false
	}
	// Deliberate safety/rejection outcomes can be empty by design. Retrying
	// them on another key or proxy is both ineffective and potentially abusive.
	if responseHasProviderRefusal(resp) {
		return false
	}
	// Explicit failures and unknown terminal reasons are not model-generated
	// empty answers. Keeping this guard here as well as in handleResponse makes
	// the no-replay invariant hold for every caller of isEmptyOutputResponse.
	if _, providerFailure := responseProviderFailure(resp); providerFailure {
		return false
	}
	// 必须是 chat 响应（有 Choices），embedding 不适用
	if len(resp.Choices) == 0 {
		return false
	}
	for _, choice := range resp.Choices {
		if choice.Message != nil && len(choice.Message.ImageGenerationCalls) > 0 {
			// A native image call can finish without image bytes. Its explicit
			// result must be delivered rather than creating another generation.
			return false
		}
		if messageHasVisibleContent(choice.Message) {
			return false
		}
	}
	return true
}

// isTruncatedOutput 判断响应是否被 max_tokens 截断：
// 任一 Choice 的 FinishReason 为 "length"（各平台 inbound 转换层已把 Gemini
// max_tokens、Anthropic max_tokens 统一映射为 OpenAI 语义的 "length"）。
// 空响应不在此判定——那属于 isEmptyOutputResponse 的职责，两条路径互斥：
// 先空输出后截断的顺序由调用方保证（relay.go 先判空再判截断）。
func isTruncatedOutput(resp *model.InternalLLMResponse) bool {
	_, limited := responseTokenLimit(resp)
	return limited
}

func responseTokenLimit(resp *model.InternalLLMResponse) (model.TerminationMetadata, bool) {
	if resp == nil {
		return model.TerminationMetadata{}, false
	}
	if resp.Termination.Cause == model.TerminationCauseTokenLimit {
		return resp.Termination, true
	}
	for _, choice := range resp.Choices {
		if termination := terminationForChoice(choice); termination.Cause == model.TerminationCauseTokenLimit {
			return termination, true
		}
	}
	return model.TerminationMetadata{}, false
}

// streamChunkHasVisibleContent 检查流式 chunk（Delta）是否包含可见内容。
// 用于流式空输出检测：当整个流式响应仅包含 reasoning chunks 而无可见内容时触发重试（issue #155）。
func streamChunkHasVisibleContent(resp *model.InternalLLMResponse) bool {
	if resp == nil {
		return false
	}
	for _, choice := range resp.Choices {
		if messageHasVisibleContent(choice.Delta) {
			return true
		}
	}
	return false
}

func streamChunkReasoningBytes(resp *model.InternalLLMResponse) int {
	if resp == nil {
		return 0
	}
	total := 0
	for _, choice := range resp.Choices {
		if choice.Delta != nil {
			total += len([]byte(choice.Delta.GetReasoningContent()))
		}
	}
	return total
}

func streamChunkVisibleBytes(resp *model.InternalLLMResponse) int {
	if resp == nil {
		return 0
	}
	total := 0
	for _, choice := range resp.Choices {
		if choice.Delta == nil {
			continue
		}
		if choice.Delta.Content.Content != nil && strings.TrimSpace(*choice.Delta.Content.Content) != "" {
			total += len([]byte(*choice.Delta.Content.Content))
		}
		total += len([]byte(choice.Delta.Refusal))
		for _, part := range choice.Delta.Content.MultipleContent {
			if (part.Type == "text" || part.Type == "output_text") && part.Text != nil && strings.TrimSpace(*part.Text) != "" {
				total += len([]byte(*part.Text))
			}
		}
	}
	return total
}

func streamChunkToolDeltaCount(resp *model.InternalLLMResponse) int {
	if resp == nil {
		return 0
	}
	total := 0
	for _, choice := range resp.Choices {
		if choice.Delta != nil {
			total += len(choice.Delta.ToolCalls)
		}
	}
	return total
}

// hopByHopHeaders 定义不应转发的 HTTP 头
var hopByHopHeaders = map[string]bool{
	"authorization":       true,
	"x-api-key":           true,
	"connection":          true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
	"content-length":      true,
	"host":                true,
	"accept-encoding":     true,
	"x-forwarded-for":     true,
	"x-forwarded-host":    true,
	"x-forwarded-proto":   true,
	"x-forwarded-port":    true,
	"x-real-ip":           true,
	"forwarded":           true,
	"cf-connecting-ip":    true,
	"true-client-ip":      true,
	"x-client-ip":         true,
	"x-cluster-client-ip": true,
	"cookie":              true,
}

type relayRequest struct {
	c                    *gin.Context
	clientCtx            context.Context
	operationCtx         context.Context
	inAdapter            model.Inbound
	internalRequest      *model.InternalLLMRequest
	metrics              *RelayMetrics
	apiKeyID             int
	requestModel         string
	groupEndpointType    string
	group                *dbmodel.Group // 新增：用于读取分组级推理缓冲策略
	iter                 *balancer.Iterator
	streamSession        *relayStreamSession
	hedgeAttempted       bool
	hedgeRemaining       int
	backgroundReplayUsed *atomic.Bool

	// firstVisibleDeadline is request-wide state shared by serial retries,
	// hedge lanes, and protocol fallback. It contains a mutex, so it must remain
	// a pointer and never be shallow-copied into a speculative attempt.
	firstVisibleDeadline *firstVisibleDeadlineState
}

// relayAttempt 尝试级上下文
type relayAttempt struct {
	*relayRequest // 嵌入请求级上下文

	outAdapter                    model.Outbound
	adapterType                   outbound.OutboundType
	channel                       *dbmodel.Channel
	usedKey                       dbmodel.ChannelKey
	endpointScope                 string
	firstTokenTimeOutSec          int
	firstVisibleCandidateDeadline time.Time
	firstVisibleParent            context.Context
	attemptTimeOutSec             int
	tryIndex                      int
	tryTotal                      int
	logAttemptNumber              int
	protocolFallbackRemaining     bool
	hedgeVisibleChunk             bool
	hedgeWinnerIsBackup           bool
	streamChunkReasoningBytes     int
	streamChunkStructural         bool
	streamChunkControl            bool
	streamImageCallResult         bool
	outboundBudget                outboundBudgetSnapshot
	outboundURL                   *url.URL
	reasoningFallbackURL          *url.URL
	reasoningFallbackFromAttempt  int
	taskState                     *catietasks.State
	backgroundReplayEnabled       bool
	backgroundReplayGetBody       func() (io.ReadCloser, error)
	backgroundQueueText           string
	backgroundQueuePrefix         bool
	streamChunkReplayEligible     bool
	networkObserver               *dbmodel.RelayNetworkObserver
	diagnosticHedgeLane           string

	// streamFinishReason is retained for legacy log messages. Canonical policy
	// decisions use streamTermination instead.
	streamFinishReason string

	// streamSawTerminalEvent distinguishes a clean transport EOF from a stream
	// that actually emitted a provider-level terminal marker.
	streamSawTerminalEvent bool

	// streamOutputCommitted is set as soon as a payload enters the replay
	// session or is written downstream. Gin's Writer only observes the latter,
	// so this closes the retry hole for disconnected replay-session owners.
	streamOutputCommitted bool

	// streamSawExplicitTerminalEvent records a stream-wide terminal marker such
	// as [DONE], an Anthropic message_stop event, or a response-level terminal
	// status. Per-choice finish reasons are tracked separately because a
	// multi-choice stream may finish one choice while another remains incomplete.
	streamSawExplicitTerminalEvent bool

	// streamObservedChoiceIndexes and streamFinishedChoiceIndexes protect
	// multi-choice streams from being accepted as complete when only one choice
	// provided a finish reason before the upstream closed.
	streamObservedChoiceIndexes map[int]struct{}
	streamFinishedChoiceIndexes map[int]struct{}
	chatPendingFinishChoices    map[int]model.Choice

	// streamTermination records the most recent terminal cause decoded from the
	// upstream stream. It is internal-only and never serialized to clients.
	streamTermination           model.TerminationMetadata
	streamStickyProviderRefusal bool
	streamStickyTokenLimit      bool
	streamOutputTextPresent     *bool
	streamAnswerText            string
	streamAnswerBypass          bool
	inlineReasoningStates       map[int]*inlineReasoningState
	inlineReasoningExtracted    bool
}

func (ra *relayAttempt) markStreamOutputCommitted() {
	if ra != nil {
		ra.streamOutputCommitted = true
	}
}

func (ra *relayAttempt) observeOutputText(present bool) {
	if ra == nil {
		return
	}
	if present {
		ra.streamOutputTextPresent = &present
		return
	}
	if ra.streamOutputTextPresent == nil && ra.streamSawExplicitTerminalEvent {
		ra.streamOutputTextPresent = &present
	}
}

func (ra *relayAttempt) streamOutputWasCommitted() bool {
	if ra == nil {
		return false
	}
	return ra.streamOutputCommitted || relaySemanticWritten(ra.c)
}

// adapterEndpointProtocol 把本次尝试实际使用的 adapter 映射成 base URL 协议绑定
// 用的协议名（与 model.UpstreamProtocol 同词汇）。
//
// 多协议渠道可以给不同协议绑定不同地址；这里返回的是「这次真的要打哪个协议」，
// 而不是渠道声明的优先级，所以回退到第二个 adapter 时地址也会跟着换。
// 返回空串表示没有协议绑定可用（透传/嵌入/未知 adapter），此时地址选择回落到
// 默认的最低延迟条目，与改动前一致。
func (ra *relayAttempt) adapterEndpointProtocol() string {
	if ra == nil {
		return ""
	}
	if (ra.adapterType == outbound.OutboundTypeRaw || ra.adapterType == outbound.OutboundTypePassthrough) && ra.relayRequest != nil {
		return dbmodel.ProtocolForRequest(ra.internalRequest)
	}
	if ra.adapterType == outbound.OutboundTypeGemini {
		return "gemini"
	}
	if ra.adapterType == outbound.OutboundTypeMimo {
		return "chat"
	}
	return outbound.EndpointProtocolForAdapter(ra.adapterType)
}

func providerTerminalFailureError(termination model.TerminationMetadata) error {
	// Cause 编码进 error 链（terminalFailureError），让 attempt() 能用
	// errors.As 取出 Cause，对确定性失败跳过自定义重试白名单。
	// 文案与旧实现逐字一致，保持 errors.Is(errProviderTerminalFailure) 兼容。
	return &terminalFailureError{termination: termination}
}

// attemptResult 封装单次尝试的结果
type attemptResult struct {
	Success       bool          // 是否成功
	Written       bool          // 流式响应是否已开始写入（不可重试）
	Err           error         // 失败时的错误
	Decision      RetryDecision // 重试决策（新增）
	EndpointScope string        // 产生此结果的连接 endpoint；空值表示旧渠道路径
}

// RetryScope 重试范围，明确四种行为边界
type RetryScope int

const (
	ScopeNone            RetryScope = iota // 不重试，请求结束（成功或直接失败）
	ScopeSameChannel                       // 同候选换 Key 重试
	ScopeNextChannel                       // 换下一个候选重试
	ScopeAbortAll                          // 停止所有重试（已写入流式响应）
	ScopeChannelCapacity                   // 渠道并发满（竞态兜底），换下一个候选重试；非渠道故障
)

func (s RetryScope) String() string {
	switch s {
	case ScopeNone:
		return "none"
	case ScopeSameChannel:
		return "same_channel"
	case ScopeNextChannel:
		return "next_channel"
	case ScopeAbortAll:
		return "abort_all"
	case ScopeChannelCapacity:
		return "channel_capacity"
	default:
		return "unknown"
	}
}

// RetryDecision 重试决策，包含决策范围、原因和状态码
type RetryDecision struct {
	Scope          RetryScope     // 决策范围
	Reason         string         // 决策原因（日志用）
	Code           int            // HTTP 状态码（0 表示非 HTTP 错误）
	IsError        bool           // 是否是错误（非成功）
	RateLimitScope RateLimitScope // 429 的影响范围；其它状态码为 Unknown
	RetryAfter     time.Duration  // 上游 Retry-After 建议等待时间
	UpstreamError  *dbmodel.RelayUpstreamError

	// SkipFailureAccounting 标记本次失败不是渠道故障（客户端主动停止、内容拦截等），
	// 因此不计入熔断器连续失败与 Auto 策略失败率窗口。
	// 契约由 attempt() 声明（见 relay.go 的 client disconnected 分支），
	// 由 executeRelay / media 循环的熔断守卫（shouldRecordChannelFailure）执行。
	// 零值 false 保持全部现存构造点语义不变。
	SkipFailureAccounting bool
}

// RateLimitScope distinguishes a credential-local 429 from an exhausted
// channel/account pool. Keeping this metadata separate from RetryScope lets a
// 429 remain same-channel retryable without forcing every 429 through the
// ordinary circuit breaker.
type RateLimitScope int

const (
	RateLimitScopeUnknown RateLimitScope = iota
	RateLimitScopeKey
	RateLimitScopeChannel
)

// String 返回决策的描述字符串，用于日志
func (d RetryDecision) String() string {
	if d.Reason == "" {
		return d.Scope.String()
	}
	return fmt.Sprintf("%s (%s)", d.Scope.String(), d.Reason)
}

// shouldRecordChannelFailure 报告本次失败是否应计入渠道级熔断器与 Auto 策略统计。
// SkipFailureAccounting 标记的失败（客户端断连、内容拦截）不是渠道故障。
//
// 这是 attempt() 与 executeRelay 之间「谁负责记熔断」契约的唯一执行点：
// attempt() 通过 RetryDecision.SkipFailureAccounting 声明语义，本函数负责执行，
// 避免契约跨函数边界漂移（见 issue：客户端断连误熔断健康渠道）。
func shouldRecordChannelFailure(decision RetryDecision) bool {
	return !decision.SkipFailureAccounting &&
		(decision.Scope == ScopeNextChannel || decision.Scope == ScopeAbortAll)
}

// markClientCancelIfGone 在客户端已断开时把 decision 标记为「不计入渠道故障」。
//
// clientCtx carries the actual HTTP connection, including when explicit replay
// has detached the operation from that connection.
// err 为 nil 时不做任何处理：成功路径不该被打上失败豁免标记。
func markClientCancelIfGone(decision *RetryDecision, clientCtx context.Context, err error) {
	if decision == nil || err == nil || clientCtx == nil {
		return
	}
	if clientCtx.Err() == nil {
		return
	}
	// 客户端已停止：熔断器与 Auto 策略统计都不该把它当渠道故障。
	// Scope 保持不变——ScopeAbortAll 仍然正确地终止重试（继续写客户端已无意义）。
	decision.SkipFailureAccounting = true
}

// isSSEDoneMarker 报告一条 SSE data 字段是否为流终止标记 [DONE]。
// 上游与适配器的写法不完全统一（有的带首尾空白），这里统一 TrimSpace 后比较。
func isSSEDoneMarker(data string) bool {
	return strings.TrimSpace(data) == "[DONE]"
}

// ClassifyRelayError 根据状态码和错误类型返回重试决策
// 这是错误分类驱动的核心函数，明确区分：
//   - 直接失败（400 类客户端错误）
//   - 换 Key 重试（401/403/429、网络错误）
//   - 换候选重试（404、5xx、超时、上游业务错误）
//   - 停止所有重试（流式响应已部分写出且本次尝试发生错误）
//
// 参数：
//   - statusCode: HTTP 状态码（0 表示非 HTTP 错误）
//   - err: 错误对象（nil 表示成功）
//   - written: 是否已开始向客户端写出响应；仅表示后续不能安全重试，不等同于失败
//
// 返回：RetryDecision 决策结果
func ClassifyRelayError(statusCode int, err error, written bool) (decision RetryDecision) {
	defer func() { decision.UpstreamError = upstreamErrorEvidence(err) }()
	if termination, ok := terminalCauseFromError(err); ok && termination.UpstreamStreamError &&
		model.IsAnthropicEnforcedSpendLimit(termination.ProviderCode, termination.ProviderDetails) {
		return RetryDecision{
			Scope:                 ScopeNone,
			Reason:                "Anthropic enforced spend limit",
			Code:                  statusCode,
			IsError:               true,
			SkipFailureAccounting: true,
		}
	}
	// 成功：无需重试。流式成功完成即使已经写出响应，也不应视为失败。
	if err == nil && statusCode >= 200 && statusCode < 300 {
		return RetryDecision{
			Scope:   ScopeNone,
			Reason:  "success",
			Code:    statusCode,
			IsError: false,
		}
	}
	if errors.Is(err, catietasks.ErrNoRetry) {
		return RetryDecision{Scope: ScopeNone, Reason: "Catie task cannot be resubmitted", Code: statusCode, IsError: true, SkipFailureAccounting: true}
	}

	if errors.Is(err, errFirstVisibleCandidateTimeout) {
		scope := ScopeNextChannel
		if written {
			scope = ScopeAbortAll
		}
		return RetryDecision{
			Scope: scope, Reason: "candidate first-visible output timeout", Code: statusCode,
			IsError: true, SkipFailureAccounting: true,
		}
	}
	if errors.Is(err, errFirstVisibleOutputTimeout) {
		return RetryDecision{
			Scope: ScopeAbortAll, Reason: "request-wide first-visible recovery deadline expired", Code: statusCode,
			IsError: true, SkipFailureAccounting: true,
		}
	}
	// 流式响应已部分写出且本次尝试发生错误：停止所有重试，避免再次写回客户端。
	if written {
		return RetryDecision{
			Scope:   ScopeAbortAll,
			Reason:  "stream response already written before failure",
			Code:    statusCode,
			IsError: true,
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		decision = classifyNonHTTPError(err)
		decision.SkipFailureAccounting = true
		return decision
	}
	if errors.Is(err, errRecoveryProbeUnavailable) {
		return RetryDecision{Scope: ScopeChannelCapacity, Reason: err.Error(), IsError: true, SkipFailureAccounting: true}
	}
	if decision, ok := classifyStructuredUpstreamError(statusCode, err); ok {
		return decision
	}

	// A clean EOF with no provider terminal marker is a proxy/upstream stream
	// failure. Before any downstream bytes are written it is safe to rotate the
	// credential once, then let the normal route loop try another channel.
	if errors.Is(err, errMissingStreamTerminal) {
		return RetryDecision{
			Scope:   ScopeSameChannel,
			Reason:  "upstream stream ended without terminal event",
			Code:    statusCode,
			IsError: true,
		}
	}

	// HTTP 错误：根据状态码分类
	if statusCode > 0 {
		// 自定义可重试码（Sub2API 风格）：命中则强制进入换 Key/换渠道重试，
		// 覆盖默认分类。已在上游被 written 中止的不受影响（该分支已提前返回）。
		// 注意：确定性失败由调用方在 ClassifyRelayError 之前排除，这里只做
		// 纯状态码查表，保持函数可单测、无外部依赖。
		if getCustomRetryableCodes()[statusCode] {
			return RetryDecision{
				Scope:   ScopeSameChannel,
				Reason:  fmt.Sprintf("custom retryable status code %d", statusCode),
				Code:    statusCode,
				IsError: true,
			}
		}
		return classifyHTTPError(statusCode, err)
	}

	// 非 HTTP 错误（网络错误、超时等）
	return classifyNonHTTPError(err)
}

// classifyHTTPError 根据 HTTP 状态码返回重试决策
func classifyHTTPError(statusCode int, err error) RetryDecision {
	switch {
	// 400 Bad Request: 客户端错误，换 channel 也无效
	case statusCode == 400:
		return RetryDecision{
			Scope:   ScopeNone,
			Reason:  "bad request, client error",
			Code:    statusCode,
			IsError: true,
		}

	// 401 Unauthorized: Key 无效，换 key 可能解决
	case statusCode == 401:
		return RetryDecision{
			Scope:   ScopeSameChannel,
			Reason:  "unauthorized, key invalid",
			Code:    statusCode,
			IsError: true,
		}

	// 403 Forbidden: Key 权限问题，换 key
	case statusCode == 403:
		return RetryDecision{
			Scope:   ScopeSameChannel,
			Reason:  "forbidden, key permission issue",
			Code:    statusCode,
			IsError: true,
		}

	// 404 Not Found: 模型/资源不存在，可能其他 channel 有
	case statusCode == 404:
		return RetryDecision{
			Scope:   ScopeNextChannel,
			Reason:  "not found, try next channel",
			Code:    statusCode,
			IsError: true,
		}

	// 429 Rate Limited: 该 key 被限，换 key（cooldown 机制也会生效）
	case statusCode == 429:
		rateLimitScope := RateLimitScopeKey
		reason := "rate limited, try another key"
		if isChannelWideRateLimitError(err) {
			rateLimitScope = RateLimitScopeChannel
			reason = "rate limited, channel capacity exhausted"
		}
		return RetryDecision{
			Scope:          ScopeSameChannel,
			Reason:         reason,
			Code:           statusCode,
			IsError:        true,
			RateLimitScope: rateLimitScope,
			RetryAfter:     retryAfterFromError(err),
		}

	// 500 Internal Server Error: 上游服务问题，换候选
	case statusCode == 500:
		return RetryDecision{
			Scope:   ScopeNextChannel,
			Reason:  "internal server error",
			Code:    statusCode,
			IsError: true,
		}

	// 502 Bad Gateway / 503 Service Unavailable / 504 Gateway Timeout: 上游网关问题，换候选
	case statusCode == 502 || statusCode == 503 || statusCode == 504:
		return RetryDecision{
			Scope:   ScopeNextChannel,
			Reason:  fmt.Sprintf("gateway error %d", statusCode),
			Code:    statusCode,
			IsError: true,
		}

	// 其他 2xx 状态码但有错误（如 transformer 错误）：换候选
	case statusCode >= 200 && statusCode < 300 && err != nil:
		return RetryDecision{
			Scope:   ScopeNextChannel,
			Reason:  "transformer error on success response",
			Code:    statusCode,
			IsError: true,
		}

	// 其他状态码：保守策略，换候选
	default:
		return RetryDecision{
			Scope:   ScopeNextChannel,
			Reason:  fmt.Sprintf("unexpected status code %d", statusCode),
			Code:    statusCode,
			IsError: true,
		}
	}
}

// classifyNonHTTPError 根据非 HTTP 错误类型返回重试决策
func classifyNonHTTPError(err error) RetryDecision {
	if err == nil {
		// 无错误但状态码无效，保守处理
		return RetryDecision{
			Scope:   ScopeNextChannel,
			Reason:  "unknown error",
			Code:    0,
			IsError: true,
		}
	}

	// 超时错误：上游响应慢，换候选
	if isTimeoutError(err) {
		return RetryDecision{
			Scope:   ScopeNextChannel,
			Reason:  "timeout",
			Code:    0,
			IsError: true,
		}
	}

	// 网络连接错误：连接失败。同渠道所有 Key 指向同一 host，换 Key 无意义，直接换渠道。
	if isNetworkError(err) {
		return RetryDecision{
			Scope:   ScopeNextChannel,
			Reason:  "network error",
			Code:    0,
			IsError: true,
		}
	}

	// 其他错误：保守策略，换候选
	return RetryDecision{
		Scope:   ScopeNextChannel,
		Reason:  err.Error(),
		Code:    0,
		IsError: true,
	}
}

// isTimeoutError 判断是否为超时错误
func isTimeoutError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	// 常见超时错误字符串匹配
	errStr := err.Error()
	return strings.Contains(errStr, "timeout") ||
		strings.Contains(errStr, "deadline exceeded") ||
		strings.Contains(errStr, "context deadline exceeded") ||
		strings.Contains(errStr, "first token timeout")
}

// isNetworkError 判断是否为网络连接错误
func isNetworkError(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) {
		// 超时错误已在 isTimeoutError 中处理，这里排除
		if netErr.Timeout() {
			return false
		}
		return true
	}
	// 常见网络错误字符串匹配
	errStr := err.Error()
	return strings.Contains(errStr, "connection refused") ||
		strings.Contains(errStr, "connection reset") ||
		strings.Contains(errStr, "network is unreachable") ||
		strings.Contains(errStr, "no such host") ||
		strings.Contains(errStr, "DNS") ||
		strings.Contains(errStr, "failed to send request")
}
