package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	tmodel "github.com/lingyuins/octopus/internal/transformer/model"
)

var (
	errBackgroundQueueNotice          = errors.New("upstream returned an Odyfree background queue notice")
	errBackgroundReplayNoRetry        = errors.New("same-endpoint background result replay failed; no further generation is allowed")
	errBackgroundReplayRepeatedNotice = errors.New("upstream repeated the background queue notice after replay")
)

const backgroundQueueNoticeMaxBytes = 1024

// Protocol metadata repeats in each delta. It must not spend the text limit
// used to recognize a short queue notice split across many complete frames.
const backgroundQueueFrameMaxBytes = 1 << 20

const backgroundQueueNoticePrefix = "✅ 请求已进入后台并发处理（并发路数："

var backgroundQueueNoticePattern = regexp.MustCompile(`^✅ 请求已进入后台并发处理（并发路数：[0-9]{1,3}），请稍后重新发送本条消息获取结果。$`)

func isOdyfreeBackgroundQueueNotice(text string) bool {
	if len(text) > backgroundQueueNoticeMaxBytes {
		return false
	}
	return backgroundQueueNoticePattern.MatchString(strings.TrimSpace(text))
}

type backgroundQueueBuffer struct {
	payloads [][]byte
	bytes    int
	text     string
	released bool
}

func (buffer *backgroundQueueBuffer) observe(text string, bypass bool, payload []byte) (bool, error) {
	if buffer == nil || buffer.released {
		return false, nil
	}
	if bypass {
		buffer.released = true
		return false, nil
	}
	candidate := buffer.text + text
	if len(candidate) > backgroundQueueNoticeMaxBytes ||
		!isOdyfreeBackgroundQueueNoticePrefix(strings.TrimSpace(candidate)) {
		buffer.released = true
		return false, nil
	}
	if buffer.bytes+len(payload) > backgroundQueueFrameMaxBytes {
		return false, fmt.Errorf("%w: upstream background queue notice exceeded frame buffer limit", errBackgroundReplayNoRetry)
	}
	buffer.text = candidate
	if len(payload) > 0 {
		buffer.payloads = append(buffer.payloads, payload)
		buffer.bytes += len(payload)
	}
	return len(buffer.payloads) > 0, nil
}

