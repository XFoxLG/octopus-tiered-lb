package gemini

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestGeminiThinkingLevelFamiliesWireUseThinkingLevelOnly(t *testing.T) {
	cases := []struct {
		model     string
		effort    string
		budget    int64
		useBudget bool
		wantLevel string
	}{
		{model: "gemini-4-carbon", effort: "xhigh", wantLevel: "high"},
		{model: "gemini-4-hydrogen", effort: "xhigh", wantLevel: "xhigh"},
		{model: "gemini-4-neon", effort: "xhigh", wantLevel: "xhigh"},
		{model: "gemini-4-carbon", budget: 32768, useBudget: true, wantLevel: "high"},
		{model: "gemini-4-hydrogen", budget: 32768, useBudget: true, wantLevel: "xhigh"},
		{model: "gemini-3.8-flash", effort: "minimal", wantLevel: "low"},
		{model: "gemini-robotics-er-2-preview", effort: "xhigh", wantLevel: "high"},
		{model: "gemini-nano-banana-2.1", effort: "low", wantLevel: "minimal"},
	}
	for _, tc := range cases {
		testName := tc.model + "/" + tc.effort
		if tc.useBudget {
			testName += "/budget"
		}
		t.Run(testName, func(t *testing.T) {
			text := "hello"
			request := &model.InternalLLMRequest{
				Model:           tc.model,
				ReasoningEffort: tc.effort,
				Messages: []model.Message{{
					Role:    "user",
					Content: model.MessageContent{Content: &text},
				}},
			}
			if tc.useBudget {
				request.ReasoningBudget = &tc.budget
			}
			geminiRequest, err := convertLLMToGeminiRequest(request)
			if err != nil {
				t.Fatalf("convertLLMToGeminiRequest() error = %v", err)
			}
			body, err := transformer.Marshal(geminiRequest)
			if err != nil {
				t.Fatalf("marshal Gemini request: %v", err)
			}

			var payload map[string]any
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Fatalf("decode Gemini request: %v", err)
			}
			generationConfig, ok := payload["generationConfig"].(map[string]any)
			if !ok {
				t.Fatalf("generationConfig missing from %s", body)
			}
			thinkingConfig, ok := generationConfig["thinkingConfig"].(map[string]any)
			if !ok {
				t.Fatalf("thinkingConfig missing from %s", body)
			}
			if got := thinkingConfig["thinkingLevel"]; got != tc.wantLevel {
				t.Fatalf("thinkingLevel = %v, want %q (body %s)", got, tc.wantLevel, body)
			}
			if _, ok := thinkingConfig["thinkingBudget"]; ok {
				t.Fatalf("thinking-level model wire body must omit thinkingBudget: %s", body)
			}
		})
	}
}

func TestGemini25FlashLiteWireUsesThinkingBudget(t *testing.T) {
	text := "hello"
	request := &model.InternalLLMRequest{
		Model:           "gemini-2.5-flash-lite",
		ReasoningEffort: "high",
		Messages: []model.Message{{
			Role:    "user",
			Content: model.MessageContent{Content: &text},
		}},
	}
	geminiRequest, err := convertLLMToGeminiRequest(request)
	if err != nil {
		t.Fatalf("convertLLMToGeminiRequest() error = %v", err)
	}
	body, err := transformer.Marshal(geminiRequest)
	if err != nil {
		t.Fatalf("marshal Gemini request: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode Gemini request: %v", err)
	}
	generationConfig, ok := payload["generationConfig"].(map[string]any)
	if !ok {
		t.Fatalf("generationConfig missing from %s", body)
	}
	thinkingConfig, ok := generationConfig["thinkingConfig"].(map[string]any)
	if !ok {
		t.Fatalf("thinkingConfig missing from %s", body)
	}
	if got := thinkingConfig["thinkingBudget"]; got != float64(24576) {
		t.Fatalf("thinkingBudget = %v, want 24576 (body %s)", got, body)
	}
	if _, ok := thinkingConfig["thinkingLevel"]; ok {
		t.Fatalf("Gemini 2.5 Flash-Lite wire body must omit thinkingLevel: %s", body)
	}
}

