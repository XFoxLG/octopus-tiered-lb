package anthropic

import (
	"context"
	"encoding/json"

	anthropicModel "github.com/lingyuins/octopus/internal/transformer/inbound/anthropic"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

type automaticCachingContextKey struct{}

func clientTopLevelCacheControl(request *model.InternalLLMRequest) *anthropicModel.CacheControl {
	if request.AnthropicCacheControl != nil {
		return convertCacheControl(request.AnthropicCacheControl)
	}
	var value struct {
		CacheControl *anthropicModel.CacheControl `json:"cache_control"`
	}
	if len(request.RawRequest) > 0 && json.Unmarshal(request.RawRequest, &value) == nil {
		return value.CacheControl
	}
	return nil
}

// WithAutomaticCaching scopes channel opt-in to one outbound request. The
// passthrough adapter forwards its original body without reading this option.
func WithAutomaticCaching(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, automaticCachingContextKey{}, enabled)
}

func preserveMessageCacheControl(blocks []anthropicModel.MessageContentBlock, control *model.CacheControl) {
	if control == nil || len(blocks) == 0 || containsMessageCacheControl(blocks, control) {
		return
	}
	if blocks[len(blocks)-1].CacheControl == nil {
		blocks[len(blocks)-1].CacheControl = convertCacheControl(control)
	}
}

func containsMessageCacheControl(blocks []anthropicModel.MessageContentBlock, control *model.CacheControl) bool {
	for _, block := range blocks {
		if block.CacheControl == nil {
			continue
		}
		if block.CacheControl.Type == control.Type && block.CacheControl.TTL == control.TTL {
			return true
		}
	}
	return false
}

func applyAutomaticCaching(ctx context.Context, request *model.InternalLLMRequest, converted *anthropicModel.MessageRequest) {
	enabled, _ := ctx.Value(automaticCachingContextKey{}).(bool)
	if !enabled || hasClientCacheControl(request) {
		return
	}
	// Anthropic applies the top-level marker to the last cacheable block.
	converted.CacheControl = &anthropicModel.CacheControl{Type: "ephemeral", TTL: "5m"}
}

func hasClientCacheControl(request *model.InternalLLMRequest) bool {
	if request.AnthropicCacheControl != nil {
		return true
	}
	for _, message := range request.Messages {
		if message.CacheControl != nil {
			return true
		}
		for _, part := range message.Content.MultipleContent {
			if part.CacheControl != nil {
				return true
			}
		}
		for _, toolCall := range message.ToolCalls {
			if toolCall.CacheControl != nil {
				return true
			}
		}
	}
	for _, tool := range request.Tools {
		if tool.CacheControl != nil {
			return true
		}
	}
	// The original JSON also covers markers on request blocks and nested tool
	// results that the cross-protocol model may not represent.
	for _, raw := range [][]byte{request.RawRequest, request.ExtraBody} {
		if len(raw) == 0 {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil || containsRequestCacheControl(value) {
			return true
		}
	}
	return false
}

func containsRequestCacheControl(value any) bool {
	request, ok := value.(map[string]any)
	if !ok {
		return false
	}
	if _, exists := request["cache_control"]; exists {
		return true
	}
	for _, field := range []string{"system", "messages"} {
		if containsContentCacheControl(request[field]) {
			return true
		}
	}
	tools, _ := request["tools"].([]any)
	for _, value := range tools {
		tool, _ := value.(map[string]any)
		if _, exists := tool["cache_control"]; exists {
			return true
		}
	}
	return false
}

func containsContentCacheControl(value any) bool {
	switch value := value.(type) {
	case map[string]any:
		if _, exists := value["cache_control"]; exists {
			return true
		}
		// Content can contain nested tool-result blocks. Tool inputs, schemas,
		// and other arbitrary JSON fields are outside the marker locations.
		return containsContentCacheControl(value["content"]) || containsContentCacheControl(value["tool_calls"])
	case []any:
		for _, child := range value {
			if containsContentCacheControl(child) {
				return true
			}
		}
	}
	return false
}
