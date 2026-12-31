package openai

import (
	"context"
	"fmt"
	"github.com/lingyuins/octopus/internal/transformer"
	"sort"
	"strings"

	"github.com/samber/lo"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

// ResponseInbound implements the Inbound interface for OpenAI Responses API.
type ResponseInbound struct {
	// State tracking
	hasResponseCreated      bool
	hasMessageItemStarted   bool
	hasReasoningItemStarted bool
	hasContentPartStarted   bool
	hasRefusalItemStarted   bool
	hasFinished             bool
	responseCompleted       bool
	termination             model.TerminationMetadata

	// Response metadata
	responseID string
	model      string
	createdAt  int64

	// Content tracking
	outputIndex         int
	contentIndex        int
	sequenceNumber      int
	currentItemID       string
	refusalItemID       string
	refusalOutputIndex  int
	refusalContentIndex int

	// Content accumulation
	accumulatedText      strings.Builder
	accumulatedReasoning strings.Builder
	accumulatedRefusal   strings.Builder

	// Tool call tracking
	toolCalls           map[int]*model.ToolCall
	toolCallItemStarted map[int]bool
	toolCallOutputIndex map[int]int
	toolCallItemID      map[int]string
	imageItems          map[string]*responseImageItem
	completedItems      map[int]ResponsesItem

	// Usage tracking
	usage *model.Usage

	// Stream chunks storage for aggregation
	streamChunks []*model.InternalLLMResponse
	// storedResponse stores the non-stream response
	storedResponse *model.InternalLLMResponse
}

// ResetResponseState restarts response IDs, event sequencing, and aggregation.
func (adapter *ResponseInbound) ResetResponseState() {
	*adapter = ResponseInbound{}
}

func (i *ResponseInbound) TransformRequest(ctx context.Context, body []byte) (*model.InternalLLMRequest, error) {
	var req ResponsesRequest
	if err := transformer.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("failed to decode responses api request: %w", err)
	}

	if req.Model == "" {
		return nil, fmt.Errorf("model is required")
	}

	return convertToInternalRequest(&req)
}

func (i *ResponseInbound) TransformResponse(ctx context.Context, response *model.InternalLLMResponse) ([]byte, error) {
	if response == nil {
		return nil, fmt.Errorf("response is nil")
	}

	// Store the response for later retrieval
	i.storedResponse = response

	// Convert to Responses API format
	resp, err := convertToResponsesAPIResponse(response)
	if err != nil {
		return nil, err
	}

	body, err := transformer.Marshal(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal responses api response: %w", err)
	}

	return body, nil
}

func (i *ResponseInbound) TransformStream(ctx context.Context, stream *model.InternalLLMResponse) ([]byte, error) {
	// The Chat protocol's [DONE] marker is not part of the Responses
	// streaming contract. Canonical Responses turns already emit
	// response.completed / response.failed / response.incomplete, so
	// re-emitting [DONE] here would only leak a foreign terminal frame.
	if stream.Object == "[DONE]" {
		return nil, nil
	}

	// Store the chunk for aggregation
	i.streamChunks = append(i.streamChunks, stream)

	var events [][]byte

	// Initialize tool call tracking maps if needed
	if i.toolCalls == nil {
		i.toolCalls = make(map[int]*model.ToolCall)
		i.toolCallItemStarted = make(map[int]bool)
		i.toolCallOutputIndex = make(map[int]int)
		i.toolCallItemID = make(map[int]string)
	}

	// Update metadata from chunk
	if i.responseID == "" && stream.ID != "" {
		i.responseID = stream.ID
	}
	if i.model == "" && stream.Model != "" {
		i.model = stream.Model
	}
	if i.createdAt == 0 && stream.Created != 0 {
		i.createdAt = stream.Created
	}
	if stream.Usage != nil {
		i.usage = stream.Usage
	}

	// Generate response.created event if first chunk
	if !i.hasResponseCreated {
		i.hasResponseCreated = true

		response := &ResponsesResponse{
			Object:    "response",
			ID:        i.responseID,
			Model:     i.model,
			CreatedAt: i.createdAt,
			Status:    lo.ToPtr("in_progress"),
			Output:    []ResponsesItem{},
		}

		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:     "response.created",
			Response: response,
		}))

		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:     "response.in_progress",
			Response: response,
		}))
	}

	// Process choices
	if len(stream.Choices) > 0 {
		choice := stream.Choices[0]

		// Handle reasoning content delta
		if choice.Delta != nil && choice.Delta.ReasoningContent != nil && *choice.Delta.ReasoningContent != "" {
			events = append(events, i.handleReasoningContent(choice.Delta.ReasoningContent)...)
		}

		// Handle text content delta
		if choice.Delta != nil && choice.Delta.Content.Content != nil && *choice.Delta.Content.Content != "" {
			events = append(events, i.handleTextContent(choice.Delta.Content.Content)...)
		}
		if choice.Delta != nil {
			if choice.Delta.Refusal != "" {
				events = append(events, i.handleRefusalContent(choice.Delta.Refusal)...)
			}
			itemEvents, err := i.handleNativeOutput(choice.Delta)
			if err != nil {
				return nil, err
			}
			events = append(events, itemEvents...)
		}

		// The canonical termination metadata is more precise than a Chat
		// Completions fallback finish_reason, especially for incomplete and
		// failed Responses API turns.
		if (choice.FinishReason != nil || choice.Termination.HasCause()) && !i.hasFinished {
			i.setStreamTermination(choice.Termination, choice.FinishReason)
		}
	}

	if !i.hasFinished && stream.Termination.HasCause() {
		i.setStreamTermination(stream.Termination, nil)
	}

	// Handle response completion once both finish_reason has arrived and we have
	// not yet emitted the completed event. Usage may arrive before or after the
	// finish_reason, so we check here independently of the current chunk's Usage
	// field (usage was already captured into i.usage on line 114).
	if i.hasFinished && !i.responseCompleted {
		// Content and tool deltas in the terminal frame must be accumulated before
		// closing output items, including response-level terminal metadata.
		events = append(events, i.closeCurrentOutputItem()...)
		i.responseCompleted = true

		terminalEventType, status, incompleteDetails, responseError := responsesTerminalEventForTermination(i.termination)
		response := &ResponsesResponse{
			Object:            "response",
			ID:                i.responseID,
			Model:             i.model,
			CreatedAt:         i.createdAt,
			Status:            &status,
			IncompleteDetails: incompleteDetails,
			Output:            i.completedOutputItems(),
			Usage:             convertUsageToResponses(i.usage),
			Error:             responseError,
		}
		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:     terminalEventType,
			Response: response,
		}))
	}

	if len(events) == 0 {
		return nil, nil
	}

	// Join events
	result := make([]byte, 0)
	for _, event := range events {
		if event != nil {
			result = append(result, event...)
		}
	}

	return result, nil
}

