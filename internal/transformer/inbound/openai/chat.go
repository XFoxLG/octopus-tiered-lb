package openai

import (
	"context"
	"github.com/lingyuins/octopus/internal/transformer"
	"strings"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

type ChatInbound struct {
	// streamChunks stores stream chunks for aggregation
	streamChunks []*model.InternalLLMResponse
	// storedResponse stores the non-stream response
	storedResponse *model.InternalLLMResponse
}

// ResetResponseState keeps discarded attempts out of later response aggregation.
func (adapter *ChatInbound) ResetResponseState() {
	*adapter = ChatInbound{}
}

func (i *ChatInbound) TransformRequest(ctx context.Context, body []byte) (*model.InternalLLMRequest, error) {
	var request model.InternalLLMRequest
	if err := transformer.Unmarshal(body, &request); err != nil {
		return nil, err
	}
	request.RawAPIFormat = model.APIFormatOpenAIChatCompletion
	// Presence probe: the internal model keeps reasoning_effort as a plain
	// string, so an omitted key and an explicit "none" both unmarshal to a
	// non-empty/empty pair we cannot tell apart afterwards. Re-scan the raw
	// body with a pointer-typed shadow struct to record whether the client
	// expressed any reasoning intent (including "none").
	var reasoningProbe struct {
		ReasoningEffort *string `json:"reasoning_effort"`
		EnableThinking  *bool   `json:"enable_thinking"`
	}
	if err := transformer.Unmarshal(body, &reasoningProbe); err == nil {
		if reasoningProbe.ReasoningEffort != nil {
			request.ReasoningExplicit = true
		}
		// REQ-01: an explicit enable_thinking value is also a reasoning intent.
		// Without this probe, "enable_thinking": false would look like a silent
		// client and a group default effort would override the user's opt-out.
		if reasoningProbe.EnableThinking != nil {
			request.ReasoningExplicit = true
		}
	}
	return &request, nil
}

func (i *ChatInbound) TransformResponse(ctx context.Context, response *model.InternalLLMResponse) ([]byte, error) {
	// Store the response for later retrieval
	i.storedResponse = response

	responseForWire := normalizeChatRefusalFinishReasons(
		materializeResponseTerminationForChat(response, false),
	)
	body, err := transformer.Marshal(responseForWire)
	if err != nil {
		return nil, err
	}
	return body, nil
}

func formatChatStreamProviderError(termination model.TerminationMetadata) ([]byte, error) {
	message := strings.TrimSpace(termination.Detail)
	if message == "" {
		message = strings.TrimSpace(termination.ProviderReason)
	}
	if message == "" {
		message = "upstream provider reported a terminal failure"
	}
	errorPayload := map[string]any{
		"message": message,
		"type":    "api_error",
	}
	if code := strings.TrimSpace(termination.ProviderCode); code != "" {
		errorPayload["code"] = code
	}
	if len(termination.ProviderDetails) > 0 {
		errorPayload["details"] = termination.ProviderDetails
	}
	payload, err := transformer.Marshal(map[string]any{"error": errorPayload})
	if err != nil {
		return nil, err
	}
	return []byte("event: error\ndata: " + string(payload) + "\n\n"), nil
}

func (i *ChatInbound) TransformStream(ctx context.Context, stream *model.InternalLLMResponse) ([]byte, error) {
	if stream.Object == "[DONE]" {
		return []byte("data: [DONE]\n\n"), nil
	}

	// Store the chunk for aggregation
	i.streamChunks = append(i.streamChunks, stream)
	if stream.Termination.Cause == model.TerminationCauseError && stream.Termination.UpstreamStreamError {
		return formatChatStreamProviderError(stream.Termination)
	}
	streamForWire := normalizeChatRefusalFinishReasons(
		materializeResponseTerminationForChat(stream, true),
	)

	var body []byte
	var err error

	// OpenAI Chat Completion stream chunks must always carry a "choices" array,
	// and every choice must carry a "delta" field — even an empty object on the
	// final finish_reason chunk. Strict clients (e.g. RikkaHub) treat a missing
	// or null choices[0].delta as a protocol violation and throw. Since
	// model.Choice.Delta is omitempty, stream chunks are serialized through a
	// dedicated type that always emits both fields per the OpenAI SSE spec.
	if streamForWire.Object == "chat.completion.chunk" {
		body, err = marshalChatChunk(streamForWire)
	} else {
		body, err = transformer.Marshal(streamForWire)
	}

	if err != nil {
		return nil, err
	}
	return []byte("data: " + string(body) + "\n\n"), nil
}

// materializeResponseTerminationForChat renders a response-level terminal
// state as the standard Chat Completions terminal choice. Some providers, such
// as Gemini prompt blocks, return no candidate at all. The metadata is kept
// internal, so without this compatibility frame legacy clients would receive
// an empty or omitted choices array and could not distinguish a policy block
// from a successful empty answer.
func materializeResponseTerminationForChat(response *model.InternalLLMResponse, streaming bool) *model.InternalLLMResponse {
	if response == nil || len(response.Choices) > 0 || !response.Termination.HasCause() {
		return response
	}

	responseForWire := *response
	finishReason := chatFinishReasonForTermination(response.Termination.Cause)
	choice := model.Choice{
		Index:        0,
		FinishReason: &finishReason,
		Termination:  response.Termination,
	}
	if !streaming {
		choice.Message = &model.Message{Role: "assistant"}
	}
	responseForWire.Choices = []model.Choice{choice}
	return &responseForWire
}

func normalizeChatRefusalFinishReasons(response *model.InternalLLMResponse) *model.InternalLLMResponse {
	if response == nil || len(response.Choices) == 0 {
		return response
	}

	var normalized *model.InternalLLMResponse
	for index, choice := range response.Choices {
		termination := choice.Termination
		if !termination.HasCause() && choice.FinishReason != nil {
			termination = model.TerminationFromOpenAICompatFinishReason(choice.FinishReason)
		}
		if termination.Cause != model.TerminationCauseRefusal || choice.FinishReason == nil {
			continue
		}
		if choice.Delta != nil && choice.Delta.Refusal != "" {
			continue
		}
		if normalized == nil {
			copy := *response
			copy.Choices = append([]model.Choice(nil), response.Choices...)
			normalized = &copy
		}
		finishReason := "stop"
		normalized.Choices[index].FinishReason = &finishReason
	}
	if normalized != nil {
		return normalized
	}
	return response
}

func chatFinishReasonForTermination(cause model.TerminationCause) string {
	return model.OpenAICompatFinishReasonForTermination(cause)
}

// streamChoice renders a chat.completion.chunk choice. The Delta field shadows
// model.Choice.Delta (which is omitempty) so that "delta" is always emitted,
// matching the OpenAI streaming spec — including an empty {} on the terminal
// finish_reason chunk.
type streamChoice struct {
	model.Choice
	Delta *model.Message `json:"delta"`
}

// marshalChatChunk serializes an OpenAI chat completion stream chunk, ensuring
// "choices" is always an array (possibly empty) and each choice always carries
// a non-null "delta" field. It does not mutate the input chunk, so the stored
// internal representation used for aggregation stays untouched.
func marshalChatChunk(stream *model.InternalLLMResponse) ([]byte, error) {
	choices := make([]streamChoice, 0, len(stream.Choices))
	for _, choice := range stream.Choices {
		delta := choice.Delta
		if delta == nil {
			delta = &model.Message{}
		} else {
			// Chat has no preview-image event. Send the final image through its
			// existing content-array format while retaining previews internally.
			if hasImagePreview(delta.Content.MultipleContent) || hasImagePreview(delta.Images) {
				copy := *delta
				copy.Content.MultipleContent = appendFinalContentParts(nil, delta.Content.MultipleContent)
				copy.Images = appendFinalContentParts(nil, delta.Images)
				delta = &copy
			}
		}
		choices = append(choices, streamChoice{Choice: choice, Delta: delta})
	}

	type alias model.InternalLLMResponse
	aux := &struct {
		*alias
		Choices []streamChoice `json:"choices"`
	}{
		alias:   (*alias)(stream),
		Choices: choices,
	}
	return transformer.Marshal(aux)
}

// GetInternalResponse returns the complete internal response for logging, statistics, etc.
// For streaming: aggregates all stored stream chunks into a complete response
// For non-streaming: returns the stored response
func (i *ChatInbound) GetInternalResponse(ctx context.Context) (*model.InternalLLMResponse, error) {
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
		// Update ID and Model if they appear in later chunks (some providers send these later)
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

				// Append content (handle both string content and multipart content)
				if delta.Content.Content != nil {
					if existingChoice.Message.Content.Content == nil {
						existingChoice.Message.Content.Content = new(string)
					}
					if contentBuilders[choice.Index] == nil {
						contentBuilders[choice.Index] = &strings.Builder{}
					}
					contentBuilders[choice.Index].WriteString(*delta.Content.Content)
				}

				// Append multipart content (for images, audio, etc.)
				if len(delta.Content.MultipleContent) > 0 {
					existingChoice.Message.Content.MultipleContent = appendFinalContentParts(
						existingChoice.Message.Content.MultipleContent,
						delta.Content.MultipleContent,
					)
				}

				// Append images (used by Gemini via OpenAI compat endpoint for image generation)
				if len(delta.Images) > 0 {
					existingChoice.Message.Content.MultipleContent = appendFinalContentParts(
						existingChoice.Message.Content.MultipleContent,
						delta.Images,
					)
				}
				existingChoice.Message.ImageGenerationCalls = appendFinalImageCalls(existingChoice.Message.ImageGenerationCalls, delta.ImageGenerationCalls)

				// Append reasoning content (supports both reasoning_content and reasoning fields)
				if delta.GetReasoningContent() != "" {
					if existingChoice.Message.ReasoningContent == nil {
						existingChoice.Message.ReasoningContent = new(string)
					}
					if reasoningBuilders[choice.Index] == nil {
						reasoningBuilders[choice.Index] = &strings.Builder{}
					}
					reasoningBuilders[choice.Index].WriteString(delta.GetReasoningContent())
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
			if len(choice.Message.Content.MultipleContent) > 0 && text != "" {
				choice.Message.Content.MultipleContent = append([]model.MessageContentPart{{Type: "text", Text: &text}}, choice.Message.Content.MultipleContent...)
				choice.Message.Content.Content = nil
			}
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
