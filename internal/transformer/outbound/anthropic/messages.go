package anthropic

import (
	"bytes"
	"context"
	"fmt"
	"github.com/lingyuins/octopus/internal/transformer"
	"net/http"
	"net/url"
	"strings"

	"github.com/samber/lo"

	anthropicModel "github.com/lingyuins/octopus/internal/transformer/inbound/anthropic"
	"github.com/lingyuins/octopus/internal/transformer/model"
	crossThinking "github.com/lingyuins/octopus/internal/transformer/thinking"
	"github.com/lingyuins/octopus/internal/utils/log"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

type MessageOutbound struct {
	// Stream state tracking
	streamID    string
	streamModel string
	streamUsage *model.Usage
	toolIndex   int
	toolCalls   map[int]*model.ToolCall
	initialized bool
}

func (o *MessageOutbound) TransformRequest(ctx context.Context, request *model.InternalLLMRequest, baseUrl, key string) (*http.Request, error) {
	if request == nil {
		return nil, fmt.Errorf("request is nil")
	}
	if err := model.ValidateReasoningEffort(request.ReasoningEffort); err != nil {
		return nil, err
	}

	// Convert to Anthropic request format
	anthropicReq := convertToAnthropicRequest(request)
	applyAutomaticCaching(ctx, request, anthropicReq)

	body, err := transformer.Marshal(anthropicReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal anthropic request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	// For streaming requests, Anthropic returns Server-Sent Events.
	if request.Stream != nil && *request.Stream {
		req.Header.Set("Accept", "text/event-stream")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	req.Header.Set("Anthropic-Version", "2023-06-01")
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}

	// Parse and set URL
	parsedUrl, err := url.Parse(strings.TrimSuffix(baseUrl, "/"))
	if err != nil {
		return nil, fmt.Errorf("failed to parse base url: %w", err)
	}

	parsedUrl.Path = parsedUrl.Path + "/messages"
	// Pass through the original query parameters exactly as-is
	if request.Query != nil {
		parsedUrl.RawQuery = request.Query.Encode()
	}
	req.URL = parsedUrl

	return req, nil
}

func (o *MessageOutbound) TransformResponse(ctx context.Context, response *http.Response) (*model.InternalLLMResponse, error) {
	if response == nil {
		return nil, fmt.Errorf("response is nil")
	}

	body, err := transformer.ReadResponseBody(response)
	if err != nil {
		return nil, err
	}

	if len(body) == 0 {
		return nil, fmt.Errorf("response body is empty")
	}

	// Check for error response
	if response.StatusCode >= 400 {
		var errResp anthropicModel.AnthropicError
		if err := transformer.Unmarshal(body, &errResp); err == nil && errResp.Error.Message != "" {
			return nil, &model.ResponseError{
				StatusCode: response.StatusCode,
				Detail: model.ErrorDetail{
					Message: errResp.Error.Message,
					Type:    errResp.Error.Type,
				},
			}
		}
		return nil, fmt.Errorf("HTTP error %d: %s", response.StatusCode, string(body))
	}

	var anthropicResp anthropicModel.Message
	if err := transformer.Unmarshal(body, &anthropicResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal anthropic response: %w", err)
	}

	// Convert to internal response
	return convertToLLMResponse(&anthropicResp), nil
}

func (o *MessageOutbound) TransformStream(ctx context.Context, eventData []byte) (*model.InternalLLMResponse, error) {
	if len(eventData) == 0 {
		return nil, nil
	}

	// Handle [DONE] marker
	if bytes.HasPrefix(eventData, []byte("[DONE]")) {
		return &model.InternalLLMResponse{
			Object:           "[DONE]",
			SawTerminalEvent: true,
		}, nil
	}

	// Initialize state if needed
	if !o.initialized {
		o.toolCalls = make(map[int]*model.ToolCall)
		o.toolIndex = -1
		o.initialized = true
	}

	// Parse the streaming event
	var streamEvent anthropicModel.StreamEvent
	if err := transformer.Unmarshal(eventData, &streamEvent); err != nil {
		return nil, fmt.Errorf("failed to unmarshal stream event: %w", err)
	}

	resp := &model.InternalLLMResponse{
		ID:      o.streamID,
		Model:   o.streamModel,
		Object:  "chat.completion.chunk",
		Created: 0,
	}

	switch streamEvent.Type {
	case "message_start":
		if streamEvent.Message != nil {
			o.streamID = streamEvent.Message.ID
			o.streamModel = streamEvent.Message.Model
			resp.ID = o.streamID
			resp.Model = o.streamModel

			if streamEvent.Message.Usage != nil &&
				(streamEvent.Message.Usage.InputTokens > 0 ||
					streamEvent.Message.Usage.OutputTokens > 0 ||
					streamEvent.Message.Usage.CacheReadInputTokens > 0 ||
					streamEvent.Message.Usage.CacheCreationInputTokens > 0) {
				o.streamUsage = convertAnthropicUsage(streamEvent.Message.Usage)
				resp.Usage = o.streamUsage
			}
		}

		resp.Choices = []model.Choice{
			{
				Index: 0,
				Delta: &model.Message{
					Role: "assistant",
				},
			},
		}

	case "content_block_start":
		if streamEvent.ContentBlock != nil {
			switch streamEvent.ContentBlock.Type {
			case "tool_use":
				o.toolIndex++
				toolCall := model.ToolCall{
					Index: o.toolIndex,
					ID:    streamEvent.ContentBlock.ID,
					Type:  "function",
					Function: model.FunctionCall{
						Name:      lo.FromPtr(streamEvent.ContentBlock.Name),
						Arguments: "",
					},
				}
				o.toolCalls[o.toolIndex] = &toolCall

				resp.Choices = []model.Choice{
					{
						Index: 0,
						Delta: &model.Message{
							Role:      "assistant",
							ToolCalls: []model.ToolCall{toolCall},
						},
					},
				}
			case "text", "thinking":
				// These are handled in content_block_delta
				return nil, nil
			default:
				return nil, nil
			}
		}

	case "content_block_delta":
		if streamEvent.Delta != nil && streamEvent.Delta.Type != nil {
			choice := model.Choice{
				Index: 0,
				Delta: &model.Message{
					Role: "assistant",
				},
			}

			switch *streamEvent.Delta.Type {
			case "text_delta":
				if streamEvent.Delta.Text != nil {
					choice.Delta.Content = model.MessageContent{
						Content: streamEvent.Delta.Text,
					}
				}
			case "input_json_delta":
				if streamEvent.Delta.PartialJSON != nil && o.toolIndex >= 0 {
					choice.Delta.ToolCalls = []model.ToolCall{
						{
							Index: o.toolIndex,
							ID:    o.toolCalls[o.toolIndex].ID,
							Type:  "function",
							Function: model.FunctionCall{
								Arguments: *streamEvent.Delta.PartialJSON,
							},
						},
					}
				}
			case "thinking_delta":
				if streamEvent.Delta.Thinking != nil {
					choice.Delta.ReasoningContent = streamEvent.Delta.Thinking
				}
			case "signature_delta":
				if streamEvent.Delta.Signature != nil {
					choice.Delta.ReasoningSignature = streamEvent.Delta.Signature
				}
			default:
				return nil, nil
			}

			resp.Choices = []model.Choice{choice}
		}

	case "message_delta":
		// message_delta 只承载 stop_reason / usage，不是 Anthropic 的消息终态；
		// 只有随后的 message_stop 才是。提前置 SawTerminalEvent 会把
		// 「message_delta 之后上游被截断、message_stop 未到达」误判为正常完成。

		if streamEvent.Usage != nil {
			usage := convertAnthropicUsage(streamEvent.Usage)
			if o.streamUsage != nil {
				// message_start 通常只有 input/cache；message_delta 补 output。
				if usage.PromptTokens == 0 && o.streamUsage.PromptTokens > 0 {
					usage.PromptTokens = o.streamUsage.PromptTokens
				}
				if usage.PromptTokensDetails == nil && o.streamUsage.PromptTokensDetails != nil {
					usage.PromptTokensDetails = o.streamUsage.PromptTokensDetails
				}
				if usage.CacheCreationInputTokens == 0 && o.streamUsage.CacheCreationInputTokens > 0 {
					usage.CacheCreationInputTokens = o.streamUsage.CacheCreationInputTokens
				}
				usage.AnthropicUsage = true
			}
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
			if usage.PromptTokensDetails != nil {
				usage.TotalTokens += usage.PromptTokensDetails.CachedTokens
			}
			usage.TotalTokens += usage.CacheCreationInputTokens
			o.streamUsage = usage
			// 必须写到本 chunk：入站聚合只认 chunk.Usage；仅更新 streamUsage
			// 而等 message_stop 时，部分网关可能不发 stop 或 stop 被丢弃，导致日志 usage 全 0。
			resp.Usage = usage
		}

		if streamEvent.Delta != nil && streamEvent.Delta.StopReason != nil {
			termination := model.TerminationFromAnthropicStopReason(
				streamEvent.Delta.StopReason,
				streamEvent.Delta.StopSequence,
			)
			resp.Choices = []model.Choice{
				{
					Index:        0,
					FinishReason: convertAnthropicFinishReason(termination.Cause),
					Termination:  termination,
				},
			}
		}

	case "message_stop":
		resp.SawTerminalEvent = true
		resp.Choices = []model.Choice{}
		if o.streamUsage != nil {
			resp.Usage = o.streamUsage
		}

	case "content_block_stop", "ping":
		return nil, nil

	case "error":
		if streamEvent.Error == nil || strings.TrimSpace(streamEvent.Error.Type) == "" || strings.TrimSpace(streamEvent.Error.Message) == "" {
			return nil, fmt.Errorf("Anthropic stream error event is missing error type or message")
		}
		return &model.InternalLLMResponse{
			ID:               o.streamID,
			Model:            o.streamModel,
			Object:           "chat.completion.chunk",
			SawTerminalEvent: true,
			Termination: model.TerminationMetadata{
				Cause:               model.TerminationCauseError,
				ProviderReason:      streamEvent.Type,
				ProviderCode:        streamEvent.Error.Type,
				ProviderDetails:     streamEvent.Error.Details,
				Detail:              streamEvent.Error.Message,
				UpstreamStreamError: true,
				ProviderHTTPStatus:  anthropicStreamErrorHTTPStatus(streamEvent.Error.Type),
				NoRetry:             anthropicStreamErrorMustNotRetry(streamEvent.Error.Type, streamEvent.Error.Details),
			},
		}, nil

	default:
		return nil, nil
	}

	return resp, nil
}

func anthropicStreamErrorHTTPStatus(errorType string) int {
	switch strings.ToLower(strings.TrimSpace(errorType)) {
	case "invalid_request_error":
		return http.StatusBadRequest
	case "authentication_error":
		return http.StatusUnauthorized
	case "billing_error":
		return http.StatusPaymentRequired
	case "permission_error":
		return http.StatusForbidden
	case "not_found_error":
		return http.StatusNotFound
	case "conflict_error":
		return http.StatusConflict
	case "request_too_large":
		return http.StatusRequestEntityTooLarge
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "api_error":
		return http.StatusInternalServerError
	case "timeout_error":
		return http.StatusGatewayTimeout
	case "overloaded_error":
		return 529
	case "content_filter", "content_policy_violation", "moderation_blocked":
		return http.StatusBadRequest
	default:
		return 0
	}
}

func anthropicStreamErrorMustNotRetry(errorType string, details map[string]any) bool {
	if model.IsAnthropicEnforcedSpendLimit(errorType, details) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(errorType)) {
	case "invalid_request_error", "content_filter", "content_policy_violation", "moderation_blocked":
		return true
	default:
		return false
	}
}

// convertToAnthropicRequest converts internal LLM request to Anthropic format
func convertToAnthropicRequest(req *model.InternalLLMRequest) *anthropicModel.MessageRequest {
	resolvedMaxTokens := resolveMaxTokens(req)
	result := &anthropicModel.MessageRequest{
		Model:       req.Model,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      req.Stream,
		MaxTokens:   resolvedMaxTokens.value,
		System:      convertSystemPrompt(req),
	}
	result.CacheControl = clientTopLevelCacheControl(req)
	req.RecordOutboundMaxTokensProvenance(resolvedMaxTokens.value, resolvedMaxTokens.source, false)
	req.RecordOutboundMaxTokensField("max_tokens")

	if req.Metadata != nil && req.Metadata["user_id"] != "" {
		result.Metadata = &anthropicModel.AnthropicMetadata{UserID: req.Metadata["user_id"]}
	}

	// Convert messages
	result.Messages = convertMessages(req)

	// Convert tools
	if len(req.Tools) > 0 {
		result.Tools = convertTools(req.Tools)
	}
	result.ToolChoice = convertToolChoice(req.ToolChoice)
	if result.ToolChoice != nil && req.ParallelToolCalls != nil {
		disable := !*req.ParallelToolCalls
		result.ToolChoice.DisableParallelToolUse = &disable
	}

	// Convert stop sequences
	if req.Stop != nil {
		result.StopSequences = convertStopSequences(req.Stop)
	}

	// Convert thinking/reasoning
	// 优先级：
	// 1) 客户端显式 budget_tokens（ReasoningBudget）→ 保留 enabled+budget，兼容老请求
	// 2) 有 reasoning effort（含 AdaptiveThinking / OpenAI reasoning_effort）→
	//    与 Claude Code 一致：adaptive + output_config.effort 原样透传，不再猜 budget
	if req.ReasoningBudget != nil && *req.ReasoningBudget == crossThinking.BudgetNone {
		// 显式 0/-1 是「关闭思考 / 动态分配」，但 Anthropic 的 enabled thinking
		// 又要求 1024 ≤ budget < max_tokens，无法如实表达；原样钳制会把
		// 「关闭」变成 1024 的意外思考。与 convertToAnthropicRequest 对空
		// effort 的既有处理一致：省略 thinking 字段，让上游用默认行为。
		// （模型名后缀 `(none)` 走的就是这条路径。）
	} else if req.ReasoningBudget != nil && *req.ReasoningBudget > crossThinking.BudgetNone {
		// 手动 thinking 必须满足 budget_tokens ∈ [1024, max_tokens)，
		// 违反约束的组合在上游是 400；出站前按 new-api 口径钳制（v2.9.1 fix-p1）。
		budgetTokens := getThinkingBudget(req.ReasoningEffort, req.ReasoningBudget)
		if budgetTokens != nil {
			clampedBudget, clampedMaxTokens, adjusted := clampThinkingBudget(*budgetTokens, result.MaxTokens)
			if adjusted {
				log.Warnf(
					"anthropic thinking budget clamped: model=%s budget_tokens %d -> %d, max_tokens %d -> %d",
					req.Model, *budgetTokens, clampedBudget, result.MaxTokens, clampedMaxTokens,
				)
				result.MaxTokens = clampedMaxTokens
				budgetTokens = &clampedBudget
				req.RecordOutboundMaxTokensProvenance(result.MaxTokens, outboundMaxTokensSource(req), true)
			}
		}
		result.Thinking = &anthropicModel.Thinking{
			Type:         anthropicModel.ThinkingTypeEnabled,
			BudgetTokens: budgetTokens,
		}
	} else if req.AdaptiveThinking || strings.TrimSpace(req.ReasoningEffort) != "" {
		result.Thinking = &anthropicModel.Thinking{
			Type: anthropicModel.ThinkingTypeAdaptive,
		}
		effort := strings.TrimSpace(req.ReasoningEffort)
		if crossThinking.NormalizeEffort(effort) == "auto" {
			effort = ""
		}
		if effort != "" {
			result.OutputConfig = &anthropicModel.OutputConfig{
				Effort: normalizeAnthropicEffort(effort),
			}
		}
	}

	if req.ResponseFormat != nil && req.ResponseFormat.Type == "json_schema" && req.ResponseFormat.JSONSchema != nil {
		if result.OutputConfig == nil {
			result.OutputConfig = &anthropicModel.OutputConfig{}
		}
		result.OutputConfig.Format = &anthropicModel.OutputFormat{Type: "json_schema", Schema: req.ResponseFormat.JSONSchema.Schema}
	}

	return result
}

func convertToolChoice(choice *model.ToolChoice) *anthropicModel.ToolChoice {
	if choice == nil {
		return nil
	}
	if choice.NamedToolChoice != nil {
		name := choice.NamedToolChoice.Function.Name
		return &anthropicModel.ToolChoice{Type: "tool", Name: &name}
	}
	if choice.ToolChoice != nil {
		mode := *choice.ToolChoice
		if mode == "required" {
			mode = "any"
		}
		if mode == "auto" || mode == "any" || mode == "none" {
			return &anthropicModel.ToolChoice{Type: mode}
		}
	}
	return nil
}

// normalizeAnthropicEffort maps a cross-protocol effort keyword onto the set
// Claude's adaptive output_config.effort accepts (max / xhigh / high / medium /
// low). OpenAI-compatible clients can send "minimal", which is not an Anthropic
// tier and would be rejected upstream with a 400; it collapses to the lowest
// available tier, matching CLIProxyAPI's MapToClaudeEffort (minimal → low).
// The rest of the enum is passed through untouched so xhigh/max still survive.
//
// "none" is deliberately not handled here: callers that need to disable
// thinking go through ReasoningBudget=0 instead of the adaptive branch.
func normalizeAnthropicEffort(effort string) string {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	switch normalized {
	case crossThinking.EffortMinimal:
		return crossThinking.EffortLow
	case "auto":
		return ""
	default:
		return normalized
	}
}

// resolveMaxTokens returns the effective limit plus the source recorded before
// transformation. Param override already records client/override provenance;
// this fallback keeps direct Anthropic requests observable and labels the
// long-standing default truthfully.
type resolvedOutboundMaxTokens struct {
	value  int64
	source string
}

func resolveMaxTokens(req *model.InternalLLMRequest) resolvedOutboundMaxTokens {
	source := ""
	var maxtoken int64 = 1
	switch {
	case req.MaxTokens != nil:
		maxtoken = *req.MaxTokens
		source = model.OutboundMaxTokensSourceClientMaxTokens
	case req.MaxCompletionTokens != nil:
		maxtoken = *req.MaxCompletionTokens
		source = model.OutboundMaxTokensSourceClientMaxCompletionTokens
	default:
		maxtoken = 8192
		source = model.OutboundMaxTokensSourceAnthropicDefault
	}
	if metadataSource := req.TransformerMetadata[model.TransformerMetadataOutboundMaxTokensSource]; metadataSource != "" {
		source = metadataSource
	}
	return resolvedOutboundMaxTokens{value: clampMinOutboundMaxTokens(maxtoken), source: source}
}

func clampMinOutboundMaxTokens(value int64) int64 {
	if value < 1 {
		return 1
	}
	return value
}

func outboundMaxTokensSource(req *model.InternalLLMRequest) string {
	if req == nil {
		return model.OutboundMaxTokensSourceAnthropicDefault
	}
	if source := strings.TrimSpace(req.TransformerMetadata[model.TransformerMetadataOutboundMaxTokensSource]); source != "" {
		return source
	}
	return model.OutboundMaxTokensSourceAnthropicDefault
}

func convertSystemPrompt(req *model.InternalLLMRequest) *anthropicModel.SystemPrompt {
	var systemMessages []model.Message
	// developer 与 system 同为系统级指令（axonhub / CLIProxyAPI 均并入 system；
	// v2.8.15 fix-p1：此前 developer 在出站被整体丢弃）。
	for _, msg := range req.Messages {
		if msg.Role == "system" || msg.Role == "developer" {
			systemMessages = append(systemMessages, msg)
		}
	}

	if len(systemMessages) == 0 {
		return nil
	}

	parts := make([]anthropicModel.SystemPromptPart, 0, len(systemMessages))
	for _, msg := range systemMessages {
		if len(msg.Content.MultipleContent) > 0 {
			start := len(parts)
			for _, part := range msg.Content.MultipleContent {
				if part.Type == "text" && part.Text != nil {
					parts = append(parts, anthropicModel.SystemPromptPart{
						Type:         "text",
						Text:         *part.Text,
						CacheControl: convertCacheControl(part.CacheControl),
					})
				}
			}
			if len(parts) > start && parts[len(parts)-1].CacheControl == nil {
				parts[len(parts)-1].CacheControl = convertCacheControl(msg.CacheControl)
			}
			continue
		}
		parts = append(parts, anthropicModel.SystemPromptPart{
			Type:         "text",
			Text:         lo.FromPtr(msg.Content.Content),
			CacheControl: convertCacheControl(msg.CacheControl),
		})
	}
	return &anthropicModel.SystemPrompt{
		MultiplePrompts: parts,
	}
}

func convertMessages(req *model.InternalLLMRequest) []anthropicModel.MessageParam {
	inputMessages := req.Messages
	if req.RawAPIFormat == model.APIFormatOpenAIResponse {
		inputMessages = normalizeResponsesToolPairing(inputMessages)
	}

	messages := make([]anthropicModel.MessageParam, 0, len(inputMessages))
	processedIndexes := make(map[int]bool)

	for _, msg := range inputMessages {
		if msg.Role == "system" || msg.Role == "developer" {
			continue
		}

		converted := convertSingleMessage(msg, inputMessages, processedIndexes)
		for _, convertedMsg := range converted {
			// Anthropic API 要求消息角色必须交替出现（user/assistant/user/assistant）。
			// 当 OpenAI 格式的多个连续 tool 消息被各自转换为独立的 user 消息时，
			// 会产生连续的同角色消息，需要合并以避免 "Improperly formed request" 错误。
			if n := len(messages); n > 0 && messages[n-1].Role == convertedMsg.Role {
				last := &messages[n-1]
				last.Content = anthropicModel.MessageContent{
					MultipleContent: append(contentToBlocks(last.Content), contentToBlocks(convertedMsg.Content)...),
				}
			} else {
				messages = append(messages, convertedMsg)
			}
		}
	}

	return messages
}
// contentToBlocks 将 MessageContent 统一展开为 MessageContentBlock 切片。
func contentToBlocks(c anthropicModel.MessageContent) []anthropicModel.MessageContentBlock {
	if len(c.MultipleContent) > 0 {
		// 返回副本，避免后续 append 污染原 slice
		return append([]anthropicModel.MessageContentBlock(nil), c.MultipleContent...)
	}
	if c.Content != nil && *c.Content != "" {
		return []anthropicModel.MessageContentBlock{{Type: "text", Text: c.Content}}
	}
	return nil
}

func convertSingleMessage(msg model.Message, allMessages []model.Message, processedIndexes map[int]bool) []anthropicModel.MessageParam {
	switch msg.Role {
	case "tool":
		return convertToolMessage(msg, allMessages, processedIndexes)
	case "user":
		if msg.MessageIndex != nil && processedIndexes[*msg.MessageIndex] {
			return nil
		}
		return convertUserMessage(msg)
	case "assistant":
		return convertAssistantMessage(msg)
	default:
		return nil
	}
}

func convertToolMessage(msg model.Message, allMessages []model.Message, processedIndexes map[int]bool) []anthropicModel.MessageParam {
	if msg.MessageIndex == nil {
		return []anthropicModel.MessageParam{{
			Role: "user",
			Content: anthropicModel.MessageContent{
				MultipleContent: []anthropicModel.MessageContentBlock{convertToolResultBlock(msg)},
			},
		}}
	}

	if processedIndexes[*msg.MessageIndex] {
		return nil
	}

	var toolMsgs []model.Message
	for _, m := range allMessages {
		if m.Role == "tool" && m.MessageIndex != nil && *m.MessageIndex == *msg.MessageIndex {
			toolMsgs = append(toolMsgs, m)
		}
	}

	if len(toolMsgs) == 0 {
		return nil
	}

	contentBlocks := make([]anthropicModel.MessageContentBlock, 0, len(toolMsgs))
	for _, tm := range toolMsgs {
		contentBlocks = append(contentBlocks, convertToolResultBlock(tm))
	}

	// Merge the associated user message content (if any) into the same Anthropic user message.
	// In Anthropic Messages, tool_result blocks live inside a user message's content array.
	// Our internal format represents tool results as separate "tool" role messages, but the
	// original Anthropic request may also include additional user content alongside tool_result.
	if userMsg := findUserMessageByIndex(allMessages, *msg.MessageIndex); userMsg != nil {
		userContent := buildMessageContent(*userMsg)
		contentBlocks = append(contentBlocks, contentToBlocks(userContent)...)
	}

	processedIndexes[*msg.MessageIndex] = true

	return []anthropicModel.MessageParam{{
		Role:    "user",
		Content: anthropicModel.MessageContent{MultipleContent: contentBlocks},
	}}
}

func findUserMessageByIndex(allMessages []model.Message, messageIndex int) *model.Message {
	for i := range allMessages {
		m := &allMessages[i]
		if m.Role == "user" && m.MessageIndex != nil && *m.MessageIndex == messageIndex {
			return m
		}
	}
	return nil
}

func convertToolResultBlock(msg model.Message) anthropicModel.MessageContentBlock {
	block := anthropicModel.MessageContentBlock{
		Type:         "tool_result",
		ToolUseID:    msg.ToolCallID,
		CacheControl: convertCacheControl(msg.CacheControl),
		IsError:      msg.ToolCallIsError,
	}

	if msg.Content.Content != nil {
		block.Content = &anthropicModel.MessageContent{
			Content: msg.Content.Content,
		}
	} else if len(msg.Content.MultipleContent) > 0 {
		blocks := make([]anthropicModel.MessageContentBlock, 0, len(msg.Content.MultipleContent))
		for _, part := range msg.Content.MultipleContent {
			if part.Type == "text" && part.Text != nil {
				blocks = append(blocks, anthropicModel.MessageContentBlock{
					Type:         "text",
					Text:         part.Text,
					CacheControl: convertCacheControl(part.CacheControl),
				})
			} else if part.Type == "image_url" {
				// v2.8.14：工具结果内的图片转回 Anthropic image 块（base64/URL），
				// 此前只保留 text 部件会把图片静默丢弃。
				if imageBlock := convertImageURLToBlock(part); imageBlock != nil {
					blocks = append(blocks, *imageBlock)
				}
			}
		}
		block.Content = &anthropicModel.MessageContent{
			MultipleContent: blocks,
		}
	}

	return block
}

func convertUserMessage(msg model.Message) []anthropicModel.MessageParam {
	content := buildMessageContent(msg)
	return []anthropicModel.MessageParam{{Role: "user", Content: content}}
}

func convertAssistantMessage(msg model.Message) []anthropicModel.MessageParam {
	if len(msg.ToolCalls) > 0 {
		return convertAssistantWithToolCalls(msg)
	}

	content := buildMessageContent(msg)
	return []anthropicModel.MessageParam{{Role: "assistant", Content: content}}
}

func convertAssistantWithToolCalls(msg model.Message) []anthropicModel.MessageParam {
	var blocks []anthropicModel.MessageContentBlock

	// Add thinking block if present
	if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
		blocks = append(blocks, anthropicModel.MessageContentBlock{
			Type:      "thinking",
			Thinking:  msg.ReasoningContent,
			Signature: ensureThinkingSignature(msg.ReasoningSignature),
		})
	}

	// Add text content if present
	if msg.Content.Content != nil && *msg.Content.Content != "" {
		blocks = append(blocks, anthropicModel.MessageContentBlock{
			Type:         "text",
			Text:         msg.Content.Content,
			CacheControl: convertCacheControl(msg.CacheControl),
		})
	} else if len(msg.Content.MultipleContent) > 0 {
		for _, part := range msg.Content.MultipleContent {
			if part.Type == "text" && part.Text != nil {
				blocks = append(blocks, anthropicModel.MessageContentBlock{
					Type:         "text",
					Text:         part.Text,
					CacheControl: convertCacheControl(part.CacheControl),
				})
			}
		}
	}

	// Add tool calls
	for _, toolCall := range msg.ToolCalls {
		input := transformer.RawMessage("{}")
		if toolCall.Function.Arguments != "" {
			if transformer.Valid([]byte(toolCall.Function.Arguments)) {
				input = transformer.RawMessage(toolCall.Function.Arguments)
			}
		}
		blocks = append(blocks, anthropicModel.MessageContentBlock{
			Type:         "tool_use",
			ID:           toolCall.ID,
			Name:         &toolCall.Function.Name,
			Input:        input,
			CacheControl: convertCacheControl(toolCall.CacheControl),
		})
	}

	if len(blocks) == 0 {
		return nil
	}
	preserveMessageCacheControl(blocks, msg.CacheControl)

	return []anthropicModel.MessageParam{{
		Role:    "assistant",
		Content: anthropicModel.MessageContent{MultipleContent: blocks},
	}}
}