func (i *ResponseInbound) handleRefusalContent(delta string) [][]byte {
	if delta == "" {
		return nil
	}
	var events [][]byte
	if i.hasMessageItemStarted {
		events = append(events, i.closeMessageItem()...)
	}
	if i.hasReasoningItemStarted {
		events = append(events, i.closeReasoningItem()...)
	}
	if !i.hasRefusalItemStarted {
		i.hasRefusalItemStarted = true
		i.refusalItemID = generateItemID()
		i.refusalOutputIndex = i.outputIndex
		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:        "response.output_item.added",
			OutputIndex: lo.ToPtr(i.refusalOutputIndex),
			Item: &ResponsesItem{
				ID:      i.refusalItemID,
				Type:    "message",
				Status:  lo.ToPtr("in_progress"),
				Role:    "assistant",
				Content: &ResponsesInput{Items: []ResponsesItem{}},
			},
		}))
		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:         "response.content_part.added",
			ItemID:       &i.refusalItemID,
			OutputIndex:  lo.ToPtr(i.refusalOutputIndex),
			ContentIndex: lo.ToPtr(i.refusalContentIndex),
			Part:         &ResponsesContentPart{Type: "refusal"},
		}))
	}
	i.accumulatedRefusal.WriteString(delta)
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.refusal.delta",
		ItemID:       &i.refusalItemID,
		OutputIndex:  lo.ToPtr(i.refusalOutputIndex),
		ContentIndex: lo.ToPtr(i.refusalContentIndex),
		Delta:        delta,
	}))
	return events
}

func (i *ResponseInbound) enqueueEvent(ev *ResponsesStreamEvent) []byte {
	ev.SequenceNumber = i.sequenceNumber
	i.sequenceNumber++

	data, err := transformer.Marshal(ev)
	if err != nil {
		return nil
	}

	return formatSSEData(data)
}

// TransformStreamInterruption renders a relay-owned transport interruption as
// the native Responses streaming `error` event. It deliberately does not
// pretend that a partial response became `response.completed` or
// `response.incomplete`: no provider supplied such a terminal state.
func (i *ResponseInbound) TransformStreamInterruption(ctx context.Context, streamErr error) ([]byte, error) {
	message := "upstream stream interrupted"
	if streamErr != nil && strings.TrimSpace(streamErr.Error()) != "" {
		message = streamErr.Error()
	}

	payload := struct {
		Type           string  `json:"type"`
		Code           string  `json:"code"`
		Message        string  `json:"message"`
		Param          *string `json:"param"`
		SequenceNumber int     `json:"sequence_number"`
	}{
		Type:           "error",
		Code:           "upstream_stream_interrupted",
		Message:        message,
		SequenceNumber: i.sequenceNumber,
	}
	if coded, ok := streamErr.(interface{ ClientErrorCode() string }); ok {
		payload.Code = coded.ClientErrorCode()
	}
	i.sequenceNumber++

	data, err := transformer.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal Responses stream error: %w", err)
	}
	return formatSSEData(data), nil
}

func (i *ResponseInbound) handleReasoningContent(content *string) [][]byte {
	var events [][]byte

	// Start reasoning output item if not started
	if !i.hasReasoningItemStarted {
		// Tool arguments may continue after reasoning or another output item.
		events = append(events, i.closeMessageItem()...)

		i.hasReasoningItemStarted = true
		i.currentItemID = generateItemID()

		item := &ResponsesItem{
			ID:      i.currentItemID,
			Type:    "reasoning",
			Status:  lo.ToPtr("in_progress"),
			Summary: []ResponsesReasoningSummary{},
		}

		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:        "response.output_item.added",
			OutputIndex: lo.ToPtr(i.outputIndex),
			Item:        item,
		}))

		// Emit reasoning_summary_part.added
		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:         "response.reasoning_summary_part.added",
			ItemID:       &i.currentItemID,
			OutputIndex:  lo.ToPtr(i.outputIndex),
			SummaryIndex: lo.ToPtr(0),
			Part:         &ResponsesContentPart{Type: "summary_text"},
		}))
	}

	// Accumulate reasoning content
	i.accumulatedReasoning.WriteString(*content)

	// Emit reasoning_summary_text.delta
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.reasoning_summary_text.delta",
		ItemID:       &i.currentItemID,
		OutputIndex:  lo.ToPtr(i.outputIndex),
		SummaryIndex: lo.ToPtr(0),
		Delta:        *content,
	}))

	return events
}

func (i *ResponseInbound) handleTextContent(content *string) [][]byte {
	var events [][]byte

	// Close reasoning item if it was started
	if i.hasReasoningItemStarted {
		events = append(events, i.closeReasoningItem()...)
	}

	// Start message output item if not started
	if !i.hasMessageItemStarted {
		i.hasMessageItemStarted = true
		i.currentItemID = generateItemID()

		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:        "response.output_item.added",
			OutputIndex: lo.ToPtr(i.outputIndex),
			Item: &ResponsesItem{
				ID:      i.currentItemID,
				Type:    "message",
				Status:  lo.ToPtr("in_progress"),
				Role:    "assistant",
				Content: &ResponsesInput{Items: []ResponsesItem{}},
			},
		}))
	}

	// Start content part if not started
	if !i.hasContentPartStarted {
		i.hasContentPartStarted = true

		events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
			Type:         "response.content_part.added",
			ItemID:       &i.currentItemID,
			OutputIndex:  lo.ToPtr(i.outputIndex),
			ContentIndex: &i.contentIndex,
			Part: &ResponsesContentPart{
				Type: "output_text",
				Text: lo.ToPtr(""),
			},
		}))
	}

	// Accumulate text content
	i.accumulatedText.WriteString(*content)

	// Emit output_text.delta
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.output_text.delta",
		ItemID:       &i.currentItemID,
		OutputIndex:  lo.ToPtr(i.outputIndex),
		ContentIndex: &i.contentIndex,
		Delta:        *content,
	}))

	return events
}

