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
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestTestChannelDoesNotMarkAcceptedStatusWithUnreadableBodyAsPassed(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var gets, posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/models"):
					gets.Add(1)
					w.Header().Set("Content-Length", "64")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"ok":true}`)
				case strings.HasSuffix(r.URL.Path, "/chat/completions"):
					posts.Add(1)
					w.WriteHeader(http.StatusInternalServerError)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)

			summary, err := TestChannel(context.Background(), appmodel.Channel{
				Type:     outbound.OutboundTypeOpenAIChat,
				BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
				Keys:     []appmodel.ChannelKey{{ChannelKey: "sk-test"}},
				Model:    "gpt-4o-mini",
			})
			if err != nil {
				t.Fatalf("TestChannel() error = %v", err)
			}
			if summary.Passed {
				t.Fatalf("TestChannel() passed = true for %d response body read error", status)
			}
			if len(summary.Results) != 1 {
				t.Fatalf("results len = %d, want 1", len(summary.Results))
			}
			result := summary.Results[0]
			if result.StatusCode != status {
				t.Fatalf("status code = %d, want %d", result.StatusCode, status)
			}
			if result.Passed {
				t.Fatalf("result passed = true for %d response body read error", status)
			}
			if !strings.Contains(result.Message, "read response body") {
				t.Fatalf("result message = %q, want read response body error", result.Message)
			}
			if got := gets.Load(); got != 1 {
				t.Fatalf("GET /models requests = %d, want 1", got)
			}
			if got := posts.Load(); got != 0 {
				t.Fatalf("model fallback POST requests = %d, want 0", got)
			}
		})
	}
}

func TestTestChannelKeepsFallbackForNonAcceptedStatus(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	var postCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			http.Error(w, `{"error":{"message":"unsupported"}}`, http.StatusBadRequest)
		case "/v1/chat/completions":
			postCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	summary, err := TestChannel(context.Background(), appmodel.Channel{
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
		Keys:     []appmodel.ChannelKey{{ChannelKey: "sk-test"}},
		Model:    "gpt-4o",
	})
	if err != nil {
		t.Fatalf("TestChannel() error = %v", err)
	}
	if !summary.Passed {
		t.Fatalf("TestChannel() passed = false, want true via model fallback: %#v", summary.Results)
	}
	if got := postCalls.Load(); got != 1 {
		t.Fatalf("fallback POST calls = %d, want 1", got)
	}
}
