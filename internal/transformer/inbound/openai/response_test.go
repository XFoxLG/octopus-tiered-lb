package openai

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestResponseInboundTransformStreamEmitsIncompleteForTokenLimit(t *testing.T) {
	finishReason := "length"
	inbound := &ResponseInbound{}
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		ID:     "resp_1",
		Model:  "gpt-test",
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &finishReason,
			Termination: model.TerminationMetadata{
				Cause:          model.TerminationCauseTokenLimit,
				ProviderReason: "incomplete",
				Detail:         "max_tokens",
			},
		}},
	})
	if err != nil {
		t.Fatalf("transform stream: %v", err)
	}

	streamText := string(streamPayload)
	if !strings.Contains(streamText, `"type":"response.incomplete"`) {
		t.Fatalf("stream payload lacks response.incomplete: %s", streamText)
	}
	if !strings.Contains(streamText, `"status":"incomplete"`) {
		t.Fatalf("stream payload lacks incomplete status: %s", streamText)
	}
	if !strings.Contains(streamText, `"incomplete_details":{"reason":"max_tokens"}`) {
		t.Fatalf("stream payload lacks max_tokens detail: %s", streamText)
	}
	if strings.Contains(streamText, `"type":"response.completed"`) {
		t.Fatalf("token-limited stream incorrectly completed: %s", streamText)
	}
}

func TestResponseInboundTransformStreamEmitsFailedForError(t *testing.T) {
	finishReason := "error"
	inbound := &ResponseInbound{}
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		ID:     "resp_1",
		Model:  "gpt-test",
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &finishReason,
			Termination: model.TerminationMetadata{
				Cause:  model.TerminationCauseError,
				Detail: "upstream failed",
			},
		}},
	})
	if err != nil {
		t.Fatalf("transform stream: %v", err)
	}

	streamText := string(streamPayload)
	if !strings.Contains(streamText, `"type":"response.failed"`) {
		t.Fatalf("stream payload lacks response.failed: %s", streamText)
	}
	if !strings.Contains(streamText, `"status":"failed"`) {
		t.Fatalf("stream payload lacks failed status: %s", streamText)
	}
	if strings.Contains(streamText, `"type":"response.completed"`) {
		t.Fatalf("failed stream incorrectly completed: %s", streamText)
	}
}

func TestResponseInboundPreservesProviderFailureCode(t *testing.T) {
	inbound := &ResponseInbound{}
	finishReason := "error"
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		ID:     "resp_1",
		Model:  "gpt-test",
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index:        0,
			FinishReason: &finishReason,
			Termination: model.TerminationMetadata{
				Cause:        model.TerminationCauseError,
				ProviderCode: "content_policy_violation",
				Detail:       "blocked",
			},
		}},
	})
	if err != nil {
		t.Fatalf("transform stream: %v", err)
	}
	if !strings.Contains(string(streamPayload), `"code":"content_policy_violation"`) {
		t.Fatalf("Responses terminal lost provider code: %s", streamPayload)
	}

	response, err := convertToResponsesAPIResponse(&model.InternalLLMResponse{
		ID: "resp_1",
		Termination: model.TerminationMetadata{
			Cause:        model.TerminationCauseError,
			ProviderCode: "content_policy_violation",
			Detail:       "blocked",
		},
	})
	if err != nil {
		t.Fatalf("convert non-stream failure: %v", err)
	}
	if response.Error == nil || response.Error.Code != "content_policy_violation" {
		t.Fatalf("Responses failure error = %#v, want provider code", response.Error)
	}
}

