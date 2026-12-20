package relay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/pkg/catietasks"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
	"github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestFirstVisibleCandidateTimeoutHandlerRotatesAfterKeepalive(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	var calls []string
	firstID, _ := prepareTranslationRetryFixture(t, false, func(request *http.Request) (*http.Response, error) {
		calls = append(calls, request.URL.Path)
		if len(calls) == 1 {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		return translationFixtureResponse(request, true), nil
	})
	first, err := channel.Get(firstID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first.FirstTokenTimeOut = 1
	first.OutboundFormatOverride = ""
	channel.GetCache().Set(firstID, *first)
	fixtureGroup, err := group.GroupGet(firstID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixtureGroup.OutboundFormat = ""
	fixtureGroup.StreamKeepaliveEnabled = true
	group.GetCache().Set(firstID, *fixtureGroup)
	group.RebuildIndexes()
	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"fixture"}],"stream":true}`)
	if len(calls) != 2 || calls[0] != "/v1/chat/completions" || calls[1] != "/v1/chat/completions" ||
		!strings.Contains(recorder.Body.String(), "translated answer") || strings.Contains(recorder.Body.String(), "event: error") {
		t.Fatalf("candidate failed to rotate after keepalive: calls=%v body=%s", calls, recorder.Body)
	}
	if balancer.IsKeyOnCooldown(firstID, firstID, "incompatible-model") {
		t.Fatal("candidate timeout cooled down key")
	}
	if _, exists := globalFailureHintCache.get(firstID, firstID, "incompatible-model"); exists {
		t.Fatal("candidate timeout stored failure hint")
	}
	if tripped, _ := balancer.IsTripped(firstID, firstID, "incompatible-model"); tripped {
		t.Fatal("candidate timeout tripped channel")
	}
	logs, lock := relaylog.GetCacheAndLock()
	lock.Lock()
	defer lock.Unlock()
	if len(logs) != 1 || len(logs[0].Attempts) != 2 {
		t.Fatalf("candidate rotation lost attempts: %+v", logs)
	}
}

func TestFirstVisibleRecoveryExpiresAcrossRouteCandidates(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	var calls []string
	fixtureID, _ := prepareTranslationRetryFixture(t, false, func(request *http.Request) (*http.Response, error) {
		calls = append(calls, request.URL.Path)
		<-request.Context().Done()
		return nil, request.Context().Err()
	})
	first, err := channel.Get(fixtureID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first.FirstTokenTimeOut = 10
	first.OutboundFormatOverride = ""
	channel.GetCache().Set(fixtureID, *first)
	fixtureGroup, err := group.GroupGet(fixtureID, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixtureGroup.OutboundFormat = ""
	recoveryTimeout := 1
	fixtureGroup.FirstVisibleRecoveryTimeoutSeconds = &recoveryTimeout
	group.GetCache().Set(fixtureID, *fixtureGroup)
	group.RebuildIndexes()

	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"fixture"}],"stream":true}`)
	if len(calls) != 1 || recorder.Code != http.StatusGatewayTimeout ||
		!strings.Contains(recorder.Body.String(), "recovery timed out") {
		t.Fatalf("recovery deadline did not stop between route candidates: calls=%v status=%d body=%s", calls, recorder.Code, recorder.Body)
	}
}

