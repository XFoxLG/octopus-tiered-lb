package openai

import (
	"context"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/model"
	crossThinking "github.com/lingyuins/octopus/internal/transformer/thinking"
	"github.com/samber/lo"
)

func normalizeOpenAICompatEffortForTest(effort string) string {
	normalized := crossThinking.NormalizeEffort(effort)
	if err := crossThinking.ValidateEffort(normalized); err != nil {
		return ""
	}
	if normalized == "none" {
		return ""
	}
	return normalized
}

func TestConvertToResponsesRequest_OmitsNoneReasoningEffort(t *testing.T) {
	req := &model.InternalLLMRequest{
		Model:           "mimo-v2.5-pro",
		ReasoningEffort: "none",
	}

	got, err := ConvertToResponsesRequest(req)
	if err != nil {
		t.Fatalf("ConvertToResponsesRequest() error = %v", err)
	}
	if got.Reasoning != nil {
		t.Fatalf("expected reasoning to be omitted, got %#v", got.Reasoning)
	}
}

func TestConvertToResponsesRequest_PreservesValidReasoningEffort(t *testing.T) {
	req := &model.InternalLLMRequest{
		Model:           "o3",
		ReasoningEffort: "high",
	}

	got, err := ConvertToResponsesRequest(req)
	if err != nil {
		t.Fatalf("ConvertToResponsesRequest() error = %v", err)
	}
	if got.Reasoning == nil {
		t.Fatalf("expected reasoning to be present")
	}
	if got.Reasoning.Effort != "high" {
		t.Fatalf("expected reasoning effort high, got %q", got.Reasoning.Effort)
	}
}

func TestConvertToResponsesRequest_PreservesMaxAndXHighReasoningEffort(t *testing.T) {
	for _, effort := range []string{"max", "xhigh", "minimal"} {
		req := &model.InternalLLMRequest{
			Model:           "gpt-5.5",
			ReasoningEffort: effort,
		}
		got, err := ConvertToResponsesRequest(req)
		if err != nil {
			t.Fatalf("ConvertToResponsesRequest() error = %v", err)
		}
		if got.Reasoning == nil {
			t.Fatalf("effort %q: expected reasoning to be present", effort)
		}
		if got.Reasoning.Effort != effort {
			t.Fatalf("effort %q: got %q", effort, got.Reasoning.Effort)
		}
	}
}

func TestConvertToResponsesRequest_MapsGeminiThinkingEffortForOpenAICompatibleEndpoint(t *testing.T) {
	tests := []struct {
		model  string
		effort string
		want   string
	}{
		{model: "gemini-4-neon", effort: "xhigh", want: "xhigh"},
		{model: "gemini-4-hydrogen", effort: "max", want: "xhigh"},
		{model: "gemini-4-carbon", effort: "xhigh", want: "high"},
		{model: "gemini-3.8-flash", effort: "minimal", want: "low"},
	}
	for _, tc := range tests {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			got, err := ConvertToResponsesRequest(&model.InternalLLMRequest{
				Model:           tc.model,
				ReasoningEffort: tc.effort,
			})
			if err != nil {
				t.Fatalf("ConvertToResponsesRequest() error = %v", err)
			}
			if got.Reasoning == nil || got.Reasoning.Effort != tc.want {
				t.Fatalf("Responses reasoning for %s/%s = %#v, want effort %q", tc.model, tc.effort, got.Reasoning, tc.want)
			}
		})
	}
}

func TestConvertToResponsesRequestRejectsInvalidReasoningBudget(t *testing.T) {
	invalidBudget := int64(-2)
	if _, err := ConvertToResponsesRequest(&model.InternalLLMRequest{
		Model:           "gemini-4-carbon",
		ReasoningBudget: &invalidBudget,
	}); err == nil {
		t.Fatal("ConvertToResponsesRequest() accepted an invalid reasoning budget")
	}
}

func TestNormalizeOpenAICompatReasoningEffort_PreservesExtendedLevels(t *testing.T) {
	cases := map[string]string{
		"":        "",
		"none":    "",
		"NONE":    "",
		"minimal": "minimal",
		"low":     "low",
		"medium":  "medium",
		"high":    "high",
		"xhigh":   "xhigh",
		"max":     "max",
		"MAX":     "max",
		"bogus":   "",
	}
	for in, want := range cases {
		if got := normalizeOpenAICompatEffortForTest(in); got != want {
			t.Fatalf("normalizeOpenAICompatEffortForTest(%q)=%q, want %q", in, got, want)
		}
	}
}

