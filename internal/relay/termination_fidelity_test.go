package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

type terminationFidelityTestOutbound struct {
	internalStream *model.InternalLLMResponse
}

func (adapter *terminationFidelityTestOutbound) TransformRequest(context.Context, *model.InternalLLMRequest, string, string) (*http.Request, error) {
	return nil, nil
}

func (adapter *terminationFidelityTestOutbound) TransformResponse(context.Context, *http.Response) (*model.InternalLLMResponse, error) {
	return nil, nil
}

func (adapter *terminationFidelityTestOutbound) TransformStream(context.Context, []byte) (*model.InternalLLMResponse, error) {
	return adapter.internalStream, nil
}

type terminationFidelityTestInbound struct {
	streamPayload []byte
}

func (adapter *terminationFidelityTestInbound) TransformRequest(context.Context, []byte) (*model.InternalLLMRequest, error) {
	return nil, nil
}

func (adapter *terminationFidelityTestInbound) TransformResponse(context.Context, *model.InternalLLMResponse) ([]byte, error) {
	return nil, nil
}

func (adapter *terminationFidelityTestInbound) TransformStream(context.Context, *model.InternalLLMResponse) ([]byte, error) {
	return adapter.streamPayload, nil
}

func (adapter *terminationFidelityTestInbound) GetInternalResponse(context.Context) (*model.InternalLLMResponse, error) {
	return nil, nil
}

type terminationFidelityErrorReadCloser struct {
	reader        *strings.Reader
	terminalError error
	returnedError bool
}

func (reader *terminationFidelityErrorReadCloser) Read(buffer []byte) (int, error) {
	if reader.reader != nil && reader.reader.Len() > 0 {
		return reader.reader.Read(buffer)
	}
	if !reader.returnedError {
		reader.returnedError = true
		return 0, reader.terminalError
	}
	return 0, io.EOF
}

func (reader *terminationFidelityErrorReadCloser) Close() error {
	return nil
}

func newTerminationFidelityRelayAttempt(t *testing.T, recorder *httptest.ResponseRecorder, internalStream *model.InternalLLMResponse, streamPayload []byte) *relayAttempt {
	t.Helper()
	gin.SetMode(gin.TestMode)
	ginContext, _ := gin.CreateTestContext(recorder)
	clientContext := context.Background()
	ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(clientContext)
	writer := newRelayResponseWriter(ginContext.Writer)
	ginContext.Writer = writer
	t.Cleanup(writer.close)
	trace := &relayRequestTrace{id: "termination-test", startedAt: time.Now()}
	trace.startDiagnosticAttempt(1, 0, "chat", context.Background())

	stream := true
	return &relayAttempt{
		relayRequest: &relayRequest{
			c:               ginContext,
			clientCtx:       clientContext,
			operationCtx:    context.Background(),
			inAdapter:       &terminationFidelityTestInbound{streamPayload: streamPayload},
			internalRequest: &model.InternalLLMRequest{Stream: &stream},
			metrics:         &RelayMetrics{RequestTrace: trace},
		},
		outAdapter: &terminationFidelityTestOutbound{
			internalStream: internalStream,
		},
		channel:          &dbmodel.Channel{Name: "termination-test"},
		logAttemptNumber: 1,
	}
}

func streamDiagnosticsForTest(t *testing.T, attempt *relayAttempt) *dbmodel.RelayStreamDiagnostics {
	t.Helper()
	diagnostics := attempt.metrics.RequestTrace.diagnosticsSnapshot()
	if diagnostics == nil || len(diagnostics.Attempts) != 1 || diagnostics.Attempts[0].Stream == nil {
		t.Fatalf("stream diagnostics missing: %#v", diagnostics)
	}
	return diagnostics.Attempts[0].Stream
}

func TestClassifyRelayErrorHandlesMissingStreamTerminal(t *testing.T) {
	beforeWrite := ClassifyRelayError(http.StatusOK, errMissingStreamTerminal, false)
	if beforeWrite.Scope != ScopeSameChannel {
		t.Fatalf("pre-write scope = %s, want %s", beforeWrite.Scope, ScopeSameChannel)
	}

	afterWrite := ClassifyRelayError(http.StatusOK, errMissingStreamTerminal, true)
	if afterWrite.Scope != ScopeAbortAll {
		t.Fatalf("post-write scope = %s, want %s", afterWrite.Scope, ScopeAbortAll)
	}
}

