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

func TestChannelProbeDrainsSuccessfulLargeResponses(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	const key = "fixture-large-response-key"
	body := strings.Repeat("x", 16*1024)
	successBody := `{"data":[{"id":"` + body + `"}]}`
	for _, statusCode := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			relaylog.SetCacheForTest(nil)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(statusCode)
				responseBody := body
				if statusCode == http.StatusOK {
					responseBody = successBody
				}
				_, _ = io.WriteString(w, responseBody)
			}))
			t.Cleanup(server.Close)

			channel := appmodel.Channel{
				ID:            71,
				Type:          outbound.OutboundTypeOpenAIChat,
				BaseUrls:      []appmodel.BaseUrl{{URL: server.URL}},
				Keys:          []appmodel.ChannelKey{{ID: 701, Enabled: true, ChannelKey: key}},
				SkipModelTest: true,
			}
			summary, err := TestChannel(
				WithSystemProbeSource(context.Background(), SystemProbeSourceKeyHealth),
				channel,
			)
			if err != nil {
				t.Fatalf("TestChannel() error = %v", err)
			}
			if !summary.Passed || len(summary.Results) != 1 {
				t.Fatalf("TestChannel() summary = %#v, want one passing result", summary)
			}
			if !summary.Results[0].Passed || summary.Results[0].StatusCode != statusCode {
				t.Fatalf("channel result = %#v, want passing HTTP %d", summary.Results[0], statusCode)
			}
			if len(summary.Results[0].ResponseBody) > 4096 {
				t.Fatalf("response preview has %d bytes, want at most 4096", len(summary.Results[0].ResponseBody))
			}

			logs := waitForSystemProbeLogs(t, 1)
			if len(logs) != 1 {
				t.Fatalf("system probe logs = %d, want exactly 1: %#v", len(logs), logs)
			}
			entry := logs[0]
			if entry.HTTPStatus != statusCode ||
				entry.GenerationOutcome != appmodel.RelayLogGenerationSuccess ||
				entry.UpstreamOutcome != appmodel.RelayLogUpstreamSuccess {
				t.Fatalf("large successful response was misclassified: %#v", entry)
			}
			probe := entry.Diagnostics.Probe
			if probe == nil || probe.ReadState != "complete" || !probe.TerminalObserved {
				t.Fatalf("large successful response was not read to EOF: %#v", probe)
			}
		})
	}

	t.Run("large failed response keeps the HTTP failure classification", func(t *testing.T) {
		relaylog.SetCacheForTest(nil)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(server.Close)

		channel := appmodel.Channel{
			ID:            72,
			Type:          outbound.OutboundTypeOpenAIChat,
			BaseUrls:      []appmodel.BaseUrl{{URL: server.URL}},
			Keys:          []appmodel.ChannelKey{{ID: 702, Enabled: true, ChannelKey: key}},
			SkipModelTest: true,
		}
		summary, err := TestChannel(
			WithSystemProbeSource(context.Background(), SystemProbeSourceKeyHealth),
			channel,
		)
		if err != nil {
			t.Fatalf("TestChannel() error = %v", err)
		}
		if summary.Passed || len(summary.Results) != 1 {
			t.Fatalf("TestChannel() summary = %#v, want one failed result", summary)
		}
		if summary.Results[0].Passed ||
			summary.Results[0].StatusCode != http.StatusUnauthorized ||
			summary.Results[0].Message != "upstream error: 401" ||
			len(summary.Results[0].ResponseBody) != 4096 {
			t.Fatalf("failed channel result = %#v, want HTTP 401 with a bounded 4096-byte preview", summary.Results[0])
		}

		logs := waitForSystemProbeLogs(t, 1)
		if len(logs) != 1 {
			t.Fatalf("system probe logs = %d, want exactly 1: %#v", len(logs), logs)
		}
		entry := logs[0]
		if entry.HTTPStatus != http.StatusUnauthorized ||
			entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
			entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed {
			t.Fatalf("large failed response changed failure classification: %#v", entry)
		}
		if entry.Diagnostics.Probe == nil || entry.Diagnostics.Probe.ReadState != "closed" {
			t.Fatalf("failed response preview was not bounded: %#v", entry.Diagnostics.Probe)
		}
	})
}

