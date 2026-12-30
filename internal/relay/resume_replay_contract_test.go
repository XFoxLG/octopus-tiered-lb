package relay

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
)

func serveResumeReplayFixtureRequest(requestBody string, headers map[string]string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	requestContext, _ := gin.CreateTestContext(recorder)
	requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(requestBody))
	requestContext.Request.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		requestContext.Request.Header.Set(name, value)
	}
	requestContext.Set("api_key_id", 890000)
	Handler(dbmodel.EndpointTypeChat, inbound.InboundTypeOpenAIChat, requestContext)
	return recorder
}

func TestHandlerExplicitResumeMissingSessionDoesNotDispatchUpstream(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetRelayStreamSessionsForTest(t)
	var upstreamCalls atomic.Int32
	prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"fresh","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"fresh generation"},"finish_reason":"stop"}]}`), nil
	})

	requestBody := `{"model":"creative-fixture","messages":[{"role":"user","content":"resume this stream"}],"stream":true}`
	recorder := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": "missing-session",
		"Last-Event-ID":     "1",
	})
	if recorder.Code != http.StatusConflict {
		t.Fatalf("missing explicit resume status = %d, want %d; body=%s", recorder.Code, http.StatusConflict, recorder.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("missing explicit resume dispatched %d upstream requests, want zero", upstreamCalls.Load())
	}
	if !strings.Contains(strings.ToLower(recorder.Body.String()), "session") {
		t.Fatalf("missing-session error was not explicit: %s", recorder.Body.String())
	}
}

func TestHandlerExplicitResumeRejectsInvalidCursorWithoutDispatch(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetRelayStreamSessionsForTest(t)
	var upstreamCalls atomic.Int32
	prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"fresh","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"fresh generation"},"finish_reason":"stop"}]}`), nil
	})

	requestBody := `{"model":"creative-fixture","messages":[{"role":"user","content":"resume this stream"}],"stream":true}`
	for _, testCase := range []struct {
		name    string
		headers map[string]string
	}{
		{name: "negative cursor", headers: map[string]string{"X-Conversation-ID": "invalid-cursor", "Last-Event-ID": "-1"}},
		{name: "nonnumeric cursor", headers: map[string]string{"X-Conversation-ID": "invalid-cursor", "Last-Event-ID": "not-a-sequence"}},
		{name: "cursor without conversation identity", headers: map[string]string{"Last-Event-ID": "1"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := serveResumeReplayFixtureRequest(requestBody, testCase.headers)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("invalid explicit resume status = %d, want %d; body=%s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
			}
			if upstreamCalls.Load() != 0 {
				t.Fatalf("invalid explicit resume dispatched %d upstream requests, want zero", upstreamCalls.Load())
			}
		})
	}
}

func TestRelayStreamReplayRejectsFutureCursorAndAcceptsTailCursor(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetRelayStreamSessionsForTest(t)
	var upstreamCalls atomic.Int32
	prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"fresh","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"fresh generation"},"finish_reason":"stop"}]}`), nil
	})

	requestBody := `{"model":"creative-fixture","messages":[{"role":"user","content":"resume this stream"}],"stream":true}`
	conversationID := "existing-session"
	requestHash := buildRelayStreamSessionHash(dbmodel.EndpointTypeChat, int(inbound.InboundTypeOpenAIChat), 890000, []byte(requestBody))
	session, created, err := acquireRelayStreamSession(conversationID, 890000, requestHash)
	if err != nil || !created || session == nil {
		t.Fatalf("create fixture session = (%v, %t, %v)", session, created, err)
	}
	session.AddPayload([]byte("data: {\"id\":\"event-1\"}\n\n"))
	session.Finish(nil)
	events, done, snapshotErr := session.Snapshot(0)
	if snapshotErr != nil || !done || len(events) != 1 {
		t.Fatalf("fixture session snapshot = (%d events, done=%t, err=%v)", len(events), done, snapshotErr)
	}
	tailCursor := events[len(events)-1].Sequence

	future := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": conversationID,
		"Last-Event-ID":     fmt.Sprint(tailCursor + 1),
	})
	if future.Code != http.StatusConflict {
		t.Fatalf("future cursor status = %d, want %d; body=%s", future.Code, http.StatusConflict, future.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("future cursor dispatched %d upstream requests, want zero", upstreamCalls.Load())
	}

	tail := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": conversationID,
		"Last-Event-ID":     fmt.Sprint(tailCursor),
	})
	if tail.Code != http.StatusOK {
		t.Fatalf("valid tail cursor status = %d, want %d; body=%s", tail.Code, http.StatusOK, tail.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("valid tail cursor dispatched %d upstream requests, want zero", upstreamCalls.Load())
	}
}