func TestReplaySessionOutputPreventsMissingTerminalRetry(t *testing.T) {
	attempt := &relayAttempt{streamOutputCommitted: true}
	decision := ClassifyRelayError(http.StatusOK, errMissingStreamTerminal, attempt.streamOutputWasCommitted())
	if decision.Scope != ScopeAbortAll {
		t.Fatalf("replay-session output decision = %s, want %s", decision.Scope, ScopeAbortAll)
	}
}

func TestRecordStreamTerminationRequiresAllObservedChoicesToFinish(t *testing.T) {
	finishReason := "stop"
	attempt := &relayAttempt{}

	attempt.recordStreamTermination(&model.InternalLLMResponse{
		Choices: []model.Choice{
			{Index: 0, FinishReason: &finishReason},
			{Index: 1},
		},
	})

	if !attempt.streamSawTerminalEvent {
		t.Fatal("finished choice must be recorded as a terminal candidate")
	}
	if !attempt.hasUnfinishedObservedStreamChoices() {
		t.Fatal("unfinished observed choice must keep EOF on the missing-terminal path")
	}

	attempt.recordStreamTermination(&model.InternalLLMResponse{
		Choices: []model.Choice{{
			Index:        1,
			FinishReason: &finishReason,
		}},
	})
	if attempt.hasUnfinishedObservedStreamChoices() {
		t.Fatal("all observed choices finished, but stream remains incomplete")
	}

	attempt.recordStreamTermination(&model.InternalLLMResponse{
		Object:           "[DONE]",
		SawTerminalEvent: true,
	})
	if attempt.hasUnfinishedObservedStreamChoices() {
		t.Fatal("an explicit stream-wide terminal marker must supersede choice tracking")
	}
}

func TestIsEmptyOutputResponseDoesNotRetryProviderRefusal(t *testing.T) {
	response := &model.InternalLLMResponse{
		Choices: []model.Choice{{
			Termination: model.TerminationMetadata{
				Cause: model.TerminationCauseContentFilter,
			},
		}},
	}
	if isEmptyOutputResponse(response) {
		t.Fatal("content-filtered empty response must not be retried as empty output")
	}
}

func TestIsEmptyOutputResponseDoesNotRetryProviderFailure(t *testing.T) {
	for _, cause := range []model.TerminationCause{
		model.TerminationCauseError,
		model.TerminationCauseUnknown,
	} {
		response := &model.InternalLLMResponse{
			Choices: []model.Choice{{
				Termination: model.TerminationMetadata{Cause: cause},
			}},
		}
		if isEmptyOutputResponse(response) {
			t.Fatalf("%q provider terminal was retried as an empty response", cause)
		}
	}
}

func TestTerminationForChoiceDerivesRefusalFallback(t *testing.T) {
	// Legacy OpenAI-compatible channels deliver plain wire strings without
	// provider-decoded Termination metadata. A "refusal" finish_reason must
	// still map onto the canonical refusal cause so empty-output retry policy
	// stays out of the way of deliberate model rejections.
	finishReason := "refusal"
	termination := terminationForChoice(model.Choice{
		FinishReason: &finishReason,
	})
	if termination.Cause != model.TerminationCauseRefusal {
		t.Fatalf("finish_reason=%q derived cause=%q, want refusal", finishReason, termination.Cause)
	}
	// Refusal is a deliberate model outcome: an empty refusal response must
	// not be retried as empty output (same guard as provider-decoded refusal).
	if isEmptyOutputResponse(&model.InternalLLMResponse{
		Choices: []model.Choice{{FinishReason: &finishReason}},
	}) {
		t.Fatal("refusal fallback must keep empty-output retry guard")
	}
}

func TestResponseProviderFailureDistinguishesFailureFromRefusal(t *testing.T) {
	providerFailure := &model.InternalLLMResponse{
		Termination: model.TerminationMetadata{
			Cause:          model.TerminationCauseError,
			ProviderReason: "response.failed",
		},
	}
	termination, found := responseProviderFailure(providerFailure)
	if !found || termination.Cause != model.TerminationCauseError {
		t.Fatalf("responseProviderFailure() = (%#v, %t), want error termination", termination, found)
	}

	modelRefusal := &model.InternalLLMResponse{
		Termination: model.TerminationMetadata{
			Cause: model.TerminationCauseRefusal,
		},
	}
	if termination, found := responseProviderFailure(modelRefusal); found {
		t.Fatalf("responseProviderFailure() = (%#v, true), refusal must remain a model outcome", termination)
	}
}

