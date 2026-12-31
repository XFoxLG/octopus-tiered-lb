package openai

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/samber/lo"
)

// Terminal snapshots can introduce images and function calls together. Their
// separate internal representations still refer to the same source output list.
func (i *ResponseInbound) handleNativeOutput(message *model.Message) ([][]byte, error) {
	type outputDelta struct {
		index int
		part  *model.MessageContentPart
		image *model.GeneratedImage
		tool  *model.ToolCall
	}
	var indexed []outputDelta
	var ordinaryContent []model.MessageContentPart
	var ordinaryTools []model.ToolCall
	for _, group := range [][]model.MessageContentPart{message.Content.MultipleContent, message.Images} {
		for _, part := range group {
			if part.GeneratedImage == nil {
				ordinaryContent = append(ordinaryContent, part)
			} else {
				indexed = append(indexed, outputDelta{index: part.GeneratedImage.OutputIndex, part: &part})
			}
		}
	}
	for _, image := range message.ImageGenerationCalls {
		indexed = append(indexed, outputDelta{index: image.OutputIndex, image: &image})
	}
	for _, tool := range message.ToolCalls {
		if tool.ResponseItem == nil {
			ordinaryTools = append(ordinaryTools, tool)
		} else {
			indexed = append(indexed, outputDelta{index: tool.Index, tool: &tool})
		}
	}
	sort.SliceStable(indexed, func(a, b int) bool { return indexed[a].index < indexed[b].index })
	events, err := i.handleImageContent(ordinaryContent)
	if err != nil {
		return nil, err
	}
	for _, delta := range indexed {
		switch {
		case delta.part != nil:
			partEvents, err := i.handleImageContent([]model.MessageContentPart{*delta.part})
			if err != nil {
				return nil, err
			}
			events = append(events, partEvents...)
		case delta.image != nil:
			events = append(events, i.handleImageCalls([]model.GeneratedImage{*delta.image})...)
		case delta.tool != nil:
			events = append(events, i.handleToolCalls([]model.ToolCall{*delta.tool})...)
		}
	}
	if len(ordinaryTools) > 0 {
		events = append(events, i.handleToolCalls(ordinaryTools)...)
	}
	return events, nil
}

// Preserve source ordering for native items in buffered and aggregated results
// without assigning an upstream index to ordinary Chat/Gemini content.
func sortNativeResponseItems(items []ResponsesItem, message *model.Message) {
	indices := make(map[string]int)
	for _, tool := range message.ToolCalls {
		if tool.ResponseItem != nil && tool.ResponseItem.ID != "" {
			indices[tool.ResponseItem.ID] = tool.Index
		}
	}
	for _, image := range message.ImageGenerationCalls {
		indices[image.ItemID] = image.OutputIndex
	}
	for _, group := range [][]model.MessageContentPart{message.Content.MultipleContent, message.Images} {
		for _, part := range group {
			if image := part.GeneratedImage; image != nil {
				indices[image.ItemID] = image.OutputIndex
			}
		}
	}
	var positions []int
	var native []ResponsesItem
	for pos, item := range items {
		if _, ok := indices[item.ID]; ok {
			positions = append(positions, pos)
			native = append(native, item)
		}
	}
	sort.SliceStable(native, func(a, b int) bool { return indices[native[a].ID] < indices[native[b].ID] })
	for pos, item := range native {
		items[positions[pos]] = item
	}
}

// responseItemsFromMessageOutputOrder renders text runs between source tool calls.
// Anthropic non-stream responses retain these entries before flattening text.
func responseItemsFromMessageOutputOrder(message *model.Message, termination model.TerminationMetadata) ([]ResponsesItem, error) {
	items := make([]ResponsesItem, 0, len(message.ResponseOutputOrder))
	var pendingText strings.Builder
	flushText := func() {
		if pendingText.Len() == 0 {
			return
		}
		text := pendingText.String()
		items = append(items, ResponsesItem{
			ID:   generateItemID(),
			Type: "message",
			Role: "assistant",
			Content: &ResponsesInput{Items: []ResponsesItem{{
				Type:        "output_text",
				Text:        &text,
				Annotations: &[]ResponsesAnnotation{},
			}}},
			Status: lo.ToPtr("completed"),
		})
		pendingText.Reset()
	}

	for _, entry := range message.ResponseOutputOrder {
		switch entry.Kind {
		case model.ResponseOutputOrderText:
			pendingText.WriteString(entry.Text)
		case model.ResponseOutputOrderToolCall:
			toolCallIndex := entry.ToolCallIndex
			if toolCallIndex < 0 || toolCallIndex >= len(message.ToolCalls) {
				return nil, fmt.Errorf("response output order references tool call index %d outside %d calls", toolCallIndex, len(message.ToolCalls))
			}
			flushText()
			toolCall := message.ToolCalls[toolCallIndex]
			itemID := toolCall.ID
			if toolCall.ResponseItem != nil && toolCall.ResponseItem.ID != "" {
				itemID = toolCall.ResponseItem.ID
			}
			items = append(items, ResponsesItem{
				ID:        itemID,
				Type:      "function_call",
				CallID:    toolCall.ID,
				Name:      toolCall.Function.Name,
				Arguments: toolCall.Function.Arguments,
				Status:    responseToolStatus(&toolCall, termination),
			})
		default:
			return nil, fmt.Errorf("response output order contains unsupported kind %d", entry.Kind)
		}
	}
	flushText()
	return items, nil
}
