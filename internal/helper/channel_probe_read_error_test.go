package helper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestTestChannelDoesNotMarkSuccessfulStatusWithUnreadableBodyAsPassed(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "128")
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	t.Cleanup(server.Close)

	summary, err := TestChannel(context.Background(), appmodel.Channel{
		Type:          outbound.OutboundTypeOpenAIChat,
		BaseUrls:      []appmodel.BaseUrl{{URL: server.URL}},
		Keys:          []appmodel.ChannelKey{{ChannelKey: "sk-test"}},
		SkipModelTest: true,
	})
	if err != nil {
		t.Fatalf("TestChannel() error = %v", err)
	}
	if summary.Passed {
		t.Fatal("TestChannel() passed = true, want false for a truncated response body")
	}
	if len(summary.Results) != 1 {
		t.Fatalf("results len = %d, want 1", len(summary.Results))
	}
	result := summary.Results[0]
	if result.StatusCode != http.StatusOK {
		t.Fatalf("status code = %d, want 200", result.StatusCode)
	}
	if result.Passed {
		t.Fatal("channel result passed = true, want false for a body read error")
	}
	if !strings.Contains(result.Message, "read response body") {
		t.Fatalf("message = %q, want body read diagnostic", result.Message)
	}
}

func TestTestChannelDoesNotRunModelFallbackWhenAcceptedStatusBodyReadFails(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	for _, statusCode := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(statusCode), func(t *testing.T) {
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
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
				default:
					t.Errorf("unexpected request method %q", r.Method)
					http.Error(w, "unexpected request", http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)

			summary, err := TestChannel(context.Background(), appmodel.Channel{
				Type:     outbound.OutboundTypeOpenAIChat,
				BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
				Keys:     []appmodel.ChannelKey{{ChannelKey: "sk-test"}},
				Model:    "gpt-test",
			})
			if err != nil {
				t.Fatalf("TestChannel() error = %v", err)
			}
			if got := getCount.Load(); got != 1 {
				t.Errorf("GET request count = %d, want 1", got)
			}
			if got := postCount.Load(); got != 0 {
				t.Errorf("model POST request count = %d, want 0 after an incomplete /models response", got)
			}
			if summary.Passed {
				t.Fatal("TestChannel() passed = true, want false for a truncated /models response")
			}
			if len(summary.Results) != 1 {
				t.Fatalf("results len = %d, want 1", len(summary.Results))
			}
			result := summary.Results[0]
			if result.StatusCode != statusCode {
				t.Errorf("status code = %d, want %d", result.StatusCode, statusCode)
			}
			if result.Passed {
				t.Fatal("channel result passed = true, want false for an incomplete /models response")
			}
			if !strings.Contains(result.Message, "read response body") {
				t.Errorf("message = %q, want body read diagnostic", result.Message)
			}
		})
	}
}

