package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	imageInbound "github.com/lingyuins/octopus/internal/transformer/inbound/openai"
	"github.com/lingyuins/octopus/internal/transformer/model"
	geminiOutbound "github.com/lingyuins/octopus/internal/transformer/outbound/gemini"
)

func TestResponsesImageToolOptionsRoundTrip(t *testing.T) {
	for _, options := range []string{
		`{"type":"image_generation","background":"transparent","output_format":"webp","quality":"high","size":"1024x1024","output_compression":0,"partial_images":2,"input_fidelity":"high","input_image_mask":{"image_url":"https://fixture.example/mask.png"},"moderation":"low"}`,
		`{"type":"image_generation","partial_images":0,"input_image_mask":{"file_id":"file_fixture"}}`,
		`{"type":"image_generation"}`,
	} {
		t.Run(options, func(t *testing.T) {
			inbound := &imageInbound.ResponseInbound{}
			request, err := inbound.TransformRequest(context.Background(), []byte(`{"model":"gpt-fixture","input":"A blue circle","tools":[`+options+`]}`))
			if err != nil {
				t.Fatal(err)
			}
			outbound := &ResponseOutbound{}
			httpRequest, err := outbound.TransformRequest(context.Background(), request, "https://fixture.example/v1", "")
			if err != nil {
				t.Fatal(err)
			}
			defer httpRequest.Body.Close()
			body, err := io.ReadAll(httpRequest.Body)
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Tools []map[string]any `json:"tools"`
			}
			var want map[string]any
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(options), &want); err != nil {
				t.Fatal(err)
			}
			if len(got.Tools) != 1 || !reflect.DeepEqual(got.Tools[0], want) {
				t.Fatalf("image tool fields changed: got=%v want=%v", got.Tools, want)
			}
		})
	}
}

func TestResponsesToolNameConflictRetainsErrorIdentity(t *testing.T) {
	provider := &ResponseOutbound{}
	for index, name := range []string{"describe", "different_tool"} {
		_, err := provider.TransformStream(context.Background(), []byte(`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_fixture","call_id":"call_fixture","name":"`+name+`","delta":""}`))
		if index == 0 && err != nil {
			t.Fatal(err)
		}
		if index == 1 && (err == nil || !strings.Contains(err.Error(), "tool name changed at output_index 0")) {
			t.Fatalf("changed upstream tool name became a callable tool: %v", err)
		}
	}
}