func TestNormalizeOpenAICompatReasoningEffortDoesNotInferProtocolFromModelAlias(t *testing.T) {
	cases := []struct {
		model  string
		effort string
		want   string
	}{
		{model: "gemini-4-argon", effort: "xhigh", want: "xhigh"},
		{model: "gemini-4-carbon", effort: "max", want: "max"},
		{model: "gemini-4-flash", effort: "minimal", want: "minimal"},
		{model: "gemini-4-hydrogen", effort: "xhigh", want: "xhigh"},
		{model: "models/gemini-4-neon", effort: "max", want: "max"},
		{model: "gemini-3.8-flash", effort: "minimal", want: "minimal"},
		{model: "gemini-3.8-flash", effort: "xhigh", want: "xhigh"},
		{model: "gemini-3.7-flash", effort: "max", want: "max"},
		{model: "gpt-5.5", effort: "xhigh", want: "xhigh"},
	}
	for _, tc := range cases {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			if got := normalizeOpenAICompatEffortForTest(tc.effort); got != tc.want {
				t.Fatalf("normalizeOpenAICompatEffortForTest(%q)=%q, want %q", tc.effort, got, tc.want)
			}
		})
	}
}

func TestResponseOutboundTransformStreamPreservesIncompleteDetails(t *testing.T) {
	outbound := &ResponseOutbound{}
	internalResponse, err := outbound.TransformStream(context.Background(), []byte(`{
		"type":"response.incomplete",
		"response":{
			"id":"resp_1",
			"model":"gpt-test",
			"status":"incomplete",
			"incomplete_details":{"reason":"max_tokens"}
		}
	}`))
	if err != nil {
		t.Fatalf("transform incomplete response: %v", err)
	}
	if internalResponse == nil || !internalResponse.SawTerminalEvent {
		t.Fatalf("terminal response = %#v, want terminal response", internalResponse)
	}
	if internalResponse.Termination.Cause != model.TerminationCauseTokenLimit {
		t.Fatalf("response cause = %q, want %q", internalResponse.Termination.Cause, model.TerminationCauseTokenLimit)
	}
	if internalResponse.Termination.Detail != "max_tokens" {
		t.Fatalf("incomplete detail = %q, want max_tokens", internalResponse.Termination.Detail)
	}
	if len(internalResponse.Choices) != 1 || internalResponse.Choices[0].FinishReason == nil || *internalResponse.Choices[0].FinishReason != "length" {
		t.Fatalf("choices = %#v, want one length terminal choice", internalResponse.Choices)
	}
}

func TestResponseOutboundTransformStreamPreservesFailure(t *testing.T) {
	outbound := &ResponseOutbound{}
	internalResponse, err := outbound.TransformStream(context.Background(), []byte(`{
		"type":"response.failed",
		"response":{
			"id":"resp_1",
			"model":"gpt-test",
			"status":"failed",
			"error":{"code":"server_error","message":"upstream failed"}
		}
	}`))
	if err != nil {
		t.Fatalf("transform failed response: %v", err)
	}
	if internalResponse == nil || internalResponse.Termination.Cause != model.TerminationCauseError {
		t.Fatalf("response = %#v, want error termination", internalResponse)
	}
	if !internalResponse.Termination.UpstreamStreamError || internalResponse.Termination.ProviderReason != "response.failed" || internalResponse.Termination.ProviderCode != "server_error" {
		t.Fatalf("failure metadata = %#v, want upstream reason and code", internalResponse.Termination)
	}
	if internalResponse.Termination.Detail != "upstream failed" {
		t.Fatalf("failure detail = %q, want upstream failed", internalResponse.Termination.Detail)
	}
}

