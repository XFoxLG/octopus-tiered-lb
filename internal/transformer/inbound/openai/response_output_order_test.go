package openai_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	in "github.com/lingyuins/octopus/internal/transformer/inbound/openai"
	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound/anthropic"
	out "github.com/lingyuins/octopus/internal/transformer/outbound/openai"
)

func TestResponsesMixedNativeOutputKeepsSourceOrder(t *testing.T) {
	tool := `{"id":"fc_fixture","type":"function_call","status":"completed","call_id":"call_fixture","name":"describe","arguments":"{\"prompt\":\"blue\"}"}`
	image := `{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw=","output_format":"png"}`
	failedImage := `{"id":"ig_failed","type":"image_generation_call","status":"failed","result":null,"error":{"code":"fixture_failed","message":"Synthetic image failure"}}`
	for _, tc := range []struct {
		name, output string
		ids          []string
	}{
		{"tool_image", "[" + tool + "," + image + "]", []string{"fc_fixture", "ig_fixture"}},
		{"image_tool", "[" + image + "," + tool + "]", []string{"ig_fixture", "fc_fixture"}},
		{"failed_image_tool_image", "[" + failedImage + "," + tool + "," + image + "]", []string{"ig_failed", "fc_fixture", "ig_fixture"}},
	} {
		for _, streaming := range []bool{false, true} {
			mode := "nonstream"
			if streaming {
				mode = "completed_only_stream"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				body := `{"id":"resp_fixture","status":"completed","output":` + tc.output + `}`
				provider, client := &out.ResponseOutbound{}, &in.ResponseInbound{}
				var output []map[string]any
				if streaming {
					chunk, err := provider.TransformStream(context.Background(), []byte(`{"type":"response.completed","response":`+body+`}`))
					if err != nil {
						t.Fatal(err)
					}
					wire, err := client.TransformStream(context.Background(), chunk)
					if err != nil {
						t.Fatal(err)
					}
					added, terminal := 0, 0
					for _, event := range responseImageEvents(t, wire) {
						if event["type"] == "response.output_item.added" {
							if added >= len(tc.ids) || event["output_index"] != float64(added) || event["item"].(map[string]any)["id"] != tc.ids[added] {
								t.Errorf("source output order changed in added event: %v", event)
							}
							added++
						}
						if event["type"] == "response.completed" {
							terminal++
							for _, item := range event["response"].(map[string]any)["output"].([]any) {
								output = append(output, item.(map[string]any))
							}
						}
					}
					if added != len(tc.ids) || terminal != 1 {
						t.Fatalf("added=%d, terminal=%d", added, terminal)
					}
					aggregated, err := client.GetInternalResponse(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					buffered, err := (&in.ResponseInbound{}).TransformResponse(context.Background(), aggregated)
					if err != nil {
						t.Fatal(err)
					}
					var snapshot struct {
						Output []map[string]any `json:"output"`
					}
					if err := json.Unmarshal(buffered, &snapshot); err != nil {
						t.Fatal(err)
					}
					if len(snapshot.Output) != len(tc.ids) {
						t.Fatalf("aggregate output items changed: %v", snapshot.Output)
					}
					for index, id := range tc.ids {
						if snapshot.Output[index]["id"] != id {
							t.Errorf("aggregate output[%d]=%v, want item %s", index, snapshot.Output[index], id)
						}
					}
				} else {
					response, err := provider.TransformResponse(context.Background(), &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))})
					if err != nil {
						t.Fatal(err)
					}
					wire, err := client.TransformResponse(context.Background(), response)
					if err != nil {
						t.Fatal(err)
					}
					var envelope struct {
						Output []map[string]any `json:"output"`
					}
					if err := json.Unmarshal(wire, &envelope); err != nil {
						t.Fatal(err)
					}
					output = envelope.Output
				}
				if len(output) != len(tc.ids) {
					t.Fatalf("output items changed: %v", output)
				}
				for index, id := range tc.ids {
					if output[index]["id"] != id {
						t.Errorf("output[%d]=%v, want item %s", index, output[index], id)
					}
				}
			})
		}
	}
}