func TestCleanGeminiSchemaRemovesNewlyUnsupportedKeywords(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":          "string",
				"pattern":       "^[a-z]+$",
				"minLength":     1,
				"maxLength":     32,
				"propertyNames": map[string]any{"type": "string"},
			},
			"count": map[string]any{
				"type":       "number",
				"minimum":    1,
				"maximum":    10,
				"multipleOf": 1,
			},
			"items": map[string]any{
				"type":        "array",
				"minItems":    1,
				"maxItems":    3,
				"uniqueItems": true,
				"items": map[string]any{
					"type": "string",
				},
			},
		},
	}

	cleanGeminiSchema(schema)

	nameSchema := schema["properties"].(map[string]any)["name"].(map[string]any)
	for _, key := range []string{"pattern", "minLength", "maxLength", "propertyNames"} {
		if _, exists := nameSchema[key]; exists {
			t.Fatalf("nameSchema still contains unsupported key %q", key)
		}
	}

	countSchema := schema["properties"].(map[string]any)["count"].(map[string]any)
	for _, key := range []string{"minimum", "maximum", "multipleOf"} {
		if _, exists := countSchema[key]; exists {
			t.Fatalf("countSchema still contains unsupported key %q", key)
		}
	}

	itemsSchema := schema["properties"].(map[string]any)["items"].(map[string]any)
	for _, key := range []string{"minItems", "maxItems", "uniqueItems"} {
		if _, exists := itemsSchema[key]; exists {
			t.Fatalf("itemsSchema still contains unsupported key %q", key)
		}
	}
}

func TestGeminiTerminationForFinishReason(t *testing.T) {
	testCases := []struct {
		name                   string
		providerReason         string
		expectedCause          model.TerminationCause
		expectedTerminalEvent  bool
		expectedWireFinish     string
		expectsWireFinishValue bool
	}{
		{
			name:                   "natural stop",
			providerReason:         "STOP",
			expectedCause:          model.TerminationCauseComplete,
			expectedTerminalEvent:  true,
			expectedWireFinish:     "stop",
			expectsWireFinishValue: true,
		},
		{
			name:                   "token limit",
			providerReason:         "MAX_TOKENS",
			expectedCause:          model.TerminationCauseTokenLimit,
			expectedTerminalEvent:  true,
			expectedWireFinish:     "length",
			expectsWireFinishValue: true,
		},
		{
			name:                   "safety filter",
			providerReason:         "SAFETY",
			expectedCause:          model.TerminationCauseContentFilter,
			expectedTerminalEvent:  true,
			expectedWireFinish:     "content_filter",
			expectsWireFinishValue: true,
		},
		{
			name:                   "recitation filter",
			providerReason:         "RECITATION",
			expectedCause:          model.TerminationCauseRecitation,
			expectedTerminalEvent:  true,
			expectedWireFinish:     "content_filter",
			expectsWireFinishValue: true,
		},
		{
			name:                   "sensitive personal information filter",
			providerReason:         "SPII",
			expectedCause:          model.TerminationCauseContentFilter,
			expectedTerminalEvent:  true,
			expectedWireFinish:     "content_filter",
			expectsWireFinishValue: true,
		},
		{
			name:                   "malformed function call",
			providerReason:         "MALFORMED_FUNCTION_CALL",
			expectedCause:          model.TerminationCauseMalformedToolCall,
			expectedTerminalEvent:  true,
			expectedWireFinish:     "length",
			expectsWireFinishValue: true,
		},
		{
			name:                   "unknown provider reason",
			providerReason:         "FUTURE_REASON",
			expectedCause:          model.TerminationCauseUnknown,
			expectedTerminalEvent:  true,
			expectedWireFinish:     "length",
			expectsWireFinishValue: true,
		},
		{
			name:                  "unspecified reason is not terminal",
			providerReason:        "FINISH_REASON_UNSPECIFIED",
			expectedCause:         model.TerminationCauseUnspecified,
			expectedTerminalEvent: false,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			actualTermination, actualTerminalEvent := model.TerminationFromGeminiFinishReason(testCase.providerReason)
			if actualTermination.Cause != testCase.expectedCause {
				t.Fatalf("cause = %q, want %q", actualTermination.Cause, testCase.expectedCause)
			}
			if actualTermination.ProviderReason != testCase.providerReason {
				t.Fatalf("provider reason = %q, want %q", actualTermination.ProviderReason, testCase.providerReason)
			}
			if actualTerminalEvent != testCase.expectedTerminalEvent {
				t.Fatalf("terminal event = %t, want %t", actualTerminalEvent, testCase.expectedTerminalEvent)
			}
			if !testCase.expectsWireFinishValue {
				return
			}

			actualWireFinish := convertGeminiFinishReason(actualTermination.Cause)
			if actualWireFinish != testCase.expectedWireFinish {
				t.Fatalf("wire finish reason = %q, want %q", actualWireFinish, testCase.expectedWireFinish)
			}
		})
	}
}

