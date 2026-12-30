package relay

import (
	"strings"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

// Flags describe parsed content, not the absence of visible text.
func streamChunkStructure(resp *model.InternalLLMResponse) bool {
	if streamChunkReasoningBytes(resp) > 0 || streamChunkHasEffectiveOutput(resp) {
		return false
	}
	for _, choice := range resp.Choices {
		if choice.Delta != nil && (choice.Delta.Role != "" || len(choice.Delta.ToolCalls) > 0 || len(choice.Delta.ImageGenerationCalls) > 0 || choice.Delta.ReasoningSignature != nil) {
			return true
		}
	}
	return false
}
func streamChunkIsEmptyControl(resp *model.InternalLLMResponse) bool {
	if resp == nil || resp.Usage != nil || resp.Error != nil || resp.SawTerminalEvent || resp.Termination.HasCause() || resp.Object == "[DONE]" {
		return false
	}
	if len(resp.Choices) == 0 {
		return true
	}
	for _, choice := range resp.Choices {
		if choice.FinishReason != nil || choice.Termination.HasCause() || choice.Logprobs != nil {
			return false
		}
		d := choice.Delta
		if d == nil || d.Role != "" || d.GetReasoningContent() != "" || d.ReasoningSignature != nil || d.Refusal != "" || len(d.ToolCalls) > 0 || len(d.Images) > 0 || len(d.ImageGenerationCalls) > 0 || d.Audio != nil || len(d.Annotations) > 0 || d.ErrorMessage != "" || multipleContentHasOutput(d.Content.MultipleContent) || (d.Content.Content != nil && strings.TrimSpace(*d.Content.Content) != "") {
			return false
		}
	}
	return true
}
func streamChunkHasEffectiveOutput(resp *model.InternalLLMResponse) bool {
	return streamChunkHasOutput(resp, true)
}

func multipleContentHasOutput(parts []model.MessageContentPart) bool {
	for _, part := range parts {
		if (part.Type == "text" || part.Type == "output_text") && part.Text != nil {
			if strings.TrimSpace(*part.Text) != "" {
				return true
			}
			continue
		}
		return true
	}
	return false
}

func streamChunkHasOutput(resp *model.InternalLLMResponse, includeImagePreviews bool) bool {
	if resp == nil {
		return false
	}
	for _, c := range resp.Choices {
		d := c.Delta
		if d == nil {
			continue
		}
		if d.Content.Content != nil && strings.TrimSpace(*d.Content.Content) != "" {
			return true
		}
		if d.Audio != nil || d.Refusal != "" {
			return true
		}
		for _, parts := range [][]model.MessageContentPart{d.Content.MultipleContent, d.Images} {
			for _, part := range parts {
				if includeImagePreviews || part.GeneratedImage == nil || part.GeneratedImage.PartialImageIndex == nil {
					if (part.Type == "text" || part.Type == "output_text") && part.Text != nil && strings.TrimSpace(*part.Text) == "" {
						continue
					}
					return true
				}
			}
		}
		for _, tool := range d.ToolCalls {
			if tool.Function.Arguments != "" {
				return true
			}
		}
	}
	return false
}