func (i *ResponseInbound) handleToolCalls(toolCalls []model.ToolCall) [][]byte {
	var events [][]byte

	// Close message item if it was started
	if i.hasMessageItemStarted {
		events = append(events, i.closeMessageItem()...)
	}

	// Close reasoning item if it was started
	if i.hasReasoningItemStarted {
		events = append(events, i.closeReasoningItem()...)
	}

	for _, tc := range toolCalls {
		toolCallIndex := tc.Index

		// Initialize tool call tracking if needed
		if _, ok := i.toolCalls[toolCallIndex]; !ok {
			i.toolCalls[toolCallIndex] = &model.ToolCall{
				Index: toolCallIndex,
				ID:    tc.ID,
				Type:  tc.Type,
				Function: model.FunctionCall{
					Name:      "",
					Arguments: "",
				},
			}

			itemID := tc.ID
			if tc.ResponseItem != nil && tc.ResponseItem.ID != "" {
				itemID = tc.ResponseItem.ID
			}
			if itemID == "" {
				itemID = generateItemID()
			}

			item := &ResponsesItem{
				ID:     itemID,
				Type:   "function_call",
				Status: lo.ToPtr("in_progress"),
				CallID: tc.ID,
				Name:   tc.Function.Name,
			}

			events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
				Type:        "response.output_item.added",
				OutputIndex: lo.ToPtr(i.outputIndex),
				Item:        item,
			}))

			i.toolCallItemStarted[toolCallIndex] = true
			i.toolCallOutputIndex[toolCallIndex] = i.outputIndex
			i.toolCallItemID[toolCallIndex] = itemID
			i.outputIndex++
		}

		// Accumulate arguments
		if tc.ID != "" {
			i.toolCalls[toolCallIndex].ID = tc.ID
		}
		i.toolCalls[toolCallIndex].Function.Name += tc.Function.Name
		i.toolCalls[toolCallIndex].Function.Arguments += tc.Function.Arguments
		if tc.ResponseItem != nil {
			i.toolCalls[toolCallIndex].ResponseItem = tc.ResponseItem
		}

		// Emit function_call_arguments.delta
		if tc.Function.Arguments != "" {
			itemID := i.toolCallItemID[toolCallIndex]

			events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
				Type:         "response.function_call_arguments.delta",
				ItemID:       &itemID,
				OutputIndex:  lo.ToPtr(i.toolCallOutputIndex[toolCallIndex]),
				ContentIndex: lo.ToPtr(0),
				Delta:        tc.Function.Arguments,
			}))
		}
	}

	return events
}

func (i *ResponseInbound) closeReasoningItem() [][]byte {
	if !i.hasReasoningItemStarted {
		return nil
	}

	var events [][]byte
	i.hasReasoningItemStarted = false
	fullReasoning := i.accumulatedReasoning.String()

	// Emit reasoning_summary_text.done
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.reasoning_summary_text.done",
		ItemID:       &i.currentItemID,
		OutputIndex:  lo.ToPtr(i.outputIndex),
		SummaryIndex: lo.ToPtr(0),
		Text:         fullReasoning,
	}))

	// Emit reasoning_summary_part.done
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.reasoning_summary_part.done",
		ItemID:       &i.currentItemID,
		OutputIndex:  lo.ToPtr(i.outputIndex),
		SummaryIndex: lo.ToPtr(0),
		Part:         &ResponsesContentPart{Type: "summary_text", Text: &fullReasoning},
	}))

	// Emit output_item.done
	item := ResponsesItem{
		ID:   i.currentItemID,
		Type: "reasoning",
		Summary: []ResponsesReasoningSummary{{
			Type: "summary_text",
			Text: fullReasoning,
		}},
	}
	i.rememberCompletedItem(i.outputIndex, item)

	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:        "response.output_item.done",
		OutputIndex: lo.ToPtr(i.outputIndex),
		Item:        &item,
	}))

	i.outputIndex++
	i.accumulatedReasoning.Reset()

	return events
}

func (i *ResponseInbound) closeMessageItem() [][]byte {
	if !i.hasMessageItemStarted {
		return nil
	}

	var events [][]byte
	i.hasMessageItemStarted = false
	fullText := i.accumulatedText.String()

	// Close content part first
	events = append(events, i.closeCurrentContentPart()...)

	// Emit output_item.done
	item := ResponsesItem{
		ID:     i.currentItemID,
		Type:   "message",
		Status: lo.ToPtr("completed"),
		Role:   "assistant",
		Content: &ResponsesInput{
			Items: []ResponsesItem{{
				Type: "output_text",
				Text: &fullText,
			}},
		},
	}
	i.rememberCompletedItem(i.outputIndex, item)

	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:        "response.output_item.done",
		OutputIndex: lo.ToPtr(i.outputIndex),
		Item:        &item,
	}))

	i.outputIndex++
	i.contentIndex = 0
	i.accumulatedText.Reset()

	return events
}

func (i *ResponseInbound) closeCurrentContentPart() [][]byte {
	if !i.hasContentPartStarted {
		return nil
	}

	var events [][]byte
	i.hasContentPartStarted = false
	fullText := i.accumulatedText.String()

	// Emit output_text.done
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.output_text.done",
		ItemID:       &i.currentItemID,
		OutputIndex:  lo.ToPtr(i.outputIndex),
		ContentIndex: &i.contentIndex,
		Text:         fullText,
	}))

	// Emit content_part.done
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.content_part.done",
		ItemID:       &i.currentItemID,
		OutputIndex:  lo.ToPtr(i.outputIndex),
		ContentIndex: &i.contentIndex,
		Part: &ResponsesContentPart{
			Type: "output_text",
			Text: lo.ToPtr(fullText),
		},
	}))

	return events
}