func TestAnthropicMessagesToResponsesPreservesTextAndToolOrder(t *testing.T) {
	type expectedItem struct {
		kind string
		text string
	}
	for _, tc := range []struct {
		name    string
		content string
		want    []expectedItem
	}{
		{
			name:    "text_then_tool_use",
			content: `[{"type":"text","text":"before"},{"type":"tool_use","id":"toolu_fixture","name":"lookup","input":{"query":"blue"}}]`,
			want:    []expectedItem{{kind: "message", text: "before"}, {kind: "function_call"}},
		},
		{
			name:    "tool_use_then_text",
			content: `[{"type":"tool_use","id":"toolu_fixture","name":"lookup","input":{"query":"blue"}},{"type":"text","text":"after"}]`,
			want:    []expectedItem{{kind: "function_call"}, {kind: "message", text: "after"}},
		},
		{
			name:    "text_then_tool_use_then_text",
			content: `[{"type":"text","text":"before"},{"type":"tool_use","id":"toolu_fixture","name":"lookup","input":{"query":"blue"}},{"type":"text","text":"after"}]`,
			want: []expectedItem{
				{kind: "message", text: "before"},
				{kind: "function_call"},
				{kind: "message", text: "after"},
			},
		},
		{
			name:    "adjacent_text_blocks",
			content: `[{"type":"text","text":"before"},{"type":"text","text":" tool"},{"type":"tool_use","id":"toolu_fixture","name":"lookup","input":{"query":"blue"}},{"type":"text","text":"after"},{"type":"text","text":" tool"}]`,
			want: []expectedItem{
				{kind: "message", text: "before tool"},
				{kind: "function_call"},
				{kind: "message", text: "after tool"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-fixture","content":` + tc.content + `,"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":2}}`
			provider, err := (&anthropic.MessageOutbound{}).TransformResponse(context.Background(), &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
			})
			if err != nil {
				t.Fatal(err)
			}
			message := provider.Choices[0].Message
			if len(message.ResponseOutputOrder) == 0 {
				t.Fatal("Anthropic source output order was lost before Responses conversion")
			}
			if message.ToolCalls[0].Index != 0 {
				t.Fatalf("public tool index=%d, want 0", message.ToolCalls[0].Index)
			}
			encodedMessage, err := json.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encodedMessage), "ResponseOutputOrder") {
				t.Fatalf("source order metadata was serialized: %s", encodedMessage)
			}

			wire, err := (&in.ResponseInbound{}).TransformResponse(context.Background(), provider)
			if err != nil {
				t.Fatal(err)
			}
			var envelope in.ResponsesResponse
			if err := json.Unmarshal(wire, &envelope); err != nil {
				t.Fatal(err)
			}
			if envelope.ID != "msg_fixture" || envelope.Model != "claude-fixture" {
				t.Fatalf("response identity changed: id=%q model=%q", envelope.ID, envelope.Model)
			}
			if len(envelope.Output) != len(tc.want) {
				t.Fatalf("output item count=%d, want %d: %s", len(envelope.Output), len(tc.want), wire)
			}

			messageIDs := make(map[string]bool)
			for index, want := range tc.want {
				item := envelope.Output[index]
				if item.Type != want.kind {
					t.Errorf("output[%d].type=%q, want %q", index, item.Type, want.kind)
				}
				switch want.kind {
				case "message":
					if item.ID == "" || item.ID == "toolu_fixture" || messageIDs[item.ID] {
						t.Errorf("output[%d] has invalid or repeated message id %q", index, item.ID)
					}
					messageIDs[item.ID] = true
					if item.Role != "assistant" || item.Content == nil || len(item.Content.Items) != 1 {
						t.Fatalf("output[%d] message role/content changed: %#v", index, item)
					}
					content := item.Content.Items[0]
					if content.Type != "output_text" || content.Text == nil || *content.Text != want.text {
						t.Errorf("output[%d] text changed: %#v, want %q", index, content, want.text)
					}
				case "function_call":
					if item.ID != "toolu_fixture" || item.CallID != "toolu_fixture" || item.Name != "lookup" {
						t.Errorf("output[%d] tool identity changed: %#v", index, item)
					}
					if item.Arguments != `{"query":"blue"}` {
						t.Errorf("output[%d] tool arguments=%q", index, item.Arguments)
					}
				}
			}
		})
	}
}

