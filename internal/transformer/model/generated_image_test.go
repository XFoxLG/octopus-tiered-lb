package model

import (
	"bytes"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer"
)

func TestCloneForAttemptPreservesGeneratedImageIsolation(t *testing.T) {
	partial := 0
	format := "png"
	status := "in_progress"
	request := &InternalLLMRequest{Messages: []Message{{Content: MessageContent{MultipleContent: []MessageContentPart{{
		Type: "image_url", ImageURL: &ImageURL{URL: "data:image/png;base64,ZmluYWw="},
		GeneratedImage: &GeneratedImage{ItemID: "ig_fixture", OutputIndex: 2, PartialImageIndex: &partial, OutputFormat: &format, Status: &status},
	}}}, ImageGenerationCalls: []GeneratedImage{{ItemID: "ig_failed", Status: &status, Error: &ErrorDetail{Code: "fixture_error", Message: "fixture failure"}}},
		ToolCalls: []ToolCall{{ID: "call_fixture", ResponseItem: &ResponseToolCallItem{ID: "fc_fixture", Status: &status}}},
	}}}
	clone := CloneForAttempt(request)
	image := clone.Messages[0].Content.MultipleContent[0].GeneratedImage
	*image.PartialImageIndex = 1
	*image.OutputFormat = "jpeg"
	*image.Status = "completed"
	image.ItemID = "ig_other"
	clone.Messages[0].ImageGenerationCalls[0].Error.Code = "changed"
	*clone.Messages[0].ToolCalls[0].ResponseItem.Status = "incomplete"
	original := request.Messages[0].Content.MultipleContent[0].GeneratedImage
	if *original.PartialImageIndex != 0 || *original.OutputFormat != "png" || *original.Status != "in_progress" || original.ItemID != "ig_fixture" {
		t.Fatal("generated image metadata leaked between attempts")
	}
	if request.Messages[0].ImageGenerationCalls[0].Error.Code != "fixture_error" || *request.Messages[0].ToolCalls[0].ResponseItem.Status != "in_progress" {
		t.Fatal("native item metadata leaked between attempts")
	}
	wire, err := transformer.Marshal(request.Messages[0].Content.MultipleContent[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte("ig_fixture")) || bytes.Contains(wire, []byte("PartialImageIndex")) || bytes.Contains(wire, []byte("GeneratedImage")) {
		t.Fatalf("internal image metadata leaked into Chat content: %s", wire)
	}
	wire, err = transformer.Marshal(request.Messages[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte("ig_failed")) || bytes.Contains(wire, []byte("fc_fixture")) || bytes.Contains(wire, []byte("fixture_error")) {
		t.Fatalf("native item metadata leaked into Chat message: %s", wire)
	}
}