func (i *ResponseInbound) closeCurrentOutputItem() [][]byte {
	var events [][]byte

	// Close message item if open
	if i.hasMessageItemStarted {
		events = append(events, i.closeMessageItem()...)
	}

	// Close reasoning item if open
	if i.hasReasoningItemStarted {
		events = append(events, i.closeReasoningItem()...)
	}

	// Close tools only at the response terminal, in their output order.
	indices := make([]int, 0, len(i.toolCalls))
	for idx := range i.toolCalls {
		indices = append(indices, idx)
	}
	sort.Slice(indices, func(a, b int) bool {
		return i.toolCallOutputIndex[indices[a]] < i.toolCallOutputIndex[indices[b]]
	})
	for _, idx := range indices {
		tc := i.toolCalls[idx]
		if i.toolCallItemStarted[idx] {
			itemID := i.toolCallItemID[idx]

			// Emit function_call_arguments.done
			toolCallOutputIdx := i.toolCallOutputIndex[idx]
			events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
				Type:        "response.function_call_arguments.done",
				ItemID:      &itemID,
				OutputIndex: &toolCallOutputIdx,
				Arguments:   tc.Function.Arguments,
			}))

			// Emit output_item.done
			item := ResponsesItem{
				ID:        itemID,
				Type:      "function_call",
				Status:    responseToolStatus(tc, i.termination),
				CallID:    tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			}
			i.rememberCompletedItem(toolCallOutputIdx, item)

			events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
				Type:        "response.output_item.done",
				OutputIndex: &toolCallOutputIdx,
				Item:        &item,
			}))

			i.toolCallItemStarted[idx] = false
		}
	}

	if i.hasRefusalItemStarted {
		events = append(events, i.closeRefusalItem()...)
	}

	return events
}

func (i *ResponseInbound) closeRefusalItem() [][]byte {
	if !i.hasRefusalItemStarted {
		return nil
	}
	i.hasRefusalItemStarted = false
	refusal := i.accumulatedRefusal.String()
	item := ResponsesItem{
		ID:     i.refusalItemID,
		Type:   "message",
		Status: lo.ToPtr("completed"),
		Role:   "assistant",
		Content: &ResponsesInput{Items: []ResponsesItem{{
			Type:    "refusal",
			Refusal: refusal,
		}}},
	}
	i.rememberCompletedItem(i.refusalOutputIndex, item)
	var events [][]byte
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.refusal.done",
		ItemID:       &i.refusalItemID,
		OutputIndex:  lo.ToPtr(i.refusalOutputIndex),
		ContentIndex: lo.ToPtr(i.refusalContentIndex),
		Refusal:      refusal,
	}))
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:         "response.content_part.done",
		ItemID:       &i.refusalItemID,
		OutputIndex:  lo.ToPtr(i.refusalOutputIndex),
		ContentIndex: lo.ToPtr(i.refusalContentIndex),
		Part:         &ResponsesContentPart{Type: "refusal", Refusal: refusal},
	}))
	events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
		Type:        "response.output_item.done",
		OutputIndex: lo.ToPtr(i.refusalOutputIndex),
		Item:        &item,
	}))
	i.outputIndex = i.refusalOutputIndex + 1
	i.accumulatedRefusal.Reset()
	return events
}

