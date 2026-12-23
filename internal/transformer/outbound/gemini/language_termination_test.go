package gemini

import (
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestGeminiLanguageFinishReasonIsContentFilter(t *testing.T) {
	termination, terminal := model.TerminationFromGeminiFinishReason("LANGUAGE")
	if !terminal {
		t.Fatal("LANGUAGE must be treated as a terminal finish reason")
	}
	if termination.Cause != model.TerminationCauseContentFilter {
		t.Fatalf("termination cause = %q, want content_filter", termination.Cause)
	}
	if got := convertGeminiFinishReason(termination.Cause); got != "content_filter" {
		t.Fatalf("wire finish reason = %q, want content_filter", got)
	}
}