func TestResponseOutboundPolicyFailuresAreNoRetryMetadata(t *testing.T) {
	for _, code := range []string{"content_filter", "content_policy_violation", "moderation_blocked"} {
		for _, tc := range []struct {
			name   string
			event  string
			status string
			error  string
			code   string
			nested bool
		}{
			{name: "failed_with_status", event: "response.failed", status: `"status":"failed"`, error: `"error":{"code":"` + code + `","message":"blocked"}`, nested: true},
			{name: "failed_without_status", event: "response.failed", error: `"error":{"code":"` + code + `","message":"blocked"}`, nested: true},
			{name: "failed_conflicting_completed_status", event: "response.failed", status: `"status":"completed"`, error: `"error":{"code":"` + code + `","message":"blocked"}`, nested: true},
			{name: "failed_conflicting_incomplete_status", event: "response.failed", status: `"status":"incomplete"`, error: `"error":{"code":"` + code + `","message":"blocked"}`, nested: true},
			{name: "error_event_with_top_level_code", event: "error", code: code},
			{name: "error_event_with_response_status_and_top_level_code", event: "error", status: `"status":"failed"`, code: code, nested: true},
		} {
			t.Run(code+"/"+tc.name, func(t *testing.T) {
				outbound := &ResponseOutbound{}
				responseError := tc.error
				if responseError == "" && tc.code != "" {
					responseError = `"code":"` + tc.code + `","message":"blocked"`
				}
				response := `"id":"resp_1"`
				if tc.status != "" {
					response += "," + tc.status
				}
				if responseError != "" {
					response += "," + responseError
				}
				eventPayload := `{"type":"` + tc.event + `"`
				if tc.code != "" {
					eventPayload += `,"code":"` + tc.code + `","message":"blocked"`
				}
				if tc.nested {
					eventPayload += `,"response":{` + response + `}`
				}
				eventPayload += `}`
				internalResponse, err := outbound.TransformStream(context.Background(), []byte(eventPayload))
				if err != nil {
					t.Fatalf("transform policy failure: %v", err)
				}
				if internalResponse == nil || !internalResponse.SawTerminalEvent {
					t.Fatalf("policy failure = %#v, want terminal event", internalResponse)
				}
				if internalResponse.Termination.Cause != model.TerminationCauseError || !internalResponse.Termination.NoRetry {
					t.Fatalf("policy termination = %#v, want provider error with NoRetry", internalResponse.Termination)
				}
				if internalResponse.Termination.ProviderCode != code {
					t.Fatalf("provider code = %q, want %q", internalResponse.Termination.ProviderCode, code)
				}
			})
		}
	}

	outbound := &ResponseOutbound{}
	internalResponse, err := outbound.TransformStream(context.Background(), []byte(`{
		"type":"response.failed",
		"response":{
			"id":"resp_1",
			"status":"failed",
			"error":{"code":"server_error","message":"upstream failed"}
		}
	}`))
	if err != nil {
		t.Fatalf("transform ordinary failure: %v", err)
	}
	if internalResponse == nil || internalResponse.Termination.NoRetry {
		t.Fatalf("ordinary provider failure must remain retryable: %#v", internalResponse)
	}
}

func TestResponseOutboundNonStreamingPolicyFailuresAreNoRetryMetadata(t *testing.T) {
	for _, code := range []string{"content_filter", "content_policy_violation", "moderation_blocked"} {
		t.Run(code, func(t *testing.T) {
			internalResponse := convertToLLMResponseFromResponses(&ResponsesResponse{
				Status: lo.ToPtr("failed"),
				Error:  &ResponsesError{Code: code, Message: "blocked"},
			})
			if internalResponse.Termination.Cause != model.TerminationCauseError ||
				internalResponse.Termination.ProviderCode != code ||
				!internalResponse.Termination.NoRetry {
				t.Fatalf("non-stream policy termination = %#v", internalResponse.Termination)
			}
		})
	}

	internalResponse := convertToLLMResponseFromResponses(&ResponsesResponse{
		Status: lo.ToPtr("failed"),
		Error:  &ResponsesError{Code: "server_error", Message: "upstream failed"},
	})
	if internalResponse.Termination.NoRetry {
		t.Fatalf("ordinary non-stream provider failure must remain retryable: %#v", internalResponse.Termination)
	}
}

