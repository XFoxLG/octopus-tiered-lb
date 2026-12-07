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
