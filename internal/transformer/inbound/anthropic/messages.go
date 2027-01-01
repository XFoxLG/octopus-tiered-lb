package anthropic

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lingyuins/octopus/internal/transformer"

	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/utils/log"
	"github.com/lingyuins/octopus/internal/utils/tokenizer"
	"github.com/lingyuins/octopus/internal/utils/xurl"
	"github.com/samber/lo"
)

type pendingAnthropicStreamBlock struct {
	kind      string
	text      strings.Builder
	signature strings.Builder
	tools     []*pendingAnthropicToolCall
}

type pendingAnthropicToolCall struct {
	index     int
	fragments []model.ToolCall
}

type MessagesInbound struct {
	// Stream state tracking
	hasStarted                bool
	hasTextContentStarted     bool
	hasThinkingContentStarted bool
	hasRefusalContent         bool
	hasFinished               bool
	messageStopped            bool
	messageID                 string
	modelName                 string
	contentIndex              int64
	stopReason                *string
	stopSequence              *string
	lastUsage                 *Usage
	pendingBlocks             []*pendingAnthropicStreamBlock
	pendingToolBlock          *pendingAnthropicStreamBlock
	pendingToolCalls          map[int]*pendingAnthropicToolCall
	inputToken                int64

	// Stream chunks storage for aggregation
	streamChunks []*model.InternalLLMResponse
	// storedResponse stores the non-stream response
	storedResponse *model.InternalLLMResponse
}

// ResetResponseState preserves the input estimate computed while parsing the
// request, but discards every response field from the previous attempt.
func (adapter *MessagesInbound) ResetResponseState() {
	*adapter = MessagesInbound{inputToken: adapter.inputToken}
}

