package relay

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/lingyuins/octopus/internal/db"
	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op"
	"github.com/lingyuins/octopus/internal/op/channel"
	"github.com/lingyuins/octopus/internal/op/group"
	"github.com/lingyuins/octopus/internal/op/setting"
	"github.com/lingyuins/octopus/internal/relay/balancer"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func TestImageGenerationPolicyFailureDoesNotResubmitAndGatewayFailureCanFailOver(t *testing.T) {
	if runIndependentRequestTestInSubprocess(t) {
		return
	}
	if err := db.InitDB("sqlite", t.TempDir()+"/image-post-retry.db", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })
	xurl.SetSSRFAllowPrivateForTest(true)
	gin.SetMode(gin.TestMode)
	for key, value := range map[model.SettingKey]string{
		model.SettingKeyRelayRetryCount:       "0",
		model.SettingKeyRelayRouteRetries:     "1",
		model.SettingKeyRelayMaxTotalAttempts: "8",
	} {
		if err := setting.SetString(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}

	assertPolicyFailureDoesNotResubmit := func(name, code string, status int) {
		t.Helper()
		var firstPosts, secondPosts atomic.Int32
		first := newImagePostFixture(t, &firstPosts, status,
			fmt.Sprintf(`{"error":{"code":%q,"message":"request blocked"}}`, code))
		second := newImagePostFixture(t, &secondPosts, http.StatusOK,
			`{"created":1,"data":[{"b64_json":"aGk="}]}`)
		createImageFailoverGroup(t, name, []imagePostCandidate{
			{name: "policy-first", server: first, priority: 0},
			{name: "policy-second", server: second, priority: 1},
		})

		recorder := invokeImageGenerationFixture(name)
		if recorder.Code != status {
			t.Fatalf("policy response status = %d, want %d; body=%s", recorder.Code, status, recorder.Body.String())
		}
		if firstPosts.Load() != 1 || secondPosts.Load() != 0 {
			t.Fatalf("policy response caused unexpected upstream POSTs: first=%d second=%d",
				firstPosts.Load(), secondPosts.Load())
		}
	}

	t.Run("content filter stays terminal with channel 400 retry enabled", func(t *testing.T) {
		assertPolicyFailureDoesNotResubmit("image-content-filter-fixture", "content_filter", http.StatusBadRequest)
	})
	t.Run("image moderation block stays terminal with channel 400 retry enabled", func(t *testing.T) {
		assertPolicyFailureDoesNotResubmit("image-moderation-fixture", "moderation_blocked", http.StatusBadRequest)
	})
	t.Run("misalignment policy stays terminal with channel 403 retry enabled", func(t *testing.T) {
		assertPolicyFailureDoesNotResubmit("image-misalignment-fixture", "misalignment_policy_violation", http.StatusForbidden)
	})

	var gatewayFirstPosts, gatewaySecondPosts atomic.Int32
	gatewayFirst := newImagePostFixture(t, &gatewayFirstPosts, http.StatusServiceUnavailable,
		`{"error":{"type":"server_error","message":"temporary fixture failure"}}`)
	gatewaySecond := newImagePostFixture(t, &gatewaySecondPosts, http.StatusOK,
		`{"created":1,"data":[{"b64_json":"aGk="}]}`)
	createImageFailoverGroup(t, "image-gateway-fixture", []imagePostCandidate{
		{name: "gateway-first", server: gatewayFirst, priority: 0},
		{name: "gateway-second", server: gatewaySecond, priority: 1},
	})

	gatewayRecorder := invokeImageGenerationFixture("image-gateway-fixture")
	if gatewayRecorder.Code != http.StatusOK {
		t.Fatalf("gateway failover status = %d, want 200; body=%s", gatewayRecorder.Code, gatewayRecorder.Body.String())
	}
	if gatewayFirstPosts.Load() != 1 || gatewaySecondPosts.Load() != 1 {
		t.Fatalf("gateway failover POST count = first:%d second:%d, want one POST to each candidate",
			gatewayFirstPosts.Load(), gatewaySecondPosts.Load())
	}
}

type imagePostCandidate struct {
	name     string
	server   *httptest.Server
	priority int
}

func newImagePostFixture(t *testing.T, posts *atomic.Int32, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		posts.Add(1)
		if request.Method != http.MethodPost || request.URL.Path != "/v1/images/generations" {
			t.Errorf("unexpected upstream request %s %s", request.Method, request.URL.Path)
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_, _ = writer.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func createImageFailoverGroup(t *testing.T, name string, candidates []imagePostCandidate) {
	t.Helper()
	testGroup := model.Group{
		Name:         name,
		EndpointType: model.EndpointTypeImageGeneration,
		Mode:         model.GroupModeFailover,
	}
	for _, candidate := range candidates {
		testChannel := model.Channel{
			Name:                    fmt.Sprintf("%s-%s", name, candidate.name),
			Type:                    outbound.OutboundTypeOpenAIChat,
			Enabled:                 true,
			Model:                   name,
			RelayRetryCountOverride: -1,
			RetryableStatusCodes:    "400,403,422",
			BaseUrls:                []model.BaseUrl{{URL: candidate.server.URL}},
			Keys:                    []model.ChannelKey{{Enabled: true, ChannelKey: "synthetic-fixture-key"}},
		}
		if err := channel.Create(&testChannel, context.Background()); err != nil {
			t.Fatalf("create channel %s: %v", candidate.name, err)
		}
		t.Cleanup(func() { balancer.RemoveChannelKeyCooldowns(testChannel.ID) })
		testGroup.Items = append(testGroup.Items, model.GroupItem{
			ChannelID: testChannel.ID,
			ModelName: name,
			Priority:  candidate.priority,
		})
	}
	if err := group.GroupCreate(&testGroup, context.Background()); err != nil {
		t.Fatalf("create image group %s: %v", name, err)
	}
}

func invokeImageGenerationFixture(modelName string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations",
		strings.NewReader(`{"model":"`+modelName+`","prompt":"fixture prompt","n":1}`))
	context.Request.Header.Set("Content-Type", "application/json")
	MediaHandler(MediaEndpointImageGeneration, context)
	return recorder
}