func decodeImageWireEvents(t *testing.T, payload []byte) []map[string]any {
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

func TestResponsesImageStreamConversionPreservesPreviewFinalAndSnapshot(t *testing.T) {
	ctx := context.Background()
	outbound := &ResponseOutbound{}
	inbound := &imageInbound.ResponseInbound{}
	var payload []byte
	for _, event := range []string{
		`{"type":"response.created","response":{"id":"resp_fixture","model":"gpt-fixture","status":"in_progress"}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"ig_fixture","type":"image_generation_call","status":"in_progress","output_format":"webp","quality":"high","size":"1024x1024","background":"transparent"}}`,
		`{"type":"response.image_generation_call.partial_image","output_index":0,"item_id":"ig_fixture","partial_image_index":0,"partial_image_b64":"cHJldmlldw==","output_format":"webp","quality":"high","size":"1024x1024","background":"transparent"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw=","output_format":"webp","quality":"high","size":"1024x1024","background":"transparent","revised_prompt":"A blue circle"}}`,
		`{"type":"response.completed","response":{"id":"resp_fixture","model":"gpt-fixture","status":"completed","output":[{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw=","output_format":"webp"}],"usage":{"input_tokens":16,"output_tokens":272,"total_tokens":288}}}`,
	} {
		chunk, err := outbound.TransformStream(ctx, []byte(event))
		if err != nil {
			t.Fatal(err)
		}
		if chunk == nil {
			continue
		}
		wire, err := inbound.TransformStream(ctx, chunk)
		if err != nil {
			t.Fatal(err)
		}
		payload = append(payload, wire...)
	}
	partial, done, terminal := 0, 0, 0
	for sequence, event := range decodeImageWireEvents(t, payload) {
		if event["sequence_number"] != float64(sequence) {
			t.Fatalf("sequence changed: %v", event)
		}
		switch event["type"] {
		case "response.image_generation_call.partial_image":
			partial++
			if event["item_id"] != "ig_fixture" || event["partial_image_index"] != float64(0) || event["partial_image_b64"] != "cHJldmlldw==" || event["output_format"] != "webp" {
				t.Fatalf("preview event changed: %v", event)
			}
		case "response.output_item.done":
			item := event["item"].(map[string]any)
			if item["type"] == "image_generation_call" {
				done++
				if item["id"] != "ig_fixture" || item["result"] != "ZmluYWw=" || item["revised_prompt"] != "A blue circle" {
					t.Fatalf("final image changed: %v", item)
				}
			}
		case "response.completed":
			terminal++
			response := event["response"].(map[string]any)
			output := response["output"].([]any)
			if len(output) != 1 || output[0].(map[string]any)["id"] != "ig_fixture" || output[0].(map[string]any)["result"] != "ZmluYWw=" {
				t.Fatalf("completed image snapshot changed: %v", output)
			}
		}
	}
	if partial != 1 || done != 1 || terminal != 1 {
		t.Fatalf("duplicated or lost events: preview=%d final=%d terminal=%d", partial, done, terminal)
	}
	aggregate, err := inbound.GetInternalResponse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parts := aggregate.Choices[0].Message.Content.MultipleContent
	if len(parts) != 1 || parts[0].ImageURL.URL != "data:image/webp;base64,ZmluYWw=" || parts[0].GeneratedImage.PartialImageIndex != nil || aggregate.Usage.TotalTokens != 288 {
		t.Fatalf("preview counted as final image or usage changed: %#v", aggregate)
	}
}

func TestResponsesCompletedOnlyPreservesIndependentImagesAndMixedText(t *testing.T) {
	ctx := context.Background()
	outbound := &ResponseOutbound{}
	inbound := &imageInbound.ResponseInbound{}
	var payload []byte
	for _, event := range []string{
		`{"type":"response.output_text.delta","delta":"Here are the images."}`,
		`{"type":"response.completed","response":{"id":"resp_fixture","model":"gpt-fixture","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Here are the images."}]},{"id":"ig_one","type":"image_generation_call","status":"completed","result":"ZmluYWw=","output_format":"jpeg"},{"id":"ig_two","type":"image_generation_call","status":"completed","result":"ZmluYWw=","output_format":"png"}]}}`,
	} {
		chunk, err := outbound.TransformStream(ctx, []byte(event))
		if err != nil {
			t.Fatal(err)
		}
		wire, err := inbound.TransformStream(ctx, chunk)
		if err != nil {
			t.Fatal(err)
		}
		payload = append(payload, wire...)
	}
	events := decodeImageWireEvents(t, payload)
	last := events[len(events)-1]
	output := last["response"].(map[string]any)["output"].([]any)
	if len(output) != 3 || output[0].(map[string]any)["type"] != "message" || output[1].(map[string]any)["id"] != "ig_one" || output[2].(map[string]any)["id"] != "ig_two" {
		t.Fatalf("mixed output order or independent image identity lost: %v", output)
	}
	aggregate, err := inbound.GetInternalResponse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parts := aggregate.Choices[0].Message.Content.MultipleContent
	if len(parts) != 3 || parts[0].Text == nil || *parts[0].Text != "Here are the images." || !strings.HasPrefix(parts[1].ImageURL.URL, "data:image/jpeg;") {
		t.Fatalf("mixed aggregate lost text or image format: %v", parts)
	}
}

func TestResponsesImageStreamChatDeliversOnlyFinalImage(t *testing.T) {
	ctx := context.Background()
	outbound := &ResponseOutbound{}
	inbound := &imageInbound.ChatInbound{}
	var payload []byte
	for _, event := range []string{
		`{"type":"response.output_text.delta","delta":"Image ready."}`,
		`{"type":"response.image_generation_call.partial_image","item_id":"ig_fixture","output_index":1,"partial_image_index":0,"partial_image_b64":"cHJldmlldw==","output_format":"png"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw=","output_format":"png"}}`,
		`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message"},{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw="}]}}`,
	} {
		chunk, err := outbound.TransformStream(ctx, []byte(event))
		if err != nil {
			t.Fatal(err)
		}
		if chunk == nil {
			continue
		}
		wire, err := inbound.TransformStream(ctx, chunk)
		if err != nil {
			t.Fatal(err)
		}
		payload = append(payload, wire...)
	}
	if bytes.Contains(payload, []byte("cHJldmlldw==")) || bytes.Count(payload, []byte("ZmluYWw=")) != 1 || bytes.Contains(payload, []byte("GeneratedImage")) {
		t.Fatalf("Chat leaked previews or duplicated a final image: %s", payload)
	}
	aggregate, err := inbound.GetInternalResponse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parts := aggregate.Choices[0].Message.Content.MultipleContent
	if len(parts) != 2 || parts[0].Text == nil || *parts[0].Text != "Image ready." || parts[1].ImageURL.URL != "data:image/png;base64,ZmluYWw=" {
		t.Fatalf("Chat aggregate lost text or counted previews: %v", parts)
	}
}

func TestResponsesImageFinalConflictsReturnProtocolError(t *testing.T) {
	ctx := context.Background()
	for _, conflicting := range []string{
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"ig_other","type":"image_generation_call","result":"ZmluYWw="}}`,
		`{"type":"response.completed","response":{"status":"completed","output":[{"id":"ig_fixture","type":"image_generation_call","result":"b3RoZXI="}]}}`,
	} {
		outbound := &ResponseOutbound{}
		first := `{"type":"response.output_item.done","output_index":0,"item":{"id":"ig_fixture","type":"image_generation_call","result":"ZmluYWw="}}`
		if _, err := outbound.TransformStream(ctx, []byte(first)); err != nil {
			t.Fatal(err)
		}
		if _, err := outbound.TransformStream(ctx, []byte(conflicting)); err == nil {
			t.Fatalf("conflicting final image accepted: %s", conflicting)
		}
	}
}

func TestResponsesImageFailureNeverBecomesCompleted(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"response.failed", "response.incomplete"} {
		outbound := &ResponseOutbound{}
		inbound := &imageInbound.ResponseInbound{}
		partial := `{"type":"response.image_generation_call.partial_image","item_id":"ig_fixture","partial_image_index":0,"partial_image_b64":"cHJldmlldw=="}`
		chunk, err := outbound.TransformStream(ctx, []byte(partial))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inbound.TransformStream(ctx, chunk); err != nil {
			t.Fatal(err)
		}
		chunk, err = outbound.TransformStream(ctx, []byte(`{"type":"`+kind+`","response":{"status":"`+strings.TrimPrefix(kind, "response.")+`","output":[]}}`))
		if err != nil {
			t.Fatal(err)
		}
		wire, err := inbound.TransformStream(ctx, chunk)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(wire, []byte(`"type":"response.completed"`)) || bytes.Contains(wire, []byte(`"type":"response.output_item.done"`)) {
			t.Fatalf("failed preview became a completed image: %s", wire)
		}
	}
}

func TestResponsesNonStreamImageMetadataAndRemoteURLBoundary(t *testing.T) {
	ctx := context.Background()
	outbound := &ResponseOutbound{}
	response, err := outbound.TransformResponse(ctx, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
		`{"id":"resp_fixture","model":"gpt-fixture","status":"completed","output":[{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw=","output_format":"jpeg","quality":"high","size":"1024x1024","revised_prompt":"A blue circle"}]}`,
	))})
	if err != nil {
		t.Fatal(err)
	}
	inbound := &imageInbound.ResponseInbound{}
	wire, err := inbound.TransformResponse(ctx, response)
	if err != nil || !bytes.Contains(wire, []byte(`"id":"ig_fixture"`)) || !bytes.Contains(wire, []byte(`"output_format":"jpeg"`)) || !bytes.Contains(wire, []byte(`"revised_prompt":"A blue circle"`)) {
		t.Fatalf("non-stream image metadata lost: %s error=%v", wire, err)
	}
	response.Choices[0].Message.Content.MultipleContent[0].ImageURL.URL = "https://fixture.example/image.png"
	if _, err := inbound.TransformResponse(ctx, response); err == nil {
		t.Fatal("remote URL was encoded as a base64 Responses image result")
	}
	inbound.ResetResponseState()
	stop := "stop"
	wire, err = inbound.TransformStream(ctx, &model.InternalLLMResponse{Choices: []model.Choice{{FinishReason: &stop}}})
	if err != nil || bytes.Contains(wire, []byte("ig_fixture")) || bytes.Contains(wire, []byte("ZmluYWw=")) {
		t.Fatalf("reset inherited previous image: %s error=%v", wire, err)
	}
}

