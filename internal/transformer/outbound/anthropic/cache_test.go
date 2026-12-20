package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	inboundAnthropic "github.com/lingyuins/octopus/internal/transformer/inbound/anthropic"
	inboundOpenAI "github.com/lingyuins/octopus/internal/transformer/inbound/openai"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

func automaticCacheRequest() *model.InternalLLMRequest {
	text := "fixture"
	return &model.InternalLLMRequest{Model: "claude-fixture", Messages: []model.Message{{Role: "user", Content: model.MessageContent{Content: &text}}}}
}

func TestAutomaticCachingUsesTopLevelFiveMinuteControl(t *testing.T) {
	request := automaticCacheRequest()
	request.RawRequest = []byte(`{"model":"claude-fixture","messages":[{"role":"user","content":"fixture"}]}`)
	original := string(request.RawRequest)
	for _, enabled := range []bool{false, true} {
		outbound, err := (&MessageOutbound{}).TransformRequest(WithAutomaticCaching(context.Background(), enabled), request, "https://example.com", "")
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(outbound.Body)
		if err != nil {
			t.Fatal(err)
		}
		outbound.Body.Close()
		var result map[string]json.RawMessage
		if err := json.Unmarshal(body, &result); err != nil {
			t.Fatal(err)
		}
		control, exists := result["cache_control"]
		if exists != enabled {
			t.Fatalf("cache control presence = %v, want %v", exists, enabled)
		}
		if enabled && string(control) != `{"type":"ephemeral","ttl":"5m"}` {
			t.Fatalf("unexpected automatic cache control %s", control)
		}
	}
	if request.AnthropicCacheControl != nil || string(request.RawRequest) != original || request.Messages[0].CacheControl != nil {
		t.Fatal("automatic caching mutated the client request")
	}
}

func TestAutomaticCachingPreservesExplicitClientMarkers(t *testing.T) {
	marker := &model.CacheControl{Type: "ephemeral", TTL: "1h"}
	for _, test := range []struct {
		name string
		set  func(*model.InternalLLMRequest)
	}{
		{"top_level", func(r *model.InternalLLMRequest) { r.AnthropicCacheControl = marker }},
		{"system", func(r *model.InternalLLMRequest) { r.Messages[0].Role = "system"; r.Messages[0].CacheControl = marker }},
		{"system_content", func(r *model.InternalLLMRequest) {
			r.Messages[0].Role = "system"
			r.Messages[0].Content = model.MessageContent{MultipleContent: []model.MessageContentPart{{Type: "text", Text: r.Messages[0].Content.Content, CacheControl: marker}}}
		}},
		{"message", func(r *model.InternalLLMRequest) { r.Messages[0].CacheControl = marker }},
		{"multipart_message", func(r *model.InternalLLMRequest) {
			r.Messages[0].CacheControl = marker
			r.Messages[0].Content = model.MessageContent{MultipleContent: []model.MessageContentPart{{Type: "text", Text: r.Messages[0].Content.Content}}}
		}},
		{"tool_only_message", func(r *model.InternalLLMRequest) {
			r.Messages[0].Role = "assistant"
			r.Messages[0].Content = model.MessageContent{}
			r.Messages[0].CacheControl = marker
			r.Messages[0].ToolCalls = []model.ToolCall{{ID: "fixture", Type: "function", Function: model.FunctionCall{Name: "fixture", Arguments: `{}`}}}
		}},
		{"content", func(r *model.InternalLLMRequest) {
			r.Messages[0].Content = model.MessageContent{MultipleContent: []model.MessageContentPart{{Type: "text", Text: r.Messages[0].Content.Content, CacheControl: marker}}}
		}},
		{"tool_definition", func(r *model.InternalLLMRequest) {
			r.Tools = []model.Tool{{Type: "function", Function: model.Function{Name: "fixture", Parameters: json.RawMessage(`{}`)}, CacheControl: marker}}
		}},
		{"tool_use", func(r *model.InternalLLMRequest) {
			r.Messages[0].Role = "assistant"
			r.Messages[0].ToolCalls = []model.ToolCall{{ID: "fixture", Type: "function", Function: model.FunctionCall{Name: "fixture", Arguments: `{}`}, CacheControl: marker}}
		}},
		{"tool_result", func(r *model.InternalLLMRequest) { r.Messages[0].Role = "tool"; r.Messages[0].CacheControl = marker }},
		{"nested_tool_result", func(r *model.InternalLLMRequest) {
			r.Messages[0].Role = "tool"
			r.Messages[0].Content = model.MessageContent{MultipleContent: []model.MessageContentPart{{Type: "text", Text: r.Messages[0].Content.Content, CacheControl: marker}}}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := automaticCacheRequest()
			test.set(request)
			converted := convertToAnthropicRequest(request)
			applyAutomaticCaching(WithAutomaticCaching(context.Background(), true), request, converted)
			body, err := json.Marshal(converted)
			if err != nil {
				t.Fatal(err)
			}
			var value any
			if err := json.Unmarshal(body, &value); err != nil {
				t.Fatal(err)
			}
			if countCacheControls(value) != 1 {
				t.Fatalf("explicit marker count changed: %s", body)
			}
			if marker.TTL != "1h" {
				t.Fatal("explicit TTL changed")
			}
		})
	}
}