type refusalResponseOutbound struct {
	response *model.InternalLLMResponse
}

func (adapter refusalResponseOutbound) TransformRequest(context.Context, *model.InternalLLMRequest, string, string) (*http.Request, error) {
	return nil, nil
}

func (adapter refusalResponseOutbound) TransformResponse(context.Context, *http.Response) (*model.InternalLLMResponse, error) {
	return adapter.response, nil
}

func (adapter refusalResponseOutbound) TransformStream(context.Context, []byte) (*model.InternalLLMResponse, error) {
	return nil, nil
}

func TestResponseRefusalIsPreservedAndAccountedAsDeterministicFailure(t *testing.T) {
	recorder := httptest.NewRecorder()
	ginContext, _ := gin.CreateTestContext(recorder)
	ginContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	refusal := "I cannot help with that request."
	response := &model.InternalLLMResponse{
		ID:    "resp_refusal",
		Model: "gpt-test",
		Usage: &model.Usage{PromptTokens: 4, CompletionTokens: 6, TotalTokens: 10},
		Choices: []model.Choice{{
			Message: &model.Message{Role: "assistant", Refusal: refusal},
			Termination: model.TerminationMetadata{
				Cause:          model.TerminationCauseRefusal,
				ProviderReason: "refusal",
				Detail:         refusal,
			},
		}},
	}
	metrics := &RelayMetrics{}
	attempt := &relayAttempt{
		relayRequest: &relayRequest{
			c:               ginContext,
			operationCtx:    context.Background(),
			internalRequest: &model.InternalLLMRequest{Model: "gpt-test"},
			metrics:         metrics,
			inAdapter:       inbound.Get(inbound.InboundTypeOpenAIChat),
		},
		outAdapter: refusalResponseOutbound{response: response},
		channel:    &dbmodel.Channel{ErrorPresentationMode: dbmodel.ChannelErrorPresentationPassthrough},
	}

	err := attempt.handleResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{}`)),
	})
	termination, found := terminalCauseFromError(err)
	if !found || termination.Cause != model.TerminationCauseRefusal {
		t.Fatalf("handleResponse() error = %v, want typed refusal terminal", err)
	}
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"refusal":"`+refusal+`"`) {
		t.Fatalf("client response lost native refusal or HTTP 200 semantics: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if metrics.InternalResponse == nil || metrics.InternalResponse.Termination.Cause != model.TerminationCauseRefusal ||
		metrics.Stats.InputToken != 4 || metrics.Stats.OutputToken != 6 {
		t.Fatalf("refusal failure accounting or usage was lost: response=%#v stats=%#v", metrics.InternalResponse, metrics.Stats)
	}
	decision := RetryDecision{
		Scope:                 ScopeNone,
		IsError:               true,
		SkipFailureAccounting: true,
	}
	if customErrorIsDeterministicFailure(termination) == false || shouldRecordChannelFailure(decision) {
		t.Fatalf("refusal accounting = deterministic:%t channelFailure:%t", customErrorIsDeterministicFailure(termination), shouldRecordChannelFailure(decision))
	}
	clientRecorder := httptest.NewRecorder()
	clientContext, _ := gin.CreateTestContext(clientRecorder)
	clientContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	writeClientTerminalError(clientContext, attempt.channel, 0, http.StatusOK, err)
	if clientRecorder.Code != http.StatusBadRequest ||
		!strings.Contains(clientRecorder.Body.String(), `"code":"refusal"`) ||
		!strings.Contains(clientRecorder.Body.String(), refusal) {
		t.Fatalf("refusal terminal presentation = status:%d body:%s", clientRecorder.Code, clientRecorder.Body.String())
	}
}

func TestResponseRefusalCollectorRequiresTerminalForRefusalTextAlone(t *testing.T) {
	refusalDelta := &model.InternalLLMResponse{Choices: []model.Choice{{
		Index: 0, Delta: &model.Message{Refusal: "partial refusal"},
	}}}
	if _, found := responseRefusal(refusalDelta); found {
		t.Fatal("non-terminal refusal text alone must not be recorded as a final refusal")
	}

	finish := "stop"
	terminal := &model.InternalLLMResponse{Choices: []model.Choice{{
		Index: 0, FinishReason: &finish, Message: &model.Message{Refusal: "complete refusal"},
	}}}
	termination, found := responseRefusal(terminal)
	if !found || termination.Cause != model.TerminationCauseRefusal ||
		termination.Detail != "complete refusal" {
		t.Fatalf("terminal refusal = (%#v, %t)", termination, found)
	}
}

func TestStreamRefusalTerminalIsDeliveredAndReturnedAsFailure(t *testing.T) {
	attempt, recorder := newStreamTestAttempt(t, context.Background())
	attempt.adapterType = outbound.OutboundTypeOpenAIChat
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
	attempt.group = &dbmodel.Group{ReasoningBufferStrategy: "immediate"}
	upstream := strings.Join([]string{
		`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"refusal":"I cannot "}}]}`,
		`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"refusal":"help with that request."}}]}`,
		`data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":6,"total_tokens":10}}`,
		`data: [DONE]`,
		"",
	}, "\n\n")
	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstream)),
	})
	termination, found := terminalCauseFromError(err)
	if !found || termination.Cause != model.TerminationCauseRefusal {
		t.Fatalf("stream refusal result = %v, want typed refusal failure", err)
	}
	wire := recorder.Body.String()
	if !strings.Contains(wire, `"refusal":"I cannot "`) ||
		!strings.Contains(wire, `"refusal":"help with that request."`) ||
		!strings.Contains(wire, `"finish_reason":"stop"`) ||
		strings.Count(wire, "data: [DONE]") != 1 ||
		strings.Contains(wire, "event: error") {
		t.Fatalf("stream refusal was not delivered as one native terminal: %s", wire)
	}
	if attempt.metrics.InternalResponse == nil ||
		attempt.metrics.InternalResponse.Termination.Cause != model.TerminationCauseRefusal ||
		attempt.metrics.Stats.InputToken != 4 || attempt.metrics.Stats.OutputToken != 6 {
		t.Fatalf("stream refusal accounting lost terminal or usage: response=%#v stats=%#v",
			attempt.metrics.InternalResponse, attempt.metrics.Stats)
	}
	decision := RetryDecision{
		Scope:                 ScopeNone,
		Reason:                "deterministic provider failure, no retry",
		IsError:               true,
		SkipFailureAccounting: true,
	}
	if decision.Scope != ScopeNone || !decision.SkipFailureAccounting ||
		shouldRecordChannelFailure(decision) {
		t.Fatalf("stream refusal decision = %+v", decision)
	}
}

