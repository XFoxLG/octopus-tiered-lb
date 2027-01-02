package anthropic

import (
	"reflect"
	"testing"

	anthropicModel "github.com/lingyuins/octopus/internal/transformer/inbound/anthropic"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestConvertResponsesToAnthropicDropsUnpairedToolItems(t *testing.T) {
	callA := responsesToolCall("call_a", "SF")
	resultA := responsesToolResult("call_a", "sunny")
	cases := []struct {
		name     string
		messages []model.Message
	}{
		{
			name: "orphan function output",
			messages: []model.Message{
				responsesUserMessage("Check both cities."),
				{Role: "assistant", ToolCalls: []model.ToolCall{callA}},
				resultA,
				responsesToolResult("call_orphan", "unmatched result"),
			},
		},
		{
			name: "dangling function call",
			messages: []model.Message{
				responsesUserMessage("Check both cities."),
				{Role: "assistant", ToolCalls: []model.ToolCall{callA}},
				resultA,
				{Role: "assistant", ToolCalls: []model.ToolCall{responsesToolCall("call_dangling", "NY")}},
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			request := convertToAnthropicRequest(responsesRequest(testCase.messages))
			if got := anthropicToolIDs(request.Messages, "tool_use"); !reflect.DeepEqual(got, []string{"call_a"}) {
				t.Fatalf("tool_use IDs = %v, want [call_a], messages = %+v", got, request.Messages)
			}
			assertToolIDs(t, request.Messages, "tool_result", []string{"call_a"})
		})
	}
}

func TestConvertResponsesToAnthropicKeepsOnlyAnsweredCallFromParallelTurn(t *testing.T) {
	callA := responsesToolCall("call_a", "SF")
	callB := responsesToolCall("call_b", "NY")
	messages := []model.Message{
		responsesUserMessage("Check both cities."),
		{Role: "assistant", ToolCalls: []model.ToolCall{callA, callB}},
		responsesToolResult("call_a", "sunny"),
	}
	request := convertToAnthropicRequest(responsesRequest(messages))

	assertToolIDs(t, request.Messages, "tool_use", []string{"call_a"})
	assertToolIDs(t, request.Messages, "tool_result", []string{"call_a"})
	if len(messages[1].ToolCalls) != 2 {
		t.Fatalf("input parallel tool calls were modified: %+v", messages[1].ToolCalls)
	}

	toolUseMessage := -1
	for index, message := range request.Messages {
		if len(anthropicToolIDs([]anthropicModel.MessageParam{message}, "tool_use")) > 0 {
			toolUseMessage = index
			break
		}
	}
	if toolUseMessage < 0 || toolUseMessage+1 >= len(request.Messages) {
		t.Fatalf("paired tool_use message is missing or unterminated: %+v", request.Messages)
	}
	followingMessage := request.Messages[toolUseMessage+1]
	if followingMessage.Role != "user" ||
		!reflect.DeepEqual(anthropicToolIDs([]anthropicModel.MessageParam{followingMessage}, "tool_result"), []string{"call_a"}) {
		t.Fatalf("remaining tool_use is not immediately followed by its matching result: %+v", request.Messages)
	}
}

func TestConvertResponsesToAnthropicKeepsTextAndAnsweredParallelCall(t *testing.T) {
	const assistantText = "I will check both cities."
	messages := []model.Message{
		responsesUserMessage("Check both cities."),
		{Role: "assistant", Content: model.MessageContent{Content: strPtr(assistantText)}},
		{Role: "assistant", ToolCalls: []model.ToolCall{responsesToolCall("call_a", "SF")}},
		{Role: "assistant", ToolCalls: []model.ToolCall{responsesToolCall("call_b", "NY")}},
		responsesToolResult("call_a", "sunny"),
	}
	request := convertToAnthropicRequest(responsesRequest(messages))

	assertToolIDs(t, request.Messages, "tool_use", []string{"call_a"})
	assertToolIDs(t, request.Messages, "tool_result", []string{"call_a"})
	if len(messages[2].ToolCalls) != 1 || messages[2].ToolCalls[0].ID != "call_a" ||
		len(messages[3].ToolCalls) != 1 || messages[3].ToolCalls[0].ID != "call_b" {
		t.Fatalf("input parallel tool calls were modified: %+v", messages[2:4])
	}

	toolUseMessage := -1
	for index, message := range request.Messages {
		if len(anthropicToolIDs([]anthropicModel.MessageParam{message}, "tool_use")) > 0 {
			toolUseMessage = index
			break
		}
	}
	if toolUseMessage < 0 || toolUseMessage+1 >= len(request.Messages) {
		t.Fatalf("paired tool_use message is missing or unterminated: %+v", request.Messages)
	}

	assistantMessage := request.Messages[toolUseMessage]
	blocks := assistantMessage.Content.MultipleContent
	if assistantMessage.Role != "assistant" || len(blocks) != 2 ||
		blocks[0].Type != "text" || blocks[0].Text == nil || *blocks[0].Text != assistantText {
		t.Fatalf("assistant text was not preserved before the paired tool call: %+v", assistantMessage)
	}
	toolCall := blocks[1]
	if toolCall.Type != "tool_use" || toolCall.ID != "call_a" || toolCall.Name == nil || *toolCall.Name != "get_weather" ||
		string(toolCall.Input) != "{\"city\":\"SF\"}" {
		t.Fatalf("paired tool call details were not preserved: %+v", toolCall)
	}

	resultMessage := request.Messages[toolUseMessage+1]
	if resultMessage.Role != "user" || len(resultMessage.Content.MultipleContent) != 1 {
		t.Fatalf("paired tool result did not immediately follow its call: %+v", request.Messages)
	}
	result := resultMessage.Content.MultipleContent[0]
	if result.Type != "tool_result" || result.ToolUseID == nil || *result.ToolUseID != "call_a" ||
		result.Content == nil || result.Content.Content == nil || *result.Content.Content != "sunny" {
		t.Fatalf("paired tool result details were not preserved: %+v", result)
	}
}

func TestConvertResponsesToAnthropicPairsParallelCallsAcrossInterleavedMessages(t *testing.T) {
	messages := []model.Message{
		responsesUserMessage("Check both cities."),
		{Role: "assistant", ToolCalls: []model.ToolCall{responsesToolCall("call_a", "SF")}},
		{Role: "assistant", ToolCalls: []model.ToolCall{responsesToolCall("call_b", "NY")}},
		responsesUserMessage("Approved command prefix saved."),
		responsesToolResult("call_a", "sunny"),
		responsesToolResult("call_b", "cloudy"),
	}
	request := convertToAnthropicRequest(responsesRequest(messages))

	assertToolIDs(t, request.Messages, "tool_use", []string{"call_a", "call_b"})
	assertToolIDs(t, request.Messages, "tool_result", []string{"call_a", "call_b"})
	if len(messages[1].ToolCalls) != 1 || len(messages[2].ToolCalls) != 1 {
		t.Fatalf("input tool calls were modified: %+v", messages[1:3])
	}
	if !anthropicMessageHasText(request.Messages, "Approved command prefix saved.") {
		t.Fatal("interleaved user content was lost")
	}

	toolUseMessage := -1
	for index, message := range request.Messages {
		if len(anthropicToolIDs([]anthropicModel.MessageParam{message}, "tool_use")) > 0 {
			toolUseMessage = index
			break
		}
	}
	if toolUseMessage < 0 || toolUseMessage+1 >= len(request.Messages) {
		t.Fatalf("paired tool_use message is missing or unterminated: %+v", request.Messages)
	}
	followingMessage := request.Messages[toolUseMessage+1]
	if followingMessage.Role != "user" ||
		!reflect.DeepEqual(anthropicToolIDs([]anthropicModel.MessageParam{followingMessage}, "tool_result"), []string{"call_a", "call_b"}) {
		t.Fatalf("parallel tool_use blocks are not immediately followed by their results: %+v", request.Messages)
	}
}

func TestConvertNonResponsesToAnthropicPreservesExistingToolHistory(t *testing.T) {
	request := convertToAnthropicRequest(&model.InternalLLMRequest{
		Model: "claude-sonnet-4-5",
		Messages: []model.Message{
			responsesUserMessage("Check this city."),
			responsesToolResult("call_orphan", "unmatched result"),
		},
	})

	assertToolIDs(t, request.Messages, "tool_result", []string{"call_orphan"})
}

func responsesRequest(messages []model.Message) *model.InternalLLMRequest {
	return &model.InternalLLMRequest{
		Model:        "claude-sonnet-4-5",
		RawAPIFormat: model.APIFormatOpenAIResponse,
		Messages:     messages,
	}
}

func responsesUserMessage(content string) model.Message {
	return model.Message{
		Role:    "user",
		Content: model.MessageContent{Content: strPtr(content)},
	}
}

func responsesToolCall(id, city string) model.ToolCall {
	return model.ToolCall{
		ID:   id,
		Type: "function",
		Function: model.FunctionCall{
			Name:      "get_weather",
			Arguments: "{\"city\":\"" + city + "\"}",
		},
	}
}

func responsesToolResult(id, content string) model.Message {
	return model.Message{
		Role:       "tool",
		ToolCallID: strPtr(id),
		Content:    model.MessageContent{Content: strPtr(content)},
	}
}

func assertToolIDs(t *testing.T, messages []anthropicModel.MessageParam, blockType string, want []string) {
	t.Helper()
	if got := anthropicToolIDs(messages, blockType); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s IDs = %v, want %v", blockType, got, want)
	}
}

func anthropicToolIDs(messages []anthropicModel.MessageParam, blockType string) []string {
	var ids []string
	for _, message := range messages {
		for _, block := range message.Content.MultipleContent {
			if block.Type == "tool_use" && blockType == "tool_use" {
				ids = append(ids, block.ID)
			}
			if block.Type == "tool_result" && blockType == "tool_result" && block.ToolUseID != nil {
				ids = append(ids, *block.ToolUseID)
			}
		}
	}
	return ids
}

func anthropicMessageHasText(messages []anthropicModel.MessageParam, text string) bool {
	for _, message := range messages {
		for _, block := range message.Content.MultipleContent {
			if block.Type == "text" && block.Text != nil && *block.Text == text {
				return true
			}
		}
	}
	return false
}
