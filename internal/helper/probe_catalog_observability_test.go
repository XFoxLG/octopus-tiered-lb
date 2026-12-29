package helper

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestSystemProbeConnectionCatalogUsesParseOutcome(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"error":{"message":"private upstream error","type":"rate_limit_error"}}`)
	}))
	t.Cleanup(server.Close)

	channel := configuredTestChannel(server.URL)
	channel.ID = 804
	channel.Name = "connection-catalog-error"
	channel.Keys = []appmodel.ChannelKey{{ID: 904, Enabled: true, ChannelKey: "fixture-catalog-key"}}
	result, err := FetchModelsPerKeyShortTimeout(
		WithSystemProbeSource(context.Background(), SystemProbeSourceModelSync),
		channel,
	)
	if err != nil {
		t.Fatalf("FetchModelsPerKeyShortTimeout() error = %v", err)
	}
	if len(result.Results) != 1 || result.Results[0].Passed {
		t.Fatalf("per-key result = %#v, want one failed key result", result.Results)
	}

	logs := waitForSystemProbeLogs(t, 1)
	if len(logs) != 1 {
		t.Fatalf("system probe logs = %d, want one entry: %#v", len(logs), logs)
	}
	entry := logs[0]
	if entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
		entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
		entry.Attempts[0].Status != appmodel.AttemptFailed {
		t.Fatalf("connection catalog parser failure was logged as success: %#v", entry)
	}
	if strings.Contains(entry.Error, "private upstream error") ||
		strings.Contains(entry.Error, "rate_limit_error") ||
		strings.Contains(entry.Error, "fixture-catalog-key") {
		t.Fatalf("system probe error leaked response or key: %#v", entry)
	}
}

type countedReadCloser struct {
	reader *strings.Reader
	read   int64
}

func (body *countedReadCloser) Read(data []byte) (int, error) {
	n, err := body.reader.Read(data)
	body.read += int64(n)
	return n, err
}

func (body *countedReadCloser) Close() error {
	return nil
}

func TestReadModelListHTTPErrorRedactsAndBoundsBodyRead(t *testing.T) {
	responseBody := strings.Repeat("private upstream detail credential-like-value ", 100)
	body := &countedReadCloser{reader: strings.NewReader(responseBody)}
	err := readModelListHTTPError(&http.Response{
		StatusCode: http.StatusTooManyRequests,
		Body:       body,
	})
	if err == nil || err.Error() != "fetch models failed: status 429" {
		t.Fatalf("readModelListHTTPError() error = %v, want status-only error", err)
	}
	if body.read > 1024 {
		t.Fatalf("read %d response bytes, want at most 1024", body.read)
	}
	if strings.Contains(err.Error(), "private upstream") || strings.Contains(err.Error(), "credential-like-value") {
		t.Fatalf("readModelListHTTPError() exposed response body: %v", err)
	}
}
