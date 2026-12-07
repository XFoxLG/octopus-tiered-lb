package openai

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/utils/xurl"
	"github.com/samber/lo"
)

type responseImageItem struct {
	item        ResponsesItem
	outputIndex int
	done        bool
}

func responseItemForImage(part model.MessageContentPart) (ResponsesItem, error) {
	data := xurl.ParseDataURL(part.ImageURL.URL)
	if data == nil || !data.IsBase64 || !strings.HasPrefix(data.MediaType, "image/") {
		return ResponsesItem{}, fmt.Errorf("cannot convert image_url to Responses image_generation_call: expected a base64 image data URL")
	}
	item := ResponsesItem{
		Type: "image_generation_call", Result: &data.Data,
		Status: lo.ToPtr("completed"), OutputFormat: lo.ToPtr(strings.TrimPrefix(data.MediaType, "image/")),
	}
	if image := part.GeneratedImage; image != nil {
		item.ID = image.ItemID
		if image.Status != nil {
			item.Status = image.Status
		}
		if image.OutputFormat != nil {
			item.OutputFormat = image.OutputFormat
		}
		item.Background, item.Quality, item.Size, item.RevisedPrompt = image.Background, image.Quality, image.Size, image.RevisedPrompt
		item.Error = image.Error
	}
	if item.ID == "" {
		item.ID = generateItemID()
	}
	return item, nil
}

func responseItemForImageCall(image model.GeneratedImage) ResponsesItem {
	return ResponsesItem{ID: image.ItemID, Type: "image_generation_call", Status: image.Status,
		Background: image.Background, OutputFormat: image.OutputFormat, Quality: image.Quality,
		Size: image.Size, RevisedPrompt: image.RevisedPrompt, Error: image.Error}
}

func (i *ResponseInbound) handleImageCalls(calls []model.GeneratedImage) [][]byte {
	var events [][]byte
	for _, image := range calls {
		if i.imageItems == nil {
			i.imageItems = make(map[string]*responseImageItem)
		}
		key := generatedImageKey(&image)
		state := i.imageItems[key]
		item := responseItemForImageCall(image)
		if state == nil {
			events = append(events, i.closeMessageItem()...)
			events = append(events, i.closeReasoningItem()...)
			state = &responseImageItem{item: item, outputIndex: i.outputIndex}
			i.imageItems[key] = state
			i.outputIndex++
			added := item
			added.Status = lo.ToPtr("in_progress")
			events = append(events, i.enqueueEvent(&ResponsesStreamEvent{Type: "response.output_item.added", OutputIndex: &state.outputIndex, Item: &added}))
		}
		if !state.done {
			state.item = item
			if !image.IsTerminal() {
				continue
			}
			state.done = true
			i.rememberCompletedItem(state.outputIndex, item)
			events = append(events, i.enqueueEvent(&ResponsesStreamEvent{Type: "response.output_item.done", OutputIndex: &state.outputIndex, Item: &item}))
		}
	}
	return events
}

func responseToolStatus(tool *model.ToolCall, termination model.TerminationMetadata) *string {
	if tool.ResponseItem != nil && tool.ResponseItem.Status != nil && *tool.ResponseItem.Status != "in_progress" {
		return tool.ResponseItem.Status
	}
	_, status, _, _ := responsesTerminalEventForTermination(termination)
	return &status
}

func generatedImageKey(image *model.GeneratedImage) string {
	if image.ItemID != "" {
		return "id:" + image.ItemID
	}
	return fmt.Sprintf("index:%d", image.OutputIndex)
}

func hasImagePreview(parts []model.MessageContentPart) bool {
	for _, part := range parts {
		if part.GeneratedImage != nil && part.GeneratedImage.PartialImageIndex != nil {
			return true
		}
	}
	return false
}

// Preview frames remain available to Responses clients, but are not independent
// final images in the complete response used by logs and usage accounting.
func appendFinalContentParts(dst []model.MessageContentPart, groups ...[]model.MessageContentPart) []model.MessageContentPart {
	for _, parts := range groups {
		for _, part := range parts {
			if image := part.GeneratedImage; image != nil {
				if image.PartialImageIndex != nil {
					continue
				}
				duplicate := false
				for _, existing := range dst {
					if existing.GeneratedImage != nil && generatedImageKey(existing.GeneratedImage) == generatedImageKey(image) {
						duplicate = true
						break
					}
				}
				if duplicate {
					continue
				}
			}
			dst = append(dst, part)
		}
	}
	return dst
}

func appendFinalImageCalls(dst []model.GeneratedImage, calls []model.GeneratedImage) []model.GeneratedImage {
	for _, call := range calls {
		if call.IsTerminal() {
			dst = append(dst, call)
		}
	}
	return dst
}

func (i *ResponseInbound) handleImageContent(groups ...[]model.MessageContentPart) ([][]byte, error) {
	var events [][]byte
	for _, parts := range groups {
		for _, part := range parts {
			if part.Type == "text" && part.Text != nil && *part.Text != "" {
				events = append(events, i.handleTextContent(part.Text)...)
				continue
			}
			if part.Type != "image_url" || part.ImageURL == nil {
				continue
			}
			item, err := responseItemForImage(part)
			if err != nil {
				return nil, err
			}
			key := "id:" + item.ID
			if part.GeneratedImage != nil {
				key = generatedImageKey(part.GeneratedImage)
			}
			if i.imageItems == nil {
				i.imageItems = make(map[string]*responseImageItem)
			}
			state := i.imageItems[key]
			if state == nil {
				events = append(events, i.closeMessageItem()...)
				events = append(events, i.closeReasoningItem()...)
				state = &responseImageItem{item: item, outputIndex: i.outputIndex}
				i.imageItems[key] = state
				i.outputIndex++
				added := item
				added.Result = nil
				added.Status = lo.ToPtr("in_progress")
				events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
					Type: "response.output_item.added", OutputIndex: &state.outputIndex, Item: &added,
				}))
			}
			if state.done {
				continue
			}
			item.ID = state.item.ID
			if image := part.GeneratedImage; image != nil && image.PartialImageIndex != nil {
				events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
					Type: "response.image_generation_call.partial_image", ItemID: &item.ID, OutputIndex: &state.outputIndex,
					PartialImageB64: *item.Result, PartialImageIndex: image.PartialImageIndex,
					Background: item.Background, OutputFormat: item.OutputFormat, Quality: item.Quality, Size: item.Size,
				}))
				continue
			}
			state.item, state.done = item, true
			i.rememberCompletedItem(state.outputIndex, item)
			events = append(events, i.enqueueEvent(&ResponsesStreamEvent{
				Type: "response.output_item.done", OutputIndex: &state.outputIndex, Item: &item,
			}))
		}
	}
	return events, nil
}

func (i *ResponseInbound) rememberCompletedItem(index int, item ResponsesItem) {
	if i.completedItems == nil {
		i.completedItems = make(map[int]ResponsesItem)
	}
	i.completedItems[index] = item
}

func (i *ResponseInbound) completedOutputItems() []ResponsesItem {
	indices := make([]int, 0, len(i.completedItems))
	for index := range i.completedItems {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	items := make([]ResponsesItem, 0, len(indices))
	for _, index := range indices {
		items = append(items, i.completedItems[index])
	}
	return items
}