func TestIsTruncatedOutputUsesCanonicalTermination(t *testing.T) {
	response := &model.InternalLLMResponse{
		Choices: []model.Choice{{
			Termination: model.TerminationMetadata{
				Cause: model.TerminationCauseTokenLimit,
			},
		}},
	}
	if !isTruncatedOutput(response) {
		t.Fatal("token-limit termination must be detected as truncated output")
	}
}

func TestHandleStreamResponseReportsMissingTerminalAfterPartialOutput(t *testing.T) {
	visibleText := "partial output"
	internalStream := &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index: 0,
			Delta: &model.Message{
				Role: "assistant",
				Content: model.MessageContent{
					Content: &visibleText,
				},
			},
		}},
	}
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, internalStream, []byte("data: partial output\n\n"))

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("data: upstream partial\n\n")),
	})
	if !errors.Is(err, errMissingStreamTerminal) {
		t.Fatalf("handleStreamResponse() error = %v, want missing terminal", err)
	}

	responseBody := recorder.Body.String()
	if !strings.Contains(responseBody, "data: partial output") {
		t.Fatalf("response body lacks partial output: %s", responseBody)
	}
	if !strings.Contains(responseBody, "event: error") {
		t.Fatalf("response body lacks SSE error event: %s", responseBody)
	}
	stream := streamDiagnosticsForTest(t, attempt)
	if stream.FailureStage != "terminal" || stream.FailureKind != "missing_terminal" || stream.FailureEventIndex != 1 {
		t.Fatalf("stream failure diagnostics = %#v, want missing terminal at event 1", stream)
	}
}