func TestFirstVisibleRecoveryHandlerTerminalStatusAndSSE(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	for _, expires := range []bool{false, true} {
		for _, keepalive := range []bool{false, true} {
			t.Run(fmt.Sprintf("expires_%t_keepalive_%t", expires, keepalive), func(t *testing.T) {
				calls := 0
				fixtureID := prepareIndependentRequestFixture(t, func(request *http.Request) (*http.Response, error) {
					calls++
					<-request.Context().Done()
					return nil, request.Context().Err()
				})
				seconds := "1"
				if !expires {
					seconds = "10"
					fixtureChannel, err := channel.Get(fixtureID, context.Background())
					if err != nil {
						t.Fatal(err)
					}
					fixtureChannel.FirstTokenTimeOut = 1
					channel.GetCache().Set(fixtureID, *fixtureChannel)
				}
				if err := setting.SetString(dbmodel.SettingKeyRelayFirstVisibleRecoveryTimeout, seconds); err != nil {
					t.Fatal(err)
				}
				if keepalive {
					enableKeepaliveForIndependentFixture(t, fixtureID)
				}
				recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"fixture"}],"stream":true}`)
				wantCode := 502
				if expires {
					wantCode = 504
				}
				if keepalive {
					if recorder.Code != 200 || strings.Count(recorder.Body.String(), "event: error") != 1 || strings.Contains(recorder.Body.String(), "[DONE]") {
						t.Fatalf("SSE terminal = %d %s", recorder.Code, recorder.Body)
					}
				} else if recorder.Code != wantCode {
					t.Fatalf("status = %d, want %d: %s", recorder.Code, wantCode, recorder.Body)
				}
				if calls != 1 {
					t.Fatalf("unexpected dispatch count = %d", calls)
				}
				if expires && !strings.Contains(recorder.Body.String(), "recovery timed out") {
					t.Fatalf("recovery attribution lost: %s", recorder.Body)
				}
			})
		}
	}
}

func TestFirstVisibleKeepaliveAndControlFramesDoNotFinishRecovery(t *testing.T) {
	for _, test := range []struct {
		name  string
		frame string
	}{
		{"keepalive", ""},
		{"control", "data: {\"type\":\"ping\"}\n\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gin.SetMode(gin.TestMode)
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", http.NoBody)
				stream := true
				request := &relayRequest{c: c, clientCtx: context.Background(), operationCtx: context.Background(), metrics: &RelayMetrics{}, groupEndpointType: dbmodel.EndpointTypeChat, internalRequest: &model.InternalLLMRequest{Stream: &stream}, firstVisibleDeadline: newFirstVisibleRecovery(time.Now(), 2)}
				attempt := &relayAttempt{relayRequest: request, channel: &dbmodel.Channel{}, firstTokenTimeOutSec: 10}
				attempt.internalRequest = request.internalRequest
				attempt.outAdapter = outbound.Get(outbound.OutboundTypeOpenAIChat)
				attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
				attempt.group = &dbmodel.Group{ReasoningBufferStrategy: "immediate"}
				writer := installRelayResponseWriter(c)
				t.Cleanup(writer.close)
				if test.name == "keepalive" {
					stop, err := writer.keepalive(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(stop)
				}
				reader, upstream := io.Pipe()
				defer reader.Close()
				defer upstream.Close()
				finished := make(chan error, 1)
				go func() {
					finished <- attempt.handleStreamResponse(context.Background(), &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: reader})
				}()
				if test.frame != "" {
					if _, err := upstream.Write([]byte(test.frame)); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
				}
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if !request.firstVisibleRecoveryExpired() {
					t.Fatal("control frame or keepalive stopped request recovery")
				}
				if strings.Count(recorder.Body.String(), "event: error\n") != 0 {
					t.Fatalf("retryable timeout wrote terminal error: %s", recorder.Body)
				}
				select {
				case err := <-finished:
					if !errors.Is(err, errFirstVisibleOutputTimeout) {
						t.Fatalf("recovery timeout attribution = %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("request recovery timeout did not stop the attempt")
				}
			})
		})
	}
}

func TestFirstVisibleRecoveryReasoningDeliveryAndBuffer(t *testing.T) {
	for _, strategy := range []string{"buffer", "immediate"} {
		for _, replay := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_replay_%t", strategy, replay), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					recorder := httptest.NewRecorder()
					attempt := newTerminationFidelityRelayAttempt(t, recorder, nil, nil)
					attempt.inAdapter = inbound.Get(inbound.InboundTypeOpenAIChat)
					attempt.outAdapter = outbound.Get(outbound.OutboundTypeOpenAIChat)
					attempt.group = &dbmodel.Group{ReasoningBufferStrategy: strategy}
					attempt.firstTokenTimeOutSec = 4
					attempt.relayRequest.firstVisibleDeadline = newFirstVisibleRecovery(time.Now(), 2)
					if replay {
						attachStreamSession(t, attempt)
					}
					reader, writer := io.Pipe()
					defer reader.Close()
					defer writer.Close()
					finished := make(chan error, 1)
					go func() {
						finished <- attempt.handleStreamResponse(context.Background(), &http.Response{StatusCode: 200, Header: make(http.Header), Body: reader})
					}()
					_, err := writer.Write([]byte("data: {\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"fixture reasoning\"}}]}\n\n"))
					if err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					time.Sleep(2 * time.Second)
					synctest.Wait()
					if strategy == "immediate" {
						if attempt.firstVisibleRecoveryExpired() || !attempt.recoveryDeadline().IsZero() {
							t.Fatal("delivered reasoning retained recovery budget")
						}
						select {
						case err := <-finished:
							t.Fatalf("recovery cut delivered reasoning: %v", err)
						default:
						}
						time.Sleep(2 * time.Second)
						synctest.Wait()
					}
					err = <-finished
					if strategy == "buffer" {
						if !errors.Is(err, errFirstVisibleOutputTimeout) || errors.Is(err, errFirstVisibleCandidateTimeout) || recorder.Body.Len() != 0 {
							t.Fatalf("buffered reasoning expiry = %v, body=%s", err, recorder.Body)
						}
					} else if !errors.Is(err, errFirstVisibleCandidateTimeout) || strings.Count(recorder.Body.String(), "event: error") != 1 {
						t.Fatalf("immediate reasoning candidate expiry = %v, body=%s", err, recorder.Body)
					}
				})
			})
		}
	}
}

func TestFirstVisibleCandidateTimeoutPreservesAnthropicUsageAfterReasoningDelivery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	inboundAdapter := inbound.Get(inbound.InboundTypeAnthropic)
	parsedRequest, err := inboundAdapter.TransformRequest(context.Background(), []byte(`{"model":"claude-fixture","max_tokens":128,"messages":[{"role":"user","content":"fixture"}]}`))
	if err != nil {
		t.Fatalf("parse Anthropic test request: %v", err)
	}
	outboundAdapter := outbound.Get(outbound.OutboundTypeAnthropic)
	for _, data := range [][]byte{
		[]byte(`{"type":"message_start","message":{"id":"msg_fixture","model":"claude-fixture","usage":{"input_tokens":100,"output_tokens":0,"cache_read_input_tokens":20,"cache_creation_input_tokens":30}}}`),
		[]byte(`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`),
		[]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reasoning"}}`),
	} {
		response, err := outboundAdapter.TransformStream(context.Background(), data)
		if err != nil {
			t.Fatalf("decode Anthropic stream event: %v", err)
		}
		if response == nil {
			continue
		}
		if _, err := inboundAdapter.TransformStream(context.Background(), response); err != nil {
			t.Fatalf("aggregate Anthropic stream event: %v", err)
		}
	}

	attempt := &relayAttempt{relayRequest: &relayRequest{
		inAdapter:       inboundAdapter,
		internalRequest: parsedRequest,
		metrics:         &RelayMetrics{},
	}}
	attempt.outAdapter = outboundAdapter
	attempt.streamOutputCommitted = true
	result := attempt.firstVisibleTimeoutResult(http.StatusOK, errFirstVisibleCandidateTimeout)
	if !result.Written || !errors.Is(result.Err, errFirstVisibleCandidateTimeout) {
		t.Fatalf("timeout attempt result lost committed state: %+v", result)
	}
	response := attempt.metrics.InternalResponse
	if response == nil || response.Usage == nil {
		t.Fatalf("Anthropic response usage was not collected on timeout: %#v", response)
	}
	if response.Usage.PromptTokens != 100 ||
		response.Usage.PromptTokensDetails == nil ||
		response.Usage.PromptTokensDetails.CachedTokens != 20 ||
		response.Usage.CacheCreationInputTokens != 30 ||
		!response.Usage.AnthropicUsage {
		t.Fatalf("Anthropic usage changed on timeout: %+v", response.Usage)
	}
	if got := cacheWriteTokensFromUsage(response); got != 30 {
		t.Fatalf("cache-write usage = %d, want 30 after timeout", got)
	}
}