func (i *MessagesInbound) TransformRequest(ctx context.Context, body []byte) (*model.InternalLLMRequest, error) {
	var anthropicReq MessageRequest
	if err := transformer.Unmarshal(body, &anthropicReq); err != nil {
		return nil, err
	}
	if anthropicReq.MaxTokens < 1 {
		anthropicReq.MaxTokens = 1
	}
	chatReq := &model.InternalLLMRequest{
		Model:               anthropicReq.Model,
		MaxTokens:           &anthropicReq.MaxTokens,
		Temperature:         anthropicReq.Temperature,
		TopP:                anthropicReq.TopP,
		Stream:              anthropicReq.Stream,
		Metadata:            map[string]string{},
		RawAPIFormat:        model.APIFormatAnthropicMessage,
		TransformerMetadata: map[string]string{},
	}
	chatReq.AnthropicCacheControl = convertToLLMCacheControl(anthropicReq.CacheControl)
	if anthropicReq.Metadata != nil {
		chatReq.Metadata["user_id"] = anthropicReq.Metadata.UserID
	}

	// Convert messages
	messages := make([]model.Message, 0, len(anthropicReq.Messages))

	// Add system message if present
	if anthropicReq.System != nil {
		if anthropicReq.System.Prompt != nil {
			// 剥离计费头 cch 动态字段，保住上游 prompt cache（v2.8.15 fix-p1）。
			systemContent := stripCchFromBillingHeader(*anthropicReq.System.Prompt)
			messages = append(messages, model.Message{
				Role: "system",
				Content: model.MessageContent{
					Content: &systemContent,
				},
			})
			i.inputToken += int64(tokenizer.CountTokens(systemContent, chatReq.Model))
		} else if len(anthropicReq.System.MultiplePrompts) > 0 {
			// Mark that system was originally in array format
			chatReq.TransformerMetadata["anthropic_system_array_format"] = "true"

			for _, prompt := range anthropicReq.System.MultiplePrompts {
				// 计费头文本块：剥离 cch 动态字段（v2.8.15 fix-p1）。
				text := stripCchFromBillingHeader(prompt.Text)
				msg := model.Message{
					Role: "system",
					Content: model.MessageContent{
						Content: &text,
					},
					CacheControl: convertToLLMCacheControl(prompt.CacheControl),
				}
				i.inputToken += int64(tokenizer.CountTokens(text, chatReq.Model))
				messages = append(messages, msg)
			}
		}
	}

	// Convert Anthropic messages to ChatCompletionMessage
	for msgIndex, msg := range anthropicReq.Messages {
		chatMsg := model.Message{
			Role: msg.Role,
		}

		var (
			hasContent    bool
			hasToolResult bool
		)

		// Convert content

		if msg.Content.Content != nil {
			chatMsg.Content = model.MessageContent{
				Content: msg.Content.Content,
			}
			hasContent = true
			i.inputToken += int64(tokenizer.CountTokens(*msg.Content.Content, chatReq.Model))
		} else if len(msg.Content.MultipleContent) > 0 {
			contentParts := make([]model.MessageContentPart, 0, len(msg.Content.MultipleContent))

			var (
				reasoningContent      string
				hasReasoningInContent bool
			)

			var reasoningSignature string

			for _, block := range msg.Content.MultipleContent {
				switch block.Type {
				case "thinking":
					// Keep thinking content in MultipleContent to preserve order
					if block.Thinking != nil && *block.Thinking != "" {
						reasoningContent = *block.Thinking
						hasReasoningInContent = true
					}

					if block.Signature != nil && *block.Signature != "" {
						reasoningSignature = *block.Signature
					}
				case "text":
					contentParts = append(contentParts, model.MessageContentPart{
						Type:         "text",
						Text:         block.Text,
						CacheControl: convertToLLMCacheControl(block.CacheControl),
					})
					i.inputToken += int64(tokenizer.CountTokens(*block.Text, chatReq.Model))
					hasContent = true
				case "image":
					if block.Source != nil {
						part := model.MessageContentPart{
							Type:         "image_url",
							CacheControl: convertToLLMCacheControl(block.CacheControl),
						}
						if block.Source.Type == "base64" {
							// Convert Anthropic image format to OpenAI format
							imageURL := fmt.Sprintf("data:%s;base64,%s", block.Source.MediaType, block.Source.Data)
							part.ImageURL = &model.ImageURL{
								URL: imageURL,
							}
						} else {
							part.ImageURL = &model.ImageURL{
								URL: block.Source.URL,
							}
						}

						contentParts = append(contentParts, part)
						hasContent = true
					}
				case "tool_result":
					hasToolResult = true
					if block.Content != nil {
						toolMsg := model.Message{
							Role:            "tool",
							MessageIndex:    lo.ToPtr(msgIndex),
							ToolCallID:      block.ToolUseID,
							CacheControl:    convertToLLMCacheControl(block.CacheControl),
							ToolCallIsError: block.IsError,
						}

						if block.Content.Content != nil {
							toolMsg.Content = model.MessageContent{
								Content: block.Content.Content,
							}
						} else if len(block.Content.MultipleContent) > 0 {
							// Handle multiple content blocks in tool_result
							toolContentParts := make([]model.MessageContentPart, 0, len(block.Content.MultipleContent))
							for _, contentBlock := range block.Content.MultipleContent {
								switch contentBlock.Type {
								case "text":
									toolContentParts = append(toolContentParts, model.MessageContentPart{
										Type:         "text",
										Text:         contentBlock.Text,
										CacheControl: convertToLLMCacheControl(contentBlock.CacheControl),
									})
									if contentBlock.Text != nil {
										i.inputToken += int64(tokenizer.CountTokens(*contentBlock.Text, chatReq.Model))
									}
								case "image":
									// v2.8.14：工具结果内的图片必须完整保留（base64 与 URL 两种
									// source，与普通 content 图片同一套归一化），此前 URL 变体被
									// 静默丢弃导致 tool content 为空。
									if contentBlock.Source != nil {
										part := model.MessageContentPart{
											Type:         "image_url",
											CacheControl: convertToLLMCacheControl(contentBlock.CacheControl),
										}
										if contentBlock.Source.Type == "base64" {
											part.ImageURL = &model.ImageURL{
												URL: fmt.Sprintf("data:%s;base64,%s", contentBlock.Source.MediaType, contentBlock.Source.Data),
											}
										} else {
											part.ImageURL = &model.ImageURL{
												URL: contentBlock.Source.URL,
											}
										}
										toolContentParts = append(toolContentParts, part)
									}
								default:
									// Preserve unknown content types as-is for forward compatibility
									if contentBlock.Text != nil {
										toolContentParts = append(toolContentParts, model.MessageContentPart{
											Type:         contentBlock.Type,
											Text:         contentBlock.Text,
											CacheControl: convertToLLMCacheControl(contentBlock.CacheControl),
										})
									}
								}
							}

							toolMsg.Content = model.MessageContent{
								MultipleContent: toolContentParts,
							}
						}

						messages = append(messages, toolMsg)
					}
				case "tool_use":
					chatMsg.ToolCalls = append(chatMsg.ToolCalls, model.ToolCall{
						ID:   block.ID,
						Type: "function",
						Function: model.FunctionCall{
							Name:      lo.FromPtr(block.Name),
							Arguments: string(block.Input),
						},
						CacheControl: convertToLLMCacheControl(block.CacheControl),
					})
					hasContent = true
				}
			}

			// Check if it's a simple text-only message (single text block)
			if len(contentParts) == 1 && contentParts[0].Type == "text" {
				// Convert single text block to simple content format for compatibility
				chatMsg.Content = model.MessageContent{
					Content: contentParts[0].Text,
				}
				// Preserve cache control at message level when simplifying
				if contentParts[0].CacheControl != nil {
					chatMsg.CacheControl = contentParts[0].CacheControl
				}

				hasContent = true
			} else if len(contentParts) > 0 {
				chatMsg.Content = model.MessageContent{
					MultipleContent: contentParts,
				}
				hasContent = true
			}

			// Assign reasoning content and signature if present
			if reasoningContent != "" && hasReasoningInContent {
				chatMsg.ReasoningContent = &reasoningContent
			}

			if reasoningSignature != "" {
				chatMsg.ReasoningSignature = &reasoningSignature
			}
		}

		if !hasContent {
			// reasoning-only 回合（仅 thinking 块、无可见文本/工具调用）：
			// 整条丢弃会让回合交替断裂成 user→user（strict OpenAI 上游可能
			// 直接拒绝），并丢失多轮 reasoning 上下文。保留为「空可见内容 +
			// reasoning」——与主裁判 axonhub / higress 口径一致：
			//   · chat 出站 generic 渠道：归一为 content:""（reasoning 不外发）；
			//   · chat 出站 DeepSeek/MiMo：仍由 standalone 合并/丢弃逻辑处理；
			//   · anthropic/gemini 出站：还原为 thinking/thought 块。
			if chatMsg.GetReasoningContent() == "" {
				continue
			}
		}

		// If this message had tool_result blocks, set MessageIndex so we can match it later
		if hasToolResult {
			chatMsg.MessageIndex = lo.ToPtr(msgIndex)
		}

		messages = append(messages, chatMsg)
	}

	chatReq.Messages = messages

	// Convert tools
	if len(anthropicReq.Tools) > 0 {
		tools := make([]model.Tool, 0, len(anthropicReq.Tools))
		for _, tool := range anthropicReq.Tools {
			llmTool := model.Tool{
				Type: "function",
				Function: model.Function{
					Name:        tool.Name,
					Description: tool.Description,
					Parameters:  tool.InputSchema,
				},
				CacheControl: convertToLLMCacheControl(tool.CacheControl),
			}
			tools = append(tools, llmTool)
			i.inputToken += int64(tokenizer.CountTokens(tool.Name, chatReq.Model))
			i.inputToken += int64(tokenizer.CountTokens(tool.Description, chatReq.Model))
			i.inputToken += int64(tokenizer.CountTokens(string(tool.InputSchema), chatReq.Model))
		}
		i.inputToken += int64(len(tools) * 3)

		chatReq.Tools = tools
	}

	if choice := anthropicReq.ToolChoice; choice != nil {
		if choice.Type == "tool" && choice.Name != nil {
			chatReq.ToolChoice = &model.ToolChoice{NamedToolChoice: &model.NamedToolChoice{Type: "function", Function: model.ToolFunction{Name: *choice.Name}}}
		} else {
			mode := choice.Type
			if mode == "any" {
				mode = "required"
			}
			if mode == "auto" || mode == "none" || mode == "required" {
				chatReq.ToolChoice = &model.ToolChoice{ToolChoice: &mode}
			}
		}
		if choice.DisableParallelToolUse != nil {
			parallel := !*choice.DisableParallelToolUse
			chatReq.ParallelToolCalls = &parallel
		}
	}
	if cfg := anthropicReq.OutputConfig; cfg != nil && cfg.Format != nil && cfg.Format.Type == "json_schema" {
		chatReq.ResponseFormat = &model.ResponseFormat{Type: "json_schema", JSONSchema: &model.ResponseFormatJSONSchema{Name: "response_schema", Schema: cfg.Format.Schema}}
	}

	// Convert stop sequences
	if len(anthropicReq.StopSequences) > 0 {
		if len(anthropicReq.StopSequences) == 1 {
			chatReq.Stop = &model.Stop{
				Stop: &anthropicReq.StopSequences[0],
			}
		} else {
			chatReq.Stop = &model.Stop{
				MultipleStop: anthropicReq.StopSequences,
			}
		}
	}

	// Convert thinking configuration to reasoning effort and preserve budget
	if anthropicReq.Thinking != nil {
		// Any thinking object — enabled, adaptive, or explicitly disabled —
		// counts as an expressed reasoning intent. The disabled case leaves
		// every reasoning field zero-valued, so this flag is the only way the
		// relay can tell "client chose no thinking" from "client said nothing".
		chatReq.ReasoningExplicit = true
		switch anthropicReq.Thinking.Type {
		case ThinkingTypeEnabled:
			if anthropicReq.Thinking.BudgetTokens != nil {
				chatReq.ReasoningEffort = thinkingBudgetToReasoningEffort(*anthropicReq.Thinking.BudgetTokens)
				chatReq.ReasoningBudget = anthropicReq.Thinking.BudgetTokens
			} else {
				log.Warnf("thinking type is 'enabled' but budget_tokens is nil, thinking will be ignored")
			}
		case ThinkingTypeAdaptive:
			if anthropicReq.OutputConfig != nil {
				chatReq.ReasoningEffort = anthropicReq.OutputConfig.Effort
			}
			chatReq.AdaptiveThinking = true
		case ThinkingTypeDisabled:
			// Explicitly disabled, nothing to do
		default:
			log.Warnf("unknown thinking type: %s", anthropicReq.Thinking.Type)
		}
	}
	return chatReq, nil
}

