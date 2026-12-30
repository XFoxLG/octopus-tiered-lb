package relay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	dbmodel "github.com/lingyuins/octopus/internal/model"
	channelop "github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/setting"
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
		if held, err := buffer.observe(part, false, payload); !held || err != nil {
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
	if held, err := buffer.observe(prefix, false, first); !held || err != nil {
		t.Fatal("notice prefix was not buffered")
	}
	if held, err := buffer.observe("this is ordinary text", false, second); held || err != nil {
		t.Fatal("ordinary text continued to be buffered as a notice")
	}
	if !buffer.released || !bytes.Equal(buffer.payloads[0], first) || bytes.Equal(buffer.payloads[0], second) {
		t.Fatalf("prefix flush state changed: %+v", buffer)
	}
}

func TestBackgroundQueueBufferRecognizesNoticeSplitPerRune(t *testing.T) {
	const notice = "✅ 请求已进入后台并发处理（并发路数：10），请稍后重新发送本条消息获取结果。"
	var buffer backgroundQueueBuffer
	for _, character := range notice {
		part := string(character)
		if held, err := buffer.observe(part, false, []byte("data: "+part+"\n\n")); !held || err != nil {
			t.Fatalf("rune %q was released: held=%t err=%v text=%q", part, held, err, buffer.text)
		}
	}
	if !buffer.matches() || buffer.text != notice {
		t.Fatalf("per-rune notice did not match: text=%q matches=%t", buffer.text, buffer.matches())
	}
}