func TestFirstVisibleRecoveryWaitsForWriterOrReplayDelivery(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		for _, replay := range []bool{false, true} {
			t.Run(fmt.Sprintf("write_failure_%t_replay_%t", failWrite, replay), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					text := "fixture visible answer"
					response := &model.InternalLLMResponse{Object: "chat.completion.chunk", Choices: []model.Choice{{Delta: &model.Message{Content: model.MessageContent{Content: &text}}}}}
					attempt := newTerminationFidelityRelayAttempt(t, httptest.NewRecorder(), response, []byte("data: fixture visible answer\n\n"))
					attempt.relayRequest.firstVisibleDeadline = newFirstVisibleRecovery(time.Now(), 2)
					attempt.firstTokenTimeOutSec = 1
					attempt.c.Writer = &milestoneTestWriter{ResponseWriter: attempt.c.Writer, metrics: attempt.metrics, test: t, fail: failWrite}
					if replay {
						attachStreamSession(t, attempt)
					}
					reader, writer := io.Pipe()
					defer reader.Close()
					defer writer.Close()
					finished := make(chan error, 1)
					go func() {
						finished <- attempt.handleStreamResponse(context.Background(), &http.Response{StatusCode: 200, Header: make(http.Header), Body: reader})
					}()
					if _, err := writer.Write([]byte("data: upstream\n\n")); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if failWrite && !replay {
						if err := <-finished; !errors.Is(err, errClientDisconnected) {
							t.Fatalf("failed write = %v", err)
						}
						if attempt.recoveryDeadline().IsZero() {
							t.Fatal("failed writer delivery stopped recovery")
						}
						return
					}
					if !attempt.recoveryDeadline().IsZero() {
						t.Fatal("semantic delivery retained recovery deadline")
					}
					time.Sleep(3 * time.Second)
					synctest.Wait()
					select {
					case err := <-finished:
						t.Fatalf("completed recovery interrupted long stream: %v", err)
					default:
					}
					_ = writer.Close()
					<-finished
				})
			})
		}
	}
}

