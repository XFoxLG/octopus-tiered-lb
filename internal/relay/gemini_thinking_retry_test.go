package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/client"
	dbmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/pkg/catietasks"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	"github.com/lingyuins/octopus/internal/transformer/inbound"
	transmodel "github.com/lingyuins/octopus/internal/transformer/model"
)

const geminiXHighRejectionBody = `{"error":{"message":"Thinking level EXTRA_HIGH is not supported for this model. Please retry with other thinking level.","type":"transient"}}`
const geminiXHighOfficialRejectionBody = `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Thinking level is unsupported: THINKING_LEVEL_XHIGH"}}`

func prepareGeminiThinkingRetryFixture(t *testing.T, protocol string, respond independentRequestTransport) int {
	t.Helper()
	fixtureID := prepareIndependentRequestFixture(t, respond)
	fixture, _ := channel.GetCache().Get(fixtureID)
	fixture.ConnectionConfig = &dbmodel.ConnectionConfig{
		Version: dbmodel.ConnectionConfigVersionDirect, Selection: "same_protocol",
		Endpoints: []dbmodel.ChannelEndpoint{{ID: "thinking-fixture", Protocol: protocol, URL: "http://192.0.2.1", URLMode: "base", Auth: "bearer", ForwardMode: "convert"}},
		Catalog:   dbmodel.ModelCatalog{Format: "manual"},
	}
	fixture.Type = fixture.ConnectionConfig.Endpoints[0].AdapterType()
	fixture.OutboundFormatOverride = ""
	fixture.CircuitBreakerThreshold = 1
	channel.GetCache().Set(fixtureID, fixture)
	fixtureGroup, _ := group.GetCache().Get(fixtureID)
	fixtureGroup.OutboundFormat = "same_protocol"
	fixtureGroup.Items[0].ModelName = "gemini-4-hydrogen-native-xhigh"
	fixtureGroup.DefaultReasoningEffort = "xhigh"
	group.GetCache().Set(fixtureID, fixtureGroup)
	group.RebuildIndexes()
	if err := setting.SetString(dbmodel.SettingKeyRelayMaxTotalAttempts, "3"); err != nil {
		t.Fatal(err)
	}
	httpClient, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		t.Fatal(err)
	}
	httpClient.Transport = independentRequestTransport(respond)
	return fixtureID
}