func TestHandleStreamResponseRecordsMalformedJSONWithoutPayload(t *testing.T) {
	const malformedPayload = `{"object":"chat.completion.chunk","choices":[`
	wire := "data: " + malformedPayload + "\n\n"
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, nil, nil)
	attempt.adapterType = outbound.OutboundTypeOpenAIChat
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(wire)),
	})
	if err == nil || !strings.Contains(err.Error(), "failed to transform stream event") {
		t.Fatalf("handleStreamResponse() error = %v, want malformed event failure", err)
	}
	stream := streamDiagnosticsForTest(t, attempt)
	if stream.FailureStage != "transform_event" || stream.FailureKind != "invalid_event" || stream.FailureEventIndex != 1 || stream.FailureEventBytes != int64(len(wire)) {
		t.Fatalf("stream failure diagnostics = %#v, want invalid event 1 (%d bytes)", stream, len(wire))
	}
	diagnosticJSON, err := json.Marshal(attempt.metrics.RequestTrace.diagnosticsSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(diagnosticJSON), malformedPayload) {
		t.Fatalf("diagnostics leaked upstream event payload: %s", diagnosticJSON)
	}
}

func TestHandleStreamResponseRecordsIncompleteFinalSSEEvent(t *testing.T) {
	const payload = `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"partial-private-text"}}]}`
	wire := "data: " + payload
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, nil, nil)
	attempt.adapterType = outbound.OutboundTypeOpenAIChat
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(wire)),
	})
	if !errors.Is(err, errMissingStreamTerminal) {
		t.Fatalf("handleStreamResponse() error = %v, want missing terminal", err)
	}
	stream := streamDiagnosticsForTest(t, attempt)
	if stream.IncompleteEventIndex != 1 || stream.IncompleteEventBytes != int64(len(wire)) {
		t.Fatalf("incomplete SSE evidence = %#v, want event 1 (%d bytes)", stream, len(wire))
	}
	diagnosticJSON, err := json.Marshal(attempt.metrics.RequestTrace.diagnosticsSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(diagnosticJSON), "partial-private-text") {
		t.Fatalf("diagnostics leaked partial response text: %s", diagnosticJSON)
	}
}

func TestHandleStreamResponseKeepsNoOutputMissingTerminalRetryable(t *testing.T) {
	internalStream := &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
	}
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, internalStream, []byte("data: metadata\n\n"))

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("data: upstream metadata\n\n")),
	})
	if !errors.Is(err, errMissingStreamTerminal) {
		t.Fatalf("handleStreamResponse() error = %v, want missing terminal", err)
	}
	if body := recorder.Body.String(); body != ": upstream control\n\n" {
		t.Fatalf("no-output missing terminal control bytes = %q", body)
	}
}

func TestHandleStreamResponseKeepsSessionOpenForPreOutputReadError(t *testing.T) {
	sessionStore := &relayStreamSessionStore{
		byKey:                make(map[string]*relayStreamSession),
		activeByConversation: make(map[string]string),
	}
	session := &relayStreamSession{
		store:             sessionStore,
		key:               "termination-pre-output",
		conversationScope: "1:termination-pre-output",
		subscribers:       make(map[chan struct{}]struct{}),
	}

	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, nil, nil)
	attempt.streamSession = session
	readError := errors.New("upstream read failed before output")

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body: &terminationFidelityErrorReadCloser{
			terminalError: readError,
		},
	})
	if !errors.Is(err, readError) {
		t.Fatalf("handleStreamResponse() error = %v, want wrapped %v", err, readError)
	}
	if session.IsDone() {
		t.Fatal("pre-output read failure prematurely finished the replay session")
	}
	if attempt.streamOutputWasCommitted() {
		t.Fatal("pre-output read failure incorrectly marked stream output committed")
	}
}

func TestHandleStreamResponseReportsPostOutputReadError(t *testing.T) {
	visibleText := "visible output"
	internalStream := &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index: 0,
			Delta: &model.Message{
				Role: "assistant",
				Content: model.MessageContent{
					Content: &visibleText,
				},
			},
		}},
	}
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, internalStream, []byte("data: visible output\n\n"))
	readError := errors.New("upstream read failed after output")

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body: &terminationFidelityErrorReadCloser{
			reader:        strings.NewReader("data: upstream visible output\n\n"),
			terminalError: readError,
		},
	})
	if !errors.Is(err, readError) {
		t.Fatalf("handleStreamResponse() error = %v, want wrapped %v", err, readError)
	}
	if !attempt.streamOutputWasCommitted() {
		t.Fatal("post-output read failure did not mark stream output committed")
	}

	responseBody := recorder.Body.String()
	if !strings.Contains(responseBody, "data: visible output") {
		t.Fatalf("response body lacks visible output: %s", responseBody)
	}
	if !strings.Contains(responseBody, "event: error") {
		t.Fatalf("response body lacks SSE interruption event: %s", responseBody)
	}
	if !strings.Contains(responseBody, `"type":"api_error"`) || !strings.Contains(responseBody, `"code":"stream_interrupted"`) {
		t.Fatalf("response body lacks OpenAI-compatible interruption envelope: %s", responseBody)
	}
	stream := streamDiagnosticsForTest(t, attempt)
	if stream.FailureStage != "upstream_read" || stream.FailureKind != "read_error" {
		t.Fatalf("stream failure diagnostics = %#v, want upstream read error", stream)
	}
}