func (i *MessagesInbound) TransformResponse(ctx context.Context, response *model.InternalLLMResponse) ([]byte, error) {
	// Store the response for later retrieval
	i.storedResponse = response

	resp := &Message{
		ID:    response.ID,
		Type:  "message",
		Role:  "assistant",
		Model: response.Model,
		// Anthropic requires content to be an array even when a prompt-level
		// safety block prevented the provider from producing any candidate.
		Content: []MessageContentBlock{},
	}

	// Convert choices to content blocks
	if len(response.Choices) > 0 {
		choice := response.Choices[0]

		var message *model.Message

		if choice.Message != nil {
			message = choice.Message
		} else if choice.Delta != nil {
			message = choice.Delta
		}

		if message != nil {
			var contentBlocks []MessageContentBlock

			// Handle reasoning content (thinking) first if present
			if message.ReasoningContent != nil && *message.ReasoningContent != "" {
				thinkingBlock := MessageContentBlock{
					Type:     "thinking",
					Thinking: message.ReasoningContent,
				}
				if message.ReasoningSignature != nil && *message.ReasoningSignature != "" {
					thinkingBlock.Signature = message.ReasoningSignature
				} else {
					thinkingBlock.Signature = lo.ToPtr("ANTHROPIC_MAGIC_STRING_TRIGGER_REDACTED_THINKING_46C9A13E193C177646C7398A98432ECCCE4C1253D5E2D82641AC0E52CC2876CB")
				}

				contentBlocks = append(contentBlocks, thinkingBlock)
			}

			// Handle regular content
			if message.Content.Content != nil && *message.Content.Content != "" {
				contentBlocks = append(contentBlocks, MessageContentBlock{
					Type: "text",
					Text: message.Content.Content,
				})
			} else if len(message.Content.MultipleContent) > 0 {
				for _, part := range message.Content.MultipleContent {
					switch part.Type {
					case "text":
						if part.Text != nil {
							contentBlocks = append(contentBlocks, MessageContentBlock{
								Type: "text",
								Text: part.Text,
							})
						}
					case "image_url":
						if part.ImageURL != nil && part.ImageURL.URL != "" {
							// Convert OpenAI image format to Anthropic format
							url := part.ImageURL.URL
							if parsed := xurl.ParseDataURL(url); parsed != nil {
								contentBlocks = append(contentBlocks, MessageContentBlock{
									Type: "image",
									Source: &ImageSource{
										Type:      "base64",
										MediaType: parsed.MediaType,
										Data:      parsed.Data,
									},
								})
							} else {
								contentBlocks = append(contentBlocks, MessageContentBlock{
									Type: "image",
									Source: &ImageSource{
										Type: "url",
										URL:  part.ImageURL.URL,
									},
								})
							}
						}
					}
				}
			}

			if message.Refusal != "" {
				contentBlocks = append(contentBlocks, MessageContentBlock{
					Type: "text",
					Text: lo.ToPtr(message.Refusal),
				})
			}

			// Handle tool calls
			if len(message.ToolCalls) > 0 {
				for _, toolCall := range message.ToolCalls {
					var input transformer.RawMessage
					if toolCall.Function.Arguments != "" {
						// Attempt to use the provided arguments; repair if invalid, fallback to {}
						if transformer.Valid([]byte(toolCall.Function.Arguments)) {
							input = transformer.RawMessage(toolCall.Function.Arguments)
						} else {
							input = transformer.RawMessage("{}")
						}
					} else {
						input = transformer.RawMessage("{}")
					}

					contentBlocks = append(contentBlocks, MessageContentBlock{
						Type:  "tool_use",
						ID:    toolCall.ID,
						Name:  &toolCall.Function.Name,
						Input: input,
					})
				}
			}

			resp.Content = contentBlocks
		}

		termination := choice.Termination
		if message != nil && message.Refusal != "" && refusalSupersedesCompletion(termination, choice.FinishReason) {
			termination.Cause = model.TerminationCauseRefusal
		}
		if stopReason, stopSequence, hasTermination := resolveAnthropicStopReason(termination, choice.FinishReason); hasTermination {
			resp.StopReason = &stopReason
			resp.StopSequence = stopSequence
		}
	}

	if resp.StopReason == nil && response.Termination.HasCause() {
		if stopReason, stopSequence, hasTermination := resolveAnthropicStopReason(response.Termination, nil); hasTermination {
			resp.StopReason = &stopReason
			resp.StopSequence = stopSequence
		}
	}

	// Convert usage
	if response.Usage != nil {
		usage := &Usage{
			InputTokens:  response.Usage.PromptTokens,
			OutputTokens: response.Usage.CompletionTokens,
		}
		if response.Usage.PromptTokensDetails != nil {
			usage.CacheReadInputTokens = response.Usage.PromptTokensDetails.CachedTokens
			usage.InputTokens -= usage.CacheReadInputTokens
		}
		resp.Usage = usage
	}

	return transformer.Marshal(resp)
}

