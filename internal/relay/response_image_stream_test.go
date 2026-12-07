package relay

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/inbound"
	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	outopenai "github.com/lingyuins/octopus/internal/transformer/outbound/openai"
)

func TestResponsesImagePreviewVisibilityMatchesClientProtocol(t *testing.T) {
	for _, protocol := range []inbound.InboundType{inbound.InboundTypeOpenAIChat, inbound.InboundTypeOpenAIResponse} {
		recorder := httptest.NewRecorder()
		attempt := newTerminationFidelityRelayAttempt(t, recorder, nil, nil)
		attempt.inAdapter = inbound.Get(protocol)
		attempt.outAdapter = &outopenai.ResponseOutbound{}
		attempt.adapterType = outbound.OutboundTypeOpenAIResponse
		preview := `{"type":"response.image_generation_call.partial_image","output_index":0,"item_id":"ig_fixture","partial_image_index":0,"partial_image_b64":"cHJldmlldw=="}`
		wire, visible, err := attempt.transformStreamData(context.Background(), preview)
		if err != nil {
			t.Fatal(err)
		}
		if protocol == inbound.InboundTypeOpenAIChat {
			if visible || !attempt.streamChunkStructural || strings.Contains(string(wire), "cHJldmlldw==") {
				t.Fatalf("hidden preview counted as Chat output: visible=%v structural=%v wire=%s", visible, attempt.streamChunkStructural, wire)
			}
		} else if !visible || !strings.Contains(string(wire), `"type":"response.image_generation_call.partial_image"`) {
			t.Fatalf("Responses preview was lost: visible=%v wire=%s", visible, wire)
		}
		final := `{"type":"response.output_item.done","output_index":0,"item":{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"ZmluYWw="}}`
		wire, visible, err = attempt.transformStreamData(context.Background(), final)
		if err != nil || !visible || !strings.Contains(string(wire), "ZmluYWw=") {
			t.Fatalf("final image not delivered: visible=%v error=%v wire=%s", visible, err, wire)
		}
	}
}

func TestResponsesImageStreamPreservesLargeFinalAndRequiresTerminal(t *testing.T) {
	image := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("safe image", 1200)))
	for _, complete := range []bool{false, true} {
		recorder := httptest.NewRecorder()
		attempt := newTerminationFidelityRelayAttempt(t, recorder, nil, nil)
		attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIResponse)
		attempt.outAdapter = &outopenai.ResponseOutbound{}
		attempt.adapterType = outbound.OutboundTypeOpenAIResponse
		body := "data: " + `{"type":"response.output_item.done","output_index":0,"item":{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"` + image + `","output_format":"png"}}` + "\n\n"
		if complete {
			body += "data: " + `{"type":"response.completed","response":{"id":"resp_fixture","status":"completed","output":[{"id":"ig_fixture","type":"image_generation_call","status":"completed","result":"` + image + `","output_format":"png"}]}}` + "\n\n"
		}
		response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
		err := attempt.handleStreamResponse(context.Background(), response)
		wire := recorder.Body.String()
		if complete {
			if err != nil || strings.Count(wire, `"type":"response.completed"`) != 1 || !strings.Contains(wire, image) {
				t.Fatalf("large final image stream failed: error=%v bytes=%d", err, len(wire))
			}
		} else if !errors.Is(err, errMissingStreamTerminal) || strings.Contains(wire, `"type":"response.completed"`) {
			t.Fatalf("image item done became response completion: error=%v", err)
		}
		if strings.Count(wire, `"type":"response.output_item.done"`) != 1 {
			t.Fatalf("duplicated final image item: bytes=%d", len(wire))
		}
	}
}

func TestResponseImagePartialContentIsNotReasoning(t *testing.T) {
	index := 0
	chunk := &model.InternalLLMResponse{Choices: []model.Choice{{Delta: &model.Message{Content: model.MessageContent{MultipleContent: []model.MessageContentPart{{
		Type: "image_url", ImageURL: &model.ImageURL{URL: "data:image/png;base64,cHJldmlldw=="}, GeneratedImage: &model.GeneratedImage{PartialImageIndex: &index},
	}}}}}}}
	if streamChunkReasoningBytes(chunk) != 0 || streamChunkIsEmptyControl(chunk) || !streamChunkHasEffectiveOutput(chunk) || streamChunkHasOutput(chunk, false) {
		t.Fatal("image preview classified as reasoning/control or final-only output")
	}
}

