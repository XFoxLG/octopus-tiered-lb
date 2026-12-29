package relay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lingyuins/octopus/internal/client"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
)

func TestHandlerNonStreamingSuccessBodyHonorsOperationDeadline(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	allowPrivateTestTarget(t)

	var upstreamCalls atomic.Int32
	headersFlushed := make(chan struct{}, 1)
	bodyClosed := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		call := upstreamCalls.Add(1)
		if call == 1 {
			writer.Header().Set("Content-Type", "application/x-fixture-upstream")
			writer.Header().Set("X-Fixture-Upstream", "must-not-commit")
			writer.WriteHeader(http.StatusOK)
			if _, err := io.WriteString(writer, "partial upstream body"); err != nil {
				t.Errorf("write stalled fixture prefix: %v", err)
				return
			}
			writer.(http.Flusher).Flush()
			headersFlushed <- struct{}{}
			<-request.Context().Done()
			bodyClosed <- struct{}{}
			return
		}

		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"id":"fixture","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"completed before deadline"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":3,"total_tokens":4}}`)
	}))
	defer func() {
		server.CloseClientConnections()
		server.Close()
	}()

	fixtureID := prepareIndependentRequestFixture(t, nil)
	fixtureHTTPClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatal(err)
	}
	fixtureHTTPClient.Transport = http.DefaultTransport
	fixtureChannel, err := channel.Get(fixtureID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixtureChannel.BaseUrls = []dbmodel.BaseUrl{{URL: server.URL}}
	channel.GetCache().Set(fixtureID, *fixtureChannel)

	fixtureGroup, err := group.GroupGet(fixtureID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixtureGroup.RequestTimeoutSeconds = 2
	noRecoveryDeadline := 0
	fixtureGroup.FirstVisibleRecoveryTimeoutSeconds = &noRecoveryDeadline
	group.GetCache().Set(fixtureID, *fixtureGroup)
	group.RebuildIndexes()

	handlerFinished := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		handlerFinished <- serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"stalled fixture"}],"stream":false}`)
	}()
	select {
	case <-headersFlushed:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not flush successful response headers")
	}
	var stalledRecorder *httptest.ResponseRecorder
	select {
	case stalledRecorder = <-handlerFinished:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled successful response body bypassed the operation deadline")
	}
	stalledResponse := stalledRecorder.Result()
	if stalledResponse.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("stalled response status = %d, want 504; body=%s", stalledResponse.StatusCode, stalledRecorder.Body.String())
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("stalled request made %d upstream calls, want 1", upstreamCalls.Load())
	}
	select {
	case <-bodyClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed-out response body was not closed")
	}
	if strings.Contains(stalledRecorder.Body.String(), "partial upstream body") {
		t.Fatalf("partial upstream body reached the client: %s", stalledRecorder.Body.String())
	}
	if got := stalledResponse.Header.Get("X-Fixture-Upstream"); got != "" {
		t.Fatalf("upstream response header committed before body completion: %q", got)
	}
	if got := stalledResponse.Header.Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("timeout response content type = %q, want the gateway JSON error", got)
	}
	if !strings.Contains(stalledRecorder.Body.String(), "relay operation timed out") {
		t.Fatalf("gateway timeout attribution missing: %s", stalledRecorder.Body.String())
	}

	completedRecorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"completed fixture"}],"stream":false}`)
	if completedRecorder.Code != http.StatusOK || !strings.Contains(completedRecorder.Body.String(), "completed before deadline") {
		t.Fatalf("completed response was not delivered: status=%d body=%s", completedRecorder.Code, completedRecorder.Body.String())
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("completed request made %d cumulative upstream calls, want 2", upstreamCalls.Load())
	}
}