func TestBackgroundQueueBufferLimitFailsWithoutReleasingNotice(t *testing.T) {
	var buffer backgroundQueueBuffer
	held, err := buffer.observe("✅ 请求已进入后台", false, make([]byte, backgroundQueueFrameMaxBytes+1))
	if held || !errors.Is(err, errBackgroundReplayNoRetry) || buffer.released || len(buffer.payloads) != 0 {
		t.Fatalf("oversized queue frame was released or treated as success: held=%t err=%v", held, err)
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

func TestBackgroundReplayNonStreamRepeatedNoticeFailsWithoutAnotherPost(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	const notice = "✅ 请求已进入后台并发处理（并发路数：10），请稍后重新发送本条消息获取结果。"
	var calls atomic.Int32
	var requestURLs []string
	var authorizations []string
	fixtureID := prepareBackgroundReplayFixture(t, func(request *http.Request) (*http.Response, error) {
		requestURLs = append(requestURLs, request.URL.String())
		authorizations = append(authorizations, request.Header.Get("Authorization"))
		if calls.Add(1) > 2 {
			return nil, fmt.Errorf("unexpected additional upstream generation %d", calls.Load())
		}
		return newIndependentFixtureResponse(request, http.StatusOK,
			fmt.Sprintf(`{"id":"queue","object":"chat.completion","model":"creative-fixture","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, notice)), nil
	})
	allowBackgroundReplayFixtureRetries(t, fixtureID)

	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","messages":[{"role":"user","content":"fixture prompt"}]}`)
	if recorder.Code < http.StatusBadRequest {
		t.Fatalf("repeated queue notice was returned as success: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.Len() == 0 {
		t.Fatal("repeated queue notice did not produce a visible error body")
	}
	if strings.Contains(recorder.Body.String(), "请求已进入后台") || calls.Load() != 2 {
		t.Fatalf("queue marker leaked or request was posted again: calls=%d body=%s", calls.Load(), recorder.Body.String())
	}
	if len(requestURLs) != 2 || requestURLs[0] != requestURLs[1] ||
		len(authorizations) != 2 || authorizations[0] != authorizations[1] {
		t.Fatalf("replay switched endpoint or key: urls=%q authorizations=%q", requestURLs, authorizations)
	}
}

func TestBackgroundReplayStreamRepeatedNoticeFailsWithoutAnotherPost(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	var calls atomic.Int32
	var requestURLs []string
	var authorizations []string
	fixtureID := prepareBackgroundReplayFixture(t, func(request *http.Request) (*http.Response, error) {
		requestURLs = append(requestURLs, request.URL.String())
		authorizations = append(authorizations, request.Header.Get("Authorization"))
		if calls.Add(1) > 2 {
			return nil, fmt.Errorf("unexpected additional upstream generation %d", calls.Load())
		}
		var stream strings.Builder
		for _, character := range "✅ 请求已进入后台并发处理（并发路数：10），请稍后重新发送本条消息获取结果。" {
			fmt.Fprintf(&stream, "data: {\"id\":\"queued-result\",\"object\":\"chat.completion.chunk\",\"model\":\"creative-fixture\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", string(character))
		}
		stream.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		response := newIndependentFixtureResponse(request, http.StatusOK, stream.String())
		response.Header.Set("Content-Type", "text/event-stream")
		return response, nil
	})
	allowBackgroundReplayFixtureRetries(t, fixtureID)

	recorder := serveIndependentFixtureRequest(`{"model":"creative-fixture","stream":true,"messages":[{"role":"user","content":"fixture prompt"}]}`)
	if recorder.Code < http.StatusBadRequest {
		t.Fatalf("repeated queue notice was returned as success: status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if recorder.Body.Len() == 0 || strings.Contains(recorder.Body.String(), "[DONE]") {
		t.Fatalf("repeated queue notice must produce an error without a success terminal: body=%s", recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "请求已进入后台") || calls.Load() != 2 {
		t.Fatalf("queue marker leaked or stream was posted again: calls=%d body=%s", calls.Load(), recorder.Body.String())
	}
	if len(requestURLs) != 2 || requestURLs[0] != requestURLs[1] ||
		len(authorizations) != 2 || authorizations[0] != authorizations[1] {
		t.Fatalf("replay switched endpoint or key: urls=%q authorizations=%q", requestURLs, authorizations)
	}
}

func TestBackgroundReplayFailureReturnsClientErrorWithoutAnotherPost(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	for _, stream := range []bool{false, true} {
		for _, failure := range []string{"http", "invalid_json", "read_error"} {
			t.Run(fmt.Sprintf("stream=%t/%s", stream, failure), func(t *testing.T) {
				var calls atomic.Int32
				fixtureID := prepareBackgroundReplayFixture(t, func(request *http.Request) (*http.Response, error) {
					if calls.Add(1) > 2 {
						return nil, fmt.Errorf("unexpected additional generation")
					}
					if calls.Load() == 1 {
						const notice = "✅ 请求已进入后台并发处理（并发路数：10），请稍后重新发送本条消息获取结果。"
						if stream {
							response := newIndependentFixtureResponse(request, http.StatusOK, fmt.Sprintf("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", notice))
							response.Header.Set("Content-Type", "text/event-stream")
							return response, nil
						}
						return newIndependentFixtureResponse(request, http.StatusOK, fmt.Sprintf(`{"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, notice)), nil
					}
					if failure == "http" {
						return newIndependentFixtureResponse(request, http.StatusServiceUnavailable, `{"error":{"message":"result retrieval unavailable"}}`), nil
					}
					response := newIndependentFixtureResponse(request, http.StatusOK, "{broken")
					if stream {
						response.Header.Set("Content-Type", "text/event-stream")
						response.Body = io.NopCloser(strings.NewReader("data: {broken\n\n"))
					}
					if failure == "read_error" {
						response.Body = io.NopCloser(backgroundReplayReadFailure{})
					}
					return response, nil
				})
				allowBackgroundReplayFixtureRetries(t, fixtureID)
				recorder := serveIndependentFixtureRequest(fmt.Sprintf(`{"model":"creative-fixture","stream":%t,"messages":[{"role":"user","content":"fixture prompt"}]}`, stream))
				if recorder.Code < http.StatusBadRequest || recorder.Body.Len() == 0 || !strings.Contains(recorder.Body.String(), "error") {
					t.Fatalf("retrieval failure returned success or no client error: status=%d body=%s", recorder.Code, recorder.Body.String())
				}
				if calls.Load() != 2 || strings.Contains(recorder.Body.String(), "请求已进入后台") || strings.Contains(recorder.Body.String(), "[DONE]") {
					t.Fatalf("failed replay leaked notice/terminal or repeated generation: calls=%d body=%s", calls.Load(), recorder.Body.String())
				}
			})
		}
	}
}

type backgroundReplayReadFailure struct{}

func (backgroundReplayReadFailure) Read([]byte) (int, error) {
	return 0, fmt.Errorf("fixture result read failure")
}

func allowBackgroundReplayFixtureRetries(t *testing.T, fixtureID int) {
	t.Helper()
	fixture, ok := channelop.GetCache().Get(fixtureID)
	if !ok {
		t.Fatal("background replay fixture channel disappeared")
	}
	secondKey := fixture.Keys[0]
	secondKey.ID += 1000
	fixture.Keys = append(fixture.Keys, secondKey)
	channelop.GetCache().Set(fixtureID, fixture)
	channelop.GetKeyCache().Set(secondKey.ID, secondKey)
	t.Cleanup(func() { channelop.GetKeyCache().Del(secondKey.ID) })

	backupID := fixtureID + 10000
	backup := fixture
	backup.ID, backup.Name = backupID, "background-replay-fallback-fixture"
	backup.Keys = []dbmodel.ChannelKey{{ID: backupID, ChannelID: backupID, Enabled: true, ChannelKey: "fixture-only-key"}}
	channelop.GetCache().Set(backupID, backup)
	channelop.GetKeyCache().Set(backupID, backup.Keys[0])
	t.Cleanup(func() { channelop.GetCache().Del(backupID); channelop.GetKeyCache().Del(backupID) })

	fixtureGroup, ok := group.GetCache().Get(fixtureID)
	if !ok {
		t.Fatal("background replay fixture group disappeared")
	}
	fixtureGroup.Items = append(fixtureGroup.Items, dbmodel.GroupItem{ChannelID: backupID, ModelName: "creative-fixture", Priority: 2, Weight: 1})
	group.GetCache().Set(fixtureID, fixtureGroup)
	group.RebuildIndexes()
	for key, value := range map[dbmodel.SettingKey]string{
		dbmodel.SettingKeyRelayRetryCount:       "2",
		dbmodel.SettingKeyRelayRouteRetries:     "2",
		dbmodel.SettingKeyRelayMaxTotalAttempts: "8",
	} {
		if err := setting.SetString(key, value); err != nil {
			t.Fatal(err)
		}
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