func TestResponseFailedImageItemIsStructureAndNotEmptyRetry(t *testing.T) {
	failed := "failed"
	message := &model.Message{ImageGenerationCalls: []model.GeneratedImage{{ItemID: "ig_failed", Status: &failed}}}
	chunk := &model.InternalLLMResponse{Choices: []model.Choice{{Delta: message, Message: message}}}
	if streamChunkHasEffectiveOutput(chunk) || streamChunkReasoningBytes(chunk) != 0 || streamChunkIsEmptyControl(chunk) || !streamChunkStructure(chunk) {
		t.Fatal("failed image call counted as content/reasoning/control")
	}
	if isEmptyOutputResponse(chunk) {
		t.Fatal("native failed image call must not trigger another generation")
	}
}

func TestResponseImageDeclarationRemainsStructureUntilResult(t *testing.T) {
	for _, protocol := range []inbound.InboundType{inbound.InboundTypeOpenAIChat, inbound.InboundTypeOpenAIResponse} {
		attempt := newTerminationFidelityRelayAttempt(t, httptest.NewRecorder(), nil, nil)
		attempt.inAdapter = inbound.Get(protocol)
		attempt.outAdapter = &outopenai.ResponseOutbound{}
		declaration := `{"type":"response.output_item.added","output_index":0,"item":{"id":"ig_fixture","type":"image_generation_call","status":"in_progress"}}`
		_, visible, err := attempt.transformStreamData(context.Background(), declaration)
		if err != nil || visible || !attempt.streamChunkStructural || attempt.streamImageCallResult {
			t.Fatalf("image declaration counted as result: visible=%v structural=%v result=%v err=%v", visible, attempt.streamChunkStructural, attempt.streamImageCallResult, err)
		}
		failed := `{"type":"response.output_item.done","output_index":0,"item":{"id":"ig_fixture","type":"image_generation_call","status":"failed","result":null}}`
		_, visible, err = attempt.transformStreamData(context.Background(), failed)
		if err != nil || visible || !attempt.streamImageCallResult {
			t.Fatalf("actual failed image result was lost: visible=%v result=%v err=%v", visible, attempt.streamImageCallResult, err)
		}
	}
}

func TestRawResponsesImageStreamKeepsOriginalFrames(t *testing.T) {
	for _, adapter := range []outbound.OutboundType{outbound.OutboundTypeRaw, outbound.OutboundTypePassthrough} {
		recorder := httptest.NewRecorder()
		attempt := newTerminationFidelityRelayAttempt(t, recorder, nil, nil)
		attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIResponse)
		attempt.outAdapter = &outopenai.ResponseOutbound{}
		attempt.adapterType = adapter
		attempt.internalRequest.RawAPIFormat = model.APIFormatOpenAIResponse
		body := ": provider ping\r\n\r\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"ig_fixture\",\"type\":\"image_generation_call\",\"status\":\"in_progress\"}}\r\n\r\nid: partial-1\r\nevent: response.image_generation_call.partial_image\r\ndata: {\"type\":\"response.image_generation_call.partial_image\",\"item_id\":\"ig_fixture\",\"partial_image_index\":0,\"partial_image_b64\":\"cHJldmlldw==\"}\r\n\r\n" +
			"event: response.output_item.done\r\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"ig_fixture\",\"type\":\"image_generation_call\",\"result\":\"ZmluYWw=\"}}\r\n\r\n" +
			"event: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"id\":\"ig_fixture\",\"type\":\"image_generation_call\",\"result\":\"ZmluYWw=\"}]}}\r\n\r\n"
		response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
		if err := attempt.handleStreamResponse(context.Background(), response); err != nil {
			t.Fatal(err)
		}
		if recorder.Body.String() != body {
			t.Fatalf("raw image observation rewrote wire bytes: adapter=%v", adapter)
		}
	}
}
