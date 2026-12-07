package openai

import (
	"fmt"

	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/samber/lo"
)

func responsesImageContent(item ResponsesItem, outputIndex int) model.MessageContentPart {
	format := "png"
	if item.OutputFormat != nil && *item.OutputFormat != "" {
		format = *item.OutputFormat
	}
	image := responsesImageMetadata(item, outputIndex)
	part := model.MessageContentPart{GeneratedImage: &image}
	if item.Result != nil && *item.Result != "" {
		part.Type = "image_url"
		part.ImageURL = &model.ImageURL{URL: "data:image/" + format + ";base64," + *item.Result}
	}
	return part
}

func responsesImageMetadata(item ResponsesItem, outputIndex int) model.GeneratedImage {
	return model.GeneratedImage{
		ItemID: item.ID, OutputIndex: outputIndex, Status: item.Status,
		Background: item.Background, OutputFormat: item.OutputFormat,
		Quality: item.Quality, Size: item.Size, RevisedPrompt: item.RevisedPrompt,
		Error: item.Error,
	}
}

func appendImageItemToMessage(message *model.Message, part model.MessageContentPart) {
	if part.ImageURL == nil {
		message.ImageGenerationCalls = append(message.ImageGenerationCalls, *part.GeneratedImage)
	} else {
		message.Content.MultipleContent = append(message.Content.MultipleContent, part)
	}
}

func (o *ResponseOutbound) rememberImageItem(index int, item ResponsesItem) {
	if o.imageItems == nil {
		o.imageItems = make(map[int]ResponsesItem)
		o.imageDone = make(map[int]bool)
	}
	previous := o.imageItems[index]
	if item.ID == "" {
		item.ID = previous.ID
	}
	if item.OutputFormat == nil {
		item.OutputFormat = previous.OutputFormat
	}
	if item.Background == nil {
		item.Background = previous.Background
	}
	if item.Quality == nil {
		item.Quality = previous.Quality
	}
	if item.Size == nil {
		item.Size = previous.Size
	}
	if item.RevisedPrompt == nil {
		item.RevisedPrompt = previous.RevisedPrompt
	}
	if item.Error == nil {
		item.Error = previous.Error
	}
	o.imageItems[index] = item
}

func (o *ResponseOutbound) finishImageItem(index int, item ResponsesItem) (model.MessageContentPart, bool, error) {
	previous := o.imageItems[index]
	if previous.ID != "" && item.ID != "" && previous.ID != item.ID {
		return model.MessageContentPart{}, false, fmt.Errorf("Responses image item identity changed at output_index %d", index)
	}
	if o.imageDone[index] {
		if item.Result != nil && previous.Result != nil && *item.Result != *previous.Result {
			return model.MessageContentPart{}, false, fmt.Errorf("Responses final image changed at output_index %d", index)
		}
		return model.MessageContentPart{}, false, nil
	}
	if item.Status == nil {
		item.Status = lo.ToPtr("completed")
	}
	o.rememberImageItem(index, item)
	item = o.imageItems[index]
	if item.Status != nil && *item.Status != "completed" && *item.Status != "failed" && *item.Status != "incomplete" {
		return model.MessageContentPart{}, false, fmt.Errorf("Responses image result has nonterminal status %q at output_index %d", *item.Status, index)
	}
	o.imageDone[index] = true
	return responsesImageContent(item, index), true, nil
}

func (o *ResponseOutbound) appendTerminalImages(resp *model.InternalLLMResponse, terminal *ResponsesResponse) error {
	if terminal == nil {
		return nil
	}
	if terminal.ID != "" {
		resp.ID = terminal.ID
	}
	if terminal.Model != "" {
		resp.Model = terminal.Model
	}
	resp.Created = terminal.CreatedAt
	message := &model.Message{Role: "assistant"}
	for index, item := range terminal.Output {
		if item.Type != "image_generation_call" {
			continue
		}
		if item.Status == nil {
			item.Status = terminal.Status
		}
		part, ok, err := o.finishImageItem(index, item)
		if err != nil {
			return err
		}
		if ok {
			appendImageItemToMessage(message, part)
		}
	}
	if len(message.Content.MultipleContent) > 0 || len(message.ImageGenerationCalls) > 0 {
		resp.Choices[0].Delta = message
	}
	return nil
}

func (o *ResponseOutbound) validateImageIdentity(index int, itemID string) error {
	if previous := o.imageItems[index]; previous.ID != "" && itemID != "" && previous.ID != itemID {
		return fmt.Errorf("Responses image item identity changed at output_index %d", index)
	}
	return nil
}