// GetInternalResponse returns the complete internal response for logging, statistics, etc.
// For streaming: aggregates all stored stream chunks into a complete response
// For non-streaming: returns the stored response
func (i *ResponseInbound) GetInternalResponse(ctx context.Context) (*model.InternalLLMResponse, error) {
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
				existingChoice.Message.Content.MultipleContent = appendFinalContentParts(
					existingChoice.Message.Content.MultipleContent, delta.Content.MultipleContent, delta.Images,
				)
				existingChoice.Message.ImageGenerationCalls = appendFinalImageCalls(existingChoice.Message.ImageGenerationCalls, delta.ImageGenerationCalls)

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

				// Append refusal deltas just like text and reasoning. Some
				// providers split one refusal over multiple stream chunks.
				existingChoice.Message.Refusal += delta.Refusal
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

// formatSSEData formats data as SSE data line
func formatSSEData(data []byte) []byte {
	return []byte(fmt.Sprintf("data: %s\n\n", string(data)))
}

// Request types

type ResponsesRequest struct {
	Model             string                `json:"model"`
	Instructions      string                `json:"instructions,omitempty"`
	Input             ResponsesInput        `json:"input"`
	Tools             []ResponsesTool       `json:"tools,omitempty"`
	ToolChoice        *ResponsesToolChoice  `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool                 `json:"parallel_tool_calls,omitempty"`
	Stream            *bool                 `json:"stream,omitempty"`
	Text              *ResponsesTextOptions `json:"text,omitempty"`
	Store             *bool                 `json:"store,omitempty"`
	ServiceTier       *string               `json:"service_tier,omitempty"`
	PromptCacheKey    *string               `json:"prompt_cache_key,omitempty"`
	User              *string               `json:"user,omitempty"`
	Metadata          map[string]string     `json:"metadata,omitempty"`
	MaxOutputTokens   *int64                `json:"max_output_tokens,omitempty"`
	Temperature       *float64              `json:"temperature,omitempty"`
	TopP              *float64              `json:"top_p,omitempty"`
	Reasoning         *ResponsesReasoning   `json:"reasoning,omitempty"`
	Include           []string              `json:"include,omitempty"`
	TopLogprobs       *int64                `json:"top_logprobs,omitempty"`
}

type ResponsesInput struct {
	Text  *string
	Items []ResponsesItem
}

func (i ResponsesInput) MarshalJSON() ([]byte, error) {
	if i.Text != nil {
		return transformer.Marshal(i.Text)
	}
	return transformer.Marshal(i.Items)
}

func (i *ResponsesInput) UnmarshalJSON(data []byte) error {
	var text string
	if err := transformer.Unmarshal(data, &text); err == nil {
		i.Text = &text
		return nil
	}
	var items []ResponsesItem
	if err := transformer.Unmarshal(data, &items); err == nil {
		i.Items = items
		return nil
	}
	return fmt.Errorf("invalid input format")
}

type ResponsesItem struct {
	ID       string          `json:"id,omitempty"`
	Type     string          `json:"type,omitempty"`
	Role     string          `json:"role,omitempty"`
	Content  *ResponsesInput `json:"content,omitempty"`
	Refusal  string          `json:"refusal,omitempty"`
	Status   *string         `json:"status,omitempty"`
	Text     *string         `json:"text,omitempty"`
	ImageURL *string         `json:"image_url,omitempty"`
	Detail   *string         `json:"detail,omitempty"`

	// Annotations for output_text content
	Annotations *[]ResponsesAnnotation `json:"annotations,omitempty"`

	// Function call fields
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`

	// Function call output
	Output *ResponsesInput `json:"output,omitempty"`

	// Image generation fields
	Result        *string            `json:"result,omitempty"`
	Background    *string            `json:"background,omitempty"`
	OutputFormat  *string            `json:"output_format,omitempty"`
	Quality       *string            `json:"quality,omitempty"`
	Size          *string            `json:"size,omitempty"`
	RevisedPrompt *string            `json:"revised_prompt,omitempty"`
	Error         *model.ErrorDetail `json:"error,omitempty"`

	// Reasoning fields
	Summary          []ResponsesReasoningSummary `json:"summary,omitempty"`
	EncryptedContent *string                     `json:"encrypted_content,omitempty"`
}

func (item ResponsesItem) isOutputMessageContent() bool {
	if item.Content == nil || len(item.Content.Items) == 0 {
		return false
	}
	for _, ci := range item.Content.Items {
		if ci.Type == "output_text" {
			return true
		}
	}
	return false
}

func (item ResponsesItem) GetContentItems() []ResponsesContentItem {
	if item.Content == nil || len(item.Content.Items) == 0 {
		return nil
	}
	result := make([]ResponsesContentItem, 0, len(item.Content.Items))
	for _, ci := range item.Content.Items {
		text := ""
		if ci.Text != nil {
			text = *ci.Text
		}
		result = append(result, ResponsesContentItem{
			Type: ci.Type,
			Text: text,
		})
	}
	return result
}

type ResponsesContentItem struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type ResponsesReasoningSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type ResponsesAnnotation struct {
	Type       string  `json:"type"`
	StartIndex *int    `json:"start_index,omitempty"`
	EndIndex   *int    `json:"end_index,omitempty"`
	URL        *string `json:"url,omitempty"`
	Title      *string `json:"title,omitempty"`
	FileID     *string `json:"file_id,omitempty"`
	Filename   *string `json:"filename,omitempty"`
}

type ResponsesTool struct {
	Type              string         `json:"type,omitempty"`
	Name              string         `json:"name,omitempty"`
	Description       string         `json:"description,omitempty"`
	Parameters        map[string]any `json:"parameters,omitempty"`
	Strict            *bool          `json:"strict,omitempty"`
	Background        string         `json:"background,omitempty"`
	InputFidelity     string         `json:"input_fidelity,omitempty"`
	InputImageMask    map[string]any `json:"input_image_mask,omitempty"`
	Moderation        string         `json:"moderation,omitempty"`
	PartialImages     *int64         `json:"partial_images,omitempty"`
	OutputFormat      string         `json:"output_format,omitempty"`
	Quality           string         `json:"quality,omitempty"`
	Size              string         `json:"size,omitempty"`
	OutputCompression *int64         `json:"output_compression,omitempty"`
}

type ResponsesToolChoice struct {
	Mode *string `json:"mode,omitempty"`
	Type *string `json:"type,omitempty"`
	Name *string `json:"name,omitempty"`
}

func (t *ResponsesToolChoice) UnmarshalJSON(data []byte) error {
	var mode string
	if err := transformer.Unmarshal(data, &mode); err == nil {
		t.Mode = &mode
		return nil
	}

	type Alias ResponsesToolChoice
	var alias Alias
	if err := transformer.Unmarshal(data, &alias); err == nil {
		*t = ResponsesToolChoice(alias)
		return nil
	}

	return fmt.Errorf("invalid tool choice format")
}

type ResponsesTextOptions struct {
	Format    *ResponsesTextFormat `json:"format,omitempty"`
	Verbosity *string              `json:"verbosity,omitempty"`
}

type ResponsesTextFormat struct {
	Type   string                 `json:"type,omitempty"`
	Name   string                 `json:"name,omitempty"`
	Schema transformer.RawMessage `json:"schema,omitempty"`
	Strict *bool                  `json:"strict,omitempty"`
}

type ResponsesReasoning struct {
	Effort    string `json:"effort,omitempty"`
	MaxTokens *int64 `json:"max_tokens,omitempty"`
}

// Response types

type ResponsesResponse struct {
	Object            string                      `json:"object"`
	ID                string                      `json:"id"`
	Model             string                      `json:"model"`
	CreatedAt         int64                       `json:"created_at"`
	Output            []ResponsesItem             `json:"output"`
	Status            *string                     `json:"status,omitempty"`
	IncompleteDetails *ResponsesIncompleteDetails `json:"incomplete_details,omitempty"`
	Usage             *ResponsesUsage             `json:"usage,omitempty"`
	Error             *ResponsesError             `json:"error,omitempty"`
}

type ResponsesIncompleteDetails struct {
	Reason string `json:"reason,omitempty"`
}

type ResponsesUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	InputTokenDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens       int64 `json:"output_tokens"`
	OutputTokenDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens int64 `json:"total_tokens"`
}