func TestHandleStreamResponseIgnoresReadErrorAfterAcceptedTerminal(t *testing.T) {
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, nil, nil)
	attempt.adapterType = outbound.OutboundTypeOpenAIChat
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
	readError := errors.New("socket closed after terminal event")

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body: &terminationFidelityErrorReadCloser{
			reader: strings.NewReader(
				"data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"complete output\"},\"finish_reason\":\"stop\"}]}\n\n" +
					"data: [DONE]\n\n",
			),
			terminalError: readError,
		},
	})
	if err != nil {
		t.Fatalf("handleStreamResponse() error = %v, want successful terminal completion", err)
	}
	if strings.Contains(recorder.Body.String(), "event: error") {
		t.Fatalf("accepted terminal received a second error event: %s", recorder.Body.String())
	}
	diagnostics := attempt.metrics.RequestTrace.diagnosticsSnapshot()
	if diagnostics == nil || len(diagnostics.Attempts) != 1 {
		t.Fatalf("attempt diagnostics missing after successful stream: %#v", diagnostics)
	}
	if stream := diagnostics.Attempts[0].Stream; stream != nil &&
		(stream.IncompleteEventIndex != 0 || stream.IncompleteEventBytes != 0) {
		t.Fatalf("complete SSE frames were marked incomplete: %#v", stream)
	}
}

func TestHandleStreamResponseBuffersOneInterruptionForReplaySession(t *testing.T) {
	visibleText := "visible output"
	internalStream := &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index: 0,
			Delta: &model.Message{
				Role: "assistant",
				Content: model.MessageContent{
					Content: &visibleText,
				},
			},
		}},
	}
	sessionStore := &relayStreamSessionStore{
		byKey:                make(map[string]*relayStreamSession),
		activeByConversation: make(map[string]string),
	}
	session := &relayStreamSession{
		store:             sessionStore,
		key:               "termination-replay",
		conversationScope: "1:termination-replay",
		subscribers:       make(map[chan struct{}]struct{}),
	}
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, internalStream, []byte("data: visible output\n\n"))
	attempt.streamSession = session
	readError := errors.New("upstream read failed after replayable output")

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body: &terminationFidelityErrorReadCloser{
			reader:        strings.NewReader("data: upstream visible output\n\n"),
			terminalError: readError,
		},
	})
	if !errors.Is(err, readError) {
		t.Fatalf("handleStreamResponse() error = %v, want wrapped %v", err, readError)
	}
	if !session.IsDone() {
		t.Fatal("post-output interruption must finish the replay session")
	}

	events, done, sessionErr := session.Snapshot(0)
	if !done || sessionErr != nil {
		t.Fatalf("session Snapshot() = (%#v, done=%t, err=%v), want done with buffered native error", events, done, sessionErr)
	}
	if len(events) != 2 {
		t.Fatalf("replay event count = %d, want visible payload plus one interruption", len(events))
	}
	if !strings.Contains(string(events[1].Payload), "event: error") {
		t.Fatalf("replay terminal event = %s, want error event", events[1].Payload)
	}

	replayRecorder := httptest.NewRecorder()
	replayContext, _ := gin.CreateTestContext(replayRecorder)
	replayContext.Request = httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	serveRelayStreamSession(replayContext, &relayRequest{
		streamSession: session,
		internalRequest: &model.InternalLLMRequest{
			ResumeFromEventID: 0,
		},
	})
	if count := strings.Count(replayRecorder.Body.String(), "event: error"); count != 1 {
		t.Fatalf("replay error event count = %d, want exactly 1; body=%s", count, replayRecorder.Body.String())
	}
}

