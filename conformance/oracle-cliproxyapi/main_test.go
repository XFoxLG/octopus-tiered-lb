package main

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestParseResponseStreamChunk(t *testing.T) {
	tests := []struct {
		name    string
		chunk   string
		want    []responseStreamEvent
		wantErr bool
	}{
		{
			name:  "preserves Anthropic event names and JSON data",
			chunk: "event: message_start\ndata: {\"type\":\"message_start\"}\n\n",
			want: []responseStreamEvent{{
				Event: "message_start",
				Data:  json.RawMessage(`{"type":"message_start"}`),
			}},
		},
		{
			name:  "accepts JSON chunks",
			chunk: `{"type":"message_start"}`,
			want:  []responseStreamEvent{{Data: json.RawMessage(`{"type":"message_start"}`)}},
		},
		{
			name:  "normalizes a non-JSON SSE data payload",
			chunk: "data: [DONE]\n\n",
			want:  []responseStreamEvent{{Data: json.RawMessage(`"[DONE]"`)}},
		},
		{
			name:    "rejects bytes without JSON or SSE data",
			chunk:   "translator output",
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseResponseStreamChunk([]byte(test.chunk))
			if (err != nil) != test.wantErr {
				t.Fatalf("parseResponseStreamChunk() error = %v, wantErr %t", err, test.wantErr)
			}
			if test.wantErr {
				return
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("parseResponseStreamChunk() = %#v, want %#v", got, test.want)
			}
		})
	}
}