func TestAutomaticCachingSuppressesInjectionForRawExtensionMarkers(t *testing.T) {
	for _, source := range []string{"raw_request", "extra_body"} {
		for _, test := range []struct {
			name string
			raw  string
		}{
			{"top_level", `{"cache_control":null}`},
			{"system", `{"system":[{"cache_control":{"type":"ephemeral"}}]}`},
			{"message", `{"messages":[{"cache_control":{"type":"ephemeral"}}]}`},
			{"content", `{"messages":[{"content":[{"type":"text","text":"fixture","cache_control":{"type":"ephemeral"}}]}]}`},
			{"tool_use", `{"messages":[{"content":[{"type":"tool_use","id":"fixture","name":"fixture","input":{},"cache_control":{"type":"ephemeral"}}]}]}`},
			{"tool_call", `{"messages":[{"tool_calls":[{"cache_control":{"type":"ephemeral"}}]}]}`},
			{"nested_tool_result_extension", `{"messages":[{"content":[{"type":"tool_result","content":[{"cache_control":{"type":"ephemeral"}}]}]}]}`},
			{"nested_tool_result", `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture","content":[{"type":"text","text":"fixture","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}]}`},
			{"tool_definition", `{"tools":[{"cache_control":null}]}`},
		} {
			t.Run(source+"/"+test.name, func(t *testing.T) {
				request := automaticCacheRequest()
				if source == "raw_request" {
					request.RawRequest = []byte(test.raw)
				} else {
					request.ExtraBody = []byte(test.raw)
				}
				converted := convertToAnthropicRequest(request)
				applyAutomaticCaching(WithAutomaticCaching(context.Background(), true), request, converted)
				if converted.CacheControl != nil {
					t.Fatal("automatic marker added over raw client marker")
				}
				if source == "raw_request" && string(request.RawRequest) != test.raw {
					t.Fatal("raw request changed")
				}
				if source == "extra_body" && string(request.ExtraBody) != test.raw {
					t.Fatal("extra body changed")
				}
			})
		}
	}
}

func TestAutomaticCachingIgnoresNestedToolSchemaProperty(t *testing.T) {
	body := `{
		"model":"claude-fixture",
		"max_tokens":10,
		"tools":[{"name":"fixture","input_schema":{"type":"object","properties":{"cache_control":{"type":"string"}}}}],
		"messages":[{"role":"user","content":"fixture"}]
	}`
	for _, source := range []string{"raw_request", "extra_body"} {
		t.Run(source, func(t *testing.T) {
			request, err := (&inboundAnthropic.MessagesInbound{}).TransformRequest(context.Background(), []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			if source == "raw_request" {
				request.RawRequest = []byte(body)
			} else {
				request.ExtraBody = []byte(body)
			}
			outbound, err := (&MessageOutbound{}).TransformRequest(WithAutomaticCaching(context.Background(), true), request, "https://example.com", "")
			if err != nil {
				t.Fatal(err)
			}
			wire, err := io.ReadAll(outbound.Body)
			_ = outbound.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				CacheControl *inboundAnthropic.CacheControl `json:"cache_control"`
				Tools        []inboundAnthropic.Tool        `json:"tools"`
			}
			if err := json.Unmarshal(wire, &result); err != nil {
				t.Fatal(err)
			}
			if result.CacheControl == nil || result.CacheControl.Type != "ephemeral" || result.CacheControl.TTL != "5m" {
				t.Fatalf("automatic five-minute cache control missing: %s", wire)
			}
			if len(result.Tools) != 1 || !strings.Contains(string(result.Tools[0].InputSchema), `"cache_control":{"type":"string"}`) {
				t.Fatalf("tool schema property changed: %s", wire)
			}
		})
	}
}

func countCacheControls(value any) int {
	count := 0
	switch value := value.(type) {
	case map[string]any:
		if _, exists := value["cache_control"]; exists {
			count++
		}
		for _, child := range value {
			count += countCacheControls(child)
		}
	case []any:
		for _, child := range value {
			count += countCacheControls(child)
		}
	}
	return count
}