type ResponsesError struct {
	Code    string         `json:"code,omitempty"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

type ResponsesStreamEvent struct {
	Type              string                `json:"type"`
	SequenceNumber    int                   `json:"sequence_number"`
	Response          *ResponsesResponse    `json:"response,omitempty"`
	OutputIndex       *int                  `json:"output_index,omitempty"`
	Item              *ResponsesItem        `json:"item,omitempty"`
	ItemID            *string               `json:"item_id,omitempty"`
	ContentIndex      *int                  `json:"content_index,omitempty"`
	Delta             string                `json:"delta,omitempty"`
	Refusal           string                `json:"refusal,omitempty"`
	Text              string                `json:"text,omitempty"`
	Name              string                `json:"name,omitempty"`
	CallID            string                `json:"call_id,omitempty"`
	Arguments         string                `json:"arguments,omitempty"`
	SummaryIndex      *int                  `json:"summary_index,omitempty"`
	Part              *ResponsesContentPart `json:"part,omitempty"`
	PartialImageB64   string                `json:"partial_image_b64,omitempty"`
	PartialImageIndex *int                  `json:"partial_image_index,omitempty"`
	Background        *string               `json:"background,omitempty"`
	OutputFormat      *string               `json:"output_format,omitempty"`
	Quality           *string               `json:"quality,omitempty"`
	Size              *string               `json:"size,omitempty"`
}

type ResponsesContentPart struct {
	Type        string                `json:"type"`
	Text        *string               `json:"text,omitempty"`
	Refusal     string                `json:"refusal,omitempty"`
	Annotations []ResponsesAnnotation `json:"annotations,omitempty"`
}

func (i *ResponseInbound) setStreamTermination(termination model.TerminationMetadata, finishReason *string) {
	if !termination.HasCause() {
		termination = terminationForChatFinishReason(finishReason)
	}
	if i.accumulatedRefusal.Len() > 0 &&
		(termination.Cause == model.TerminationCauseUnspecified ||
			termination.Cause == model.TerminationCauseComplete) {
		termination.Cause = model.TerminationCauseRefusal
		termination.Detail = i.accumulatedRefusal.String()
	}
	i.termination = termination
	i.hasFinished = termination.HasCause()
}

func terminationForChatFinishReason(finishReason *string) model.TerminationMetadata {
	return model.TerminationFromOpenAICompatFinishReason(finishReason)
}

func responsesTerminalEventForTermination(termination model.TerminationMetadata) (string, string, *ResponsesIncompleteDetails, *ResponsesError) {
	switch termination.Cause {
	case model.TerminationCauseComplete,
		model.TerminationCauseStopSequence,
		model.TerminationCauseToolCall,
		model.TerminationCauseRefusal:
		return "response.completed", "completed", nil, nil
	case model.TerminationCauseTokenLimit,
		model.TerminationCauseContextExhausted,
		model.TerminationCausePauseTurn:
		return "response.incomplete", "incomplete", &ResponsesIncompleteDetails{
			Reason: "max_tokens",
		}, nil
	case model.TerminationCauseContentFilter,
		model.TerminationCauseRecitation,
		model.TerminationCausePromptBlocked:
		return "response.incomplete", "incomplete", &ResponsesIncompleteDetails{
			Reason: "content_filter",
		}, nil
	default:
		message := strings.TrimSpace(termination.Detail)
		if message == "" {
			message = "upstream response failed before completion"
		}
		return "response.failed", "failed", nil, &ResponsesError{
			Code:    termination.ProviderCode,
			Message: message,
			Details: termination.ProviderDetails,
		}
	}
}

// Conversion functions

func convertToInternalRequest(req *ResponsesRequest) (*model.InternalLLMRequest, error) {
	chatReq := &model.InternalLLMRequest{
		Model:               req.Model,
		Temperature:         req.Temperature,
		TopP:                req.TopP,
		Stream:              req.Stream,
		Store:               req.Store,
		ServiceTier:         req.ServiceTier,
		PromptCacheKey:      req.PromptCacheKey,
		User:                req.User,
		Metadata:            req.Metadata,
		MaxCompletionTokens: req.MaxOutputTokens,
		TopLogprobs:         req.TopLogprobs,
		ParallelToolCalls:   req.ParallelToolCalls,
		RawAPIFormat:        model.APIFormatOpenAIResponse,
		TransformerMetadata: map[string]string{},
		Include:             append([]string(nil), req.Include...),
	}

	if req.Input.Text == nil && len(req.Input.Items) > 0 {
		chatReq.TransformOptions.ArrayInputs = lo.ToPtr(true)
	}

	// Convert reasoning
	if req.Reasoning != nil {
		// Any reasoning object counts as an expressed intent, even an empty
		// one — the Responses API has no "none" keyword, and a client that
		// bothered to send reasoning {} has made a deliberate choice.
		chatReq.ReasoningExplicit = true
		if req.Reasoning.Effort != "" {
			chatReq.ReasoningEffort = req.Reasoning.Effort
		}
		if req.Reasoning.MaxTokens != nil {
			chatReq.ReasoningBudget = req.Reasoning.MaxTokens
		}
	}

	// Convert tool choice
	if req.ToolChoice != nil {
		chatReq.ToolChoice = convertToolChoiceToInternal(req.ToolChoice)
	}

	// Convert instructions to system message
	messages := make([]model.Message, 0)
	if req.Instructions != "" {
		messages = append(messages, model.Message{
			Role: "system",
			Content: model.MessageContent{
				Content: lo.ToPtr(req.Instructions),
			},
		})
	}

	// Convert input to messages
	inputMessages, err := convertInputToMessages(&req.Input)
	if err != nil {
		return nil, err
	}
	messages = append(messages, inputMessages...)
	chatReq.Messages = messages

	// Convert tools
	if len(req.Tools) > 0 {
		tools, err := convertToolsToInternal(req.Tools)
		if err != nil {
			return nil, err
		}
		chatReq.Tools = tools
	}

	// Convert text format
	if req.Text != nil && req.Text.Format != nil && req.Text.Format.Type != "" {
		chatReq.ResponseFormat = &model.ResponseFormat{
			Type: req.Text.Format.Type,
		}
		if req.Text.Format.Type == "json_schema" {
			chatReq.ResponseFormat.JSONSchema = &model.ResponseFormatJSONSchema{Name: req.Text.Format.Name, Schema: req.Text.Format.Schema, Strict: req.Text.Format.Strict}
		}
	}

	return chatReq, nil
}

func convertToolChoiceToInternal(src *ResponsesToolChoice) *model.ToolChoice {
	if src == nil {
		return nil
	}

	result := &model.ToolChoice{}
	if src.Mode != nil {
		result.ToolChoice = src.Mode
	} else if src.Type != nil && src.Name != nil {
		result.NamedToolChoice = &model.NamedToolChoice{
			Type: *src.Type,
			Function: model.ToolFunction{
				Name: *src.Name,
			},
		}
	}
	return result
}

func convertInputToMessages(input *ResponsesInput) ([]model.Message, error) {
	if input == nil {
		return nil, nil
	}

	// Simple text input
	if input.Text != nil {
		return []model.Message{
			{
				Role: "user",
				Content: model.MessageContent{
					Content: input.Text,
				},
			},
		}, nil
	}

	// Array of items
	messages := make([]model.Message, 0, len(input.Items))
	for _, item := range input.Items {
		msg, err := convertItemToMessage(&item)
		if err != nil {
			return nil, err
		}
		if msg != nil {
			messages = append(messages, *msg)
		}
	}

	return messages, nil
}

func convertItemToMessage(item *ResponsesItem) (*model.Message, error) {
	if item == nil {
		return nil, nil
	}

	switch item.Type {
	case "message", "input_text", "":
		msg := &model.Message{
			Role: item.Role,
		}

		if item.Content != nil && len(item.Content.Items) > 0 && item.isOutputMessageContent() {
			msg.Content = convertContentItemsToMessageContent(item.GetContentItems())
		} else if item.Content != nil {
			msg.Content = convertInputToMessageContent(*item.Content)
		} else if item.Text != nil {
			msg.Content = model.MessageContent{Content: item.Text}
		}

		return msg, nil

	case "input_image":
		if item.ImageURL != nil {
			return &model.Message{
				Role: lo.Ternary(item.Role != "", item.Role, "user"),
				Content: model.MessageContent{
					MultipleContent: []model.MessageContentPart{
						{
							Type: "image_url",
							ImageURL: &model.ImageURL{
								URL:    *item.ImageURL,
								Detail: item.Detail,
							},
						},
					},
				},
			}, nil
		}
		return nil, nil

	case "function_call":
		return &model.Message{
			Role: "assistant",
			ToolCalls: []model.ToolCall{
				{
					ID:   item.CallID,
					Type: "function",
					Function: model.FunctionCall{
						Name:      item.Name,
						Arguments: item.Arguments,
					},
				},
			},
		}, nil

	case "function_call_output":
		var outputContent model.MessageContent
		if item.Output != nil {
			outputContent = convertInputToMessageContent(*item.Output)
		}
		return &model.Message{
			Role:       "tool",
			ToolCallID: lo.ToPtr(item.CallID),
			Content:    outputContent,
		}, nil

	case "reasoning":
		msg := &model.Message{
			Role: "assistant",
		}

		var reasoningText strings.Builder
		for _, summary := range item.Summary {
			reasoningText.WriteString(summary.Text)
		}

		if reasoningText.Len() > 0 {
			msg.ReasoningContent = lo.ToPtr(reasoningText.String())
		}

		if item.EncryptedContent != nil && *item.EncryptedContent != "" {
			msg.ReasoningSignature = item.EncryptedContent
		}

		return msg, nil

	default:
		return nil, nil
	}
}

func convertInputToMessageContent(input ResponsesInput) model.MessageContent {
	if input.Text != nil {
		return model.MessageContent{Content: input.Text}
	}

	parts := make([]model.MessageContentPart, 0, len(input.Items))
	for _, item := range input.Items {
		switch item.Type {
		case "input_text", "text", "output_text":
			if item.Text != nil {
				parts = append(parts, model.MessageContentPart{
					Type: "text",
					Text: item.Text,
				})
			}
		case "input_image":
			if item.ImageURL != nil {
				parts = append(parts, model.MessageContentPart{
					Type: "image_url",
					ImageURL: &model.ImageURL{
						URL:    *item.ImageURL,
						Detail: item.Detail,
					},
				})
			}
		}
	}

	if len(parts) == 1 && parts[0].Type == "text" && parts[0].Text != nil {
		return model.MessageContent{Content: parts[0].Text}
	}

	return model.MessageContent{MultipleContent: parts}
}

func convertContentItemsToMessageContent(items []ResponsesContentItem) model.MessageContent {
	if len(items) == 1 && (items[0].Type == "output_text" || items[0].Type == "input_text" || items[0].Type == "text") {
		return model.MessageContent{Content: lo.ToPtr(items[0].Text)}
	}

	parts := make([]model.MessageContentPart, 0, len(items))
	for _, item := range items {
		switch item.Type {
		case "output_text", "input_text", "text":
			parts = append(parts, model.MessageContentPart{
				Type: "text",
				Text: lo.ToPtr(item.Text),
			})
		}
	}

	return model.MessageContent{MultipleContent: parts}
}

func convertToolsToInternal(tools []ResponsesTool) ([]model.Tool, error) {
	result := make([]model.Tool, 0, len(tools))

	for _, tool := range tools {
		switch tool.Type {
		case "function":
			params, err := transformer.Marshal(tool.Parameters)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal function parameters: %w", err)
			}

			result = append(result, model.Tool{
				Type: "function",
				Function: model.Function{
					Name:        tool.Name,
					Description: tool.Description,
					Parameters:  params,
					Strict:      tool.Strict,
				},
			})

		case "image_generation":
			result = append(result, model.Tool{
				Type: "image_generation",
				ImageGeneration: &model.ImageGeneration{
					Background:        tool.Background,
					InputFidelity:     tool.InputFidelity,
					InputImageMask:    tool.InputImageMask,
					Moderation:        tool.Moderation,
					PartialImages:     tool.PartialImages,
					OutputFormat:      tool.OutputFormat,
					Quality:           tool.Quality,
					Size:              tool.Size,
					OutputCompression: tool.OutputCompression,
				},
			})
		}
	}

	return result, nil
}

func convertToResponsesAPIResponse(resp *model.InternalLLMResponse) (*ResponsesResponse, error) {
	termination := terminationForInternalResponse(resp)
	_, responseStatus, incompleteDetails, responseError := responsesTerminalEventForTermination(termination)
	result := &ResponsesResponse{
		Object:            "response",
		ID:                resp.ID,
		Model:             resp.Model,
		CreatedAt:         resp.Created,
		Output:            make([]ResponsesItem, 0),
		Status:            &responseStatus,
		IncompleteDetails: incompleteDetails,
		Error:             responseError,
	}

	// Convert usage
	result.Usage = convertUsageToResponses(resp.Usage)

	// Convert choices to output items
	for _, choice := range resp.Choices {
		outputStart := len(result.Output)
		var message *model.Message
		if choice.Message != nil {
			message = choice.Message
		} else if choice.Delta != nil {
			message = choice.Delta
		}

		if message == nil {
			continue
		}
		if message.Refusal != "" {
			result.Output = append(result.Output, ResponsesItem{
				ID:     generateItemID(),
				Type:   "message",
				Role:   "assistant",
				Status: lo.ToPtr("completed"),
				Content: &ResponsesInput{Items: []ResponsesItem{{
					Type:    "refusal",
					Refusal: message.Refusal,
				}}},
			})
		}

		// Handle reasoning content
		if message.ReasoningContent != nil && *message.ReasoningContent != "" {
			result.Output = append(result.Output, ResponsesItem{
				ID:     generateItemID(),
				Type:   "reasoning",
				Status: lo.ToPtr("completed"),
				Summary: []ResponsesReasoningSummary{
					{
						Type: "summary_text",
						Text: *message.ReasoningContent,
					},
				},
			})
		}

		if len(message.ResponseOutputOrder) > 0 {
			orderedItems, err := responseItemsFromMessageOutputOrder(message, termination)
			if err != nil {
				return nil, err
			}
			result.Output = append(result.Output, orderedItems...)
			continue
		}

		// Handle tool calls
		if len(message.ToolCalls) > 0 {
			for _, toolCall := range message.ToolCalls {
				itemID := toolCall.ID
				if toolCall.ResponseItem != nil && toolCall.ResponseItem.ID != "" {
					itemID = toolCall.ResponseItem.ID
				}
				result.Output = append(result.Output, ResponsesItem{
					ID:        itemID,
					Type:      "function_call",
					CallID:    toolCall.ID,
					Name:      toolCall.Function.Name,
					Arguments: toolCall.Function.Arguments,
					Status:    responseToolStatus(&toolCall, termination),
				})
			}
		}
		for _, image := range message.ImageGenerationCalls {
			result.Output = append(result.Output, responseItemForImageCall(image))
		}

		// Handle text content
		if message.Content.Content != nil && *message.Content.Content != "" {
			text := *message.Content.Content
			result.Output = append(result.Output, ResponsesItem{
				ID:   generateItemID(),
				Type: "message",
				Role: "assistant",
				Content: &ResponsesInput{
					Items: []ResponsesItem{
						{
							Type:        "output_text",
							Text:        &text,
							Annotations: &[]ResponsesAnnotation{},
						},
					},
				},
				Status: lo.ToPtr("completed"),
			})
		}
		if len(message.Content.MultipleContent) > 0 || len(message.Images) > 0 {
			contentItems := make([]ResponsesItem, 0)
			flushTextItems := func() {
				if len(contentItems) > 0 {
					result.Output = append(result.Output, ResponsesItem{
						ID: generateItemID(), Type: "message", Role: "assistant",
						Content: &ResponsesInput{Items: contentItems}, Status: lo.ToPtr("completed"),
					})
					contentItems = nil
				}
			}

			for _, part := range appendFinalContentParts(nil, message.Content.MultipleContent, message.Images) {
				switch part.Type {
				case "text":
					if part.Text != nil {
						text := *part.Text
						contentItems = append(contentItems, ResponsesItem{
							Type:        "output_text",
							Text:        &text,
							Annotations: &[]ResponsesAnnotation{},
						})
					}
				case "image_url":
					if part.ImageURL != nil {
						flushTextItems()
						item, err := responseItemForImage(part)
						if err != nil {
							return nil, err
						}
						result.Output = append(result.Output, item)
					}
				}
			}

			flushTextItems()
		}
		sortNativeResponseItems(result.Output[outputStart:], message)
		if message.Refusal != "" {
			sort.SliceStable(result.Output[outputStart:], func(left, right int) bool {
				leftIndex, leftHasIndex := responseItemOrder(result.Output[outputStart+left], message)
				rightIndex, rightHasIndex := responseItemOrder(result.Output[outputStart+right], message)
				if leftHasIndex != rightHasIndex {
					return leftHasIndex
				}
				return leftIndex < rightIndex
			})
		}
	}

	// Preserve a provider-level no-candidate terminal result as output: [].
	// Creating an empty assistant message here would falsely claim that a model
	// output item existed when a prompt block stopped generation before it began.
	hasResponseLevelNoCandidateTermination := len(resp.Choices) == 0 && resp.Termination.HasCause()
	if len(result.Output) == 0 && !hasResponseLevelNoCandidateTermination {
		emptyText := ""
		result.Output = []ResponsesItem{
			{
				ID:   generateItemID(),
				Type: "message",
				Role: "assistant",
				Content: &ResponsesInput{
					Items: []ResponsesItem{
						{
							Type: "output_text",
							Text: &emptyText,
						},
					},
				},
				Status: result.Status,
			},
		}
	}

	return result, nil
}

func responseItemOrder(item ResponsesItem, message *model.Message) (int, bool) {
	for _, tool := range message.ToolCalls {
		if tool.ResponseItem != nil && tool.ResponseItem.ID == item.ID {
			return tool.Index, true
		}
	}
	for _, image := range message.ImageGenerationCalls {
		if image.ItemID == item.ID {
			return image.OutputIndex, true
		}
	}
	for _, part := range appendFinalContentParts(nil, message.Content.MultipleContent, message.Images) {
		if part.GeneratedImage != nil && part.GeneratedImage.ItemID == item.ID {
			return part.GeneratedImage.OutputIndex, true
		}
	}
	return 0, false
}

func terminationForInternalResponse(response *model.InternalLLMResponse) model.TerminationMetadata {
	if response == nil {
		return model.TerminationMetadata{
			Cause:          model.TerminationCauseError,
			ProviderReason: "missing_response",
		}
	}
	if response.Termination.HasCause() {
		return response.Termination
	}
	for _, choice := range response.Choices {
		if choice.Termination.HasCause() {
			return choice.Termination
		}
		if choice.FinishReason != nil {
			return terminationForChatFinishReason(choice.FinishReason)
		}
	}

	return model.TerminationMetadata{
		Cause: model.TerminationCauseComplete,
	}
}

func convertUsageToResponses(usage *model.Usage) *ResponsesUsage {
	if usage == nil {
		return nil
	}

	result := &ResponsesUsage{
		InputTokens:  usage.PromptTokens,
		OutputTokens: usage.CompletionTokens,
		TotalTokens:  usage.TotalTokens,
	}

	if usage.PromptTokensDetails != nil {
		result.InputTokenDetails.CachedTokens = usage.PromptTokensDetails.CachedTokens
	}

	if usage.CompletionTokensDetails != nil {
		result.OutputTokenDetails.ReasoningTokens = usage.CompletionTokensDetails.ReasoningTokens
	}

	return result
}

func generateItemID() string {
	return fmt.Sprintf("item_%s", lo.RandomString(16, lo.AlphanumericCharset))
}