func TestKeyHealthProbeRejectsUnreadableAcceptedResponses(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	for _, statusCode := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(http.StatusText(statusCode), func(t *testing.T) {
			relaylog.SetCacheForTest(nil)
			var getCount atomic.Int32
			var postCount atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					getCount.Add(1)
					w.Header().Set("Content-Length", "128")
					w.WriteHeader(statusCode)
					_, _ = io.WriteString(w, `{"data":[]}`)
				case http.MethodPost:
					postCount.Add(1)
					http.Error(w, "unexpected fallback", http.StatusInternalServerError)
				default:
					http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)

			channel := appmodel.Channel{
				ID:       73,
				Type:     outbound.OutboundTypeOpenAIChat,
				BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
				Keys:     []appmodel.ChannelKey{{ID: 703, Enabled: true, ChannelKey: "fixture-incomplete-key"}},
				Model:    "model-a",
			}
			summary, err := TestChannel(
				WithSystemProbeSource(context.Background(), SystemProbeSourceKeyHealth),
				channel,
			)
			if err != nil {
				t.Fatalf("TestChannel() error = %v", err)
			}
			if summary.Passed || len(summary.Results) != 1 || summary.Results[0].Passed {
				t.Fatalf("TestChannel() summary = %#v, want one failed result", summary)
			}
			if summary.Results[0].StatusCode != statusCode ||
				!strings.Contains(summary.Results[0].Message, "read response body") {
				t.Fatalf("TestChannel() result = %#v, want HTTP %d body-read failure", summary.Results[0], statusCode)
			}
			if getCount.Load() != 1 || postCount.Load() != 0 {
				t.Fatalf("request counts GET/POST = %d/%d, want 1/0", getCount.Load(), postCount.Load())
			}

			logs := waitForSystemProbeLogs(t, 1)
			if len(logs) != 1 {
				t.Fatalf("system probe logs = %d, want exactly 1: %#v", len(logs), logs)
			}
			entry := logs[0]
			probe := entry.Diagnostics.Probe
			if entry.HTTPStatus != statusCode ||
				entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
				entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
				probe.ReadState != "error" ||
				probe.TerminalObserved {
				t.Fatalf("incomplete key-health response was misclassified: %#v", entry)
			}
		})
	}
}

func TestKeyHealthProbeRejectsSuccessfulHTTPErrorEnvelope(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	var postCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCount.Add(1)
			http.Error(w, "unexpected fallback", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"error":{"message":"quota exhausted","type":"insufficient_quota"}}`)
	}))
	t.Cleanup(server.Close)

	summary, err := TestChannel(
		WithSystemProbeSource(context.Background(), SystemProbeSourceKeyHealth),
		appmodel.Channel{
			ID:       74,
			Type:     outbound.OutboundTypeOpenAIChat,
			BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
			Keys:     []appmodel.ChannelKey{{ID: 704, Enabled: true, ChannelKey: "fixture-error-envelope-key"}},
			Model:    "model-a",
		},
	)
	if err != nil {
		t.Fatalf("TestChannel() error = %v", err)
	}
	if summary.Passed || len(summary.Results) != 1 || summary.Results[0].Passed {
		t.Fatalf("TestChannel() summary = %#v, want one failed result", summary)
	}
	if !strings.Contains(summary.Results[0].Message, "upstream error") {
		t.Fatalf("message = %q, want upstream error diagnostic", summary.Results[0].Message)
	}
	if postCount.Load() != 0 {
		t.Fatalf("model fallback POST count = %d, want 0", postCount.Load())
	}

	logs := waitForSystemProbeLogs(t, 1)
	if len(logs) != 1 {
		t.Fatalf("system probe logs = %d, want exactly 1: %#v", len(logs), logs)
	}
	entry := logs[0]
	if entry.HTTPStatus != http.StatusOK ||
		entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
		entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed {
		t.Fatalf("HTTP 200 error envelope was misclassified: %#v", entry)
	}
}

func TestTestChannelManualFallbackPreservesAcceptedResponseWithoutProtocolTerminal(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models":
			http.Error(w, `{"error":"models unavailable"}`, http.StatusBadRequest)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"model-a","choices":[{"index":0,"message":{"role":"assistant","content":"partial"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	summary, err := TestChannel(context.Background(), appmodel.Channel{
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
		Keys:     []appmodel.ChannelKey{{ChannelKey: "fixture-manual-key"}},
		Model:    "model-a",
	})
	if err != nil {
		t.Fatalf("TestChannel() error = %v", err)
	}
	if !summary.Passed || len(summary.Results) != 1 || !summary.Results[0].Passed {
		t.Fatalf("manual channel test = %#v, want historical adapter-success behavior", summary)
	}
	if summary.Results[0].Message != "ok (via model call)" {
		t.Fatalf("result message = %q, want model fallback success", summary.Results[0].Message)
	}
}
