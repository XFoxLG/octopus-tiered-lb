package anthropic

import (
	"context"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestMessagesInboundGetInternalResponsePreservesSparseChoiceIndexes(t *testing.T) {
	first := "first"
	second := "second"
	inbound := &MessagesInbound{
		streamChunks: []*model.InternalLLMResponse{
			{
				ID:      "resp-id",
				Object:  "chat.completion.chunk",
				Created: 1,
				Model:   "claude-test",
				Choices: []model.Choice{
					{
						Index: 2,
						Delta: &model.Message{
							Role: "assistant",
							Content: model.MessageContent{
								Content: &second,
							},
						},
					},
				},
			},
			{
				ID:      "resp-id",
				Object:  "chat.completion.chunk",
				Created: 1,
				Model:   "claude-test",
				Choices: []model.Choice{
					{
						Index: 1,
						Delta: &model.Message{
							Role: "assistant",
							Content: model.MessageContent{
								Content: &first,
							},
						},
					},
				},
			},
		},
	}

	resp, err := inbound.GetInternalResponse(context.Background())
	if err != nil {
		t.Fatalf("GetInternalResponse() error = %v", err)
	}
	if resp == nil {
		t.Fatal("GetInternalResponse() response = nil")
	}
	if len(resp.Choices) != 2 {
		t.Fatalf("GetInternalResponse() choices len = %d, want 2", len(resp.Choices))
	}
	if resp.Choices[0].Index != 1 || resp.Choices[1].Index != 2 {
		t.Fatalf("GetInternalResponse() indexes = [%d %d], want [1 2]", resp.Choices[0].Index, resp.Choices[1].Index)
	}
	if resp.Choices[0].Message == nil || resp.Choices[0].Message.Content.Content == nil || *resp.Choices[0].Message.Content.Content != first {
		t.Fatalf("GetInternalResponse() first content = %+v, want %q", resp.Choices[0].Message, first)
	}
	if resp.Choices[1].Message == nil || resp.Choices[1].Message.Content.Content == nil || *resp.Choices[1].Message.Content.Content != second {
		t.Fatalf("GetInternalResponse() second content = %+v, want %q", resp.Choices[1].Message, second)
	}
}

func TestMessagesInboundAdaptiveThinkingPreservesOptionalEffort(t *testing.T) {
	tests := []struct {
		name       string
		output     string
		wantEffort string
	}{
		{name: "uses provider default when effort is omitted"},
		{name: "preserves explicit xhigh", output: `,"output_config":{"effort":"xhigh"}`, wantEffort: "xhigh"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"claude-sonnet-4-6","max_tokens":128,"thinking":{"type":"adaptive"}` +
				tc.output +
				`,"messages":[{"role":"user","content":"hello"}]}`
			request, err := (&MessagesInbound{}).TransformRequest(context.Background(), []byte(body))
			if err != nil {
				t.Fatalf("TransformRequest() error = %v", err)
			}
			if !request.AdaptiveThinking || !request.ReasoningExplicit {
				t.Fatalf("adaptive intent = adaptive:%t explicit:%t, want both true", request.AdaptiveThinking, request.ReasoningExplicit)
			}
			if request.ReasoningEffort != tc.wantEffort {
				t.Fatalf("reasoning effort = %q, want %q", request.ReasoningEffort, tc.wantEffort)
			}
		})
	}
}

func TestMessagesInboundTransformStreamFinishesWithoutUsage(t *testing.T) {
	finishReason := "length"
	inbound := &MessagesInbound{}
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &finishReason,
			Termination: model.TerminationMetadata{
				Cause: model.TerminationCausePauseTurn,
			},
		}},
	})
	if err != nil {
		t.Fatalf("transform stream: %v", err)
	}

	donePayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{Object: "[DONE]"})
	if err != nil {
		t.Fatalf("finalize stream: %v", err)
	}
	streamText := string(streamPayload) + string(donePayload)
	if !strings.Contains(streamText, `"type":"message_delta"`) {
		t.Fatalf("stream payload lacks message_delta: %s", streamText)
	}
	if !strings.Contains(streamText, `"stop_reason":"pause_turn"`) {
		t.Fatalf("stream payload lacks pause_turn: %s", streamText)
	}
	if !strings.Contains(streamText, `"type":"message_stop"`) {
		t.Fatalf("stream payload lacks message_stop: %s", streamText)
	}
}

func TestMessagesInboundTransformResponsePreservesStopSequence(t *testing.T) {
	finishReason := "stop"
	inbound := &MessagesInbound{}
	responsePayload, err := inbound.TransformResponse(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion",
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &finishReason,
			Termination: model.TerminationMetadata{
				Cause:        model.TerminationCauseStopSequence,
				StopSequence: "<END>",
			},
		}},
	})
	if err != nil {
		t.Fatalf("transform response: %v", err)
	}

	var anthropicResponse Message
	if err := transformer.Unmarshal(responsePayload, &anthropicResponse); err != nil {
		t.Fatalf("decode response payload: %v", err)
	}
	if anthropicResponse.StopReason == nil || *anthropicResponse.StopReason != "stop_sequence" {
		t.Fatalf("stop reason = %v, want stop_sequence", anthropicResponse.StopReason)
	}
	if anthropicResponse.StopSequence == nil || *anthropicResponse.StopSequence != "<END>" {
		t.Fatalf("stop sequence = %v, want <END>", anthropicResponse.StopSequence)
	}
}

func TestMessagesInboundTransformResponseMapsRefusal(t *testing.T) {
	finishReason := "stop"
	inbound := &MessagesInbound{}
	responsePayload, err := inbound.TransformResponse(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion",
		Choices: []model.Choice{{
			Index:        0,
			Message:      &model.Message{Role: "assistant", Refusal: "I cannot help with that request."},
			FinishReason: &finishReason,
		}},
		Usage: &model.Usage{PromptTokens: 12, CompletionTokens: 7, TotalTokens: 19},
	})
	if err != nil {
		t.Fatalf("TransformResponse() error = %v", err)
	}

	var response Message
	if err := transformer.Unmarshal(responsePayload, &response); err != nil {
		t.Fatalf("decode response payload: %v", err)
	}
	if len(response.Content) != 1 || response.Content[0].Type != "text" ||
		response.Content[0].Text == nil || *response.Content[0].Text != "I cannot help with that request." {
		t.Fatalf("response content = %#v, want refusal text block", response.Content)
	}
	if response.StopReason == nil || *response.StopReason != "refusal" {
		t.Fatalf("stop reason = %v, want refusal", response.StopReason)
	}
	if response.Usage == nil || response.Usage.InputTokens != 12 || response.Usage.OutputTokens != 7 {
		t.Fatalf("usage = %#v, want input 12 and output 7", response.Usage)
	}
}

func TestMessagesInboundTransformStreamAggregatesRefusalAndPreservesUsage(t *testing.T) {
	inbound := &MessagesInbound{}
	finishReason := "stop"
	chunks := []*model.InternalLLMResponse{
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{Role: "assistant", Refusal: "I cannot "},
			}},
			Usage: &model.Usage{PromptTokens: 12, CompletionTokens: 2, TotalTokens: 14},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{Refusal: "help with that request."},
			}},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index:        0,
				FinishReason: &finishReason,
				Termination:  model.TerminationMetadata{Cause: model.TerminationCauseComplete},
			}},
		},
	}

	var streamText strings.Builder
	for _, chunk := range chunks {
		payload, err := inbound.TransformStream(context.Background(), chunk)
		if err != nil {
			t.Fatalf("TransformStream() error = %v", err)
		}
		streamText.Write(payload)
	}
	donePayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{Object: "[DONE]"})
	if err != nil {
		t.Fatalf("finalize stream: %v", err)
	}
	streamText.Write(donePayload)
	payload := streamText.String()

	if !strings.Contains(payload, `"type":"text_delta","text":"I cannot "`) ||
		!strings.Contains(payload, `"type":"text_delta","text":"help with that request."`) {
		t.Fatalf("stream payload missing refusal text deltas: %s", payload)
	}
	if !strings.Contains(payload, `"stop_reason":"refusal"`) {
		t.Fatalf("stream payload missing refusal terminal reason: %s", payload)
	}
	if !strings.Contains(payload, `"type":"message_stop"`) {
		t.Fatalf("stream payload missing message_stop: %s", payload)
	}
	if !strings.Contains(payload, `"input_tokens":12`) || !strings.Contains(payload, `"output_tokens":2`) {
		t.Fatalf("stream payload did not preserve observed usage: %s", payload)
	}

	response, err := inbound.GetInternalResponse(context.Background())
	if err != nil {
		t.Fatalf("GetInternalResponse() error = %v", err)
	}
	if len(response.Choices) != 1 || response.Choices[0].Message == nil ||
		response.Choices[0].Message.Refusal != "I cannot help with that request." {
		t.Fatalf("aggregated refusal = %#v, want concatenated refusal", response.Choices)
	}
}

func TestMessagesInboundPromptBlockUsesEmptyContentArray(t *testing.T) {
	inbound := &MessagesInbound{}
	responsePayload, err := inbound.TransformResponse(context.Background(), &model.InternalLLMResponse{
		ID:     "msg_1",
		Model:  "gemini-test",
		Object: "chat.completion",
		Termination: model.TerminationMetadata{
			Cause: model.TerminationCausePromptBlocked,
		},
	})
	if err != nil {
		t.Fatalf("TransformResponse() error = %v", err)
	}

	responseText := string(responsePayload)
	if !strings.Contains(responseText, `"content":[]`) {
		t.Fatalf("prompt-blocked response content = %s, want empty array", responseText)
	}
	if strings.Contains(responseText, `"content":null`) {
		t.Fatalf("prompt-blocked response contains invalid null content: %s", responseText)
	}
	if !strings.Contains(responseText, `"stop_reason":"refusal"`) {
		t.Fatalf("prompt-blocked response missing refusal stop reason: %s", responseText)
	}
}

func TestMessagesInboundPromptBlockStreamTerminatesWithoutText(t *testing.T) {
	inbound := &MessagesInbound{}
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Termination: model.TerminationMetadata{
			Cause: model.TerminationCausePromptBlocked,
		},
	})
	if err != nil {
		t.Fatalf("TransformStream() error = %v", err)
	}

	donePayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{Object: "[DONE]"})
	if err != nil {
		t.Fatalf("finalize stream: %v", err)
	}
	streamText := string(streamPayload) + string(donePayload)
	if !strings.Contains(streamText, `"type":"message_start"`) {
		t.Fatalf("prompt-blocked stream lacks message_start: %s", streamText)
	}
	if !strings.Contains(streamText, `"type":"message_delta"`) || !strings.Contains(streamText, `"stop_reason":"refusal"`) {
		t.Fatalf("prompt-blocked stream lacks refusal terminal delta: %s", streamText)
	}
	if !strings.Contains(streamText, `"type":"message_stop"`) {
		t.Fatalf("prompt-blocked stream lacks message_stop: %s", streamText)
	}
}

func TestMessagesInboundStreamRendersProviderFailureAsErrorEvent(t *testing.T) {
	inbound := &MessagesInbound{}
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Termination: model.TerminationMetadata{
			Cause:  model.TerminationCauseError,
			Detail: "upstream response failed",
		},
	})
	if err != nil {
		t.Fatalf("TransformStream() error = %v", err)
	}

	streamText := string(streamPayload)
	if !strings.Contains(streamText, "event:error") {
		t.Fatalf("provider failure lacks Anthropic error event: %s", streamText)
	}
	if !strings.Contains(streamText, `"type":"error"`) || !strings.Contains(streamText, `"type":"api_error"`) {
		t.Fatalf("provider failure has invalid Anthropic error payload: %s", streamText)
	}

	providerCodePayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		Termination: model.TerminationMetadata{
			Cause:               model.TerminationCauseError,
			ProviderCode:        "overloaded_error",
			Detail:              "Overloaded",
			UpstreamStreamError: true,
		},
	})
	if err != nil {
		t.Fatalf("TransformStream() provider code error = %v", err)
	}
	if !strings.Contains(string(providerCodePayload), `"type":"overloaded_error"`) {
		t.Fatalf("provider error type was not preserved: %s", providerCodePayload)
	}
	if strings.Contains(streamText, `"stop_reason":"refusal"`) || strings.Contains(streamText, `"type":"message_stop"`) {
		t.Fatalf("provider failure was incorrectly rendered as a model refusal: %s", streamText)
	}
	if !strings.Contains(streamText, `"request_id":null`) {
		t.Fatalf("provider failure lacks Anthropic null request_id: %s", streamText)
	}
}

func TestMessagesInboundStreamRendersErrorFinishReasonAsErrorEvent(t *testing.T) {
	finishReason := "error"
	inbound := &MessagesInbound{}
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			FinishReason: &finishReason,
		}},
	})
	if err != nil {
		t.Fatalf("TransformStream() error = %v", err)
	}

	streamText := string(streamPayload)
	if !strings.Contains(streamText, "event:error") || !strings.Contains(streamText, `"type":"api_error"`) {
		t.Fatalf("error finish reason lacks Anthropic error event: %s", streamText)
	}
	if strings.Contains(streamText, `"stop_reason":"refusal"`) || strings.Contains(streamText, `"type":"message_stop"`) {
		t.Fatalf("error finish reason was rendered as a model terminal: %s", streamText)
	}
}

func TestMessagesInboundRendersTransportInterruptionAsErrorEvent(t *testing.T) {
	inbound := &MessagesInbound{}
	streamPayload, err := inbound.TransformStreamInterruption(context.Background(), context.DeadlineExceeded)
	if err != nil {
		t.Fatalf("TransformStreamInterruption() error = %v", err)
	}

	streamText := string(streamPayload)
	if !strings.Contains(streamText, "event:error") || !strings.Contains(streamText, `"type":"api_error"`) {
		t.Fatalf("transport interruption lacks Anthropic API error envelope: %s", streamText)
	}
	if !strings.Contains(streamText, "context deadline exceeded") {
		t.Fatalf("transport interruption message missing: %s", streamText)
	}
}

func TestMessagesInboundAggregationPreservesResponseTermination(t *testing.T) {
	inbound := &MessagesInbound{
		streamChunks: []*model.InternalLLMResponse{{
			Object:           "chat.completion.chunk",
			SawTerminalEvent: true,
			Termination: model.TerminationMetadata{
				Cause: model.TerminationCausePromptBlocked,
			},
		}},
	}

	response, err := inbound.GetInternalResponse(context.Background())
	if err != nil {
		t.Fatalf("GetInternalResponse() error = %v", err)
	}
	if response == nil || response.Termination.Cause != model.TerminationCausePromptBlocked {
		t.Fatalf("response termination = %#v, want prompt_blocked", response)
	}
	if !response.SawTerminalEvent {
		t.Fatal("response-level terminal marker was lost during aggregation")
	}
}

func TestMessagesInboundTransformStreamBuffersInterleavedToolArguments(t *testing.T) {
	inbound := &MessagesInbound{}
	thinking := "Checking both requested values."
	content := "I will check the status and format the region."
	trailingContent := "The tool results are being prepared."
	chunks := []*model.InternalLLMResponse{
		{
			Object: "chat.completion.chunk",
			ID:     "chatcmpl-fixture-interleaved-tools",
			Model:  "conformance-fixture-model",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{Role: "assistant", ReasoningContent: &thinking},
			}},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{Content: model.MessageContent{Content: &content}},
			}},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{ToolCalls: []model.ToolCall{{
					Index: 0,
					ID:    "call_fixture_lookup_status",
					Type:  "function",
					Function: model.FunctionCall{
						Name:      "lookup_value",
						Arguments: `{"key":"status"`,
					},
				}}},
			}},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{ToolCalls: []model.ToolCall{{
					Index: 1,
					ID:    "call_fixture_format_region",
					Type:  "function",
					Function: model.FunctionCall{
						Name:      "format_value",
						Arguments: `{"region":"north","style":"`,
					},
				}}},
			}},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{Content: model.MessageContent{Content: &trailingContent}},
			}},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{ToolCalls: []model.ToolCall{{
					Index:    0,
					Function: model.FunctionCall{Arguments: `}`},
				}}},
			}},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{ToolCalls: []model.ToolCall{{
					Index:    1,
					Function: model.FunctionCall{Arguments: `compact"}`},
				}}},
			}},
		},
	}

	var earlyOutput strings.Builder
	for _, chunk := range chunks {
		payload, err := inbound.TransformStream(context.Background(), chunk)
		if err != nil {
			t.Fatalf("TransformStream() error = %v", err)
		}
		earlyOutput.Write(payload)
	}
	if strings.Contains(earlyOutput.String(), `"type":"tool_use"`) {
		t.Fatal("tool blocks should wait until all interleaved arguments can be emitted in order")
	}

	finishReason := "tool_calls"
	finishPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &finishReason,
		}},
	})
	if err != nil {
		t.Fatalf("finish tool calls: %v", err)
	}
	usagePayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Usage:  &model.Usage{PromptTokens: 20, CompletionTokens: 19, TotalTokens: 39},
	})
	if err != nil {
		t.Fatalf("usage tail: %v", err)
	}
	donePayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{Object: "[DONE]"})
	if err != nil {
		t.Fatalf("finish stream: %v", err)
	}

	toolPayload := string(finishPayload) + string(usagePayload) + string(donePayload)
	firstTool := strings.Index(toolPayload, `"id":"call_fixture_lookup_status"`)
	secondTool := strings.Index(toolPayload, `"id":"call_fixture_format_region"`)
	if firstTool < 0 || secondTool < 0 || firstTool >= secondTool {
		t.Fatalf("tool blocks are missing or out of order: %s", toolPayload)
	}
	trailingText := strings.Index(toolPayload, `"text":"The tool results are being prepared."`)
	if trailingText <= secondTool {
		t.Fatalf("content received after tool calls was reordered: %s", toolPayload)
	}
	if !strings.Contains(toolPayload, `"partial_json":"{\"key\":\"status\"}"`) ||
		!strings.Contains(toolPayload, `"partial_json":"{\"region\":\"north\",\"style\":\"compact\"}"`) {
		t.Fatalf("interleaved arguments were not kept with their tool call: %s", toolPayload)
	}
	if !strings.Contains(toolPayload, `"stop_reason":"tool_use"`) ||
		!strings.Contains(toolPayload, `"input_tokens":20`) ||
		!strings.Contains(toolPayload, `"output_tokens":19`) ||
		!strings.Contains(toolPayload, `"type":"message_stop"`) {
		t.Fatalf("terminal usage or message stop is missing: %s", toolPayload)
	}

	response, err := inbound.GetInternalResponse(context.Background())
	if err != nil {
		t.Fatalf("GetInternalResponse() error = %v", err)
	}
	if response == nil || len(response.Choices) != 1 || len(response.Choices[0].Message.ToolCalls) != 2 {
		t.Fatalf("aggregated tool calls = %#v, want two calls", response)
	}
	calls := response.Choices[0].Message.ToolCalls
	if calls[0].ID != "call_fixture_lookup_status" || calls[0].Function.Arguments != `{"key":"status"}` {
		t.Fatalf("tool call 0 = %+v, want lookup status arguments", calls[0])
	}
	if calls[1].ID != "call_fixture_format_region" || calls[1].Function.Arguments != `{"region":"north","style":"compact"}` {
		t.Fatalf("tool call 1 = %+v, want format region arguments", calls[1])
	}
}