func TestConvertGeminiResponsePreservesCandidateTermination(t *testing.T) {
	providerReason := "MAX_TOKENS"
	geminiResponse := &model.GeminiGenerateContentResponse{
		Candidates: []*model.GeminiCandidate{{
			Index:        0,
			FinishReason: &providerReason,
		}},
	}

	internalResponse := convertGeminiToLLMResponse(geminiResponse, true)
	if !internalResponse.SawTerminalEvent {
		t.Fatal("candidate finish reason did not mark the stream terminal")
	}
	if len(internalResponse.Choices) != 1 {
		t.Fatalf("choice count = %d, want 1", len(internalResponse.Choices))
	}

	termination := internalResponse.Choices[0].Termination
	if termination.Cause != model.TerminationCauseTokenLimit {
		t.Fatalf("candidate cause = %q, want %q", termination.Cause, model.TerminationCauseTokenLimit)
	}
	if termination.ProviderReason != providerReason {
		t.Fatalf("candidate provider reason = %q, want %q", termination.ProviderReason, providerReason)
	}
	if internalResponse.Choices[0].FinishReason == nil || *internalResponse.Choices[0].FinishReason != "length" {
		t.Fatalf("wire finish reason = %v, want length", internalResponse.Choices[0].FinishReason)
	}
}

func TestConvertGeminiResponsePreservesPromptBlock(t *testing.T) {
	geminiResponse := &model.GeminiGenerateContentResponse{
		PromptFeedback: &model.GeminiPromptFeedback{
			BlockReason: "SAFETY",
		},
	}

	internalResponse := convertGeminiToLLMResponse(geminiResponse, true)
	if len(internalResponse.Choices) != 0 {
		t.Fatalf("choice count = %d, want 0", len(internalResponse.Choices))
	}
	if !internalResponse.SawTerminalEvent {
		t.Fatal("prompt block did not mark the stream terminal")
	}
	if internalResponse.Termination.Cause != model.TerminationCausePromptBlocked {
		t.Fatalf("prompt block cause = %q, want %q", internalResponse.Termination.Cause, model.TerminationCausePromptBlocked)
	}
	if internalResponse.Termination.BlockReason != "SAFETY" {
		t.Fatalf("prompt block reason = %q, want SAFETY", internalResponse.Termination.BlockReason)
	}
}