func (i *MessagesInbound) TransformStream(ctx context.Context, stream *model.InternalLLMResponse) ([]byte, error) {
	// Final usage can arrive after Chat's finish-reason chunk, so emit the
	// Anthropic terminal events only when the relay reaches the stream end.
	if stream.Object == "[DONE]" {
		return i.finishStream()
	}

	// Store the chunk for aggregation
	i.streamChunks = append(i.streamChunks, stream)
	if stream.Usage != nil {
		i.lastUsage = i.convertUsage(stream.Usage)
	}
	if termination, providerFailure := streamProviderFailure(stream); providerFailure {
		return transformAnthropicStreamProviderFailure(termination)
	}

	var events [][]byte

	// Initialize message ID and model from first chunk
	if i.messageID == "" && stream.ID != "" {
		i.messageID = stream.ID
	}
	if i.modelName == "" && stream.Model != "" {
		i.modelName = stream.Model
	}

	// Generate message_start event if this is the first chunk
	if !i.hasStarted {
		i.hasStarted = true

		usage := &Usage{
			InputTokens:  i.inputToken,
			OutputTokens: 1,
		}
		if i.lastUsage != nil {
			usage = i.lastUsage
		}

		startEvent := StreamEvent{
			Type: "message_start",
			Message: &StreamMessage{
				ID:      i.messageID,
				Type:    "message",
				Role:    "assistant",
				Model:   i.modelName,
				Content: []MessageContentBlock{},
				Usage:   usage,
			},
		}

		data, err := transformer.Marshal(startEvent)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal message_start event: %w", err)
		}
		events = append(events, formatSSEEvent("message_start", data))
	}

	if len(i.pendingBlocks) > 0 {
		return i.transformPendingStream(stream)
	}

	// Process the current chunk
	if len(stream.Choices) > 0 {
		choice := stream.Choices[0]

		// Handle reasoning content (thinking) delta
		if choice.Delta != nil && choice.Delta.ReasoningContent != nil && *choice.Delta.ReasoningContent != "" {

			// Generate content_block_start if this is the first thinking content
			if !i.hasThinkingContentStarted {
				i.hasThinkingContentStarted = true

				startEvent := StreamEvent{
					Type:  "content_block_start",
					Index: &i.contentIndex,
					ContentBlock: &MessageContentBlock{
						Type:      "thinking",
						Thinking:  lo.ToPtr(""),
						Signature: lo.ToPtr(""),
					},
				}
				data, err := transformer.Marshal(startEvent)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal content_block_start event: %w", err)
				}
				events = append(events, formatSSEEvent("content_block_start", data))
			}

			// Generate content_block_delta for thinking
			deltaEvent := StreamEvent{
				Type:  "content_block_delta",
				Index: &i.contentIndex,
				Delta: &StreamDelta{
					Type:     lo.ToPtr("thinking_delta"),
					Thinking: choice.Delta.ReasoningContent,
				},
			}
			data, err := transformer.Marshal(deltaEvent)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal content_block_delta event: %w", err)
			}
			events = append(events, formatSSEEvent("content_block_delta", data))
		}

		// Add signature delta if signature is available
		if choice.Delta != nil && choice.Delta.ReasoningSignature != nil && *choice.Delta.ReasoningSignature != "" {
			sigEvent := StreamEvent{
				Type:  "content_block_delta",
				Index: &i.contentIndex,
				Delta: &StreamDelta{
					Type:      lo.ToPtr("signature_delta"),
					Signature: choice.Delta.ReasoningSignature,
				},
			}
			data, err := transformer.Marshal(sigEvent)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal signature_delta event: %w", err)
			}
			events = append(events, formatSSEEvent("content_block_delta", data))
		}

		// Handle content delta
		if choice.Delta != nil && choice.Delta.Content.Content != nil && *choice.Delta.Content.Content != "" {
			// If the thinking content has started before the text content, we need to stop it
			if i.hasThinkingContentStarted {
				i.hasThinkingContentStarted = false

				stopEvent := StreamEvent{
					Type:  "content_block_stop",
					Index: &i.contentIndex,
				}
				data, err := transformer.Marshal(stopEvent)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal content_block_stop event: %w", err)
				}
				events = append(events, formatSSEEvent("content_block_stop", data))

				i.contentIndex++
			}

			// Generate content_block_start if this is the first content
			if !i.hasTextContentStarted {
				i.hasTextContentStarted = true

				startEvent := StreamEvent{
					Type:  "content_block_start",
					Index: &i.contentIndex,
					ContentBlock: &MessageContentBlock{
						Type: "text",
						Text: lo.ToPtr(""),
					},
				}
				data, err := transformer.Marshal(startEvent)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal content_block_start event: %w", err)
				}
				events = append(events, formatSSEEvent("content_block_start", data))
			}

			// Generate content_block_delta
			deltaEvent := StreamEvent{
				Type:  "content_block_delta",
				Index: &i.contentIndex,
				Delta: &StreamDelta{
					Type: lo.ToPtr("text_delta"),
					Text: choice.Delta.Content.Content,
				},
			}
			data, err := transformer.Marshal(deltaEvent)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal content_block_delta event: %w", err)
			}
			events = append(events, formatSSEEvent("content_block_delta", data))
		}

		if choice.Delta != nil && choice.Delta.Refusal != "" {
			i.hasRefusalContent = true

			if i.hasThinkingContentStarted {
				i.hasThinkingContentStarted = false

				stopEvent := StreamEvent{
					Type:  "content_block_stop",
					Index: &i.contentIndex,
				}
				data, err := transformer.Marshal(stopEvent)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal refusal thinking content_block_stop event: %w", err)
				}
				events = append(events, formatSSEEvent("content_block_stop", data))

				i.contentIndex++
			}

			if !i.hasTextContentStarted {
				i.hasTextContentStarted = true

				startEvent := StreamEvent{
					Type:  "content_block_start",
					Index: &i.contentIndex,
					ContentBlock: &MessageContentBlock{
						Type: "text",
						Text: lo.ToPtr(""),
					},
				}
				data, err := transformer.Marshal(startEvent)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal refusal content_block_start event: %w", err)
				}
				events = append(events, formatSSEEvent("content_block_start", data))
			}

			refusal := choice.Delta.Refusal
			deltaEvent := StreamEvent{
				Type:  "content_block_delta",
				Index: &i.contentIndex,
				Delta: &StreamDelta{
					Type: lo.ToPtr("text_delta"),
					Text: &refusal,
				},
			}
			data, err := transformer.Marshal(deltaEvent)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal refusal content_block_delta event: %w", err)
			}
			events = append(events, formatSSEEvent("content_block_delta", data))
		}

		// Handle tool calls. Anthropic content blocks must stay sequential, so
		// buffer tool inputs until the upstream tool_calls terminal is known.
		if choice.Delta != nil && len(choice.Delta.ToolCalls) > 0 {
			if i.hasThinkingContentStarted {
				i.hasThinkingContentStarted = false
				stopEvent := StreamEvent{Type: "content_block_stop", Index: &i.contentIndex}
				data, err := transformer.Marshal(stopEvent)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal content_block_stop event: %w", err)
				}
				events = append(events, formatSSEEvent("content_block_stop", data))
				i.contentIndex++
			}
			if i.hasTextContentStarted {
				i.hasTextContentStarted = false
				stopEvent := StreamEvent{Type: "content_block_stop", Index: &i.contentIndex}
				data, err := transformer.Marshal(stopEvent)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal content_block_stop event: %w", err)
				}
				events = append(events, formatSSEEvent("content_block_stop", data))
				i.contentIndex++
			}

			for _, deltaToolCall := range choice.Delta.ToolCalls {
				i.bufferToolCallDelta(deltaToolCall)
			}
		}
		// Handle finish reason. Internal termination metadata takes precedence
		// over the OpenAI-shaped fallback so native Anthropic clients retain
		// pause_turn, refusal, stop_sequence, and context-window semantics.
		if (choice.FinishReason != nil || choice.Termination.HasCause()) && !i.hasFinished {
			termination := choice.Termination
			if i.hasRefusalContent && refusalSupersedesCompletion(termination, choice.FinishReason) {
				termination.Cause = model.TerminationCauseRefusal
			}
			i.setStreamTermination(termination, choice.FinishReason)

			// Only emit content_block_stop if a content block is currently open
			if i.hasTextContentStarted || i.hasThinkingContentStarted {
				stopEvent := StreamEvent{
					Type:  "content_block_stop",
					Index: &i.contentIndex,
				}
				data, err := transformer.Marshal(stopEvent)
				if err != nil {
					return nil, fmt.Errorf("failed to marshal content_block_stop event: %w", err)
				}
				events = append(events, formatSSEEvent("content_block_stop", data))
			}

		}
	}

	// Gemini can report a prompt-level safety block without producing a choice.
	// It is still a terminal response and must not leave an Anthropic client
	// waiting indefinitely for message_delta/message_stop.
	if !i.hasFinished && stream.Termination.HasCause() {
		termination := stream.Termination
		if i.hasRefusalContent && refusalSupersedesCompletion(termination, nil) {
			termination.Cause = model.TerminationCauseRefusal
		}
		i.setStreamTermination(termination, nil)
	}
	if i.hasFinished && len(i.pendingBlocks) > 0 {
		pendingEvents, err := i.flushPendingStreamBlocks()
		if err != nil {
			return nil, err
		}
		events = append(events, pendingEvents...)
	}

	// Chat usage-only tail chunks arrive after finish_reason. Keep the terminal
	// events pending until [DONE] so message_delta carries the final usage.

	if len(events) == 0 {
		return nil, nil
	}

	return joinSSEEvents(events), nil
}

