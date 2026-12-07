package openai

import (
	"fmt"
	"strings"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

func responseToolItemMetadata(item ResponsesItem) *model.ResponseToolCallItem {
	return &model.ResponseToolCallItem{ID: item.ID, Status: item.Status}
}

func (o *ResponseOutbound) rememberToolItem(index int, item ResponsesItem) {
	if o.toolItems == nil {
		o.toolItems = make(map[int]ResponsesItem)
	}
	previous := o.toolItems[index]
	if item.ID == "" {
		item.ID = previous.ID
	}
	if item.CallID == "" {
		item.CallID = previous.CallID
	}
	if item.Name == "" {
		item.Name = previous.Name
	}
	if item.Status == nil {
		item.Status = previous.Status
	}
	o.toolItems[index] = item
}

// Item snapshots contain complete arguments; only a not-yet-delivered suffix
// may be added to the existing argument deltas.
func (o *ResponseOutbound) finishToolItem(index int, item ResponsesItem) (model.ToolCall, error) {
	previous := o.toolItems[index]
	if previous.Name != "" && item.Name != "" && previous.Name != item.Name {
		return model.ToolCall{}, fmt.Errorf("Responses tool name changed at output_index %d", index)
	}
	if !strings.HasPrefix(item.Arguments, previous.Arguments) {
		return model.ToolCall{}, fmt.Errorf("Responses tool arguments changed at output_index %d", index)
	}
	remaining := strings.TrimPrefix(item.Arguments, previous.Arguments)
	o.rememberToolItem(index, item)
	item = o.toolItems[index]
	tool := model.ToolCall{Index: index, ID: item.CallID, Type: "function", ResponseItem: responseToolItemMetadata(item),
		Function: model.FunctionCall{Arguments: remaining}}
	if previous.Name == "" {
		tool.Function.Name = item.Name
	}
	return tool, nil
}

func (o *ResponseOutbound) appendTerminalTools(resp *model.InternalLLMResponse, terminal *ResponsesResponse) error {
	if terminal == nil {
		return nil
	}
	for index, item := range terminal.Output {
		if item.Type != "function_call" {
			continue
		}
		tool, err := o.finishToolItem(index, item)
		if err != nil {
			return err
		}
		if resp.Choices[0].Delta == nil {
			resp.Choices[0].Delta = &model.Message{Role: "assistant"}
		}
		resp.Choices[0].Delta.ToolCalls = append(resp.Choices[0].Delta.ToolCalls, tool)
	}
	return nil
}
