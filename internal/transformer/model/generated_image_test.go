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
	}}}}}}
	clone := CloneForAttempt(request)
	image := clone.Messages[0].Content.MultipleContent[0].GeneratedImage
	*image.PartialImageIndex = 1
	*image.OutputFormat = "jpeg"
	*image.Status = "completed"
	image.ItemID = "ig_other"
	original := request.Messages[0].Content.MultipleContent[0].GeneratedImage
	if *original.PartialImageIndex != 0 || *original.OutputFormat != "png" || *original.Status != "in_progress" || original.ItemID != "ig_fixture" {
		t.Fatal("generated image metadata leaked between attempts")
	}
	wire, err := transformer.Marshal(request.Messages[0].Content.MultipleContent[0])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte("ig_fixture")) || bytes.Contains(wire, []byte("PartialImageIndex")) || bytes.Contains(wire, []byte("GeneratedImage")) {
		t.Fatalf("internal image metadata leaked into Chat content: %s", wire)
	}
}
