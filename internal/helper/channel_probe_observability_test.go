package helper

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestKeyHealthProbeResponseBodyLimit(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	for _, testCase := range []struct {
		name       string
		statusCode int
		oversized  bool
	}{
		{name: "HTTP 200 exact boundary", statusCode: http.StatusOK},
		{name: "HTTP 200 oversized", statusCode: http.StatusOK, oversized: true},
		{name: "HTTP 429 exact boundary", statusCode: http.StatusTooManyRequests},
		{name: "HTTP 429 oversized", statusCode: http.StatusTooManyRequests, oversized: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			relaylog.SetCacheForTest(nil)
			bodyLength := int(channelProbeMaxResponseBodyBytes)
			if testCase.oversized {
				bodyLength++
			}
			body := strings.Repeat("x", bodyLength)
			if testCase.statusCode == http.StatusOK {
				prefix := `{"data":[]}`
				body = prefix + strings.Repeat(" ", bodyLength-len(prefix))
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(testCase.statusCode)
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(server.Close)

			channel := appmodel.Channel{
				ID:            81,
				Type:          outbound.OutboundTypeOpenAIChat,
				BaseUrls:      []appmodel.BaseUrl{{URL: server.URL}},
				Keys:          []appmodel.ChannelKey{{ID: 811, Enabled: true, ChannelKey: "fixture-body-limit-key"}},
				SkipModelTest: true,
			}
			summary, err := TestChannel(
				WithSystemProbeSource(context.Background(), SystemProbeSourceKeyHealth),
				channel,
			)
			if err != nil {
				t.Fatalf("TestChannel() error = %v", err)
			}
			wantPassed := !testCase.oversized
			if len(summary.Results) != 1 || summary.Passed != wantPassed || summary.Results[0].Passed != wantPassed {
				t.Fatalf("TestChannel() summary = %#v, want passed=%t", summary, wantPassed)
			}
			result := summary.Results[0]
			if result.StatusCode != testCase.statusCode || len(result.ResponseBody) > 4096 {
				t.Fatalf("channel result = %#v, want HTTP %d and bounded preview", result, testCase.statusCode)
			}
			if testCase.oversized && !strings.Contains(result.Message, "response body exceeds") {
				t.Fatalf("oversized result message = %q, want response-size error", result.Message)
			}

			logs := waitForSystemProbeLogs(t, 1)
			if len(logs) != 1 {
				t.Fatalf("system probe logs = %d, want exactly 1: %#v", len(logs), logs)
			}
			entry := logs[0]
			probe := entry.Diagnostics.Probe
			if probe == nil || entry.HTTPStatus != testCase.statusCode {
				t.Fatalf("system probe entry = %#v, want HTTP %d and probe evidence", entry, testCase.statusCode)
			}
			wantOutcome := appmodel.RelayLogGenerationSuccess
			wantUpstream := appmodel.RelayLogUpstreamSuccess
			wantReadState := "complete"
			wantTerminal := true
			if testCase.oversized {
				wantOutcome = appmodel.RelayLogGenerationFailed
				wantUpstream = appmodel.RelayLogUpstreamFailed
				wantReadState = "error"
				wantTerminal = false
			}
			if entry.GenerationOutcome != wantOutcome ||
				entry.UpstreamOutcome != wantUpstream ||
				probe.ReadState != wantReadState ||
				probe.TerminalObserved != wantTerminal {
				t.Fatalf("system probe outcome = generation %q upstream %q read %q terminal %t, want %q %q %q %t",
					entry.GenerationOutcome, entry.UpstreamOutcome, probe.ReadState, probe.TerminalObserved,
					wantOutcome, wantUpstream, wantReadState, wantTerminal)
			}
		})
	}
}