func TestConvertGeminiResponseTreatsUnspecifiedPromptFeedbackAsUnknownTerminal(t *testing.T) {
	geminiResponse := &model.GeminiGenerateContentResponse{
		PromptFeedback: &model.GeminiPromptFeedback{
			BlockReason: "BLOCK_REASON_UNSPECIFIED",
		},
	}

	internalResponse := convertGeminiToLLMResponse(geminiResponse, true)
	if !internalResponse.SawTerminalEvent {
		t.Fatal("no-candidate prompt feedback must mark the stream terminal")
	}
	if internalResponse.Termination.Cause != model.TerminationCauseUnknown {
		t.Fatalf("prompt feedback cause = %q, want %q", internalResponse.Termination.Cause, model.TerminationCauseUnknown)
	}
	if internalResponse.Termination.Detail == "" {
		t.Fatal("unknown prompt feedback must retain diagnostic detail")
	}
}

func TestMessagesOutboundTransformStreamDistinguishesEmptyFrameAndTerminalMarker(t *testing.T) {
	outbound := &MessagesOutbound{}
	emptyResponse, err := outbound.TransformStream(context.Background(), nil)
	if err != nil {
		t.Fatalf("transform empty SSE frame: %v", err)
	}
	if emptyResponse != nil {
		t.Fatalf("empty SSE frame response = %#v, want nil", emptyResponse)
	}

	terminalResponse, err := outbound.TransformStream(context.Background(), []byte("[DONE]"))
	if err != nil {
		t.Fatalf("transform terminal marker: %v", err)
	}
	if terminalResponse == nil || !terminalResponse.SawTerminalEvent {
		t.Fatalf("terminal marker response = %#v, want terminal response", terminalResponse)
	}
}

func TestConvertGeminiResponseMapsErrorFrameToFailureTerminal(t *testing.T) {
	internalResponse := convertGeminiToLLMResponse(&model.GeminiGenerateContentResponse{
		Error: &model.GeminiErrorEnvelope{
			Code:    model.GeminiFlexibleErrorCode("400"),
			Message: "contents is not specified",
			Status:  "INVALID_ARGUMENT",
		},
	}, true)
	if !internalResponse.SawTerminalEvent {
		t.Fatal("Gemini error frame must mark the stream terminal")
	}
	if internalResponse.Termination.Cause != model.TerminationCauseError {
		t.Fatalf("termination cause = %q, want %q", internalResponse.Termination.Cause, model.TerminationCauseError)
	}
	if internalResponse.Termination.ProviderReason != "INVALID_ARGUMENT" {
		t.Fatalf("provider reason = %q, want INVALID_ARGUMENT", internalResponse.Termination.ProviderReason)
	}
	if internalResponse.Termination.Detail != "contents is not specified" {
		t.Fatalf("termination detail = %q, want provider message", internalResponse.Termination.Detail)
	}
	if internalResponse.Error == nil || internalResponse.Error.Detail.Message != "contents is not specified" || internalResponse.Error.Detail.Code != "400" || internalResponse.Error.Detail.Type != "INVALID_ARGUMENT" {
		t.Fatalf("error detail = %#v, want provider fields", internalResponse.Error)
	}
}

func TestMessagesOutboundTransformStreamMapsErrorFrameToFailureTerminal(t *testing.T) {
	outbound := &MessagesOutbound{}
	internalResponse, err := outbound.TransformStream(context.Background(), []byte(`{"error":{"code":400,"message":"Invalid tool type: ","status":"INVALID_ARGUMENT"}}`))
	if err != nil {
		t.Fatalf("transform Gemini error frame: %v", err)
	}
	if internalResponse == nil || !internalResponse.SawTerminalEvent {
		t.Fatalf("error frame response = %#v, want terminal response", internalResponse)
	}
	if internalResponse.Termination.Cause != model.TerminationCauseError || internalResponse.Termination.ProviderReason != "INVALID_ARGUMENT" {
		t.Fatalf("termination = %#v, want provider error cause", internalResponse.Termination)
	}
	if internalResponse.Error == nil || internalResponse.Error.Detail.Message != "Invalid tool type:" {
		t.Fatalf("error detail = %#v, want provider message", internalResponse.Error)
	}
}