func TestAutomaticCachingRoundTripPreservesNestedClientControl(t *testing.T) {
	for _, body := range []string{
		`{"model":"claude-fixture","max_tokens":10,"cache_control":{"type":"ephemeral","ttl":"1h"},"messages":[{"role":"user","content":"fixture"}]}`,
		`{"model":"claude-fixture","max_tokens":10,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture","content":[{"type":"text","text":"fixture","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}]}`,
	} {
		request, err := (&inboundAnthropic.MessagesInbound{}).TransformRequest(context.Background(), []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		request.RawRequest = []byte(body)
		built, err := (&MessageOutbound{}).TransformRequest(WithAutomaticCaching(context.Background(), true), request, "https://example.com", "")
		if err != nil {
			t.Fatal(err)
		}
		wire, err := io.ReadAll(built.Body)
		built.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		var value any
		if err := json.Unmarshal(wire, &value); err != nil {
			t.Fatal(err)
		}
		if countCacheControls(value) != 1 || !strings.Contains(string(wire), `"ttl":"1h"`) {
			t.Fatal("round-trip changed client cache control")
		}
	}
}

func TestAutomaticCachingPreservesCompatibleChatClientControl(t *testing.T) {
	for _, body := range []string{
		`{"model":"claude-fixture","cache_control":{"type":"ephemeral","ttl":"1h"},"messages":[{"role":"user","content":"fixture"}]}`,
		`{"model":"claude-fixture","messages":[{"role":"system","content":[{"type":"text","text":"fixture","cache_control":{"type":"ephemeral","ttl":"1h"}}]},{"role":"user","content":"fixture"}]}`,
		`{"model":"claude-fixture","tools":[{"type":"function","function":{"name":"fixture","parameters":{}},"cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"fixture"}]}`,
		`{"model":"claude-fixture","messages":[{"role":"tool","tool_call_id":"fixture","content":"fixture","cache_control":{"type":"ephemeral","ttl":"1h"}}]}`,
	} {
		request, err := (&inboundOpenAI.ChatInbound{}).TransformRequest(context.Background(), []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		request.RawRequest = []byte(body)
		converted := convertToAnthropicRequest(request)
		applyAutomaticCaching(WithAutomaticCaching(context.Background(), true), request, converted)
		wire, err := json.Marshal(converted)
		if err != nil {
			t.Fatal(err)
		}
		var value any
		if err := json.Unmarshal(wire, &value); err != nil {
			t.Fatal(err)
		}
		if countCacheControls(value) != 1 || !strings.Contains(string(wire), `"ttl":"1h"`) {
			t.Fatal("compatible client cache control was changed")
		}
	}
}

func TestAssistantToolRequestRoundTripKeepsFourExplicitCacheBreakpoints(t *testing.T) {
	body := `{
		"model":"claude-fixture",
		"max_tokens":128,
		"tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
		"messages":[
			{"role":"user","content":[{"type":"text","text":"u1","cache_control":{"type":"ephemeral"}},{"type":"text","text":"u2","cache_control":{"type":"ephemeral"}}]},
			{"role":"assistant","content":[{"type":"text","text":"summary","cache_control":{"type":"ephemeral"}},{"type":"tool_use","id":"tool-1","name":"lookup","input":{}}]}
		]
	}`
	request, err := (&inboundAnthropic.MessagesInbound{}).TransformRequest(context.Background(), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	request.RawRequest = []byte(body)
	outboundRequest, err := (&MessageOutbound{}).TransformRequest(
		WithAutomaticCaching(context.Background(), true),
		request,
		"https://example.com",
		"",
	)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := io.ReadAll(outboundRequest.Body)
	_ = outboundRequest.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	var value any
	if err := json.Unmarshal(wire, &value); err != nil {
		t.Fatal(err)
	}
	if got := countCacheControls(value); got != 4 {
		t.Fatalf("round-trip cache breakpoint count = %d, want original count 4: %s", got, wire)
	}
}

func TestAssistantMessageCacheControlIsNotDuplicatedOnToolUse(t *testing.T) {
	marker := &model.CacheControl{Type: "ephemeral", TTL: "1h"}
	text := "thinking summary"
	name := "lookup"
	message := model.Message{
		Role:         "assistant",
		CacheControl: marker,
		Content: model.MessageContent{MultipleContent: []model.MessageContentPart{
			{Type: "text", Text: &text, CacheControl: marker},
		}},
		ToolCalls: []model.ToolCall{{
			ID:           "tool-1",
			Type:         "function",
			Function:     model.FunctionCall{Name: name, Arguments: `{}`},
			CacheControl: nil,
		}},
	}

	converted := convertAssistantWithToolCalls(message)
	if len(converted) != 1 || len(converted[0].Content.MultipleContent) != 2 {
		t.Fatalf("converted assistant blocks = %#v", converted)
	}
	body, err := json.Marshal(converted[0])
	if err != nil {
		t.Fatal(err)
	}
	var wire any
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if countCacheControls(wire) != 1 {
		t.Fatalf("message cache marker was duplicated: %s", body)
	}
	if marker.TTL != "1h" {
		t.Fatalf("message cache marker TTL changed to %q", marker.TTL)
	}
}