func TestKeyHealthProbeStopsReadingNonterminatingResponseAtLimit(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("HTTP response writer does not support flushing")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := io.WriteString(w, `{"data":[]}`); err != nil {
			return
		}
		flusher.Flush()
		chunk := strings.Repeat(" ", 32*1024)
		for {
			select {
			case <-r.Context().Done():
				return
			default:
			}
			if _, err := io.WriteString(w, chunk); err != nil {
				return
			}
			flusher.Flush()
		}
	}))
	t.Cleanup(server.Close)

	channel := appmodel.Channel{
		ID:            82,
		Type:          outbound.OutboundTypeOpenAIChat,
		BaseUrls:      []appmodel.BaseUrl{{URL: server.URL}},
		Keys:          []appmodel.ChannelKey{{ID: 821, Enabled: true, ChannelKey: "fixture-nonterminating-key"}},
		SkipModelTest: true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	summary, err := TestChannel(
		WithSystemProbeSource(ctx, SystemProbeSourceKeyHealth),
		channel,
	)
	if err != nil {
		t.Fatalf("TestChannel() error = %v", err)
	}
	if summary.Passed || len(summary.Results) != 1 || summary.Results[0].Passed {
		t.Fatalf("TestChannel() summary = %#v, want one failed result", summary)
	}
	if !strings.Contains(summary.Results[0].Message, "response body exceeds") {
		t.Fatalf("nonterminating response error = %q, want response-size error", summary.Results[0].Message)
	}

	logs := waitForSystemProbeLogs(t, 1)
	if len(logs) != 1 {
		t.Fatalf("system probe logs = %d, want exactly 1: %#v", len(logs), logs)
	}
	entry := logs[0]
	probe := entry.Diagnostics.Probe
	if probe == nil ||
		entry.HTTPStatus != http.StatusOK ||
		entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
		entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
		probe.ReadState == "complete" ||
		probe.TerminalObserved {
		t.Fatalf("nonterminating response was not recorded as incomplete: %#v", entry)
	}
}

func TestConfiguredKeyHealthRecordsFinalProtocolOutcome(t *testing.T) {
	for _, testCase := range []struct {
		name           string
		responseBody   string
		wantPassed     bool
		wantGeneration string
		wantTerminal   bool
	}{
		{
			name:           "malformed protocol JSON",
			responseBody:   `{"choices":[`,
			wantGeneration: "unknown",
		},
		{
			name:           "missing terminal",
			responseBody:   `{"id":"chat-1","object":"chat.completion","model":"model-a","choices":[{"index":0,"message":{"role":"assistant","content":"partial"}}]}`,
			wantGeneration: "unknown",
		},
		{
			name:           "completed terminal",
			responseBody:   `{"id":"chat-1","object":"chat.completion","model":"model-a","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
			wantPassed:     true,
			wantGeneration: "completed",
			wantTerminal:   true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			setupHelperDB(t)
			relaylog.SetCacheForTest(nil)
			t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
			xurl.SetSSRFAllowPrivateForTest(true)
			t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, testCase.responseBody)
			}))
			t.Cleanup(server.Close)

			channel := configuredTestChannel(server.URL + "/service")
			channel.ID = 83
			channel.Keys = []appmodel.ChannelKey{{ID: 831, Enabled: true, ChannelKey: "fixture-configured-semantic-key"}}
			channel.ConnectionConfig.Endpoints[0].ForwardMode = "passthrough"
			summary, err := TestChannel(
				WithSystemProbeSource(context.Background(), SystemProbeSourceKeyHealth),
				channel,
			)
			if err != nil {
				t.Fatalf("TestChannel() error = %v", err)
			}
			if len(summary.Results) != 1 || summary.Passed != testCase.wantPassed || summary.Results[0].Passed != testCase.wantPassed {
				t.Fatalf("TestChannel() summary = %#v, want passed=%t", summary, testCase.wantPassed)
			}

			logs := waitForSystemProbeLogs(t, 1)
			if len(logs) != 1 {
				t.Fatalf("system probe logs = %d, want exactly 1: %#v", len(logs), logs)
			}
			entry := logs[0]
			probe := entry.Diagnostics.Probe
			if probe == nil || entry.HTTPStatus != http.StatusOK || probe.ReadState != "complete" {
				t.Fatalf("system probe entry = %#v, want complete HTTP 200 evidence", entry)
			}
			wantOutcome := appmodel.RelayLogGenerationFailed
			wantUpstream := appmodel.RelayLogUpstreamFailed
			if testCase.wantPassed {
				wantOutcome = appmodel.RelayLogGenerationSuccess
				wantUpstream = appmodel.RelayLogUpstreamSuccess
			}
			if entry.GenerationOutcome != wantOutcome ||
				entry.UpstreamOutcome != wantUpstream ||
				probe.GenerationState != testCase.wantGeneration ||
				probe.TerminalObserved != testCase.wantTerminal {
				t.Fatalf("configured protocol outcome = %#v, want generation=%q upstream=%q state=%q terminal=%t",
					entry, wantOutcome, wantUpstream, testCase.wantGeneration, testCase.wantTerminal)
			}
		})
	}
}
