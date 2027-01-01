package helper

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestSystemProbeKeyHealthRecordsFallbackSemanticOutcomes(t *testing.T) {
	for testCaseIndex, testCase := range []struct {
		name           string
		responseBody   string
		wantPassed     bool
		wantGeneration string
		wantTerminal   bool
	}{
		{
			name:           "error envelope",
			responseBody:   `{"error":{"message":"model rejected"}}`,
			wantGeneration: "unknown",
		},
		{
			name:           "missing terminal",
			responseBody:   `{"id":"chat-1","object":"chat.completion","model":"model-a","choices":[{"index":0,"message":{"role":"assistant","content":"partial"}}]}`,
			wantGeneration: "unknown",
		},
		{
			name:           "completed response",
			responseBody:   `{"id":"chat-1","object":"chat.completion","model":"model-a","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`,
			wantPassed:     true,
			wantGeneration: "completed",
			wantTerminal:   true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			channelID := 5000 + testCaseIndex
			setupHelperDB(t)
			relaylog.SetCacheForTest(nil)
			t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
			xurl.SetSSRFAllowPrivateForTest(true)
			t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })
			const fixtureKey = "auth-value"
			var postCount atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					http.Error(w, `{"error":"models unavailable"}`, http.StatusBadRequest)
				case "/v1/chat/completions":
					postCount.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, testCase.responseBody)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			channel := appmodel.Channel{
				ID:                channelID,
				Name:              "health-channel",
				Type:              outbound.OutboundTypeOpenAIChat,
				UpstreamProtocols: []string{"chat_only"},
				BaseUrls:          []appmodel.BaseUrl{{URL: server.URL}},
				Keys:              []appmodel.ChannelKey{{ID: 303, Enabled: true, ChannelKey: fixtureKey}},
				Model:             "model-a",
			}
			summary, err := TestChannel(
				WithSystemProbeSource(context.Background(), SystemProbeSourceKeyHealth),
				channel,
			)
			if err != nil {
				t.Fatalf("TestChannel() error = %v", err)
			}
			if summary.Passed != testCase.wantPassed {
				t.Fatalf("TestChannel() passed = %t, want %t: %#v", summary.Passed, testCase.wantPassed, summary)
			}
			if count := postCount.Load(); count != 1 {
				t.Fatalf("fallback POST count = %d, want exactly one", count)
			}

			logs := waitForSystemProbeLogsForChannel(t, channelID, 2)
			if len(logs) != 2 {
				t.Fatalf("system probe logs = %d, want GET and fallback POST: %#v", len(logs), logs)
			}
			var fallback *appmodel.RelayLog
			for index := range logs {
				entry := &logs[index]
				if entry.Diagnostics == nil || entry.Diagnostics.Probe == nil {
					t.Fatalf("missing system probe metadata: %#v", entry)
				}
				if strings.Contains(entry.RequestAPIKeyName, fixtureKey) || strings.Contains(entry.Error, fixtureKey) {
					t.Fatalf("secret leaked in system probe log: %#v", entry)
				}
				if entry.Diagnostics.Probe.TerminalKind == systemProbeCategoryModelCall {
					fallback = entry
				}
			}
			if fallback == nil {
				t.Fatalf("missing model fallback log: %#v", logs)
			}

			probe := fallback.Diagnostics.Probe
			wantOutcome := appmodel.RelayLogGenerationFailed
			wantUpstream := appmodel.RelayLogUpstreamFailed
			if testCase.wantPassed {
				wantOutcome = appmodel.RelayLogGenerationSuccess
				wantUpstream = appmodel.RelayLogUpstreamSuccess
			}
			if fallback.HTTPStatus != http.StatusOK ||
				fallback.GenerationOutcome != wantOutcome ||
				fallback.UpstreamOutcome != wantUpstream ||
				probe.ReadState != "complete" ||
				probe.GenerationState != testCase.wantGeneration ||
				probe.TerminalObserved != testCase.wantTerminal {
				t.Fatalf("fallback semantic outcome = %#v, want generation=%q terminal=%t",
					fallback, testCase.wantGeneration, testCase.wantTerminal)
			}
			if !testCase.wantPassed && fallback.Error != "model response did not complete normally" {
				t.Fatalf("fallback error = %q, want explicit semantic failure", fallback.Error)
			}
		})
	}
}