func TestMessagesInboundTransformStreamOrdersToolBlocksByIndex(t *testing.T) {
	inbound := &MessagesInbound{}
	chunks := []*model.InternalLLMResponse{
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{ToolCalls: []model.ToolCall{{
					Index: 1,
					ID:    "call_index_one",
					Type:  "function",
					Function: model.FunctionCall{
						Name:      "second_tool",
						Arguments: `{"position":1}`,
					},
				}}},
			}},
		},
		{
			Object: "chat.completion.chunk",
			Choices: []model.Choice{{
				Index: 0,
				Delta: &model.Message{ToolCalls: []model.ToolCall{{
					Index: 0,
					ID:    "call_index_zero",
					Type:  "function",
					Function: model.FunctionCall{
						Name:      "first_tool",
						Arguments: `{"position":0}`,
					},
				}}},
			}},
		},
	}

	var output strings.Builder
	for _, chunk := range chunks {
		payload, err := inbound.TransformStream(context.Background(), chunk)
		if err != nil {
			t.Fatalf("TransformStream() error = %v", err)
		}
		output.Write(payload)
	}

	finishReason := "tool_calls"
	finishPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &finishReason,
		}},
	})
	if err != nil {
		t.Fatalf("finish tool calls: %v", err)
	}
	output.Write(finishPayload)
	donePayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{Object: "[DONE]"})
	if err != nil {
		t.Fatalf("finish stream: %v", err)
	}
	output.Write(donePayload)

	streamOutput := output.String()
	firstTool := strings.Index(streamOutput, `"id":"call_index_zero"`)
	secondTool := strings.Index(streamOutput, `"id":"call_index_one"`)
	if firstTool < 0 || secondTool < 0 || firstTool >= secondTool {
		t.Fatalf("tool blocks do not follow tool indexes: %s", streamOutput)
	}

	response, err := inbound.GetInternalResponse(context.Background())
	if err != nil {
		t.Fatalf("GetInternalResponse() error = %v", err)
	}
	if response == nil || len(response.Choices) != 1 || len(response.Choices[0].Message.ToolCalls) != 2 {
		t.Fatalf("aggregated tool calls = %#v, want two calls", response)
	}
	calls := response.Choices[0].Message.ToolCalls
	if calls[0].ID != "call_index_zero" || calls[1].ID != "call_index_one" {
		t.Fatalf("aggregated tool order = [%q %q], want index order [call_index_zero call_index_one]", calls[0].ID, calls[1].ID)
	}
}