func buildMessageContent(msg model.Message) anthropicModel.MessageContent {
	// Thinking-only 回合（无可见文本、无多块）：只回吐 thinking 块。
	// 若落入下方空内容分支会序列化为 `{}`，strict Anthropic 上游直接 400
	// （v2.9.2 fix-p2 B：anthropic 入站不再丢弃 reasoning-only 回合）。
	if msg.Content.Content == nil && len(msg.Content.MultipleContent) == 0 && hasThinkingContent(msg) {
		return anthropicModel.MessageContent{MultipleContent: []anthropicModel.MessageContentBlock{{
			Type:      "thinking",
			Thinking:  msg.ReasoningContent,
			Signature: ensureThinkingSignature(msg.ReasoningSignature),
		}}}
	}

	// Handle simple string content
	if msg.Content.Content != nil {
		if msg.CacheControl != nil || hasThinkingContent(msg) {
			return buildMultipleContentWithThinking(msg)
		}
		return anthropicModel.MessageContent{Content: msg.Content.Content}
	}

	// Handle multiple content parts
	if len(msg.Content.MultipleContent) > 0 {
		return convertMultiplePartContent(msg)
	}

	return anthropicModel.MessageContent{}
}

func hasThinkingContent(msg model.Message) bool {
	return msg.ReasoningContent != nil && *msg.ReasoningContent != ""
}