func TestResponseOutboundDecodesRefusalOutputItemAndStream(t *testing.T) {
	response := convertToLLMResponseFromResponses(&ResponsesResponse{
		ID:     "resp_refusal",
		Model:  "gpt-test",
		Status: lo.ToPtr("completed"),
		Output: []ResponsesItem{{
			ID:     "msg_refusal",
			Type:   "message",
			Role:   "assistant",
			Status: lo.ToPtr("completed"),
			Content: &ResponsesInput{Items: []ResponsesItem{{
				Type:    "refusal",
				Refusal: "I cannot help with that request.",
			}}},
		}},
	})
	if response.Termination.Cause != model.TerminationCauseRefusal ||
		len(response.Choices) != 1 || response.Choices[0].Message.Refusal != "I cannot help with that request." ||
		response.Choices[0].FinishReason == nil || *response.Choices[0].FinishReason != "stop" {
		t.Fatalf("decoded non-stream refusal = %#v", response)
	}

	outbound := &ResponseOutbound{}
	var visibleRefusal string
	for _, event := range []string{
		`{"type":"response.refusal.delta","delta":"I cannot "}`,
		`{"type":"response.refusal.delta","delta":"help with that."}`,
		`{"type":"response.refusal.done","refusal":"I cannot help with that."}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I cannot help with that."}]}}`,
		`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"I cannot help with that."}]}],"usage":{"input_tokens":2,"output_tokens":5,"total_tokens":7}}}`,
	} {
		chunk, err := outbound.TransformStream(context.Background(), []byte(event))
		if err != nil {
			t.Fatalf("decode Responses event %s: %v", event, err)
		}
		for _, choice := range chunk.Choices {
			if choice.Delta != nil {
				visibleRefusal += choice.Delta.Refusal
			}
		}
		if strings.Contains(event, `"type":"response.completed"`) &&
			(chunk.Termination.Cause != model.TerminationCauseRefusal || !chunk.SawTerminalEvent ||
				chunk.Usage == nil || chunk.Usage.TotalTokens != 7) {
			t.Fatalf("completed refusal terminal = %#v", chunk)
		}
	}
	if visibleRefusal != "I cannot help with that." {
		t.Fatalf("stream refusal = %q", visibleRefusal)
	}
}

// v2.8.15 协议层 fix-p1：chat/anthropic 入站的 max_tokens 落在 MaxTokens；
// responses 出站此前只读 MaxCompletionTokens，导致 max_output_tokens 丢失
// （对拍 diff：/max_output_tokens|only_oracle）。
func TestConvertToResponsesRequestFallsBackToMaxTokens(t *testing.T) {
	limit := int64(64)
	got, err := ConvertToResponsesRequest(&model.InternalLLMRequest{
		Model:     "gpt-5-nano",
		MaxTokens: &limit,
	})
	if err != nil {
		t.Fatalf("ConvertToResponsesRequest() error = %v", err)
	}
	if got.MaxOutputTokens == nil || *got.MaxOutputTokens != 64 {
		t.Fatalf("max_output_tokens = %v, want 64（MaxTokens 回退）", got.MaxOutputTokens)
	}
}

func TestConvertToResponsesRequestPrefersMaxTokensWhenBothSet(t *testing.T) {
	maxTokens := int64(64)
	maxCompletion := int64(512)
	got, err := ConvertToResponsesRequest(&model.InternalLLMRequest{
		Model:               "gpt-5-nano",
		MaxTokens:           &maxTokens,
		MaxCompletionTokens: &maxCompletion,
	})
	if err != nil {
		t.Fatalf("ConvertToResponsesRequest() error = %v", err)
	}
	if got.MaxOutputTokens == nil || *got.MaxOutputTokens != 64 {
		t.Fatalf("max_output_tokens = %v, want 64（MaxTokens 优先）", got.MaxOutputTokens)
	}
}

func TestConvertToResponsesRequestUsesMaxCompletionTokens(t *testing.T) {
	limit := int64(256)
	got, err := ConvertToResponsesRequest(&model.InternalLLMRequest{
		Model:               "gpt-5-nano",
		MaxCompletionTokens: &limit,
	})
	if err != nil {
		t.Fatalf("ConvertToResponsesRequest() error = %v", err)
	}
	if got.MaxOutputTokens == nil || *got.MaxOutputTokens != 256 {
		t.Fatalf("max_output_tokens = %v, want 256", got.MaxOutputTokens)
	}
}
