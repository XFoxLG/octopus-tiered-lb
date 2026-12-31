package relay

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestAnthropicMessagesReceivesChatUsageOnlyTail(t *testing.T) {
	const terminalStream = `data: {"id":"cached-usage-fixture","object":"chat.completion.chunk","model":"fixture","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}

data: {"id":"cached-usage-fixture","object":"chat.completion.chunk","model":"fixture","choices":[{"index":0,"delta":{"content":"cached usage answer"},"finish_reason":null}]}

data: {"id":"cached-usage-fixture","object":"chat.completion.chunk","model":"fixture","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

`

	const usageOnlyTail = `data: {"id":"cached-usage-fixture","object":"chat.completion.chunk","model":"fixture","choices":[],"usage":{"prompt_tokens":18,"completion_tokens":11,"total_tokens":29,"prompt_tokens_details":{"cached_tokens":7}}}

`
	const duplicateUsageOnlyTail = `data: {"id":"cached-usage-fixture","object":"chat.completion.chunk","model":"fixture","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":12,"total_tokens":32,"prompt_tokens_details":{"cached_tokens":8}}}

`

	for _, tc := range []struct {
		name            string
		tail            string
		wantOutputUsage []string
	}{
		{
			name:            "usage-only tail before done",
			tail:            usageOnlyTail + `data: [DONE]

`,
			wantOutputUsage: []string{`"input_tokens":11`, `"output_tokens":11`, `"cache_read_input_tokens":7`},
		},
		{
			name: "finish chunk followed by clean EOF",
		},
		{
			name:            "usage-only tail followed by clean EOF without done",
			tail:            usageOnlyTail,
			wantOutputUsage: []string{`"input_tokens":11`, `"output_tokens":11`, `"cache_read_input_tokens":7`},
		},
		{
			name:            "repeated usage tail does not change final usage",
			tail:            usageOnlyTail + duplicateUsageOnlyTail + `data: [DONE]

`,
			wantOutputUsage: []string{`"input_tokens":11`, `"output_tokens":11`, `"cache_read_input_tokens":7`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt, recorder := newStreamTestAttempt(t, context.Background())
			attempt.adapterType = outbound.OutboundTypeOpenAIChat
			attempt.outAdapter = outbound.Get(attempt.adapterType)
			attempt.inAdapter = inbound.Get(inbound.InboundTypeAnthropic)
			attempt.group = &appmodel.Group{ReasoningBufferStrategy: "immediate"}

			body := io.NopCloser(strings.NewReader(terminalStream + tc.tail))
			err := attempt.handleStreamResponse(context.Background(), &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       body,
			})
			if err != nil {
				t.Fatalf("handle stream response: %v", err)
			}

			output := recorder.Body.String()
			if got := strings.Count(output, "event:message_delta"); got != 1 {
				t.Fatalf("message_delta count = %d, want 1: %s", got, output)
			}
			if got := strings.Count(output, "event:message_stop"); got != 1 {
				t.Fatalf("message_stop count = %d, want 1: %s", got, output)
			}
			for _, field := range tc.wantOutputUsage {
				if !strings.Contains(output, field) {
					t.Fatalf("final Anthropic usage lacks %s: %s", field, output)
				}
			}
		})
	}
}