// ensureThinkingSignature 保证 thinking 块序列化时始终带 signature 键：
// 无真实签名时输出空串而非省略键。sub2api 审计 + axonhub 对拍：严格客户端
// （如 Grok Build）会因缺 signature 键报 missing field signature（v2.8.15 fix-p1）。
func ensureThinkingSignature(sig *string) *string {
	if sig != nil && *sig != "" {
		return sig
	}
	empty := ""
	return &empty
}

func buildMultipleContentWithThinking(msg model.Message) anthropicModel.MessageContent {
	var blocks []anthropicModel.MessageContentBlock

	if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
		blocks = append(blocks, anthropicModel.MessageContentBlock{
			Type:      "thinking",
			Thinking:  msg.ReasoningContent,
			Signature: ensureThinkingSignature(msg.ReasoningSignature),
		})
	}

	blocks = append(blocks, anthropicModel.MessageContentBlock{
		Type:         "text",
		Text:         msg.Content.Content,
		CacheControl: convertCacheControl(msg.CacheControl),
	})

	return anthropicModel.MessageContent{MultipleContent: blocks}
}

func convertMultiplePartContent(msg model.Message) anthropicModel.MessageContent {
	blocks := make([]anthropicModel.MessageContentBlock, 0, len(msg.Content.MultipleContent))

	for _, part := range msg.Content.MultipleContent {
		switch part.Type {
		case "text":
			if part.Text != nil {
				blocks = append(blocks, anthropicModel.MessageContentBlock{
					Type:         "text",
					Text:         part.Text,
					CacheControl: convertCacheControl(part.CacheControl),
				})
			}
		case "image_url":
			if part.ImageURL != nil && part.ImageURL.URL != "" {
				block := convertImageURLToBlock(part)
				if block != nil {
					blocks = append(blocks, *block)
				}
			}
		}
	}

	// Add tool calls if present
	for _, toolCall := range msg.ToolCalls {
		input := transformer.RawMessage("{}")
		if toolCall.Function.Arguments != "" {
			if transformer.Valid([]byte(toolCall.Function.Arguments)) {
				input = transformer.RawMessage(toolCall.Function.Arguments)
			}
		}
		blocks = append(blocks, anthropicModel.MessageContentBlock{
			Type:         "tool_use",
			ID:           toolCall.ID,
			Name:         &toolCall.Function.Name,
			Input:        input,
			CacheControl: convertCacheControl(toolCall.CacheControl),
		})
	}

	if len(blocks) == 0 {
		return anthropicModel.MessageContent{}
	}
	preserveMessageCacheControl(blocks, msg.CacheControl)

	return anthropicModel.MessageContent{MultipleContent: blocks}
}