func TestResponseInboundRendersTransportInterruptionAsErrorEvent(t *testing.T) {
	inbound := &ResponseInbound{sequenceNumber: 4}
	streamPayload, err := inbound.TransformStreamInterruption(context.Background(), context.DeadlineExceeded)
	if err != nil {
		t.Fatalf("TransformStreamInterruption() error = %v", err)
	}

	streamText := string(streamPayload)
	if !strings.Contains(streamText, `"type":"error"`) {
		t.Fatalf("transport interruption lacks error event: %s", streamText)
	}
	if !strings.Contains(streamText, `"code":"upstream_stream_interrupted"`) {
		t.Fatalf("transport interruption lacks error code: %s", streamText)
	}
	if !strings.Contains(streamText, `"param":null`) {
		t.Fatalf("transport interruption lacks null parameter: %s", streamText)
	}
	if !strings.Contains(streamText, `"sequence_number":4`) {
		t.Fatalf("transport interruption sequence = %s, want 4", streamText)
	}
	if inbound.sequenceNumber != 5 {
		t.Fatalf("next sequence number = %d, want 5", inbound.sequenceNumber)
	}
}

func TestResponseInboundPromptBlockStreamStaysEmptyAndIncomplete(t *testing.T) {
	inbound := &ResponseInbound{}
	streamPayload, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		ID:     "resp_1",
		Model:  "gemini-test",
		Object: "chat.completion.chunk",
		Termination: model.TerminationMetadata{
			Cause: model.TerminationCausePromptBlocked,
		},
	})
	if err != nil {
		t.Fatalf("TransformStream() error = %v", err)
	}

	streamText := string(streamPayload)
	if !strings.Contains(streamText, `"type":"response.incomplete"`) {
		t.Fatalf("prompt-blocked stream lacks response.incomplete: %s", streamText)
	}
	if !strings.Contains(streamText, `"incomplete_details":{"reason":"content_filter"}`) {
		t.Fatalf("prompt-blocked stream lacks content_filter reason: %s", streamText)
	}
	if !strings.Contains(streamText, `"output":[]`) {
		t.Fatalf("prompt-blocked stream must retain empty output: %s", streamText)
	}
	if strings.Contains(streamText, `"type":"message"`) {
		t.Fatalf("prompt-blocked stream fabricated an assistant output item: %s", streamText)
	}
}

