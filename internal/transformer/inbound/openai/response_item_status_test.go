package openai_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	in "github.com/lingyuins/octopus/internal/transformer/inbound/openai"
	out "github.com/lingyuins/octopus/internal/transformer/outbound/openai"
)

func imageItemStatusEvents(t *testing.T, providerEvents []string) ([]map[string]any, *in.ResponseInbound) {
	t.Helper()
	provider, client := &out.ResponseOutbound{}, &in.ResponseInbound{}
	var events []map[string]any
	for _, event := range providerEvents {
		chunk, err := provider.TransformStream(context.Background(), []byte(event))
		if err != nil {
			t.Fatal(err)
		}
		if chunk == nil {
			continue
		}
		payload, err := client.TransformStream(context.Background(), chunk)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, responseImageEvents(t, payload)...)
	}
	return events, client
}

func TestResponsesNonStreamFailedImageAndIncompleteToolStatus(t *testing.T) {
	provider := &out.ResponseOutbound{}
	response, err := provider.TransformResponse(context.Background(), &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
		`{"id":"resp_fixture","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"id":"fc_partial","type":"function_call","status":"incomplete","call_id":"call_partial","name":"describe","arguments":"{\"prompt\":"},{"id":"ig_failed","type":"image_generation_call","status":"failed","result":null,"error":{"type":"image_generation_error","code":"fixture_blocked","message":"Synthetic generation failure"}}]}`,
	))})
	if err != nil {
		t.Fatal(err)
	}
	client := &in.ResponseInbound{}
	payload, err := client.TransformResponse(context.Background(), response)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Status string           `json:"status"`
		Output []map[string]any `json:"output"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Status != "incomplete" || len(envelope.Output) != 2 || envelope.Output[0]["id"] != "fc_partial" || envelope.Output[0]["status"] != "incomplete" {
		t.Fatalf("nonstream item state changed: %s", payload)
	}
	assertFailedImageItem(t, envelope.Output[1])
}

func TestResponsesFailedImageRetainsItemWithoutImageBytes(t *testing.T) {
	for _, terminal := range []string{"failed", "completed"} {
		t.Run(terminal, func(t *testing.T) {
			item := `{"id":"ig_failed","type":"image_generation_call","status":"failed","result":null,"error":{"type":"image_generation_error","code":"fixture_blocked","message":"Synthetic generation failure"}}`
			events, client := imageItemStatusEvents(t, []string{
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"ig_failed","type":"image_generation_call","status":"in_progress"}}`,
				`{"type":"response.image_generation_call.partial_image","output_index":0,"item_id":"ig_failed","partial_image_index":0,"partial_image_b64":"aGVsbG8="}`,
				`{"type":"response.output_item.done","output_index":0,"item":` + item + `}`,
				`{"type":"response.` + terminal + `","response":{"id":"resp_fixture","status":"` + terminal + `","output":[` + item + `]}}`,
			})
			done, end := 0, 0
			for _, event := range events {
				if event["type"] == "response.output_item.done" {
					done++
					assertFailedImageItem(t, event["item"].(map[string]any))
				}
				if event["type"] == "response."+terminal {
					end++
					output := event["response"].(map[string]any)["output"].([]any)
					if len(output) != 1 {
						t.Fatalf("failed image item disappeared: %v", output)
					}
					assertFailedImageItem(t, output[0].(map[string]any))
				}
			}
			if done != 1 || end != 1 {
				t.Errorf("image item done=%d, envelope terminal=%d", done, end)
			}
			aggregated, err := client.GetInternalResponse(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(aggregated.Choices[0].Message.Content.MultipleContent) != 0 {
				t.Fatal("failed image or preview counted as a generated image")
			}
		})
	}
}

func assertFailedImageItem(t *testing.T, item map[string]any) {
	t.Helper()
	if item["id"] != "ig_failed" || item["status"] != "failed" || item["result"] != nil {
		t.Errorf("failed item identity/status/empty result changed: %v", item)
	}
	if err, ok := item["error"].(map[string]any); !ok || err["code"] != "fixture_blocked" || err["message"] != "Synthetic generation failure" {
		t.Errorf("failed image error lost: %v", item)
	}
}

func TestResponsesIncompleteToolRetainsItemStatus(t *testing.T) {
	for _, itemDone := range []bool{false, true} {
		for _, status := range []string{"incomplete", "failed"} {
			t.Run(status, func(t *testing.T) {
				item := `{"id":"fc_partial","type":"function_call","status":"` + status + `","call_id":"call_partial","name":"describe","arguments":"{\"prompt\":"}`
				input := []string{
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_partial","type":"function_call","status":"in_progress","call_id":"call_partial","name":"describe"}}`,
					`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_partial","delta":"{\"prompt\":"}`,
				}
				if itemDone {
					input = append(input, `{"type":"response.output_item.done","output_index":0,"item":`+item+`}`)
				}
				input = append(input, `{"type":"response.`+status+`","response":{"status":"`+status+`","incomplete_details":{"reason":"max_output_tokens"},"output":[`+item+`]}}`)
				events, _ := imageItemStatusEvents(t, input)
				for _, event := range events {
					if event["type"] != "response."+status {
						continue
					}
					output := event["response"].(map[string]any)["output"].([]any)
					if len(output) != 1 || output[0].(map[string]any)["status"] != status || output[0].(map[string]any)["arguments"] != `{"prompt":` {
						t.Errorf("unfinished tool promoted to completed: %v", output)
					}
				}
			})
		}
	}
}