func convertImageURLToBlock(part model.MessageContentPart) *anthropicModel.MessageContentBlock {
	if part.ImageURL == nil || part.ImageURL.URL == "" {
		return nil
	}

	url := part.ImageURL.URL
	if parsed := xurl.ParseDataURL(url); parsed != nil {
		return &anthropicModel.MessageContentBlock{
			Type: "image",
			Source: &anthropicModel.ImageSource{
				Type:      "base64",
				MediaType: parsed.MediaType,
				Data:      parsed.Data,
			},
			CacheControl: convertCacheControl(part.CacheControl),
		}
	}

	return &anthropicModel.MessageContentBlock{
		Type: "image",
		Source: &anthropicModel.ImageSource{
			Type: "url",
			URL:  part.ImageURL.URL,
		},
		CacheControl: convertCacheControl(part.CacheControl),
	}
}

func convertTools(tools []model.Tool) []anthropicModel.Tool {
	result := make([]anthropicModel.Tool, 0, len(tools))
	for _, tool := range tools {
		if tool.Type != "function" {
			continue
		}
		result = append(result, anthropicModel.Tool{
			Name:         tool.Function.Name,
			Description:  tool.Function.Description,
			InputSchema:  tool.Function.Parameters,
			CacheControl: convertCacheControl(tool.CacheControl),
		})
	}
	return result
}

