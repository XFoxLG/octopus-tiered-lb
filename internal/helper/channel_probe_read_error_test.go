package helper

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	appmodel "github.com/lingyuins/octopus/internal/model"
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