func (i *MessagesInbound) bufferToolCallDelta(delta model.ToolCall) {
	if i.pendingToolCalls == nil {
		i.pendingToolCalls = make(map[int]*pendingAnthropicToolCall)
	}

	toolCall := i.pendingToolCalls[delta.Index]
	if toolCall == nil {
		toolCall = &pendingAnthropicToolCall{index: delta.Index}
		i.pendingToolCalls[delta.Index] = toolCall
		if i.pendingToolBlock == nil {
			i.pendingToolBlock = &pendingAnthropicStreamBlock{kind: "tools"}
			i.pendingBlocks = append(i.pendingBlocks, i.pendingToolBlock)
		}
		i.pendingToolBlock.tools = append(i.pendingToolBlock.tools, toolCall)
	}
	toolCall.fragments = append(toolCall.fragments, delta)
}

func (i *MessagesInbound) bufferPendingText(kind, text string) {
	if last := len(i.pendingBlocks) - 1; last >= 0 && i.pendingBlocks[last].kind == kind {
		i.pendingBlocks[last].text.WriteString(text)
		return
	}

	block := &pendingAnthropicStreamBlock{kind: kind}
	block.text.WriteString(text)
	i.pendingBlocks = append(i.pendingBlocks, block)
}

func (i *MessagesInbound) bufferPendingThinkingSignature(signature string) {
	var block *pendingAnthropicStreamBlock
	if last := len(i.pendingBlocks) - 1; last >= 0 && i.pendingBlocks[last].kind == "thinking" {
		block = i.pendingBlocks[last]
	} else {
		block = &pendingAnthropicStreamBlock{kind: "thinking"}
		i.pendingBlocks = append(i.pendingBlocks, block)
	}
	block.signature.WriteString(signature)
}