func convertStopSequences(stop *model.Stop) []string {
	if stop == nil {
		return nil
	}
	if stop.Stop != nil {
		return []string{*stop.Stop}
	}
	if len(stop.MultipleStop) > 0 {
		return stop.MultipleStop
	}
	return nil
}

func convertCacheControl(cc *model.CacheControl) *anthropicModel.CacheControl {
	if cc == nil {
		return nil
	}
	return &anthropicModel.CacheControl{
		Type: cc.Type,
		TTL:  cc.TTL,
	}
}

func getThinkingBudget(effort string, budget *int64) *int64 {
	if budget != nil {
		return budget
	}

	result := int64(crossThinking.BudgetDefault)
	if mapped, ok := crossThinking.EffortToBudget(effort); ok && mapped > 0 {
		result = mapped
	}
	return &result
}

// Response conversion functions

func convertToLLMResponse(resp *anthropicModel.Message) *model.InternalLLMResponse {
	if resp == nil {
		return &model.InternalLLMResponse{
			Object: "chat.completion",
		}
	}

	result := &model.InternalLLMResponse{
		ID:      resp.ID,
		Object:  "chat.completion",
		Model:   resp.Model,
		Created: 0,
	}

	var (
		content             model.MessageContent
		thinkingText        *string
		thinkingSignature   *string
		toolCalls           []model.ToolCall
		textParts           []string
		responseOutputOrder []model.ResponseOutputOrderEntry
	)

	for _, block := range resp.Content {
		switch block.Type {
		case "text":
			if block.Text != nil && *block.Text != "" {
				textParts = append(textParts, *block.Text)
				content.MultipleContent = append(content.MultipleContent, model.MessageContentPart{
					Type: "text",
					Text: block.Text,
				})
				responseOutputOrder = append(responseOutputOrder, model.ResponseOutputOrderEntry{
					Kind: model.ResponseOutputOrderText,
					Text: *block.Text,
				})
			}
		case "tool_use":
			if block.ID != "" && block.Name != nil {
				input := "{}"
				if len(block.Input) > 0 {
					input = string(block.Input)
				}
				toolCallIndex := len(toolCalls)
				toolCalls = append(toolCalls, model.ToolCall{
					ID:   block.ID,
					Type: "function",
					Function: model.FunctionCall{
						Name:      *block.Name,
						Arguments: input,
					},
				})
				responseOutputOrder = append(responseOutputOrder, model.ResponseOutputOrderEntry{
					Kind:          model.ResponseOutputOrderToolCall,
					ToolCallIndex: toolCallIndex,
				})
			}
		case "thinking":
			if block.Thinking != nil {
				thinkingText = block.Thinking
			}
			thinkingSignature = block.Signature
		}
	}

	// If we only have text content, use simple string format
	if len(textParts) > 0 && len(content.MultipleContent) == len(textParts) {
		allText := strings.Join(textParts, "")
		content.Content = &allText
		content.MultipleContent = nil
	}

	message := &model.Message{
		Role:               resp.Role,
		Content:            content,
		ToolCalls:          toolCalls,
		ReasoningContent:   thinkingText,
		ReasoningSignature: thinkingSignature,
	}
	if len(textParts) > 0 && len(toolCalls) > 0 {
		message.ResponseOutputOrder = responseOutputOrder
	}

	termination := model.TerminationFromAnthropicStopReason(resp.StopReason, resp.StopSequence)
	choice := model.Choice{
		Index:        0,
		Message:      message,
		FinishReason: convertAnthropicFinishReason(termination.Cause),
		Termination:  termination,
	}
	if len(toolCalls) > 0 && !choice.Termination.HasCause() {
		choice.Termination.Cause = model.TerminationCauseToolCall
		choice.FinishReason = lo.ToPtr("tool_calls")
	}

	result.Choices = []model.Choice{choice}
	result.Usage = convertAnthropicUsage(resp.Usage)

	return result
}

