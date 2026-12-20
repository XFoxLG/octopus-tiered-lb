package openai

import (
	"context"
	"encoding/json"
	"io"
	"testing"

	inboundopenai "github.com/lingyuins/octopus/internal/transformer/inbound/openai"
)

func TestResponsePromptCacheKeySurvivesInboundAndOutbound(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantKey string
		present bool
	}{
		{
			name:    "string",
			body:    `{"model":"responses-model","input":"hello","prompt_cache_key":"session-prefix"}`,
			wantKey: "session-prefix",
			present: true,
		},
		{
			name:    "empty_string",
			body:    `{"model":"responses-model","input":"hello","prompt_cache_key":""}`,
			present: true,
		},
		{
			name: "omitted",
			body: `{"model":"responses-model","input":"hello"}`,
		},
		{
			name: "null",
			body: `{"model":"responses-model","input":"hello","prompt_cache_key":null}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, err := (&inboundopenai.ResponseInbound{}).TransformRequest(context.Background(), []byte(test.body))
			if err != nil {
				t.Fatalf("inbound TransformRequest() error = %v", err)
			}
			httpRequest, err := (&ResponseOutbound{}).TransformRequest(context.Background(), request, "https://provider.example.test/v1", "")
			if err != nil {
				t.Fatalf("outbound TransformRequest() error = %v", err)
			}
			defer httpRequest.Body.Close()
			body, err := io.ReadAll(httpRequest.Body)
			if err != nil {
				t.Fatalf("ReadAll() error = %v", err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatalf("Unmarshal() error = %v", err)
			}
			encodedKey, present := fields["prompt_cache_key"]
			if present != test.present {
				t.Fatalf("outbound prompt_cache_key presence = %t, want %t", present, test.present)
			}
			if !present {
				return
			}
			var key string
			if err := json.Unmarshal(encodedKey, &key); err != nil {
				t.Fatalf("outbound prompt_cache_key is not a string: %v", err)
			}
			if key != test.wantKey {
				t.Fatalf("outbound prompt_cache_key = %q, want %q", key, test.wantKey)
			}
		})
	}
}
