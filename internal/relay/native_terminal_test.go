package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
	tm "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestNativeTerminalEndsWithoutSocketEOF(t *testing.T) {
	cases := []struct {
		name    string
		adapter outbound.OutboundType
		frames  string
		failure string
	}{
		{"responses_complete", outbound.OutboundTypeOpenAIResponse, `{"type":"response.output_text.delta","delta":"answer","output_index":0,"content_index":0}` + "\n" + `{"type":"response.completed","response":{"id":"r","status":"completed","usage":{"input_tokens":2,"output_tokens":3}}}`, ""},
		{"responses_length", outbound.OutboundTypeOpenAIResponse, `{"type":"response.output_text.delta","delta":"partial","output_index":0,"content_index":0}` + "\n" + `{"type":"response.incomplete","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":2,"output_tokens":3}}}`, "token_limit"},
		{"responses_failed", outbound.OutboundTypeOpenAIResponse, `{"type":"response.failed","response":{"id":"r","status":"failed","error":{"type":"server_error","message":"fixture failed"}}}`, "fixture failed"},
		{"messages", outbound.OutboundTypeAnthropic, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}` + "\n" + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}` + "\n" + `{"type":"message_stop"}`, ""},
		{"gemini", outbound.OutboundTypeGemini, `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}`, ""},
		{"chat_usage_tail", outbound.OutboundTypeOpenAIChat, `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}]}` + "\n" + `{"object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempt, recorder := newStreamTestAttempt(t, context.Background())
				attempt.adapterType = tc.adapter
				attempt.outAdapter = outbound.Get(tc.adapter)
				attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
				attempt.group = &appmodel.Group{ReasoningBufferStrategy: "immediate"}
				reader, writer := io.Pipe()
				defer writer.Close()
				go func() {
					for _, frame := range strings.Split(tc.frames, "\n") {
						_, _ = io.WriteString(writer, "data: "+frame+"\n\n")
					}
				}()
				done := make(chan error, 1)
				go func() {
					done <- attempt.handleStreamResponse(context.Background(), &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader})
				}()
				select {
				case err := <-done:
					if tc.failure == "" && err != nil {
						t.Fatalf("terminal outcome: %v body=%s", err, recorder.Body.String())
					}
					if tc.failure != "" {
						termination, ok := terminalCauseFromError(err)
						if !ok {
							t.Fatalf("typed terminal lost: %v body=%s", err, recorder.Body.String())
						}
						if tc.failure == "token_limit" && termination.Cause != tm.TerminationCauseTokenLimit {
							t.Fatalf("token-limit terminal = %#v body=%s", termination, recorder.Body.String())
						}
						if tc.failure != "token_limit" && !strings.Contains(err.Error(), tc.failure) {
							t.Fatalf("typed failure %q lost: %v body=%s", tc.failure, err, recorder.Body.String())
						}
					}
				case <-time.After(2 * time.Second):
					t.Fatal("native terminal waited for EOF")
				}
				if (tc.failure == "" || tc.failure == "token_limit") && strings.Count(recorder.Body.String(), "data: [DONE]") != 1 {
					t.Fatalf("Chat conversion missing/duplicate DONE: %s", recorder.Body.String())
				}
				if tc.failure != "" && tc.failure != "token_limit" && strings.Contains(recorder.Body.String(), "[DONE]") {
					t.Fatal("failure became success")
				}
			})
		})
	}
}

func TestMessagesDeltaWithoutStopRemainsMissingTerminal(t *testing.T) {
	attempt, recorder := newStreamTestAttempt(t, context.Background())
	attempt.adapterType = outbound.OutboundTypeAnthropic
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
	attempt.group = &appmodel.Group{ReasoningBufferStrategy: "immediate"}
	err := attempt.handleStreamResponse(context.Background(), &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"))})
	if !errors.Is(err, errMissingStreamTerminal) || strings.Contains(recorder.Body.String(), "[DONE]") {
		t.Fatalf("message_delta accepted as terminal: %v %s", err, recorder.Body.String())
	}
}

func TestResponsesBareErrorFrameIsAProviderFailure(t *testing.T) {
	attempt, recorder := newStreamTestAttempt(t, context.Background())
	attempt.adapterType = outbound.OutboundTypeOpenAIResponse
	attempt.outAdapter = outbound.Get(attempt.adapterType)
	attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
	attempt.group = &appmodel.Group{ReasoningBufferStrategy: "immediate"}

	err := attempt.handleStreamResponse(context.Background(), &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader(
			"data: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"fixture failure\"}\n\n",
		)),
	})
	termination, ok := terminalCauseFromError(err)
	if !ok || !termination.Cause.IsProviderFailure() {
		t.Fatalf("bare Responses error outcome = (%v, %v), want provider failure", termination, err)
	}
	if strings.Contains(recorder.Body.String(), "data: [DONE]") {
		t.Fatalf("Responses failure leaked Chat [DONE]: %s", recorder.Body.String())
	}
}

func TestResponsesPolicyCodesAreHedgeTerminalFrames(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
	}{
		{name: "content_filter", code: "content_filter"},
		{name: "content_policy_violation", code: "content_policy_violation"},
		{name: "moderation_blocked", code: "moderation_blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt, recorder := newStreamTestAttempt(t, context.Background())
			attempt.adapterType = outbound.OutboundTypeOpenAIResponse
			attempt.outAdapter = outbound.Get(attempt.adapterType)
			attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIResponse)
			attempt.group = &appmodel.Group{ReasoningBufferStrategy: "buffer"}
			err := attempt.handleStreamResponse(context.Background(), &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(
					fmt.Sprintf(`data: {"type":"response.failed","response":{"id":"r","status":"failed","error":{"code":%q,"message":"fixture failure"}}}`+"\n\n", tc.code),
				)),
			})
			if err == nil {
				t.Fatal("provider terminal returned nil")
			}
			termination, ok := terminalCauseFromError(err)
			if !ok || !termination.NoRetry || !customErrorIsDeterministicFailure(termination) {
				t.Fatalf("policy termination = (%#v, %t), err=%v", termination, ok, err)
			}
			if !attempt.hedgeTerminalChunk() {
				t.Fatal("buffered policy terminal must be eligible to finish its hedge lane")
			}
			if got := hedgeMustStop(attempt, http.StatusOK, err); !got {
				t.Fatal("policy terminal must stop speculative retry")
			}
			if body := recorder.Body.String(); !strings.Contains(body, `"code":"`+tc.code+`"`) {
				t.Fatalf("client Responses terminal lost provider code: %s", body)
			}
		})
	}
}

func TestResponsesServerErrorCanFailOverThroughHedgeCoordinator(t *testing.T) {
	var backupStarts atomic.Int32
	serverErr := errors.New("ordinary upstream failure")
	backup := func(_ context.Context, emit func(relayHedgeFrame) error) error {
		return emit(relayHedgeFrame{Payload: []byte("backup"), Visible: true})
	}
	primary := func(context.Context, func(relayHedgeFrame) error) error {
		return serverErr
	}
	outcome, hedgeErr := coordinateRelayHedge(context.Background(), time.Hour, primary, func() relayHedgeLane {
		backupStarts.Add(1)
		return backup
	}, func(_ int, frame relayHedgeFrame) error {
		if string(frame.Payload) != "backup" {
			t.Fatalf("winner payload = %q", frame.Payload)
		}
		return nil
	})
	if !outcome.BackupStarted || backupStarts.Load() != 1 || outcome.Winner != 1 || hedgeErr != nil {
		t.Fatalf("server error did not fail over: outcome=%+v starts=%d err=%v", outcome, backupStarts.Load(), hedgeErr)
	}
}

func TestResponsesPolicyFailureDoesNotStartHedgeBackup(t *testing.T) {
	for _, code := range []string{"content_filter", "content_policy_violation", "moderation_blocked"} {
		t.Run(code, func(t *testing.T) {
			var backupStarts atomic.Int32
			termination := tm.TerminationMetadata{
				Cause:        tm.TerminationCauseError,
				ProviderCode: code,
				NoRetry:      true,
				Detail:       "blocked",
			}
			policyErr := providerTerminalFailureError(termination)
			responseAdapter := inbound.Get(inbound.InboundTypeOpenAIResponse)
			finishReason := "error"
			primary := func(ctx context.Context, emit func(relayHedgeFrame) error) error {
				payload, err := responseAdapter.TransformStream(ctx, &tm.InternalLLMResponse{
					ID:     "resp_policy",
					Model:  "gpt-test",
					Object: "chat.completion.chunk",
					Choices: []tm.Choice{{
						Index:        0,
						FinishReason: &finishReason,
						Termination:  termination,
					}},
				})
				if err != nil {
					return err
				}
				if !strings.Contains(string(payload), `"code":"`+code+`"`) {
					return fmt.Errorf("Responses terminal omitted provider code %q", code)
				}
				if err := emit(relayHedgeFrame{Payload: payload, Terminal: true}); err != nil {
					return err
				}
				return &hedgeTerminalError{policyErr}
			}
			var delivered string
			outcome, hedgeErr := coordinateRelayHedge(context.Background(), time.Hour, primary, func() relayHedgeLane {
				backupStarts.Add(1)
				return func(context.Context, func(relayHedgeFrame) error) error {
					t.Fatal("policy terminal must not run backup")
					return nil
				}
			}, func(_ int, frame relayHedgeFrame) error {
				delivered = string(frame.Payload)
				return nil
			})
			if backupStarts.Load() != 0 || outcome.BackupStarted || outcome.Winner != 0 {
				t.Fatalf("policy terminal started backup: outcome=%+v starts=%d", outcome, backupStarts.Load())
			}
			if !errors.Is(hedgeErr, policyErr) {
				t.Fatalf("coordinator error = %v, want policy failure", hedgeErr)
			}
			if !strings.Contains(delivered, `"code":"`+code+`"`) {
				t.Fatalf("policy terminal was not delivered before stopping hedge: %s", delivered)
			}
		})
	}
}

func TestNativeProtocolsWithoutTerminalRemainMissingTerminal(t *testing.T) {
	cases := []struct {
		name    string
		adapter outbound.OutboundType
		frame   string
	}{
		{
			name:    "responses",
			adapter: outbound.OutboundTypeOpenAIResponse,
			frame:   `{"type":"response.output_text.delta","delta":"partial","output_index":0,"content_index":0}`,
		},
		{
			name:    "gemini",
			adapter: outbound.OutboundTypeGemini,
			frame:   `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"partial"}]}}]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempt, recorder := newStreamTestAttempt(t, context.Background())
			attempt.adapterType = tc.adapter
			attempt.outAdapter = outbound.Get(tc.adapter)
			attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
			attempt.group = &appmodel.Group{ReasoningBufferStrategy: "immediate"}

			err := attempt.handleStreamResponse(context.Background(), &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader("data: " + tc.frame + "\n\n")),
			})
			if !errors.Is(err, errMissingStreamTerminal) {
				t.Fatalf("missing-terminal outcome = %v, body=%s", err, recorder.Body.String())
			}
			if strings.Contains(recorder.Body.String(), "data: [DONE]") {
				t.Fatalf("incomplete native stream became a successful Chat completion: %s", recorder.Body.String())
			}
		})
	}
}