func TestResponsesWithoutOutputOrderMetadataKeepsExistingToolThenText(t *testing.T) {
	text := "plain text"
	for _, tc := range []struct {
		name    string
		content model.MessageContent
	}{
		{name: "simple_text", content: model.MessageContent{Content: &text}},
		{name: "text_part", content: model.MessageContent{MultipleContent: []model.MessageContentPart{{Type: "text", Text: &text}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := &model.InternalLLMResponse{Choices: []model.Choice{{
				Message: &model.Message{
					Role:    "assistant",
					Content: tc.content,
					ToolCalls: []model.ToolCall{{
						ID:   "call_fixture",
						Type: "function",
						Function: model.FunctionCall{
							Name:      "lookup",
							Arguments: "{}",
						},
					}},
				},
			}}}
			wire, err := (&in.ResponseInbound{}).TransformResponse(context.Background(), response)
			if err != nil {
				t.Fatal(err)
			}
			var envelope in.ResponsesResponse
			if err := json.Unmarshal(wire, &envelope); err != nil {
				t.Fatal(err)
			}
			if len(envelope.Output) != 2 {
				t.Fatalf("output item count=%d, want 2", len(envelope.Output))
			}
			tool, message := envelope.Output[0], envelope.Output[1]
			if tool.Type != "function_call" || tool.ID != "call_fixture" || tool.CallID != "call_fixture" {
				t.Errorf("tool item changed without order metadata: %#v", tool)
			}
			if message.Type != "message" || message.Content == nil || len(message.Content.Items) != 1 {
				t.Fatalf("message changed without order metadata: %#v", message)
			}
			content := message.Content.Items[0]
			if content.Type != "output_text" || content.Text == nil || *content.Text != text {
				t.Errorf("message text changed without order metadata: %#v", content)
			}
		})
	}
}

func TestResponsesCompatibleToolDeltaKeepsIdentity(t *testing.T) {
	for _, name := range []string{"first_delta", "late_identity", "repeated_identity", "terminal_identity"} {
		late := name == "late_identity" || name == "terminal_identity"
		t.Run(name, func(t *testing.T) {
			provider, client, chat := &out.ResponseOutbound{}, &in.ResponseInbound{}, &in.ChatInbound{}
			input := []string{
				`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_compat","call_id":"call_compat","name":"describe","delta":"{\"prompt\":"}`,
				`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_compat","delta":"\"blue\"}"}`,
				`{"type":"response.completed","response":{"status":"completed","output":[]}}`,
			}
			if late {
				input[0] = `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"prompt\":"}`
				input[1] = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_compat","call_id":"call_compat","name":"describe","delta":"\"blue\"}"}`
			} else if name == "repeated_identity" {
				input[1] = `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_compat","call_id":"call_compat","name":"describe","delta":"\"blue\"}"}`
			}
			if name == "terminal_identity" {
				input[1] = `{"type":"response.function_call_arguments.delta","output_index":0,"delta":"\"blue\"}"}`
				input[2] = `{"type":"response.completed","response":{"status":"completed","output":[{"id":"fc_compat","type":"function_call","call_id":"call_compat","name":"describe","arguments":"{\"prompt\":\"blue\"}"}]}}`
			}
			var wire []map[string]any
			for _, event := range input {
				chunk, err := provider.TransformStream(context.Background(), []byte(event))
				if err != nil {
					t.Fatal(err)
				}
				part, err := client.TransformStream(context.Background(), chunk)
				if err != nil {
					t.Fatal(err)
				}
				wire = append(wire, responseImageEvents(t, part)...)
				if _, err := chat.TransformStream(context.Background(), chunk); err != nil {
					t.Fatal(err)
				}
			}
			itemID := ""
			for _, event := range wire {
				switch event["type"] {
				case "response.output_item.added":
					itemID = event["item"].(map[string]any)["id"].(string)
					if !late && (itemID != "fc_compat" || event["item"].(map[string]any)["call_id"] != "call_compat") {
						t.Errorf("delta identity missing in added item: %v", event)
					}
				case "response.function_call_arguments.delta", "response.function_call_arguments.done":
					if event["item_id"] != itemID {
						t.Errorf("already-started item identity changed: %v", event)
					}
				case "response.completed":
					tool := event["response"].(map[string]any)["output"].([]any)[0].(map[string]any)
					if tool["id"] != itemID || tool["call_id"] != "call_compat" || tool["name"] != "describe" || tool["arguments"] != `{"prompt":"blue"}` {
						t.Errorf("tool cannot link its result: %v", tool)
					}
				}
			}
			for _, aggregate := range []interface {
				GetInternalResponse(context.Context) (*model.InternalLLMResponse, error)
			}{client, chat} {
				response, err := aggregate.GetInternalResponse(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				tool := response.Choices[0].Message.ToolCalls[0]
				if tool.ID != "call_compat" || tool.Function.Name != "describe" || tool.Function.Arguments != `{"prompt":"blue"}` {
					t.Errorf("aggregate tool identity changed: %#v", tool)
				}
			}
		})
	}
}

func TestResponsesDeclaredImageBeforeToolKeepsStreamOrder(t *testing.T) {
	image := `{"id":"ig_first","type":"image_generation_call","status":"completed","result":"ZmluYWw=","output_format":"png"}`
	tool := `{"id":"fc_second","type":"function_call","status":"completed","call_id":"call_second","name":"describe","arguments":"{}"}`
	provider, client, chat := &out.ResponseOutbound{}, &in.ResponseInbound{}, &in.ChatInbound{}
	var wire []map[string]any
	for index, event := range []string{
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"ig_first","type":"image_generation_call","status":"in_progress"}}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_second","type":"function_call","status":"in_progress","call_id":"call_second","name":"describe"}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_second","delta":"{}"}`,
		`{"type":"response.output_item.done","output_index":0,"item":` + image + `}`,
		`{"type":"response.output_item.done","output_index":1,"item":` + tool + `}`,
		`{"type":"response.completed","response":{"status":"completed","output":[` + image + `,` + tool + `]}}`,
	} {
		chunk, err := provider.TransformStream(context.Background(), []byte(event))
		if err != nil {
			t.Fatal(err)
		}
		part, err := client.TransformStream(context.Background(), chunk)
		if err != nil {
			t.Fatal(err)
		}
		events := responseImageEvents(t, part)
		if index == 0 && (len(events) != 3 || events[2]["type"] != "response.output_item.added" || events[2]["item"].(map[string]any)["id"] != "ig_first") {
			t.Errorf("image declaration was lost or marked done: %v", events)
		}
		wire = append(wire, events...)
		if _, err := chat.TransformStream(context.Background(), chunk); err != nil {
			t.Fatal(err)
		}
	}
	added, done := 0, 0
	for _, event := range wire {
		if event["type"] == "response.output_item.added" {
			if event["output_index"] != float64(added) || event["item"].(map[string]any)["id"] != []string{"ig_first", "fc_second"}[added] {
				t.Errorf("declared order changed: %v", event)
			}
			added++
		}
		if event["type"] == "response.output_item.done" {
			done++
		}
		if event["type"] == "response.completed" {
			output := event["response"].(map[string]any)["output"].([]any)
			if len(output) != 2 || output[0].(map[string]any)["id"] != "ig_first" || output[1].(map[string]any)["id"] != "fc_second" {
				t.Errorf("terminal declared order changed: %v", output)
			}
		}
	}
	if added != 2 || done != 2 {
		t.Errorf("added=%d, done=%d", added, done)
	}
	for _, aggregate := range []interface {
		GetInternalResponse(context.Context) (*model.InternalLLMResponse, error)
	}{client, chat} {
		response, err := aggregate.GetInternalResponse(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		message := response.Choices[0].Message
		if len(message.ImageGenerationCalls) != 0 || len(message.Content.MultipleContent) != 1 || message.Content.MultipleContent[0].GeneratedImage.PartialImageIndex != nil {
			t.Errorf("in-progress declaration counted as a final result: %#v", message)
		}
	}
}