func TestConvertToResponsesAPIResponseUsesIncompleteStatus(t *testing.T) {
	response, err := convertToResponsesAPIResponse(&model.InternalLLMResponse{
		ID:    "resp_1",
		Model: "gpt-test",
		Termination: model.TerminationMetadata{
			Cause:  model.TerminationCauseTokenLimit,
			Detail: "max_tokens",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.Status == nil || *response.Status != "incomplete" {
		t.Fatalf("status = %v, want incomplete", response.Status)
	}
	if response.IncompleteDetails == nil || response.IncompleteDetails.Reason != "max_tokens" {
		t.Fatalf("incomplete details = %#v, want max_tokens", response.IncompleteDetails)
	}
	if len(response.Output) != 0 {
		t.Fatalf("no-candidate incomplete response output = %#v, want empty", response.Output)
	}
}

func TestResponseInboundAggregationPreservesResponseTermination(t *testing.T) {
	inbound := &ResponseInbound{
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

func TestResponseInboundRefusalIsAssistantMessageContent(t *testing.T) {
	refusal := "I cannot help with that request."
	response, err := convertToResponsesAPIResponse(&model.InternalLLMResponse{
		ID:    "resp_refusal",
		Model: "gpt-test",
		Usage: &model.Usage{PromptTokens: 4, CompletionTokens: 6, TotalTokens: 10},
		Choices: []model.Choice{{
			Message: &model.Message{Role: "assistant", Refusal: refusal},
			Termination: model.TerminationMetadata{
				Cause:          model.TerminationCauseRefusal,
				ProviderReason: "refusal",
			},
		}},
	})
	if err != nil {
		t.Fatalf("convert refusal response: %v", err)
	}
	if response.Status == nil || *response.Status != "completed" {
		t.Fatalf("Responses status = %v, want completed", response.Status)
	}
	if len(response.Output) != 1 || response.Output[0].Type != "message" ||
		response.Output[0].Role != "assistant" || response.Output[0].Content == nil ||
		len(response.Output[0].Content.Items) != 1 ||
		response.Output[0].Content.Items[0].Type != "refusal" ||
		response.Output[0].Content.Items[0].Refusal != refusal {
		t.Fatalf("Responses output did not preserve the assistant refusal message: %#v", response.Output)
	}
	if response.Usage == nil || response.Usage.InputTokens != 4 ||
		response.Usage.OutputTokens != 6 || response.Usage.TotalTokens != 10 {
		t.Fatalf("Responses usage = %#v, want original usage", response.Usage)
	}
}

func TestResponseInboundRefusalStreamAggregatesNativeEvents(t *testing.T) {
	inbound := &ResponseInbound{}
	first, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		ID: "resp_refusal", Model: "gpt-test", Object: "chat.completion.chunk",
		Choices: []model.Choice{{Index: 0, Delta: &model.Message{Role: "assistant", Refusal: "I cannot "}}},
	})
	if err != nil {
		t.Fatalf("first refusal delta: %v", err)
	}
	second, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		ID: "resp_refusal", Model: "gpt-test", Object: "chat.completion.chunk",
		Choices: []model.Choice{{Index: 0, Delta: &model.Message{Refusal: "help with that."}}},
	})
	if err != nil {
		t.Fatalf("second refusal delta: %v", err)
	}
	finishReason := "stop"
	terminal, err := inbound.TransformStream(context.Background(), &model.InternalLLMResponse{
		ID: "resp_refusal", Model: "gpt-test", Object: "chat.completion.chunk",
		Usage:   &model.Usage{PromptTokens: 4, CompletionTokens: 6, TotalTokens: 10},
		Choices: []model.Choice{{Index: 0, FinishReason: &finishReason, Termination: model.TerminationMetadata{Cause: model.TerminationCauseRefusal}}},
	})
	if err != nil {
		t.Fatalf("refusal terminal: %v", err)
	}

	wire := string(first) + string(second) + string(terminal)
	for _, event := range []string{
		`"type":"response.refusal.delta"`,
		`"type":"response.refusal.done"`,
		`"type":"response.content_part.done"`,
		`"type":"response.output_item.done"`,
		`"type":"response.completed"`,
		`"status":"completed"`,
		`"refusal":"I cannot help with that."`,
	} {
		if !strings.Contains(wire, event) {
			t.Fatalf("Responses refusal stream lacks %s: %s", event, wire)
		}
	}
	if strings.Contains(wire, `"type":"response.incomplete"`) || strings.Contains(wire, `"type":"response.failed"`) {
		t.Fatalf("Responses refusal must preserve native completed status: %s", wire)
	}

	frames := strings.Split(strings.TrimSpace(string(terminal)), "\n\n")
	if len(frames) == 0 {
		t.Fatal("terminal refusal frame is missing")
	}
	lastFrame := frames[len(frames)-1]
	var finalEvent ResponsesStreamEvent
	if err := json.Unmarshal([]byte(strings.TrimPrefix(lastFrame, "data: ")), &finalEvent); err != nil {
		t.Fatalf("decode terminal event: %v", err)
	}
	if finalEvent.Response == nil || finalEvent.Response.Usage == nil ||
		finalEvent.Response.Usage.InputTokens != 4 || finalEvent.Response.Usage.OutputTokens != 6 {
		t.Fatalf("terminal usage = %#v, want original usage", finalEvent.Response)
	}

	aggregated, err := inbound.GetInternalResponse(context.Background())
	if err != nil {
		t.Fatalf("aggregate refusal stream: %v", err)
	}
	if len(aggregated.Choices) != 1 || aggregated.Choices[0].Message == nil ||
		aggregated.Choices[0].Message.Refusal != "I cannot help with that." ||
		aggregated.Choices[0].Termination.Cause != model.TerminationCauseRefusal ||
		aggregated.Usage == nil || aggregated.Usage.TotalTokens != 10 {
		t.Fatalf("aggregated refusal response = %#v", aggregated)
	}
}