func TestChatFinishTailBoundedAndMultipleChoices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempt, recorder := newStreamTestAttempt(t, context.Background())
		attempt.adapterType = outbound.OutboundTypeOpenAIChat
		attempt.outAdapter = outbound.Get(attempt.adapterType)
		attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
		attempt.group = &appmodel.Group{ReasoningBufferStrategy: "immediate"}
		attempt.internalRequest.RawRequest = []byte(`{"n":2}`)
		attempt.internalRequest.RawAPIFormat = tm.APIFormatOpenAIChatCompletion
		reader, writer := io.Pipe()
		defer writer.Close()
		go func() {
			_, _ = io.WriteString(writer, "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"one\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(writer, "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			time.Sleep(2 * time.Second)
			_, _ = io.WriteString(writer, "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":1,\"delta\":{\"content\":\"two\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(writer, "data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":1,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		}()
		done := make(chan error, 1)
		go func() {
			done <- attempt.handleStreamResponse(context.Background(), &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader})
		}()
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("first choice ended all choices")
		default:
		}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("finish tail wait was unbounded")
		}
		if !strings.Contains(recorder.Body.String(), "two") || strings.Count(recorder.Body.String(), "[DONE]") != 1 {
			t.Fatal("multiple choices lost or duplicate terminal")
		}
	})
}