func convertAnthropicFinishReason(cause model.TerminationCause) *string {
	switch cause {
	case model.TerminationCauseUnspecified:
		return nil
	case model.TerminationCauseComplete, model.TerminationCauseStopSequence:
		return lo.ToPtr("stop")
	case model.TerminationCauseToolCall:
		return lo.ToPtr("tool_calls")
	case model.TerminationCauseContentFilter,
		model.TerminationCauseRecitation,
		model.TerminationCausePromptBlocked,
		model.TerminationCauseRefusal:
		return lo.ToPtr("content_filter")
	default:
		// Chat Completions cannot faithfully encode pause_turn, context
		// exhaustion, malformed tool calls, or future provider reasons. `length`
		// is the standard conservative signal for a response that is not known to
		// be complete; the exact cause remains in Termination.
		return lo.ToPtr("length")
	}
}

func convertAnthropicUsage(usage *anthropicModel.Usage) *model.Usage {
	if usage == nil {
		return nil
	}

	result := &model.Usage{
		PromptTokens:             usage.InputTokens,
		CompletionTokens:         usage.OutputTokens,
		TotalTokens:              usage.InputTokens + usage.OutputTokens + usage.CacheReadInputTokens + usage.CacheCreationInputTokens,
		CacheCreationInputTokens: usage.CacheCreationInputTokens,
		AnthropicUsage:           true,
	}

	if usage.CacheReadInputTokens > 0 {
		result.PromptTokensDetails = &model.PromptTokensDetails{
			CachedTokens: usage.CacheReadInputTokens,
		}
	}
	return result
}
