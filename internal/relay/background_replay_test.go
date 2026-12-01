package relay

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	channelop "github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestBackgroundQueueNoticeMatchesOnlyExactNotice(t *testing.T) {
	const notice = "✅ 请求已进入后台并发处理（并发路数：10），请稍后重新发送本条消息获取结果。"
	for _, text := range []string{
		notice,
		" \n" + notice + "\n ",
	} {
		if !isOdyfreeBackgroundQueueNotice(text) {
			t.Errorf("exact notice was not recognized: %q", text)
		}
	}
	for _, text := range []string{
		"",
		notice + " 后续正文",
		strings.Replace(notice, "10", "1000", 1),
		strings.Replace(notice, "请稍后", "请重新", 1),
		"✅ 请求已进入后台并发处理（并发路数：10），稍后获取结果。",
	} {
		if isOdyfreeBackgroundQueueNotice(text) {
			t.Errorf("non-exact response was treated as a queue notice: %q", text)
		}
	}
}

func TestBackgroundQueueBufferRecognizesNoticeSplitAcrossDeltas(t *testing.T) {
	const notice = "✅ 请求已进入后台并发处理（并发路数：10），请稍后重新发送本条消息获取结果。"
	parts := []string{"✅ 请求已进入后台", "并发处理（并发路数：", "10），请稍后重新发送", "本条消息获取结果。"}
	var buffer backgroundQueueBuffer
	var payloads [][]byte
	for _, part := range parts {
		payload := []byte("data: " + part + "\n\n")
		payloads = append(payloads, payload)
		if !buffer.observe(part, false, payload) {
			t.Fatalf("valid notice prefix released at delta %q", part)
		}
	}
	if !buffer.matches() || buffer.text != notice {
		t.Fatalf("buffer did not recognize complete notice: text=%q matches=%t", buffer.text, buffer.matches())
	}
	if len(buffer.payloads) != len(payloads) {
		t.Fatalf("held %d chunks, want %d", len(buffer.payloads), len(payloads))
	}
	for i := range payloads {
		if !bytes.Equal(buffer.payloads[i], payloads[i]) {
			t.Fatalf("held payload %d changed: %q", i, buffer.payloads[i])
		}
	}
}

func TestBackgroundQueueBufferReleasesOrdinaryTextWithoutChangingFrames(t *testing.T) {
	prefix := "✅ 请求已进入后台并发处理（并发路数："
	first := []byte("data: " + prefix + "\n\n")
	second := []byte("data: this is ordinary text\n\n")
	var buffer backgroundQueueBuffer
	if !buffer.observe(prefix, false, first) {
		t.Fatal("notice prefix was not buffered")
	}
	if buffer.observe("this is ordinary text", false, second) {
		t.Fatal("ordinary text continued to be buffered as a notice")
	}
	if !buffer.released || !bytes.Equal(buffer.payloads[0], first) || bytes.Equal(buffer.payloads[0], second) {
		t.Fatalf("prefix flush state changed: %+v", buffer)
	}
}

func TestBackgroundReplayNonStreamUsesSameEndpointAndExactRequestOnce(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	var calls atomic.Int32
	var mutex sync.Mutex
	var requestBodies [][]byte
	prepareBackgroundReplayFixture(t, func(request *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		mutex.Lock()
		requestBodies = append(requestBodies, body)
		mutex.Unlock()
		if request.Header.Get("Authorization") != "Bearer fixture-only-key" {
			return nil, fmt.Errorf("unexpected auth header %q", request.Header.Get("Authorization"))
		}
		switch calls.Add(1) {
		case 1:
			return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"queue","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"✅ 请求已进入后台并发处理（并发路数：10），请稍后重新发送本条消息获取结果。"},"finish_reason":"stop"}]}`), nil
		case 2:
			return newIndependentFixtureResponse(request, http.StatusOK, `{"id":"result","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"recovered result"},"finish_reason":"stop"}]}`), nil
		default:
			return nil, fmt.Errorf("unexpected additional upstream generation %d", calls.Load())
		}
	})

	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"fixture prompt"}]}`)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "recovered result") {
		t.Fatalf("replay response status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "请求已进入后台") || calls.Load() != 2 {
		t.Fatalf("queue marker leaked or request was repeated: calls=%d body=%s", calls.Load(), recorder.Body.String())
	}
	if len(requestBodies) != 2 || !bytes.Equal(requestBodies[0], requestBodies[1]) {
		t.Fatalf("replay did not preserve the exact outbound request: %q", requestBodies)
	}
}

func TestBackgroundReplayStreamBuffersSplitNoticeUntilTerminal(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	var calls atomic.Int32
	prepareBackgroundReplayFixture(t, func(request *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			response := newIndependentFixtureResponse(request, http.StatusOK, strings.Join([]string{
				`data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"✅ 请求已进入后台"}}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"并发处理（并发路数："}}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"10），请稍后重新发送"}}]}`,
				`data: {"choices":[{"index":0,"delta":{"content":"本条消息获取结果。"}}]}`,
				`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
				"",
			}, "\n\n"))
			response.Header.Set("Content-Type", "text/event-stream")
			return response, nil
		}
		if calls.Load() != 2 {
			return nil, fmt.Errorf("unexpected additional upstream generation %d", calls.Load())
		}
		response := newIndependentFixtureResponse(request, http.StatusOK, strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"content":"recovered stream"}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
			"",
		}, "\n\n"))
		response.Header.Set("Content-Type", "text/event-stream")
		return response, nil
	})

	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","stream":true,"messages":[{"role":"user","content":"fixture prompt"}]}`)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "recovered stream") {
		t.Fatalf("stream replay status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "请求已进入后台") || calls.Load() != 2 {
		t.Fatalf("queue marker leaked or stream was regenerated: calls=%d body=%s", calls.Load(), recorder.Body.String())
	}
}

func prepareBackgroundReplayFixture(t *testing.T, responder independentRequestTransport) int {
	t.Helper()
	fixtureID := prepareIndependentRequestFixture(t, responder)
	fixture, ok := channelop.GetCache().Get(fixtureID)
	if !ok {
		t.Fatal("isolated fixture channel disappeared")
	}
	fixture.ConnectionConfig = &dbmodel.ConnectionConfig{
		Version:   dbmodel.ConnectionConfigVersionMedia,
		Selection: "configured",
		Endpoints: []dbmodel.ChannelEndpoint{{
			ID:               "chat-background-replay",
			Protocol:         "chat",
			URL:              "http://192.0.2.1/v1",
			URLMode:          "base",
			Auth:             "bearer",
			ForwardMode:      "convert",
			BackgroundReplay: true,
		}},
		Catalog: dbmodel.ModelCatalog{Format: "manual"},
	}
	if err := fixture.ConnectionConfig.Validate(); err != nil {
		t.Fatalf("background replay fixture config invalid: %v", err)
	}
	fixture.Type = outbound.OutboundTypeOpenAIChat
	channelop.GetCache().Set(fixtureID, fixture)
	return fixtureID
}