func TestTestChannelRejectsSuccessfulHTTPErrorEnvelope(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"error":{"message":"quota exhausted","type":"insufficient_quota"}}`)
	}))
	t.Cleanup(server.Close)

	summary, err := TestChannel(context.Background(), appmodel.Channel{
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
		Keys:     []appmodel.ChannelKey{{ChannelKey: "sk-test"}},
		Model:    "gpt-test",
	})
	if err != nil {
		t.Fatalf("TestChannel() error = %v", err)
	}
	if summary.Passed || len(summary.Results) != 1 {
		t.Fatalf("TestChannel() summary = %#v, want one failed result", summary)
	}
	if summary.Results[0].Passed {
		t.Fatal("channel result passed = true, want false for an HTTP 200 error envelope")
	}
	if !strings.Contains(summary.Results[0].Message, "upstream error") {
		t.Fatalf("message = %q, want upstream error diagnostic", summary.Results[0].Message)
	}
}

func TestSuccessfulMalformedModelsResponsesFailFetchKeyHealthAndSystemProbes(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "empty body"},
		{name: "non-JSON", body: "upstream unavailable"},
		{name: "truncated JSON", body: `{"data":[`},
		{name: "HTTP 200 error envelope", body: `{"error":{"message":"quota exhausted"}}`},
		{name: "missing model list", body: `{}`},
		{name: "null model list", body: `{"data":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relaylog.SetCacheForTest(nil)
			var getCount atomic.Int32
			var postCount atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					getCount.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, tc.body)
				case http.MethodPost:
					postCount.Add(1)
					http.Error(w, "unexpected fallback", http.StatusInternalServerError)
				default:
					t.Errorf("unexpected request method %q", r.Method)
					http.Error(w, "unexpected request", http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)

			channel := appmodel.Channel{
				ID:       75,
				Type:     outbound.OutboundTypeOpenAIChat,
				BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
				Keys:     []appmodel.ChannelKey{{ID: 705, Enabled: true, ChannelKey: "sk-test"}},
				Model:    "gpt-test",
			}
			if _, err := FetchModels(
				WithSystemProbeSource(context.Background(), SystemProbeSourceModelSync),
				channel,
			); err == nil {
				t.Fatal("FetchModels() error = nil, want malformed response failure")
			}

			perKey, err := FetchModelsPerKey(
				WithSystemProbeSource(context.Background(), SystemProbeSourceModelSync),
				channel,
			)
			if err != nil {
				t.Fatalf("FetchModelsPerKey() error = %v", err)
			}
			if len(perKey.Results) != 1 || perKey.Results[0].Passed {
				t.Fatalf("per-key result = %#v, want one failed key result", perKey.Results)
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
			if len(summary.Results[0].ResponseBody) > 4096 {
				t.Fatalf("response preview has %d bytes, want at most 4096", len(summary.Results[0].ResponseBody))
			}
			if !strings.Contains(summary.Results[0].Message, "decode response body") &&
				!strings.Contains(summary.Results[0].Message, "upstream error") &&
				!strings.Contains(summary.Results[0].Message, "response field") &&
				!strings.Contains(summary.Results[0].Message, "response is missing") {
				t.Fatalf("TestChannel() message = %q, want a decode or upstream error", summary.Results[0].Message)
			}
			if got := getCount.Load(); got != 3 {
				t.Errorf("GET request count = %d, want 3", got)
			}
			if got := postCount.Load(); got != 0 {
				t.Errorf("model fallback POST count = %d, want 0", got)
			}

			logs := waitForSystemProbeLogs(t, 3)
			if len(logs) != 3 {
				t.Fatalf("system probe logs = %d, want exactly 3: %#v", len(logs), logs)
			}
			for _, entry := range logs {
				if entry.HTTPStatus != http.StatusOK ||
					entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
					entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed {
					t.Fatalf("malformed HTTP 200 response was classified as successful: %#v", entry)
				}
			}
		})
	}
}

func TestChannelProbePreviewRedactsRequestCredentials(t *testing.T) {
	for _, secret := range []string{
		"custom-key-sensitive-value-123456",
		`test-secret-with-"quote"-and-\slash`,
	} {
		t.Run("credential", func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				encodedSecret, _ := json.Marshal(r.Header.Get("X-Probe-Key"))
				_, _ = io.WriteString(w, `{"error":`+string(encodedSecret)+`}`)
			}))
			t.Cleanup(server.Close)
			request, err := http.NewRequest(http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("X-Probe-Key", secret)

			_, preview, err := doChannelProbeRequest(server.Client(), request, "data")
			if err == nil {
				t.Fatal("doChannelProbeRequest() error = nil, want error envelope failure")
			}
			encodedSecret, _ := json.Marshal(secret)
			escapedSecret := string(encodedSecret[1 : len(encodedSecret)-1])
			if strings.Contains(preview, secret) || strings.Contains(preview, escapedSecret) {
				t.Fatalf("response preview exposes request credential: %q", preview)
			}
			if !strings.Contains(preview, "[redacted]") {
				t.Fatalf("response preview has no redaction marker: %q", preview)
			}
			if len(preview) > 4096 {
				t.Fatalf("response preview has %d bytes, want at most 4096", len(preview))
			}
		})
	}
}

func TestChannelProbeRedactsCredentialsWhenAcceptedBodyReadFails(t *testing.T) {
	const secret = `test-secret-with-"quote"-and-\slash`
	encodedSecret, err := json.Marshal(secret)
	if err != nil {
		t.Fatal(err)
	}
	responseBody := `{"error":` + string(encodedSecret) + `}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(responseBody)+32))
		_, _ = io.WriteString(w, responseBody)
	}))
	t.Cleanup(server.Close)

	request, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+secret)
	_, preview, err := doChannelProbeRequest(server.Client(), request, "data")
	if err == nil || !strings.Contains(err.Error(), "read response body") {
		t.Fatalf("doChannelProbeRequest() error = %v, want body-read failure", err)
	}
	if strings.Contains(preview, secret) || strings.Contains(preview, string(encodedSecret[1:len(encodedSecret)-1])) {
		t.Fatal("truncated response preview exposes request credential")
	}
	if !strings.Contains(preview, "[redacted]") {
		t.Fatal("truncated response preview has no redaction marker")
	}
}