func TestGeminiInlineImagesConvertToResponsesWithMixedText(t *testing.T) {
	ctx := context.Background()
	upstream := &geminiOutbound.MessagesOutbound{}
	chunk, err := upstream.TransformStream(ctx, []byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"Before image."},{"inlineData":{"mimeType":"image/jpeg","data":"ZmluYWw="}},{"text":"After image."}]},"finishReason":"STOP"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	client := &imageInbound.ResponseInbound{}
	wire, err := client.TransformStream(ctx, chunk)
	if err != nil {
		t.Fatal(err)
	}
	events := decodeImageWireEvents(t, wire)
	output := events[len(events)-1]["response"].(map[string]any)["output"].([]any)
	if len(output) != 3 || output[0].(map[string]any)["type"] != "message" || output[1].(map[string]any)["output_format"] != "jpeg" || output[2].(map[string]any)["type"] != "message" {
		t.Fatalf("existing Gemini inline images or mixed order lost: %v", output)
	}
	aggregate, err := client.GetInternalResponse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	aggregateWire, err := client.TransformResponse(ctx, aggregate)
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]any
	if err := json.Unmarshal(aggregateWire, &response); err != nil {
		t.Fatal(err)
	}
	output = response["output"].([]any)
	if len(output) != 3 || output[0].(map[string]any)["type"] != "message" || output[1].(map[string]any)["output_format"] != "jpeg" || output[2].(map[string]any)["type"] != "message" {
		t.Fatalf("non-stream mixed image order lost: %v", output)
	}
}

func TestResponsesImageStreamEventsReachInternalContent(t *testing.T) {
	for _, event := range []string{
		`{"type":"response.image_generation_call.partial_image","output_index":0,"item_id":"ig_fixture","partial_image_index":0,"partial_image_b64":"aGVsbG8=","output_format":"png"}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"aGVsbG8=","output_format":"png"}}`,
		`{"type":"response.completed","response":{"id":"resp_fixture","model":"gpt-fixture","status":"completed","output":[{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"aGVsbG8=","output_format":"png"}]}}`,
	} {
		outbound := &ResponseOutbound{}
		chunk, err := outbound.TransformStream(context.Background(), []byte(event))
		if err != nil {
			t.Fatal(err)
		}
		if chunk == nil || len(chunk.Choices) != 1 || chunk.Choices[0].Delta == nil || len(chunk.Choices[0].Delta.Content.MultipleContent) != 1 {
			t.Fatalf("image event lost: %s", event)
		}
		part := chunk.Choices[0].Delta.Content.MultipleContent[0]
		if part.Type != "image_url" || part.ImageURL == nil || part.ImageURL.URL != "data:image/png;base64,aGVsbG8=" {
			t.Fatalf("image event became text or lost bytes: %#v", part)
		}
	}
}