func TestFirstVisibleTimeoutExcludesImagesAudioAndTasks(t *testing.T) {
	stream := true
	for _, test := range []struct {
		name, endpoint string
		request        *model.InternalLLMRequest
		task           bool
	}{
		{"images", dbmodel.EndpointTypeImageGeneration, &model.InternalLLMRequest{Stream: &stream}, false},
		{"image modality", dbmodel.EndpointTypeChat, &model.InternalLLMRequest{Stream: &stream, Modalities: []string{"image"}}, false},
		{"audio", dbmodel.EndpointTypeChat, &model.InternalLLMRequest{Stream: &stream, Modalities: []string{"audio"}}, false},
		{"Catie task state", dbmodel.EndpointTypeChat, &model.InternalLLMRequest{Stream: &stream}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			attempt := &relayAttempt{relayRequest: &relayRequest{groupEndpointType: test.endpoint, internalRequest: test.request, firstVisibleDeadline: newFirstVisibleRecovery(time.Now().Add(-time.Hour), 1)}}
			if test.task {
				attempt.taskState = catietasks.NewState()
			}
			guard := attempt.withFirstVisibleDeadline(context.Background(), 1)
			defer guard.Close()
			if _, enabled := attempt.remainingFirstVisibleDeadline(); enabled || attempt.firstVisibleTimeoutEnabled() || guard.Context().Err() != nil {
				t.Fatal("excluded endpoint acquired first-visible timer")
			}
		})
	}
}

func TestFirstVisibleRecoveryUsesCandidateTimeoutWithZeroGlobalBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := true
		request := &relayRequest{
			groupEndpointType: dbmodel.EndpointTypeChat,
			internalRequest:   &model.InternalLLMRequest{Stream: &stream},
		}
		attempt := &relayAttempt{relayRequest: request, firstTokenTimeOutSec: 2}
		guard := attempt.withFirstVisibleDeadline(context.Background(), 2)
		defer guard.Close()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !guard.TimedOut() || !errors.Is(attempt.firstVisibleTimeoutError(), errFirstVisibleCandidateTimeout) {
			t.Fatal("zero global budget disabled the per-candidate deadline")
		}
	})
}

func TestFirstVisibleRecoveryIsExcludedForAsyncTaskTransport(t *testing.T) {
	stream := true
	request := &relayRequest{
		groupEndpointType: dbmodel.EndpointTypeChat,
		internalRequest: &model.InternalLLMRequest{
			Stream: &stream,
		},
		firstVisibleDeadline: newFirstVisibleRecovery(time.Now().Add(-time.Hour), 1),
	}
	plan := dbmodel.ConnectionPlan{
		Endpoint: &dbmodel.ChannelEndpoint{
			Protocol:  "chat",
			Transport: dbmodel.EndpointTransportCatieTasks,
		},
	}
	if firstVisibleRecoveryAppliesToPlan(request, plan) {
		t.Fatal("async task transport remained subject to first-visible recovery")
	}
	if !firstVisibleRecoveryAppliesToPlan(request, dbmodel.ConnectionPlan{}) {
		t.Fatal("direct chat request lost first-visible recovery")
	}
}