func (i *MessagesInbound) transformPendingStream(stream *model.InternalLLMResponse) ([]byte, error) {
	var events [][]byte
	var finishReason *string
	var termination model.TerminationMetadata

	if len(stream.Choices) > 0 {
		choice := stream.Choices[0]
		if choice.Delta != nil {
			delta := choice.Delta
			if delta.ReasoningContent != nil && *delta.ReasoningContent != "" {
				i.bufferPendingText("thinking", *delta.ReasoningContent)
			}
			if delta.ReasoningSignature != nil && *delta.ReasoningSignature != "" {
				i.bufferPendingThinkingSignature(*delta.ReasoningSignature)
			}
			if delta.Content.Content != nil && *delta.Content.Content != "" {
				i.bufferPendingText("text", *delta.Content.Content)
			}
			if delta.Refusal != "" {
				i.hasRefusalContent = true
				i.bufferPendingText("text", delta.Refusal)
			}
			for _, toolCall := range delta.ToolCalls {
				i.bufferToolCallDelta(toolCall)
			}
		}
		finishReason = choice.FinishReason
		termination = choice.Termination
	}

	if !i.hasFinished && (finishReason != nil || termination.HasCause()) {
		if i.hasRefusalContent && refusalSupersedesCompletion(termination, finishReason) {
			termination.Cause = model.TerminationCauseRefusal
		}
		i.setStreamTermination(termination, finishReason)
	}
	if !i.hasFinished && stream.Termination.HasCause() {
		termination = stream.Termination
		if i.hasRefusalContent && refusalSupersedesCompletion(termination, nil) {
			termination.Cause = model.TerminationCauseRefusal
		}
		i.setStreamTermination(termination, nil)
	}

	if i.hasFinished {
		pendingEvents, err := i.flushPendingStreamBlocks()
		if err != nil {
			return nil, err
		}
		events = append(events, pendingEvents...)
	}
	return joinSSEEvents(events), nil
}

func (i *MessagesInbound) flushPendingStreamBlocks() ([][]byte, error) {
	events := make([][]byte, 0, len(i.pendingBlocks)*3)
	appendEvent := func(event StreamEvent) error {
		data, err := transformer.Marshal(event)
		if err != nil {
			return fmt.Errorf("failed to marshal pending %s event: %w", event.Type, err)
		}
		events = append(events, formatSSEEvent(event.Type, data))
		return nil
	}

	for _, block := range i.pendingBlocks {
		index := i.contentIndex
		switch block.kind {
		case "thinking":
			if err := appendEvent(StreamEvent{
				Type:  "content_block_start",
				Index: &index,
				ContentBlock: &MessageContentBlock{
					Type:      "thinking",
					Thinking:  lo.ToPtr(""),
					Signature: lo.ToPtr(""),
				},
			}); err != nil {
				return nil, err
			}
			if block.text.Len() > 0 || block.signature.Len() > 0 {
				thinking := block.text.String()
				if err := appendEvent(StreamEvent{
					Type:  "content_block_delta",
					Index: &index,
					Delta: &StreamDelta{Type: lo.ToPtr("thinking_delta"), Thinking: &thinking},
				}); err != nil {
					return nil, err
				}
			}
			if block.signature.Len() > 0 {
				signature := block.signature.String()
				if err := appendEvent(StreamEvent{
					Type:  "content_block_delta",
					Index: &index,
					Delta: &StreamDelta{Type: lo.ToPtr("signature_delta"), Signature: &signature},
				}); err != nil {
					return nil, err
				}
			}
		case "text":
			if err := appendEvent(StreamEvent{
				Type:  "content_block_start",
				Index: &index,
				ContentBlock: &MessageContentBlock{
					Type: "text",
					Text: lo.ToPtr(""),
				},
			}); err != nil {
				return nil, err
			}
			text := block.text.String()
			if err := appendEvent(StreamEvent{
				Type:  "content_block_delta",
				Index: &index,
				Delta: &StreamDelta{Type: lo.ToPtr("text_delta"), Text: &text},
			}); err != nil {
				return nil, err
			}
		case "tools":
			sort.Slice(block.tools, func(left, right int) bool {
				return block.tools[left].index < block.tools[right].index
			})
			for _, toolCall := range block.tools {
				var id string
				var nameBuilder, argumentsBuilder strings.Builder
				for _, fragment := range toolCall.fragments {
					if fragment.ID != "" {
						id = fragment.ID
					}
					nameBuilder.WriteString(fragment.Function.Name)
					argumentsBuilder.WriteString(fragment.Function.Arguments)
				}
				name := nameBuilder.String()
				toolIndex := i.contentIndex
				if err := appendEvent(StreamEvent{
					Type:  "content_block_start",
					Index: &toolIndex,
					ContentBlock: &MessageContentBlock{
						Type:  "tool_use",
						ID:    id,
						Name:  &name,
						Input: transformer.RawMessage("{}"),
					},
				}); err != nil {
					return nil, err
				}
				if argumentsBuilder.Len() > 0 {
					arguments := argumentsBuilder.String()
					if err := appendEvent(StreamEvent{
						Type:  "content_block_delta",
						Index: &toolIndex,
						Delta: &StreamDelta{Type: lo.ToPtr("input_json_delta"), PartialJSON: &arguments},
					}); err != nil {
						return nil, err
					}
				}
				if err := appendEvent(StreamEvent{Type: "content_block_stop", Index: &toolIndex}); err != nil {
					return nil, err
				}
				i.contentIndex++
			}
			continue
		default:
			return nil, fmt.Errorf("unknown pending Anthropic stream block %q", block.kind)
		}

		if err := appendEvent(StreamEvent{Type: "content_block_stop", Index: &index}); err != nil {
			return nil, err
		}
		i.contentIndex++
	}

	i.pendingBlocks = nil
	i.pendingToolBlock = nil
	i.pendingToolCalls = nil
	return events, nil
}

func (i *MessagesInbound) finishStream() ([]byte, error) {
	if !i.hasFinished || i.messageStopped {
		return nil, nil
	}

	msgDeltaEvent := StreamEvent{Type: "message_delta"}
	if i.stopReason != nil {
		msgDeltaEvent.Delta = &StreamDelta{
			StopReason:   i.stopReason,
			StopSequence: i.stopSequence,
		}
	}
	if i.lastUsage != nil {
		msgDeltaEvent.Usage = i.lastUsage
	}
	data, err := transformer.Marshal(msgDeltaEvent)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal message_delta event: %w", err)
	}
	events := [][]byte{formatSSEEvent("message_delta", data)}

	data, err = transformer.Marshal(StreamEvent{Type: "message_stop"})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal message_stop event: %w", err)
	}
	events = append(events, formatSSEEvent("message_stop", data))
	i.messageStopped = true

	result := make([]byte, 0)
	for index, event := range events {
		if index > 0 {
			result = append(result, '\n')
		}
		result = append(result, event...)
	}
	return result, nil
}

