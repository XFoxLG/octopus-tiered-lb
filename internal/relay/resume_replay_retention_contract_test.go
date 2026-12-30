package relay

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
)

func TestHandlerHistoryAndTailCursorsReplayOnlyExpectedEvents(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetRelayStreamSessionsForTest(t)
	var upstreamCalls atomic.Int32
	prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return newIndependentFixtureResponse(request, http.StatusOK, `{"choices":[]}`), nil
	})

	requestBody := `{"model":"creative-fixture","messages":[{"role":"user","content":"replay history"}],"stream":true}`
	conversationID := "history-and-tail-cursors"
	requestHash := buildRelayStreamSessionHash(dbmodel.EndpointTypeChat, int(inbound.InboundTypeOpenAIChat), 890000, []byte(requestBody))
	session, created, err := acquireRelayStreamSession(conversationID, 890000, requestHash)
	if err != nil || !created || session == nil {
		t.Fatalf("create fixture session = (%v, %t, %v)", session, created, err)
	}
	session.AddPayload([]byte("data: {\"id\":\"stored-replay-event-1\"}\n\n"))
	session.AddPayload([]byte("data: {\"id\":\"stored-replay-event-2\"}\n\n"))
	session.Finish(nil)

	history := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": conversationID,
		"Last-Event-ID":     "1",
	})
	if history.Code != http.StatusOK {
		t.Fatalf("history replay status = %d, want %d; body=%s", history.Code, http.StatusOK, history.Body.String())
	}
	if strings.Contains(history.Body.String(), "stored-replay-event-1") || !strings.Contains(history.Body.String(), "stored-replay-event-2") {
		t.Fatalf("history cursor replayed the wrong events: %s", history.Body.String())
	}

	tail := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": conversationID,
		"Last-Event-ID":     "2",
	})
	if tail.Code != http.StatusOK {
		t.Fatalf("tail replay status = %d, want %d; body=%s", tail.Code, http.StatusOK, tail.Body.String())
	}
	if strings.Contains(tail.Body.String(), "stored-replay-event-1") || strings.Contains(tail.Body.String(), "stored-replay-event-2") {
		t.Fatalf("tail cursor replayed an already-delivered event: %s", tail.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("existing-session replay dispatched %d upstream requests, want zero", upstreamCalls.Load())
	}
}

func TestHandlerExpiredExplicitResumeDoesNotDispatchUpstream(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetRelayStreamSessionsForTest(t)
	var upstreamCalls atomic.Int32
	prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return newIndependentFixtureResponse(request, http.StatusOK, `{"choices":[]}`), nil
	})

	requestBody := `{"model":"creative-fixture","messages":[{"role":"user","content":"expired replay"}],"stream":true}`
	conversationID := "expired-session"
	requestHash := buildRelayStreamSessionHash(dbmodel.EndpointTypeChat, int(inbound.InboundTypeOpenAIChat), 890000, []byte(requestBody))
	session, created, err := acquireRelayStreamSession(conversationID, 890000, requestHash)
	if err != nil || !created || session == nil {
		t.Fatalf("create fixture session = (%v, %t, %v)", session, created, err)
	}
	session.Finish(nil)
	session.mu.Lock()
	session.updatedAt = time.Now().Add(-doneSessionRetention() - time.Second)
	session.mu.Unlock()

	recorder := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": conversationID,
		"Last-Event-ID":     "1",
	})
	if recorder.Code != http.StatusConflict {
		t.Fatalf("expired resume status = %d, want %d; body=%s", recorder.Code, http.StatusConflict, recorder.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("expired resume dispatched %d upstream requests, want zero", upstreamCalls.Load())
	}
}

func TestHandlerEvictedExplicitResumeDoesNotDispatchUpstream(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetRelayStreamSessionsForTest(t)
	var upstreamCalls atomic.Int32
	prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return newIndependentFixtureResponse(request, http.StatusOK, `{"choices":[]}`), nil
	})

	maxSessions := 1
	overrideStreamSessionMaxSessions = &maxSessions
	defer func() { overrideStreamSessionMaxSessions = nil }()

	requestBody := `{"model":"creative-fixture","messages":[{"role":"user","content":"evicted replay"}],"stream":true}`
	conversationID := "evicted-session"
	requestHash := buildRelayStreamSessionHash(dbmodel.EndpointTypeChat, int(inbound.InboundTypeOpenAIChat), 890000, []byte(requestBody))
	session, created, err := acquireRelayStreamSession(conversationID, 890000, requestHash)
	if err != nil || !created || session == nil {
		t.Fatalf("create fixture session = (%v, %t, %v)", session, created, err)
	}
	session.Finish(nil)
	if _, created, err := acquireRelayStreamSession("overflow-session", 890000, requestHash+1); err != nil || !created {
		t.Fatalf("create overflow fixture session = (created=%t, err=%v)", created, err)
	}

	recorder := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": conversationID,
		"Last-Event-ID":     "1",
	})
	if recorder.Code != http.StatusConflict {
		t.Fatalf("evicted resume status = %d, want %d; body=%s", recorder.Code, http.StatusConflict, recorder.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("evicted resume dispatched %d upstream requests, want zero", upstreamCalls.Load())
	}
}