func geminiThinkingFixtureResponse(request *http.Request, protocol string, stream bool) *http.Response {
	if protocol == "chat" {
		return translationFixtureResponse(request, stream)
	}
	if protocol == "gemini" {
		body := `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"recovered answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":2,"totalTokenCount":4}}`
		if stream {
			body = "data: " + body + "\n\n"
		}
		response := newIndependentFixtureResponse(request, http.StatusOK, body)
		if stream {
			response.Header.Set("Content-Type", "text/event-stream")
		}
		return response
	}
	if !stream {
		return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"recovered","object":"response","status":"completed","model":"gemini-4-hydrogen-native-xhigh","output":[{"type":"message","id":"message","role":"assistant","content":[{"type":"output_text","text":"recovered answer"}]}],"usage":{"input_tokens":2,"output_tokens":2,"total_tokens":4}}`)
	}
	response := newIndependentFixtureResponse(request, http.StatusOK, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"response_id\":\"recovered\",\"item_id\":\"message\",\"output_index\":0,\"content_index\":0,\"delta\":\"recovered answer\"}\n\nevent: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"recovered\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"recovered answer\"}]}],\"usage\":{\"input_tokens\":2,\"output_tokens\":2,\"total_tokens\":4}}}\n\n")
	response.Header.Set("Content-Type", "text/event-stream")
	return response
}

func serveGeminiThinkingFixtureRequest(body string, kind inbound.InboundType) (*httptest.ResponseRecorder, *relayRequestTrace) {
	recorder := httptest.NewRecorder()
	requestContext, _ := gin.CreateTestContext(recorder)
	requestContext.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	requestContext.Request.Header.Set("Content-Type", "application/json")
	requestContext.Set("api_key_id", 890000)
	trace := newRelayRequestTrace(requestContext.Request, false)
	requestContext.Set(relayRequestTraceContextKey, trace)
	Handler(dbmodel.EndpointTypeChat, kind, requestContext)
	trace.completeClientEgress(requestContext.Writer.Status(), requestContext.Writer.Header())
	saveUnclaimedRelayTrace(requestContext, trace)
	return recorder, trace
}

func TestHandlerGeminiThinkingHighRetryUsesSameTarget(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	for _, protocol := range []string{"chat", "responses", "gemini"} {
		for _, stream := range []bool{false, true} {
			for _, clientProtocol := range []inbound.InboundType{inbound.InboundTypeOpenAIChat, inbound.InboundTypeOpenAIResponse, inbound.InboundTypeAnthropic} {
				t.Run(fmt.Sprintf("%s/stream=%t/client=%d", protocol, stream, clientProtocol), func(t *testing.T) {
					var calls atomic.Int32
					var firstURL, firstAuthorization string
					var firstBody map[string]any
					fixtureID := prepareGeminiThinkingRetryFixture(t, protocol, func(request *http.Request) (*http.Response, error) {
						if request.Method != http.MethodPost || request.URL.Host != "192.0.2.1" {
							return nil, fmt.Errorf("unexpected upstream method or host")
						}
						var body map[string]any
						if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
							return nil, err
						}
						level, actualModel := "", ""
						switch protocol {
						case "chat":
							level, _ = body["reasoning_effort"].(string)
							actualModel, _ = body["model"].(string)
						case "responses":
							level, _ = body["reasoning"].(map[string]any)["effort"].(string)
							actualModel, _ = body["model"].(string)
						case "gemini":
							thinkingConfig := body["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)
							level, _ = thinkingConfig["thinkingLevel"].(string)
							if _, exists := thinkingConfig["thinkingBudget"]; exists {
								return nil, fmt.Errorf("budget and level were emitted together")
							}
							if !strings.Contains(request.URL.Path, "gemini-4-hydrogen-native-xhigh:") {
								return nil, fmt.Errorf("upstream model alias changed")
							}
							actualModel = "gemini-4-hydrogen-native-xhigh"
						}
						if actualModel != "gemini-4-hydrogen-native-xhigh" {
							return nil, fmt.Errorf("model changed to %q", actualModel)
						}
						switch calls.Add(1) {
						case 1:
							firstURL, firstAuthorization = request.URL.String(), request.Header.Get("Authorization")
							firstBody = body
							if level != "xhigh" {
								return nil, fmt.Errorf("initial level=%q, want xhigh", level)
							}
							status := http.StatusBadRequest
							if protocol == "responses" {
								status = http.StatusUnprocessableEntity
							}
							return newIndependentFixtureResponse(request, status, geminiXHighRejectionBody), nil
						case 2:
							if level != "high" || request.URL.String() != firstURL || request.Header.Get("Authorization") != firstAuthorization {
								return nil, fmt.Errorf("fallback changed target or level=%q", level)
							}
							switch protocol {
							case "chat":
								firstBody["reasoning_effort"] = "high"
							case "responses":
								firstBody["reasoning"].(map[string]any)["effort"] = "high"
							case "gemini":
								firstBody["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)["thinkingLevel"] = "high"
							}
							if !reflect.DeepEqual(firstBody, body) {
								return nil, fmt.Errorf("retry changed request fields beyond thinking level")
							}
							return geminiThinkingFixtureResponse(request, protocol, stream), nil
						default:
							return nil, fmt.Errorf("unexpected additional generation")
						}
					})
					requestBody := fmt.Sprintf(`{"model":"creative-fixture","messages":[{"role":"user","content":"continue"}],"stream":%t}`, stream)
					switch clientProtocol {
					case inbound.InboundTypeOpenAIResponse:
						requestBody = fmt.Sprintf(`{"model":"creative-fixture","input":"continue","stream":%t}`, stream)
					case inbound.InboundTypeAnthropic:
						requestBody = fmt.Sprintf(`{"model":"creative-fixture","max_tokens":128,"messages":[{"role":"user","content":"continue"}],"stream":%t}`, stream)
					}
					recorder, trace := serveGeminiThinkingFixtureRequest(requestBody, clientProtocol)
					if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "answer") || calls.Load() != 2 {
						t.Fatalf("thinking retry failed: calls=%d status=%d body=%s", calls.Load(), recorder.Code, recorder.Body.String())
					}
					if balancer.IsKeyOnCooldown(fixtureID, fixtureID, "gemini-4-hydrogen-native-xhigh") {
						t.Fatal("unsupported thinking level cooled down the key")
					}
					if tripped, _ := balancer.IsTripped(fixtureID, fixtureID, "gemini-4-hydrogen-native-xhigh"); tripped {
						t.Fatal("unsupported thinking level tripped the circuit")
					}
					diagnostics := trace.diagnostics
					if len(diagnostics.Attempts) != 2 || diagnostics.SelectedAttempt != diagnostics.Attempts[1].Attempt ||
						diagnostics.Attempts[0].OutboundReasoningEffort != "xhigh" || diagnostics.Attempts[1].OutboundReasoningEffort != "high" ||
						diagnostics.Attempts[1].ReasoningFallbackFromAttempt != diagnostics.Attempts[0].Attempt {
						t.Fatalf("actual attempts/levels not retained: %+v", diagnostics)
					}
					logs, cacheLock := relaylog.GetCacheAndLock()
					cacheLock.Lock()
					defer cacheLock.Unlock()
					if len(logs) != 1 || logs[0].ReasoningEffort != "high" || len(logs[0].Attempts) != 2 {
						t.Fatalf("final effective reasoning or attempt log is wrong: %+v", logs)
					}
				})
			}
		}
	}
}

func TestHandlerGeminiThinkingHighRetryBoundaries(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	for _, scenario := range []string{"supported", "ordinary_error", "missing_level", "budget_exhausted", "nonretryable", "rejection_after_downgrade", "other_candidate_keeps_intent"} {
		t.Run(scenario, func(t *testing.T) {
			var calls atomic.Int32
			var levels []string
			fixtureID := prepareGeminiThinkingRetryFixture(t, "chat", func(request *http.Request) (*http.Response, error) {
				var body struct {
					Model  string `json:"model"`
					Effort string `json:"reasoning_effort"`
				}
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
					return nil, err
				}
				levels = append(levels, body.Effort)
				calls.Add(1)
				if scenario == "supported" || body.Model == "gemini-4-neon" {
					return translationFixtureResponse(request, false), nil
				}
				if scenario == "ordinary_error" {
					return newIndependentFixtureResponse(request, http.StatusBadRequest, `{"error":{"message":"Invalid messages"}}`), nil
				}
				return newIndependentFixtureResponse(request, http.StatusBadRequest, geminiXHighRejectionBody), nil
			})
			fixtureGroup, _ := group.GetCache().Get(fixtureID)
			if scenario == "missing_level" {
				fixtureGroup.DefaultReasoningEffort = ""
			}
			if scenario == "other_candidate_keeps_intent" {
				fixtureGroup.Items = append(fixtureGroup.Items, dbmodel.GroupItem{ChannelID: fixtureID, ModelName: "gemini-4-neon", Priority: 2, Weight: 1})
			}
			group.GetCache().Set(fixtureID, fixtureGroup)
			group.RebuildIndexes()
			if scenario == "budget_exhausted" {
				if err := setting.SetString(dbmodel.SettingKeyRelayMaxTotalAttempts, "1"); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "nonretryable" {
				fixture, _ := channel.GetCache().Get(fixtureID)
				fixture.NonRetryableStatusCodes = "400"
				channel.GetCache().Set(fixtureID, fixture)
			}
			_ = serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"continue"}]}`)
			wantCalls := int32(1)
			switch scenario {
			case "rejection_after_downgrade":
				wantCalls = 2
			case "other_candidate_keeps_intent":
				wantCalls = 3
			}
			if calls.Load() != wantCalls {
				t.Fatalf("calls=%d, want %d; levels=%v", calls.Load(), wantCalls, levels)
			}
			if scenario == "supported" && levels[0] != "xhigh" || scenario == "other_candidate_keeps_intent" && strings.Join(levels, ",") != "xhigh,high,xhigh" {
				t.Fatalf("original reasoning intent was changed: %v", levels)
			}
		})
	}
}

