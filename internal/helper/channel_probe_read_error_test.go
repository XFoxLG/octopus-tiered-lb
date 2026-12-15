package helper

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
