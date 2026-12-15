package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	transmodel "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestResolveRelayLogEndpointType(t *testing.T) {
	tests := []struct {
		name     string
		request  string
		matched  string
		expected string
	}{
		{
			name:     "preserves matched deepseek endpoint",
			request:  dbmodel.EndpointTypeChat,
			matched:  dbmodel.EndpointTypeDeepSeek,
			expected: dbmodel.EndpointTypeDeepSeek,
		},
		{
			name:     "falls back to requested endpoint when group is wildcard",
			request:  dbmodel.EndpointTypeAudioSpeech,
			matched:  dbmodel.EndpointTypeAll,
			expected: dbmodel.EndpointTypeAudioSpeech,
		},
		{
			name:     "keeps embeddings request when group endpoint missing",
			request:  dbmodel.EndpointTypeEmbeddings,
			matched:  "",
			expected: dbmodel.EndpointTypeEmbeddings,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveRelayLogEndpointType(tc.request, tc.matched); got != tc.expected {
				t.Fatalf("resolveRelayLogEndpointType(%q, %q) = %q, want %q", tc.request, tc.matched, got, tc.expected)
			}
		})
	}
}

func TestRelayAttemptDiagnosticProtocolUsesSelectedEndpointProtocol(t *testing.T) {
	tests := []struct {
		name        string
		adapterType outbound.OutboundType
		protocol    string
		want        string
	}{
		{name: "OpenAI Responses", adapterType: outbound.OutboundTypeOpenAIResponse, protocol: "responses", want: "responses"},
		{name: "Anthropic Messages", adapterType: outbound.OutboundTypeAnthropic, protocol: "messages", want: "messages"},
		{name: "Embedding", adapterType: outbound.OutboundTypeOpenAIEmbedding, protocol: "embeddings", want: "embeddings"},
		{name: "Chat", adapterType: outbound.OutboundTypeOpenAIChat, protocol: "chat", want: "chat"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := dbmodel.ChannelEndpoint{ID: "selected", Protocol: tc.protocol}
			attempt := &relayAttempt{
				relayRequest: &relayRequest{
					internalRequest: &transmodel.InternalLLMRequest{},
				},
				channel: &dbmodel.Channel{
					SelectedConnectionPlan: &dbmodel.ConnectionPlan{
						Endpoint:    &endpoint,
						AdapterType: tc.adapterType,
					},
				},
				adapterType: tc.adapterType,
			}

			if got := attempt.diagnosticProtocol(); got != tc.want {
				t.Fatalf("diagnosticProtocol() = %q, want %q", got, tc.want)
			}

			trace := &relayRequestTrace{
				captureContent: true,
				attempts:       make(map[int]*relayAttemptBoundaryCapture),
			}
			trace.startDiagnosticAttempt(1, 2, attempt.diagnosticProtocol(), context.Background())

			upstreamRequest := httptest.NewRequest(http.MethodPost, "https://upstream.example/", nil)
			trace.wrapUpstreamRequest(1, attempt.diagnosticProtocol(), upstreamRequest)
			upstreamResponse := &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       http.NoBody,
			}
			trace.wrapUpstreamResponse(1, attempt.diagnosticProtocol(), upstreamResponse, true)

			diagnostics := trace.diagnosticsSnapshot()
			if diagnostics == nil || len(diagnostics.Attempts) != 1 || diagnostics.Attempts[0].Protocol != tc.want {
				t.Fatalf("diagnostic attempt protocol = %#v, want %q", diagnostics, tc.want)
			}
			for _, content := range trace.contents() {
				if content.Boundary == dbmodel.RelayLogBoundaryUpstreamRequest ||
					content.Boundary == dbmodel.RelayLogBoundaryUpstreamResponse {
					if content.Protocol != tc.want {
						t.Errorf("boundary %q protocol = %q, want %q", content.Boundary, content.Protocol, tc.want)
					}
				}
			}
		})
	}
}

func TestRelayAttemptDiagnosticProtocolPreservesRawAndUnknownAdapters(t *testing.T) {
	tests := []struct {
		name        string
		adapterType outbound.OutboundType
		request     *transmodel.InternalLLMRequest
		want        string
	}{
		{
			name:        "raw uses incoming endpoint protocol",
			adapterType: outbound.OutboundTypeRaw,
			request:     &transmodel.InternalLLMRequest{RawAPIFormat: transmodel.APIFormatOpenAIResponse},
			want:        "responses",
		},
		{
			name:        "passthrough uses incoming endpoint protocol",
			adapterType: outbound.OutboundTypePassthrough,
			request:     &transmodel.InternalLLMRequest{RawAPIFormat: transmodel.APIFormatAnthropicMessage},
			want:        "messages",
		},
		{
			name:        "unknown adapter keeps its adapter label",
			adapterType: outbound.OutboundType(-1),
			request:     &transmodel.InternalLLMRequest{},
			want:        "unknown",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			attempt := &relayAttempt{
				relayRequest: &relayRequest{internalRequest: tc.request},
				adapterType:  tc.adapterType,
			}
			if got := attempt.diagnosticProtocol(); got != tc.want {
				t.Fatalf("diagnosticProtocol() = %q, want %q", got, tc.want)
			}
		})
	}
}