func TestGeminiThinkingHighRetryRequiresExactCompleteEvidence(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		body      string
		status    int
		readError bool
		want      bool
		mutate    func(*relayAttempt)
	}{
		{name: "exact", body: geminiXHighRejectionBody, status: 400, want: true},
		{name: "official_xhigh", body: geminiXHighOfficialRejectionBody, status: 400, want: true},
		{name: "unconfirmed_official_extra_high", body: `{"error":{"message":"Thinking level is unsupported: THINKING_LEVEL_EXTRA_HIGH"}}`, status: 400},
		{name: "echo", body: `{"error":{"message":"Invalid messages","input":` + geminiXHighRejectionBody + `}}`, status: 400},
		{name: "truncated", body: geminiXHighRejectionBody, status: 400, readError: true},
		{name: "server_error", body: geminiXHighRejectionBody, status: 500},
		{name: "other_level", body: strings.ReplaceAll(geminiXHighRejectionBody, "EXTRA_HIGH", "MEDIUM"), status: 400},
		{name: "already_written", body: geminiXHighRejectionBody, status: 400, mutate: func(ra *relayAttempt) { ra.streamOutputCommitted = true }},
		{name: "budget", body: geminiXHighRejectionBody, status: 400, mutate: func(ra *relayAttempt) { ra.outboundBudget.ReasoningFromBudget = true }},
		{name: "raw", body: geminiXHighRejectionBody, status: 400, mutate: func(ra *relayAttempt) { ra.adapterType = dbmodel.ChannelEndpoint{ForwardMode: "raw"}.AdapterType() }},
		{name: "passthrough", body: geminiXHighRejectionBody, status: 400, mutate: func(ra *relayAttempt) {
			ra.adapterType = dbmodel.ChannelEndpoint{ForwardMode: "passthrough"}.AdapterType()
		}},
		{name: "submitted_task", body: geminiXHighRejectionBody, status: 400, mutate: func(ra *relayAttempt) { ra.taskState = catietasks.NewState() }},
		{name: "background_replay", body: geminiXHighRejectionBody, status: 400, mutate: func(ra *relayAttempt) { ra.backgroundReplayEnabled = true }},
		{name: "already_downgraded", body: geminiXHighRejectionBody, status: 400, mutate: func(ra *relayAttempt) { ra.reasoningFallbackFromAttempt = 1 }},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			requestContext, _ := gin.CreateTestContext(recorder)
			request := &dbmodel.Channel{}
			ra := &relayAttempt{relayRequest: &relayRequest{c: requestContext}, channel: request}
			ra.relayRequest.internalRequest = &transmodel.InternalLLMRequest{Model: "gemini-4-hydrogen"}
			ra.adapterType = dbmodel.ChannelEndpoint{Protocol: "chat"}.AdapterType()
			ra.outboundBudget.ReasoningEffort = "xhigh"
			if testCase.mutate != nil {
				testCase.mutate(ra)
			}
			err := &upstreamHTTPError{statusCode: testCase.status, body: testCase.body}
			if testCase.readError {
				err.cause = io.ErrUnexpectedEOF
			}
			if got := ra.canRetryGeminiThinkingHigh(attemptResult{Err: err, Decision: RetryDecision{Scope: ScopeNextChannel}}); got != testCase.want {
				t.Fatalf("retry authorization=%t, want %t", got, testCase.want)
			}
		})
	}
}

func TestGeminiThinkingHighOfficialRejectionUsesRetryClassification(t *testing.T) {
	err := readUpstreamHTTPError(
		&http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(geminiXHighOfficialRejectionBody)),
		},
		1024,
	)
	decision := ClassifyRelayError(http.StatusBadRequest, err, false)
	if decision.Scope != ScopeNextChannel ||
		decision.UpstreamError == nil ||
		decision.UpstreamError.Category != "reasoning_incompatible" ||
		!decision.SkipFailureAccounting {
		t.Fatalf("official xhigh rejection classification = %+v", decision)
	}

	unconfirmed := readUpstreamHTTPError(
		&http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"Thinking level is unsupported: THINKING_LEVEL_EXTRA_HIGH"}}`)),
		},
		1024,
	)
	unconfirmedDecision := ClassifyRelayError(http.StatusBadRequest, unconfirmed, false)
	if unconfirmedDecision.UpstreamError != nil && unconfirmedDecision.UpstreamError.Category == "reasoning_incompatible" {
		t.Fatalf("unconfirmed official extra-high text was classified as reasoning incompatibility: %+v", unconfirmedDecision)
	}
}