func TestHandleStreamResponseFailsProviderTerminalError(t *testing.T) {
	internalStream := &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Termination: model.TerminationMetadata{
			Cause:          model.TerminationCauseError,
			ProviderReason: "response.failed",
			Detail:         "upstream reported a failure",
		},
	}
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, internalStream, []byte("data: provider terminal failure\n\n"))

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader("data: upstream failure terminal\n\n")),
	})
	if !errors.Is(err, errProviderTerminalFailure) {
		t.Fatalf("handleStreamResponse() error = %v, want provider terminal failure", err)
	}
	if !attempt.streamOutputWasCommitted() {
		t.Fatal("provider terminal failure did not mark its terminal payload committed")
	}
	if strings.Contains(recorder.Body.String(), "event: error") {
		t.Fatalf("provider-native terminal failure received a duplicate generic SSE error: %s", recorder.Body.String())
	}
}

func TestHandleStreamResponseWaitsForVisibleOutputBeforeFirstTimeout(t *testing.T) {
	internalStream := &model.InternalLLMResponse{Object: "chat.completion.chunk"}
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, internalStream, []byte("data: metadata\n\n"))
	attempt.firstTokenTimeOutSec = 1
	attempt.group = &dbmodel.Group{ReasoningBufferStrategy: "buffer"}

	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	go func() {
		_, _ = writer.Write([]byte("data: upstream metadata\n\n"))
	}()

	result := make(chan error, 1)
	go func() {
		result <- attempt.handleStreamResponse(context.Background(), &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       reader,
		})
	}()

	select {
	case err := <-result:
		if !errors.Is(err, errFirstVisibleOutputTimeout) {
			t.Fatalf("handleStreamResponse() error = %v, want first visible output timeout", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("metadata-only stream incorrectly disabled the first visible output timeout")
	}
	if body := recorder.Body.String(); body != ": upstream control\n\n" {
		t.Fatalf("metadata-only stream control bytes = %q", body)
	}
}

func TestHandleStreamResponseNonSSEStalledBodyHonorsFirstVisibleDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := httptest.NewRecorder()
		attempt := newTerminationFidelityRelayAttempt(t, recorder, &model.InternalLLMResponse{}, nil)
		attempt.firstTokenTimeOutSec = 1
		attempt.ensureFirstVisibleDeadlineState().deadline = time.Now().Add(time.Second)

		body := newFakeStallBody()
		result := make(chan error, 1)
		go func() {
			result <- attempt.handleStreamResponse(context.Background(), &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
				Body:       body,
			})
		}()

		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case err := <-result:
			if !errors.Is(err, errFirstVisibleOutputTimeout) {
				t.Fatalf("handleStreamResponse() error = %v, want first visible output timeout", err)
			}
		default:
			t.Fatal("non-SSE stalled body bypassed the request-wide first-visible deadline")
		}
		if recorder.Body.Len() != 0 {
			t.Fatalf("non-SSE stalled body wrote downstream data: %s", recorder.Body.String())
		}
	})
}

func TestHandleStreamResponseAbortsIdleVisibleStream(t *testing.T) {
	visibleText := "visible output"
	internalStream := &model.InternalLLMResponse{
		Object: "chat.completion.chunk",
		Choices: []model.Choice{{
			Index: 0,
			Delta: &model.Message{
				Role: "assistant",
				Content: model.MessageContent{
					Content: &visibleText,
				},
			},
		}},
	}
	recorder := httptest.NewRecorder()
	attempt := newTerminationFidelityRelayAttempt(t, recorder, internalStream, []byte("data: visible output\n\n"))
	attempt.group = &dbmodel.Group{StreamIdleTimeout: 1}

	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	go func() {
		_, _ = writer.Write([]byte("data: upstream visible output\n\n"))
	}()

	result := make(chan error, 1)
	go func() {
		result <- attempt.handleStreamResponse(context.Background(), &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       reader,
		})
	}()

	select {
	case err := <-result:
		if !errors.Is(err, errStreamIdleTimeout) {
			t.Fatalf("handleStreamResponse() error = %v, want stream idle timeout", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("visible stream did not abort after idle timeout")
	}

	responseBody := recorder.Body.String()
	if !strings.Contains(responseBody, "data: visible output") {
		t.Fatalf("idle stream response lacks visible output: %s", responseBody)
	}
	if !strings.Contains(responseBody, "event: error") {
		t.Fatalf("idle stream response lacks SSE error event: %s", responseBody)
	}
}