func (i *MessagesInbound) convertUsage(usage *model.Usage) *Usage {
	anthropicUsage := &Usage{
		InputTokens:  usage.PromptTokens,
		OutputTokens: usage.CompletionTokens,
	}
	if usage.PromptTokensDetails != nil {
		anthropicUsage.CacheReadInputTokens = usage.PromptTokensDetails.CachedTokens
		anthropicUsage.InputTokens -= anthropicUsage.CacheReadInputTokens
	}
	return anthropicUsage
}

func (i *MessagesInbound) setStreamTermination(termination model.TerminationMetadata, finishReason *string) {
	stopReason, stopSequence, hasTermination := resolveAnthropicStopReason(termination, finishReason)
	if !hasTermination {
		return
	}

	i.hasFinished = true
	i.stopReason = &stopReason
	i.stopSequence = stopSequence
}

// resolveAnthropicStopReason renders the canonical internal termination into
// the native Anthropic vocabulary. Provider metadata always wins over an
// OpenAI-shaped fallback finish_reason so protocol conversion does not erase
// pause_turn, stop_sequence, refusal, or context exhaustion.
func resolveAnthropicStopReason(termination model.TerminationMetadata, finishReason *string) (string, *string, bool) {
	if termination.HasCause() {
		switch termination.Cause {
		case model.TerminationCauseComplete:
			return "end_turn", nil, true
		case model.TerminationCauseStopSequence:
			if termination.StopSequence == "" {
				return "stop_sequence", nil, true
			}
			stopSequence := termination.StopSequence
			return "stop_sequence", &stopSequence, true
		case model.TerminationCauseToolCall:
			return "tool_use", nil, true
		case model.TerminationCauseTokenLimit:
			return "max_tokens", nil, true
		case model.TerminationCauseContextExhausted:
			return "model_context_window_exceeded", nil, true
		case model.TerminationCausePauseTurn:
			return "pause_turn", nil, true
		case model.TerminationCauseContentFilter,
			model.TerminationCauseRecitation,
			model.TerminationCausePromptBlocked,
			model.TerminationCauseRefusal:
			// Anthropic has no stop_reason for every policy state. `refusal` is
			// the closest non-success outcome for actual safety/refusal cases.
			return "refusal", nil, true
		default:
			// Provider failures are emitted as native Anthropic `error` stream
			// events instead of being misrepresented as a model refusal. For a
			// non-stream response, omit stop_reason rather than invent one.
			return "", nil, false
		}
	}

	if finishReason == nil {
		return "", nil, false
	}

	switch strings.ToLower(strings.TrimSpace(*finishReason)) {
	case "stop":
		return "end_turn", nil, true
	case "length":
		return "max_tokens", nil, true
	case "tool_calls", "function_call":
		return "tool_use", nil, true
	case "pause_turn":
		return "pause_turn", nil, true
	case "model_context_window_exceeded":
		return "model_context_window_exceeded", nil, true
	case "stop_sequence":
		return "stop_sequence", nil, true
	case "content_filter":
		return "refusal", nil, true
	default:
		return "", nil, false
	}
}

func refusalSupersedesCompletion(termination model.TerminationMetadata, finishReason *string) bool {
	if termination.HasCause() {
		return termination.Cause == model.TerminationCauseComplete
	}
	if finishReason == nil {
		return true
	}
	return model.TerminationFromOpenAICompatFinishReason(finishReason).Cause == model.TerminationCauseComplete
}

func streamProviderFailure(stream *model.InternalLLMResponse) (model.TerminationMetadata, bool) {
	if stream == nil {
		return model.TerminationMetadata{}, false
	}
	if stream.Termination.Cause.IsProviderFailure() {
		return stream.Termination, true
	}
	for _, choice := range stream.Choices {
		if choice.Termination.Cause.IsProviderFailure() {
			return choice.Termination, true
		}
		if choice.FinishReason == nil {
			continue
		}

		providerReason := strings.TrimSpace(*choice.FinishReason)
		if providerReason == "" {
			continue
		}
		switch strings.ToLower(providerReason) {
		case "stop",
			"length",
			"tool_calls",
			"function_call",
			"content_filter",
			"refusal",
			"pause_turn",
			"model_context_window_exceeded",
			"stop_sequence":
			continue
		case "error":
			return model.TerminationMetadata{
				Cause:          model.TerminationCauseError,
				ProviderReason: providerReason,
			}, true
		default:
			// An unrecognized terminal reason must not become a synthetic
			// Anthropic refusal or a clean message_stop.
			return model.TerminationMetadata{
				Cause:          model.TerminationCauseUnknown,
				ProviderReason: providerReason,
			}, true
		}
	}
	return model.TerminationMetadata{}, false
}

func transformAnthropicStreamProviderFailure(termination model.TerminationMetadata) ([]byte, error) {
	message := strings.TrimSpace(termination.Detail)
	if message == "" {
		message = "upstream response failed before completion"
	}
	errorType := "api_error"
	if termination.UpstreamStreamError && strings.TrimSpace(termination.ProviderCode) != "" {
		errorType = strings.TrimSpace(termination.ProviderCode)
	}
	return formatAnthropicStreamErrorWithDetails(errorType, message, termination.ProviderDetails)
}

// TransformStreamInterruption renders a relay-owned interruption using the
// Anthropic streaming error envelope. This is intentionally separate from a
// model refusal: an upstream/proxy failure is not a decision made by Claude.
func (i *MessagesInbound) TransformStreamInterruption(ctx context.Context, streamErr error) ([]byte, error) {
	message := "upstream stream interrupted"
	if streamErr != nil && strings.TrimSpace(streamErr.Error()) != "" {
		message = streamErr.Error()
	}
	return formatAnthropicStreamError(message)
}

func formatAnthropicStreamError(message string) ([]byte, error) {
	return formatAnthropicStreamErrorWithType("api_error", message)
}

func formatAnthropicStreamErrorWithType(errorType, message string) ([]byte, error) {
	return formatAnthropicStreamErrorWithDetails(errorType, message, nil)
}

func formatAnthropicStreamErrorWithDetails(errorType, message string, details map[string]any) ([]byte, error) {
	payload := struct {
		Type      string      `json:"type"`
		Error     ErrorDetail `json:"error"`
		RequestID *string     `json:"request_id"`
	}{
		Type: "error",
		Error: ErrorDetail{
			Type:    errorType,
			Message: message,
			Details: details,
		},
	}
	data, err := transformer.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal Anthropic stream error: %w", err)
	}
	return formatSSEEvent("error", data), nil
}

