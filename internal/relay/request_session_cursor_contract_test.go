package relay

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
	transmodel "github.com/lingyuins/octopus/internal/transformer/model"
)

func TestPopulateRelayRequestSessionFieldsCursorSourcePrecedence(t *testing.T) {
	testCases := []struct {
		name         string
		requestURL   string
		requestBody  string
		headerValues []string
		wantPresent  bool
		wantValid    bool
		wantSequence int64
	}{
		{
			name:         "header explicit zero takes precedence over query and body",
			requestURL:   "/v1/chat/completions?last_event_id=6",
			requestBody:  `{"last_event_id":8}`,
			headerValues: []string{"0"},
			wantPresent:  true,
			wantValid:    true,
			wantSequence: 0,
		},
		{
			name:         "query explicit zero takes precedence over body",
			requestURL:   "/v1/chat/completions?last_event_id=0",
			requestBody:  `{"last_event_id":8}`,
			wantPresent:  true,
			wantValid:    true,
			wantSequence: 0,
		},
		{
			name:         "body explicit zero is present",
			requestURL:   "/v1/chat/completions",
			requestBody:  `{"last_event_id":0}`,
			wantPresent:  true,
			wantValid:    true,
			wantSequence: 0,
		},
		{
			name:         "query last event id takes precedence over query alias",
			requestURL:   "/v1/chat/completions?last_event_id=3&resume_from_sequence=9",
			wantPresent:  true,
			wantValid:    true,
			wantSequence: 3,
		},
		{
			name:         "body last event id takes precedence over body alias",
			requestURL:   "/v1/chat/completions",
			requestBody:  `{"last_event_id":3,"resume_from_sequence":9}`,
			wantPresent:  true,
			wantValid:    true,
			wantSequence: 3,
		},
		{
			name:         "body alias is accepted when primary field is absent",
			requestURL:   "/v1/chat/completions",
			requestBody:  `{"resume_from_sequence":"9"}`,
			wantPresent:  true,
			wantValid:    true,
			wantSequence: 9,
		},
		{
			name:         "duplicate query values are invalid",
			requestURL:   "/v1/chat/completions?last_event_id=1&last_event_id=2",
			wantPresent:  true,
			wantValid:    false,
			wantSequence: 0,
		},
		{
			name:         "duplicate header values are invalid",
			requestURL:   "/v1/chat/completions?last_event_id=3",
			headerValues: []string{"1", "2"},
			wantPresent:  true,
			wantValid:    false,
			wantSequence: 0,
		},
		{
			name:         "invalid primary query does not fall back to alias or body",
			requestURL:   "/v1/chat/completions?last_event_id=invalid&resume_from_sequence=3",
			requestBody:  `{"last_event_id":4}`,
			wantPresent:  true,
			wantValid:    false,
			wantSequence: 0,
		},
		{
			name:         "negative body cursor is invalid",
			requestURL:   "/v1/chat/completions",
			requestBody:  `{"last_event_id":-1}`,
			wantPresent:  true,
			wantValid:    false,
			wantSequence: 0,
		},
		{
			name:       "ordinary request has no explicit cursor",
			requestURL: "/v1/chat/completions",
			wantValid:  true,
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			requestContext, _ := gin.CreateTestContext(recorder)
			requestContext.Request = httptest.NewRequest(http.MethodPost, testCase.requestURL, strings.NewReader(testCase.requestBody))
			for _, value := range testCase.headerValues {
				requestContext.Request.Header.Add("Last-Event-ID", value)
			}

			request := &transmodel.InternalLLMRequest{}
			populateRelayRequestSessionFields(requestContext, request, []byte(testCase.requestBody))

			if request.ResumeCursorPresent != testCase.wantPresent {
				t.Fatalf("ResumeCursorPresent = %t, want %t", request.ResumeCursorPresent, testCase.wantPresent)
			}
			if request.ResumeCursorValid != testCase.wantValid {
				t.Fatalf("ResumeCursorValid = %t, want %t", request.ResumeCursorValid, testCase.wantValid)
			}
			if request.ResumeFromEventID != testCase.wantSequence {
				t.Fatalf("ResumeFromEventID = %d, want %d", request.ResumeFromEventID, testCase.wantSequence)
			}
		})
	}
}

func TestHandlerOrdinaryStreamWithoutResumeCursorStillDispatchesUpstream(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetRelayStreamSessionsForTest(t)
	var upstreamCalls atomic.Int32
	prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		response := newIndependentFixtureResponse(request, http.StatusOK,
			`data: {"id":"fresh","object":"chat.completion.chunk","model":"creative-fixture","choices":[{"index":0,"delta":{"role":"assistant","content":"fresh generation"},"finish_reason":null}]}`+"\n\n"+
				`data: {"id":"fresh","object":"chat.completion.chunk","model":"creative-fixture","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
				"data: [DONE]\n\n")
		response.Header.Set("Content-Type", "text/event-stream")
		return response, nil
	})

	requestBody := `{"model":"creative-fixture","messages":[{"role":"user","content":"ordinary stream"}],"stream":true}`
	recorder := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": "ordinary-no-cursor",
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("ordinary request status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("ordinary request dispatched %d upstream requests, want one", upstreamCalls.Load())
	}
}

func TestHandlerExplicitZeroCursorReplaysExistingSessionWithoutDispatch(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	resetRelayStreamSessionsForTest(t)
	var upstreamCalls atomic.Int32
	prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		response := newIndependentFixtureResponse(request, http.StatusOK,
			`data: {"id":"fresh","object":"chat.completion.chunk","model":"creative-fixture","choices":[{"index":0,"delta":{"content":"fresh generation"},"finish_reason":null}]}`+"\n\n"+
				"data: [DONE]\n\n")
		response.Header.Set("Content-Type", "text/event-stream")
		return response, nil
	})

	requestBody := `{"model":"creative-fixture","messages":[{"role":"user","content":"replay existing stream"}],"stream":true}`
	conversationID := "zero-cursor-existing-session"
	requestHash := buildRelayStreamSessionHash("chat", int(inbound.InboundTypeOpenAIChat), 890000, []byte(requestBody))
	session, created, err := acquireRelayStreamSession(conversationID, 890000, requestHash)
	if err != nil || !created || session == nil {
		t.Fatalf("create fixture session = (%v, %t, %v)", session, created, err)
	}
	session.AddPayload([]byte("data: {\"id\":\"stored-replay-event\"}\n\n"))
	session.Finish(nil)

	recorder := serveResumeReplayFixtureRequest(requestBody, map[string]string{
		"X-Conversation-ID": conversationID,
		"Last-Event-ID":     "0",
	})
	if recorder.Code != http.StatusOK {
		t.Fatalf("zero-cursor replay status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "stored-replay-event") {
		t.Fatalf("zero-cursor replay omitted the stored event: %s", recorder.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("zero-cursor replay dispatched %d upstream requests, want zero", upstreamCalls.Load())
	}
}