func isOdyfreeBackgroundQueueNoticePrefix(text string) bool {
	if text == "" || strings.HasPrefix(backgroundQueueNoticePrefix, text) {
		return true
	}
	if !strings.HasPrefix(text, backgroundQueueNoticePrefix) {
		return false
	}
	remaining := text[len(backgroundQueueNoticePrefix):]
	digits := 0
	for digits < len(remaining) && remaining[digits] >= '0' && remaining[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits > 3 {
		return false
	}
	return strings.HasPrefix("），请稍后重新发送本条消息获取结果。", remaining[digits:])
}

func streamChunkCanBeBackgroundNotice(response *tmodel.InternalLLMResponse) bool {
	if response == nil {
		return true
	}
	for _, choice := range response.Choices {
		message := choice.Delta
		if message == nil {
			continue
		}
		if message.Refusal != "" || len(message.ToolCalls) > 0 || len(message.Images) > 0 ||
			message.Audio != nil || len(message.Annotations) > 0 || message.ErrorMessage != "" ||
			message.GetReasoningContent() != "" || message.ReasoningSignature != nil {
			return false
		}
		for _, part := range message.Content.MultipleContent {
			if part.Type != "text" {
				return false
			}
		}
	}
	return true
}

func (ra *relayAttempt) observeBackgroundQueuePrefix(text string, bypass, eligible bool) bool {
	if ra == nil || !ra.backgroundReplayEnabled || !eligible || bypass {
		if ra != nil {
			ra.backgroundQueueText = ""
			ra.backgroundQueuePrefix = false
		}
		return false
	}
	candidate := ra.backgroundQueueText + text
	if len(candidate) > backgroundQueueNoticeMaxBytes ||
		!isOdyfreeBackgroundQueueNoticePrefix(strings.TrimSpace(candidate)) {
		ra.backgroundQueueText = ""
		ra.backgroundQueuePrefix = false
		return false
	}
	ra.backgroundQueueText = candidate
	ra.backgroundQueuePrefix = true
	return true
}

func (buffer *backgroundQueueBuffer) matches() bool {
	return buffer != nil && !buffer.released && len(buffer.payloads) > 0 && isOdyfreeBackgroundQueueNotice(buffer.text)
}

func (ra *relayAttempt) configureBackgroundReplay(plan dbmodel.ConnectionPlan, outboundRequest *http.Request) {
	ra.backgroundReplayEnabled = false
	ra.backgroundReplayGetBody = nil
	if plan.Endpoint == nil || !plan.Endpoint.BackgroundReplay ||
		plan.Endpoint.Protocol != "chat" || plan.Endpoint.EffectiveTransport() != dbmodel.EndpointTransportDirect ||
		(plan.Endpoint.ForwardMode != "" && plan.Endpoint.ForwardMode != "convert") || plan.Endpoint.Compatibility != "" {
		return
	}
	if outboundRequest == nil || outboundRequest.GetBody == nil {
		return
	}
	ra.backgroundReplayEnabled = true
	ra.backgroundReplayGetBody = outboundRequest.GetBody
}

func (ra *relayAttempt) newBackgroundReplayRequest(template *http.Request, ctx context.Context) (*http.Request, error) {
	if !ra.backgroundReplayEnabled || ra.backgroundReplayGetBody == nil || template == nil {
		return nil, errors.New("background replay is not available for this attempt")
	}
	body, err := ra.backgroundReplayGetBody()
	if err != nil {
		return nil, fmt.Errorf("reopen exact outbound request body: %w", err)
	}
	replayRequest := template.Clone(ctx)
	replayRequest.Body = body
	replayRequest.GetBody = ra.backgroundReplayGetBody
	replayRequest.ContentLength = template.ContentLength
	return replayRequest, nil
}

func (ra *relayAttempt) backgroundQueueNoticeError(text string) error {
	if ra == nil || !ra.backgroundReplayEnabled || !isOdyfreeBackgroundQueueNotice(text) {
		return nil
	}
	if ra.relayRequest == nil || ra.relayRequest.backgroundReplayUsed == nil {
		return errBackgroundReplayNoRetry
	}
	if ra.relayRequest.backgroundReplayUsed.CompareAndSwap(false, true) {
		return errBackgroundQueueNotice
	}
	return fmt.Errorf("%w: %w", errBackgroundReplayNoRetry, errBackgroundReplayRepeatedNotice)
}

func (ra *relayAttempt) backgroundReplayFailure(status int, err error) (int, error) {
	if err == nil {
		return status, nil
	}
	return status, fmt.Errorf("%w: %w", errBackgroundReplayNoRetry, err)
}

func (ra *relayAttempt) resetBackgroundReplayResponseState() {
	if ra == nil {
		return
	}
	ra.streamFinishReason = ""
	ra.streamSawTerminalEvent = false
	ra.streamOutputCommitted = false
	ra.streamSawExplicitTerminalEvent = false
	ra.streamImageCallResult = false
	ra.streamObservedChoiceIndexes = nil
	ra.streamFinishedChoiceIndexes = nil
	ra.chatPendingFinishChoices = nil
	ra.streamTermination = tmodel.TerminationMetadata{}
	ra.streamStickyProviderRefusal = false
	ra.streamStickyTokenLimit = false
	ra.streamOutputTextPresent = nil
	ra.streamAnswerText = ""
	ra.streamAnswerBypass = false
	ra.backgroundQueueText = ""
	ra.backgroundQueuePrefix = false
	ra.streamChunkReplayEligible = false
	ra.inlineReasoningStates = nil
	ra.inlineReasoningExtracted = false
	ra.streamChunkReasoningBytes = 0
	ra.streamChunkStructural = false
	ra.streamChunkControl = false
	ra.hedgeVisibleChunk = false
	if adapter, ok := ra.inAdapter.(interface{ ResetResponseState() }); ok {
		adapter.ResetResponseState()
	}
}