// GetInternalResponse returns the complete internal response for logging, statistics, etc.
// For streaming: aggregates all stored stream chunks into a complete response
// For non-streaming: returns the stored response
func (i *MessagesInbound) GetInternalResponse(ctx context.Context) (*model.InternalLLMResponse, error) {
	// Return stored response for non-stream scenario
	if i.storedResponse != nil {
		return i.storedResponse, nil
	}

	// Aggregate stream chunks for stream scenario
	if len(i.streamChunks) == 0 {
		return nil, nil
	}

	// Use the first chunk as the base
	firstChunk := i.streamChunks[0]
	result := &model.InternalLLMResponse{
		ID:                firstChunk.ID,
		Object:            "chat.completion",
		Created:           firstChunk.Created,
		Model:             firstChunk.Model,
		SystemFingerprint: firstChunk.SystemFingerprint,
		ServiceTier:       firstChunk.ServiceTier,
	}

	// Aggregate choices by index
	choicesMap := make(map[int]*model.Choice)
	contentBuilders := make(map[int]*strings.Builder)
	reasoningBuilders := make(map[int]*strings.Builder)
	toolBuilders := make(map[int]map[int]*toolTextBuilder)

	for _, chunk := range i.streamChunks {
		// Update ID and Model if they appear in later chunks
		if chunk.ID != "" {
			result.ID = chunk.ID
		}
		if chunk.Model != "" {
			result.Model = chunk.Model
		}

		// Capture usage from the last chunk that has it
		if chunk.Usage != nil {
			result.Usage = chunk.Usage
		}
		if chunk.SawTerminalEvent {
			result.SawTerminalEvent = true
		}
		if chunk.Termination.HasCause() {
			result.Termination = chunk.Termination
		}

		for _, choice := range chunk.Choices {
			existingChoice, exists := choicesMap[choice.Index]
			if !exists {
				existingChoice = &model.Choice{
					Index:   choice.Index,
					Message: &model.Message{},
				}
				choicesMap[choice.Index] = existingChoice
			}

			// Aggregate delta content into message
			if choice.Delta != nil {
				delta := choice.Delta

				// Set role if present
				if delta.Role != "" {
					existingChoice.Message.Role = delta.Role
				}

				// Append content
				if delta.Content.Content != nil {
					if existingChoice.Message.Content.Content == nil {
						existingChoice.Message.Content.Content = new(string)
					}
					if contentBuilders[choice.Index] == nil {
						contentBuilders[choice.Index] = &strings.Builder{}
					}
					contentBuilders[choice.Index].WriteString(*delta.Content.Content)
				}

				// Append reasoning content
				if delta.ReasoningContent != nil {
					if existingChoice.Message.ReasoningContent == nil {
						existingChoice.Message.ReasoningContent = new(string)
					}
					if reasoningBuilders[choice.Index] == nil {
						reasoningBuilders[choice.Index] = &strings.Builder{}
					}
					reasoningBuilders[choice.Index].WriteString(*delta.ReasoningContent)
				}

				// Aggregate tool calls
				for _, toolCall := range delta.ToolCalls {
					if toolBuilders[choice.Index] == nil {
						toolBuilders[choice.Index] = make(map[int]*toolTextBuilder)
					}
					existingChoice.Message.ToolCalls = mergeToolCallLinear(existingChoice.Message.ToolCalls, toolCall, toolBuilders[choice.Index])
				}

				// Set refusal if present
				if delta.Refusal != "" {
					existingChoice.Message.Refusal += delta.Refusal
				}
			}

			// Capture finish reason
			if choice.FinishReason != nil {
				existingChoice.FinishReason = choice.FinishReason
			}
			if choice.Termination.HasCause() {
				existingChoice.Termination = choice.Termination
			}

			// Capture logprobs
			if choice.Logprobs != nil {
				if existingChoice.Logprobs == nil {
					existingChoice.Logprobs = &model.LogprobsContent{}
				}
				existingChoice.Logprobs.Content = append(existingChoice.Logprobs.Content, choice.Logprobs.Content...)
			}
		}
	}

	for index, choice := range choicesMap {
		if builder := contentBuilders[index]; builder != nil {
			text := builder.String()
			choice.Message.Content.Content = &text
		}
		if builder := reasoningBuilders[index]; builder != nil {
			text := builder.String()
			choice.Message.ReasoningContent = &text
		}
		for pos := range choice.Message.ToolCalls {
			tool := &choice.Message.ToolCalls[pos]
			if builder := toolBuilders[index][tool.Index]; builder != nil {
				tool.Function.Name = builder.name.String()
				tool.Function.Arguments = builder.arguments.String()
			}
		}
		sortToolCallsByIndex(choice.Message.ToolCalls)
	}
	result.Choices = model.SortedChoicesByIndex(choicesMap)

	// Clear stored chunks after aggregation
	i.streamChunks = nil

	return result, nil
}

// mergeToolCall merges a tool call delta into the existing tool calls slice
func mergeToolCall(toolCalls []model.ToolCall, delta model.ToolCall) []model.ToolCall {
	// Find existing tool call by index
	for i, tc := range toolCalls {
		if tc.Index == delta.Index {
			// Merge the delta into existing tool call
			if delta.ID != "" {
				toolCalls[i].ID = delta.ID
			}
			if delta.Type != "" {
				toolCalls[i].Type = delta.Type
			}
			if delta.Function.Name != "" {
				toolCalls[i].Function.Name += delta.Function.Name
			}
			if delta.Function.Arguments != "" {
				toolCalls[i].Function.Arguments += delta.Function.Arguments
			}
			return toolCalls
		}
	}

	// New tool call, add it
	return append(toolCalls, delta)
}

// formatSSEEvent 格式化为完整的 SSE 事件格式
func joinSSEEvents(events [][]byte) []byte {
	result := make([]byte, 0)
	for index, event := range events {
		if index > 0 {
			result = append(result, '\n')
		}
		result = append(result, event...)
	}
	return result
}

func formatSSEEvent(eventType string, data []byte) []byte {
	return []byte(fmt.Sprintf("event:%s\ndata:%s\n\n", eventType, string(data)))
}
