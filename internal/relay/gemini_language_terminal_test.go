package relay

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/transformer/model"
)

func TestGeminiLanguageFilterIsDeterministicAndDoesNotRetry(t *testing.T) {
	response, err := outbound.Get(outbound.OutboundTypeGemini).TransformResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"index":0,"finishReason":"LANGUAGE"}]}`)),
	})
	if err != nil {
		t.Fatalf("transform Gemini language-filter response: %v", err)
	}
	if len(response.Choices) != 1 || response.Choices[0].Termination.Cause != model.TerminationCauseContentFilter {
		t.Fatalf("Gemini LANGUAGE terminal = %#v, want content_filter", response)
	}
	termination := response.Choices[0].Termination
	if !customErrorIsDeterministicFailure(termination) || termination.Cause.IsProviderFailure() {
		t.Fatalf("Gemini LANGUAGE terminal is retryable/provider failure: %#v", termination)
	}
	if termination.ProviderReason != "LANGUAGE" {
		t.Fatalf("provider reason = %q, want LANGUAGE", termination.ProviderReason)
	}
}
