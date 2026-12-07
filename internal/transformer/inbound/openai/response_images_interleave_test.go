package openai_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	in "github.com/lingyuins/octopus/internal/transformer/inbound/openai"
	"github.com/lingyuins/octopus/internal/transformer/model"
	out "github.com/lingyuins/octopus/internal/transformer/outbound/openai"
)

func responseImageEvents(t *testing.T, payload []byte) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, frame := range bytes.Split(payload, []byte("\n\n")) {
		if !bytes.HasPrefix(frame, []byte("data: ")) {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal(bytes.TrimPrefix(frame, []byte("data: ")), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	return events
}

func TestResponseImagesKeepInterleavedToolArguments(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%t", parallel), func(t *testing.T) {
			ctx := context.Background()
			provider := &out.ResponseOutbound{}
			client := &in.ResponseInbound{}
			events := []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_fixture","type":"function_call","call_id":"call_fixture","name":"describe"}}`,
				`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_fixture","delta":"{\"prompt\":"}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"id":"ig_fixture","type":"image_generation_call","status":"in_progress"}}`,
				`{"type":"response.image_generation_call.partial_image","output_index":1,"item_id":"ig_fixture","partial_image_index":0,"partial_image_b64":"aGVsbG8="}`,
			}
			if parallel {
				events = append(events,
					`{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_second","type":"function_call","call_id":"call_second","name":"size"}}`,
					`{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_second","delta":"{\"width\":"}`,
				)
			}
			events = append(events,
				`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_fixture","delta":"\"blue\"}"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"fc_fixture","type":"function_call","call_id":"call_fixture","name":"describe","arguments":"{\"prompt\":\"blue\"}"}}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw="}}`,
			)
			if parallel {
				events = append(events,
					`{"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_second","delta":"64}"}`,
					`{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_second","type":"function_call","call_id":"call_second","name":"size","arguments":"{\"width\":64}"}}`,
				)
			}
			output := `[{"id":"fc_fixture","type":"function_call","call_id":"call_fixture","name":"describe","arguments":"{\"prompt\":\"blue\"}"},{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw="}`
			if parallel {
				output += `,{"id":"fc_second","type":"function_call","call_id":"call_second","name":"size","arguments":"{\"width\":64}"}`
			}
			events = append(events, `{"type":"response.completed","response":{"status":"completed","output":`+output+`]}}`)

			var wire []map[string]any
			for index, event := range events {
				chunk, err := provider.TransformStream(ctx, []byte(event))
				if err != nil {
					t.Fatal(err)
				}
				if chunk == nil {
					continue
				}
				payload, err := client.TransformStream(ctx, chunk)
				if err != nil {
					t.Fatal(err)
				}
				decoded := responseImageEvents(t, payload)
				if index < len(events)-1 {
					for _, emitted := range decoded {
						if emitted["type"] == "response.function_call_arguments.done" {
							t.Errorf("tool completed before the response terminal: %v", emitted)
						}
					}
				}
				wire = append(wire, decoded...)
			}

			expected := map[string]struct {
				index int
				args  string
			}{"call_fixture": {0, `{"prompt":"blue"}`}}
			if parallel {
				expected["call_second"] = struct {
					index int
					args  string
				}{2, `{"width":64}`}
			}
			deltas, done, finalImages, terminals := map[string]string{}, map[string]int{}, 0, 0
			for _, event := range wire {
				switch event["type"] {
				case "response.function_call_arguments.delta", "response.function_call_arguments.done":
					id := event["item_id"].(string)
					want, ok := expected[id]
					if !ok || event["output_index"] != float64(want.index) {
						t.Errorf("tool event retargeted: %v", event)
					}
					if event["type"] == "response.function_call_arguments.delta" {
						deltas[id] += event["delta"].(string)
					} else {
						done[id]++
						if event["arguments"] != want.args {
							t.Errorf("tool parameters truncated: %v", event)
						}
					}
				case "response.output_item.done":
					if event["item"].(map[string]any)["type"] == "image_generation_call" {
						finalImages++
					}
				case "response.completed":
					terminals++
					items := event["response"].(map[string]any)["output"].([]any)
					if len(items) != len(expected)+1 {
						t.Fatalf("terminal items: %v", items)
					}
					for _, item := range items {
						value := item.(map[string]any)
						if value["type"] == "function_call" && value["arguments"] != expected[value["call_id"].(string)].args {
							t.Errorf("terminal tool snapshot truncated: %v", value)
						}
					}
				}
			}
			for id, want := range expected {
				if deltas[id] != want.args || done[id] != 1 {
					t.Errorf("tool %s: args=%q, done=%d", id, deltas[id], done[id])
				}
			}
			if finalImages != 1 || terminals != 1 {
				t.Errorf("final images=%d, response terminals=%d", finalImages, terminals)
			}
		})
	}
}

func TestResponseImagesKeepAnonymousToolIdentityUntilTerminal(t *testing.T) {
	ctx := context.Background()
	client := &in.ResponseInbound{}
	first := &model.InternalLLMResponse{Choices: []model.Choice{{Delta: &model.Message{ToolCalls: []model.ToolCall{
		{Index: 4, Type: "function", Function: model.FunctionCall{Name: "describe", Arguments: `{"prompt":`}},
		{Index: 9, Type: "function", Function: model.FunctionCall{Name: "size", Arguments: `{"width":`}},
	}}}}}
	payload, err := client.TransformStream(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	ids := make(map[float64]string)
	for _, event := range responseImageEvents(t, payload) {
		if event["type"] == "response.output_item.added" {
			ids[event["output_index"].(float64)] = event["item"].(map[string]any)["id"].(string)
		}
		if event["type"] == "response.function_call_arguments.done" {
			t.Error("starting a second tool prematurely completed the first")
		}
	}
	if ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
		t.Fatalf("anonymous tools need distinct stable item IDs: %v", ids)
	}
	finish := "tool_calls"
	last := &model.InternalLLMResponse{Choices: []model.Choice{{FinishReason: &finish, Delta: &model.Message{
		Content: model.MessageContent{MultipleContent: []model.MessageContentPart{{
			Type: "image_url", ImageURL: &model.ImageURL{URL: "data:image/png;base64,ZmluYWw="},
		}}},
		ToolCalls: []model.ToolCall{
			{Index: 4, Function: model.FunctionCall{Arguments: `"blue"}`}},
			{Index: 9, Function: model.FunctionCall{Arguments: `64}`}},
		},
	}}}}
	payload, err = client.TransformStream(ctx, last)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range responseImageEvents(t, payload) {
		if event["type"] == "response.function_call_arguments.delta" || event["type"] == "response.function_call_arguments.done" {
			index := event["output_index"].(float64)
			if event["item_id"] != ids[index] {
				t.Errorf("anonymous tool identity changed: %v, original=%v", event, ids)
			}
		}
		if event["type"] == "response.completed" {
			items := event["response"].(map[string]any)["output"].([]any)
			if len(items) != 3 || items[0].(map[string]any)["arguments"] != `{"prompt":"blue"}` || items[1].(map[string]any)["arguments"] != `{"width":64}` {
				t.Errorf("mixed final-frame output lost: %v", items)
			}
		}
	}
}
