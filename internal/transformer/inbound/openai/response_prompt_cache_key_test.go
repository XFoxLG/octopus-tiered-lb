package openai

import (
	"context"
	"testing"
)

func TestResponseInboundPromptCacheKey(t *testing.T) {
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
			request, err := (&ResponseInbound{}).TransformRequest(context.Background(), []byte(test.body))
			if err != nil {
				t.Fatalf("TransformRequest() error = %v", err)
			}
			if (request.PromptCacheKey != nil) != test.present {
				t.Fatalf("prompt_cache_key presence = %t, want %t", request.PromptCacheKey != nil, test.present)
			}
			if test.present && *request.PromptCacheKey != test.wantKey {
				t.Fatalf("prompt_cache_key = %q, want %q", *request.PromptCacheKey, test.wantKey)
			}
		})
	}
}

func TestResponseInboundPromptCacheKeyRejectsNonString(t *testing.T) {
	for _, value := range []string{`42`, `true`, `{}`, `[]`} {
		t.Run(value, func(t *testing.T) {
			body := []byte(`{"model":"responses-model","input":"hello","prompt_cache_key":` + value + `}`)
			if _, err := (&ResponseInbound{}).TransformRequest(context.Background(), body); err == nil {
				t.Fatal("TransformRequest() accepted a non-string prompt_cache_key")
			}
		})
	}
}
