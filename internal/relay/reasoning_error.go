package relay

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

// Match explicit diagnostics about reasoning options, not generic "not supported"
// or an echoed request which happens to contain a reasoning field. Patterns
// are compiled once and evaluated only on failed upstream HTTP responses.
var reasoningCompatibilityPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\breasoning_effort\b\s+is\s+(?:not enabled|not supported)\s+(?:for|with)\s+this model`),
	regexp.MustCompile(`(?i)\bthinking level\b.{0,64}\bis not supported for this model\b`),
	regexp.MustCompile(`(?i)^thinking level is unsupported:\s*THINKING_LEVEL_(?:EXTRA_HIGH|XHIGH)$`),
	regexp.MustCompile(`(?is)\bunexpected reasoning effort\b.{0,96}\bsupported (?:types|values|levels)\b`),
	regexp.MustCompile(`(?i)\b(?:unsupported (?:parameter|value)|unrecognized request argument supplied):\s*["']?reasoning_effort\b`),
	// Pydantic errors are returned as either JSON or Python dict strings by
	// private gateways. Tie the validation message to this exact body field.
	regexp.MustCompile(`(?i)["']loc["']\s*:\s*[\[(]\s*["']body["']\s*,\s*["']reasoning_effort["']\s*[\])]\s*,\s*["']msg["']\s*:\s*["'](?:input should be|extra inputs are not permitted)`),
}

var geminiXHighRejectionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^thinking level (?:EXTRA_HIGH|XHIGH) is not supported for this model\. Please retry with other thinking level\.$`),
	regexp.MustCompile(`(?i)^thinking level is unsupported:\s*THINKING_LEVEL_(?:EXTRA_HIGH|XHIGH)$`),
}

// A same-target downgrade is authorized only by a complete HTTP parameter
// rejection of the level actually emitted by this converted request.
func (ra *relayAttempt) canRetryGeminiThinkingHigh(result attemptResult) bool {
	if result.Success || result.Written || result.Decision.Scope != ScopeNextChannel || ra.streamOutputWasCommitted() ||
		ra.reasoningFallbackFromAttempt != 0 || ra.taskState != nil ||
		ra.backgroundReplayEnabled || ra.outboundBudget.ReasoningFromBudget ||
		!strings.Contains(strings.ToLower(ra.internalRequest.Model), "gemini") {
		return false
	}
	switch ra.adapterType {
	case outbound.OutboundTypeOpenAIChat, outbound.OutboundTypeOpenAIResponse, outbound.OutboundTypeGemini:
	default:
		return false
	}
	level := strings.ToLower(ra.outboundBudget.ReasoningEffort)
	if level != "xhigh" && level != "extra_high" {
		return false
	}
	plan, err := ra.channel.ConnectionPlanFor(ra.adapterType)
	if err != nil || (plan.Endpoint != nil && plan.Endpoint.EffectiveTransport() != dbmodel.EndpointTransportDirect) {
		return false
	}
	var upstream *upstreamHTTPError
	if !errors.As(result.Err, &upstream) ||
		(upstream.statusCode != http.StatusBadRequest && upstream.statusCode != http.StatusUnprocessableEntity) {
		return false
	}
	fields, valid := upstreamErrorFields(upstream)
	if !valid {
		return false
	}
	message := strings.TrimSpace(fields.message)
	for _, pattern := range geminiXHighRejectionPatterns {
		if pattern.MatchString(message) {
			return true
		}
	}
	return false
}

func isReasoningCompatibilityError(upstreamText string) bool {
	message := upstreamText
	if start := strings.IndexByte(upstreamText, '{'); start >= 0 {
		var envelope struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(upstreamText[start:]), &envelope) == nil {
			if envelope.Error != nil {
				message = envelope.Error.Message
			} else if envelope.Message != "" {
				message = envelope.Message
			}
		}
	}
	for _, pattern := range reasoningCompatibilityPatterns {
		if pattern.MatchString(message) {
			return true
		}
	}
	return false
}
