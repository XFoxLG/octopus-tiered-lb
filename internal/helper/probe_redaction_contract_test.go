package helper

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestChannelTestRedactsShortAndEncodedHeaderCredentials(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	shortSecret := "red"
	quotedSecret := shortSecret + `"key\part`
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		response := map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]string{"content": "OK"},
				"finish_reason": "stop",
			}},
			"echo": map[string]string{
				"short_header":  r.Header.Get("X-Short-Credential"),
				"quoted_header": r.Header.Get("X-Quoted-Credential"),
				"query_value":   url.QueryEscape(r.Header.Get("X-Quoted-Credential")),
				"path_value":    url.PathEscape(r.Header.Get("X-Quoted-Credential")),
			},
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encode probe response: %v", err)
		}
	}))
	defer server.Close()

	channel := configuredTestChannel(server.URL)
	channel.Keys[0].ChannelKey = shortSecret
	channel.ConnectionConfig.Endpoints[0].Headers = []appmodel.CustomHeader{
		{HeaderKey: "X-Short-Credential", HeaderValue: shortSecret},
		{HeaderKey: "X-Quoted-Credential", HeaderValue: quotedSecret},
	}

	summary, err := TestChannel(context.Background(), channel)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(summary.Results) != 1 || !summary.Passed {
		resultCount := len(summary.Results)
		t.Fatalf("channel probe did not complete: calls=%d result_count=%d passed=%t", calls, resultCount, summary.Passed)
	}

	responseBody := summary.Results[0].ResponseBody
	if !strings.Contains(responseBody, "OK") {
		t.Fatal("probe response lost safe context")
	}
	var decoded struct {
		Echo map[string]string `json:"echo"`
	}
	if err := json.Unmarshal([]byte(responseBody), &decoded); err != nil {
		t.Fatal("probe response detail is no longer valid JSON")
	}
	for _, field := range []string{"short_header", "quoted_header", "query_value", "path_value"} {
		if got := decoded.Echo[field]; got != "[redacted]" {
			t.Errorf("probe response field %s = %q, want complete redaction", field, got)
		}
	}
}
