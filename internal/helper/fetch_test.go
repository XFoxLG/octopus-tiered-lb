package helper

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

// modelsUpstream 起一个按 Authorization Bearer token 返回不同模型列表的假上游。
// token 不在表里 → 401（让对应 key 抓取失败）。
func modelsUpstream(t *testing.T, modelsByToken map[string][]string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		models, ok := modelsByToken[token]
		if !ok {
			http.Error(w, `{"error":"unknown token"}`, http.StatusUnauthorized)
			return
		}
		data := make([]map[string]string, 0, len(models))
		for _, m := range models {
			data = append(data, map[string]string{"id": m})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestFetchModelsPerKeyReturnsKeyID 锁住 KeyModelResult.KeyID 的正确性：
// 逐 key 回填 channel_keys.supported_models 完全依赖它定位行（task.SyncModelsTask），
// 填错就会把 A key 的模型权限写到 B key 上。
func TestFetchModelsPerKeyReturnsKeyID(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	srv := modelsUpstream(t, map[string][]string{
		"sk-first":  {"model-1a", "model-1b"},
		"sk-second": {"model-2a"},
		// "sk-third" 故意缺席 → 401 → Passed=false，但 KeyID 仍须正确带上。
	})

	request := model.Channel{
		ID:       77,
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []model.BaseUrl{{URL: srv.URL}},
		Keys: []model.ChannelKey{
			{ID: 101, Enabled: true, ChannelKey: "sk-first", Remark: "first"},
			{ID: 202, Enabled: true, ChannelKey: "sk-second", Remark: "second"},
			{ID: 303, Enabled: true, ChannelKey: "sk-third", Remark: "third"},
			{ID: 404, Enabled: false, ChannelKey: "sk-disabled", Remark: "disabled"},
			{ID: 505, Enabled: true, ChannelKey: "   ", Remark: "blank"},
		},
	}

	result, err := FetchModelsPerKey(context.Background(), request)
	if err != nil {
		t.Fatalf("FetchModelsPerKey() error = %v", err)
	}

	// 只有「启用且非空」的 key 参与抓取：disabled / blank 都不该出现。
	if len(result.Results) != 3 {
		t.Fatalf("results len = %d, want 3 (disabled and blank keys must be skipped)", len(result.Results))
	}

	byKeyID := make(map[int]KeyModelResult, len(result.Results))
	for _, r := range result.Results {
		if r.KeyID == 0 {
			t.Errorf("result for remark=%q has KeyID=0; KeyID must carry channel_keys.id", r.KeyRemark)
		}
		if _, dup := byKeyID[r.KeyID]; dup {
			t.Errorf("duplicate KeyID %d in results", r.KeyID)
		}
		byKeyID[r.KeyID] = r
	}

	if r, ok := byKeyID[101]; !ok {
		t.Error("KeyID 101 missing from results")
	} else {
		if !r.Passed {
			t.Errorf("key 101 passed = false, want true (message=%q)", r.Message)
		}
		if r.StatusCode != http.StatusOK {
			t.Errorf("key 101 status code = %d, want %d", r.StatusCode, http.StatusOK)
		}
		if len(r.Models) != 2 || r.Models[0] != "model-1a" || r.Models[1] != "model-1b" {
			t.Errorf("key 101 models = %v, want [model-1a model-1b]", r.Models)
		}
		if r.KeyRemark != "first" {
			t.Errorf("key 101 remark = %q, want %q (KeyID must line up with the right key)", r.KeyRemark, "first")
		}
	}

	if r, ok := byKeyID[202]; !ok {
		t.Error("KeyID 202 missing from results")
	} else if !r.Passed || r.StatusCode != http.StatusOK || len(r.Models) != 1 || r.Models[0] != "model-2a" {
		t.Errorf("key 202 = passed:%v status:%d models:%v, want passed:true status:%d [model-2a]", r.Passed, r.StatusCode, r.Models, http.StatusOK)
	}

	// 失败的 key 同样要带正确 KeyID，否则调用方无从判断「哪个 key 该保留旧值」。
	if r, ok := byKeyID[303]; !ok {
		t.Error("KeyID 303 missing from results")
	} else {
		if r.Passed {
			t.Errorf("key 303 passed = true, want false (upstream returns 401)")
		}
		if r.StatusCode != http.StatusUnauthorized {
			t.Errorf("key 303 status code = %d, want %d", r.StatusCode, http.StatusUnauthorized)
		}
		if r.Message == "" {
			t.Error("key 303 message is empty; failed results should carry a reason")
		}
		if len(r.Models) != 0 {
			t.Errorf("key 303 models = %v, want empty for a failed fetch", r.Models)
		}
	}

	// AllModels 是所有成功 key 的并集。
	if len(result.AllModels) != 3 {
		t.Errorf("AllModels = %v, want the union of the 3 models from the two passing keys", result.AllModels)
	}
}

func TestFetchModelsPerKeyReportsRateLimitAndTransportStatus(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	rateLimitedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-rate-limited" {
			t.Errorf("unexpected Authorization header")
		}
		http.Error(w, `{"error":{"message":"rate limited"}}`, http.StatusTooManyRequests)
	}))
	t.Cleanup(rateLimitedServer.Close)

	request := model.Channel{
		ID:       89,
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []model.BaseUrl{{URL: rateLimitedServer.URL}},
		Keys:     []model.ChannelKey{{ID: 901, Enabled: true, ChannelKey: "sk-rate-limited"}},
	}
	result, err := FetchModelsPerKey(context.Background(), request)
	if err != nil {
		t.Fatalf("FetchModelsPerKey() error = %v", err)
	}
	if len(result.Results) != 1 {
		t.Fatalf("results len = %d, want 1", len(result.Results))
	}
	if got := result.Results[0]; got.Passed || got.StatusCode != http.StatusTooManyRequests {
		t.Errorf("rate-limited result = passed:%t status:%d, want passed:false status:%d", got.Passed, got.StatusCode, http.StatusTooManyRequests)
	}

	rateLimitedServer.Close()
	result, err = FetchModelsPerKey(context.Background(), request)
	if err != nil {
		t.Fatalf("FetchModelsPerKey() after server close error = %v", err)
	}
	if len(result.Results) != 1 {
		t.Fatalf("transport failure results len = %d, want 1", len(result.Results))
	}
	if got := result.Results[0]; got.Passed || got.StatusCode != 0 {
		t.Errorf("transport failure result = passed:%t status:%d, want passed:false status:0", got.Passed, got.StatusCode)
	}
}

type fetchModelsRoundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip fetchModelsRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestFetchModelsPerKeyResetsStatusAfterPaginatedTransportFailure(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	calls := 0
	client := &http.Client{Transport: fetchModelsRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"data":[{"id":"model-one"}],"has_more":true,"last_id":"page-one"}`)),
				Request:    request,
			}, nil
		}
		return nil, errors.New("fixture transport failure before response headers")
	})}
	request := model.Channel{
		ID:       90,
		Type:     outbound.OutboundTypeAnthropic,
		BaseUrls: []model.BaseUrl{{URL: "http://models.fixture"}},
		Keys:     []model.ChannelKey{{ID: 902, Enabled: true, ChannelKey: "sk-paginated"}},
	}

	result, err := fetchModelsPerKeyWithClient(context.Background(), client, request)
	if err != nil {
		t.Fatalf("fetchModelsPerKeyWithClient() error = %v", err)
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2", calls)
	}
	if len(result.Results) != 1 {
		t.Fatalf("results len = %d, want 1", len(result.Results))
	}
	got := result.Results[0]
	if got.Passed {
		t.Error("paginated transport failure passed, want false")
	}
	if got.StatusCode != 0 {
		t.Errorf("status code = %d, want 0 because the failing page returned no HTTP response", got.StatusCode)
	}
	if got.Message == "" {
		t.Error("transport failure message is empty")
	}
}

// TestFetchModelsPerKeyShortTimeoutUsesSameSemantics 保证后台同步用的短超时变体
// 与诊断端点用的常规变体行为一致（同样按 key 隔离请求、同样带 KeyID），
// 只是 HTTP client 超时档位不同。
func TestFetchModelsPerKeyShortTimeoutUsesSameSemantics(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	srv := modelsUpstream(t, map[string][]string{
		"sk-alpha": {"m1", "m2"},
		"sk-beta":  {"m2", "m3"},
	})

	request := model.Channel{
		ID:       88,
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []model.BaseUrl{{URL: srv.URL}},
		Keys: []model.ChannelKey{
			{ID: 11, Enabled: true, ChannelKey: "sk-alpha", Remark: "alpha"},
			{ID: 22, Enabled: true, ChannelKey: "sk-beta", Remark: "beta"},
		},
	}

	result, err := FetchModelsPerKeyShortTimeout(context.Background(), request)
	if err != nil {
		t.Fatalf("FetchModelsPerKeyShortTimeout() error = %v", err)
	}
	if len(result.Results) != 2 {
		t.Fatalf("results len = %d, want 2", len(result.Results))
	}
	seen := make(map[int][]string, 2)
	for _, r := range result.Results {
		if !r.Passed {
			t.Fatalf("key %d failed: %s", r.KeyID, r.Message)
		}
		seen[r.KeyID] = r.Models
	}
	if got := seen[11]; len(got) != 2 || got[0] != "m1" || got[1] != "m2" {
		t.Errorf("key 11 models = %v, want [m1 m2]", got)
	}
	if got := seen[22]; len(got) != 2 || got[0] != "m2" || got[1] != "m3" {
		t.Errorf("key 22 models = %v, want [m2 m3]", got)
	}
	if len(result.AllModels) != 3 {
		t.Errorf("AllModels = %v, want the 3-model union", result.AllModels)
	}
}

func strictCatalogUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func catalogRequest(baseURL string, channelType outbound.OutboundType) model.Channel {
	return model.Channel{
		Type:     channelType,
		BaseUrls: []model.BaseUrl{{URL: baseURL}},
		Keys:     []model.ChannelKey{{ID: 1, Enabled: true, ChannelKey: "sk-catalog-test"}},
	}
}

func invalidCatalogBodies(field string) []struct {
	name string
	body string
} {
	return []struct {
		name string
		body string
	}{
		{name: "empty_object", body: `{}`},
		{name: "null_field", body: `{"` + field + `":null}`},
		{name: "error_envelope", body: `{"error":{"message":"upstream failure"},"` + field + `":[]}`},
		{name: "truncated_json", body: `{"` + field + `":[]`},
		{name: "trailing_json_value", body: `{"` + field + `":[]} {"extra":true}`},
	}
}

func TestFetchModelsRejectsInvalidCatalogBodies(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	catalogs := []struct {
		name        string
		channelType outbound.OutboundType
		field       string
	}{
		{name: "openai", channelType: outbound.OutboundTypeOpenAIChat, field: "data"},
		{name: "gemini", channelType: outbound.OutboundTypeGemini, field: "models"},
		{name: "anthropic", channelType: outbound.OutboundTypeAnthropic, field: "data"},
	}
	for _, catalog := range catalogs {
		catalog := catalog
		for _, invalid := range invalidCatalogBodies(catalog.field) {
			invalid := invalid
			t.Run(catalog.name+"/"+invalid.name, func(t *testing.T) {
				srv := strictCatalogUpstream(t, invalid.body)
				models, err := FetchModels(context.Background(), catalogRequest(srv.URL, catalog.channelType))
				if err == nil {
					t.Fatalf("FetchModels() accepted invalid catalog body and returned %v", models)
				}
			})
		}
	}
}

func TestFetchModelsPerKeyRejectsInvalidCatalogBodies(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	catalogs := []struct {
		name        string
		channelType outbound.OutboundType
		field       string
	}{
		{name: "openai", channelType: outbound.OutboundTypeOpenAIChat, field: "data"},
		{name: "gemini", channelType: outbound.OutboundTypeGemini, field: "models"},
		{name: "anthropic", channelType: outbound.OutboundTypeAnthropic, field: "data"},
	}
	for _, catalog := range catalogs {
		catalog := catalog
		for _, invalid := range invalidCatalogBodies(catalog.field) {
			invalid := invalid
			t.Run(catalog.name+"/"+invalid.name, func(t *testing.T) {
				srv := strictCatalogUpstream(t, invalid.body)
				result, err := FetchModelsPerKey(context.Background(), catalogRequest(srv.URL, catalog.channelType))
				if err != nil {
					t.Fatalf("FetchModelsPerKey() error = %v", err)
				}
				if len(result.Results) != 1 {
					t.Fatalf("results len = %d, want 1", len(result.Results))
				}
				got := result.Results[0]
				if got.Passed {
					t.Fatalf("FetchModelsPerKey() marked invalid catalog as passed: %+v", got)
				}
				if got.StatusCode != http.StatusOK {
					t.Errorf("status code = %d, want %d", got.StatusCode, http.StatusOK)
				}
				if got.Message == "" {
					t.Error("failed catalog result has empty message")
				}
			})
		}
	}
}

func TestFetchModelsPreservesValidEmptyCatalogs(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	catalogs := []struct {
		name        string
		channelType outbound.OutboundType
		body        string
	}{
		{name: "openai", channelType: outbound.OutboundTypeOpenAIChat, body: `{"data":[]}`},
		{name: "gemini", channelType: outbound.OutboundTypeGemini, body: `{"models":[]}`},
		{name: "anthropic", channelType: outbound.OutboundTypeAnthropic, body: `{"data":[]}`},
	}
	for _, catalog := range catalogs {
		catalog := catalog
		t.Run(catalog.name, func(t *testing.T) {
			srv := strictCatalogUpstream(t, catalog.body)
			models, err := FetchModels(context.Background(), catalogRequest(srv.URL, catalog.channelType))
			if err != nil {
				t.Fatalf("FetchModels() error = %v", err)
			}
			if len(models) != 0 {
				t.Fatalf("FetchModels() returned %v, want an empty catalog", models)
			}
		})
	}
}

func TestFetchModelsPerKeyPreservesValidEmptyCatalogs(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	catalogs := []struct {
		name        string
		channelType outbound.OutboundType
		body        string
	}{
		{name: "openai", channelType: outbound.OutboundTypeOpenAIChat, body: `{"data":[]}`},
		{name: "gemini", channelType: outbound.OutboundTypeGemini, body: `{"models":[]}`},
		{name: "anthropic", channelType: outbound.OutboundTypeAnthropic, body: `{"data":[]}`},
	}
	for _, catalog := range catalogs {
		catalog := catalog
		t.Run(catalog.name, func(t *testing.T) {
			srv := strictCatalogUpstream(t, catalog.body)
			result, err := FetchModelsPerKey(context.Background(), catalogRequest(srv.URL, catalog.channelType))
			if err != nil {
				t.Fatalf("FetchModelsPerKey() error = %v", err)
			}
			if len(result.Results) != 1 {
				t.Fatalf("results len = %d, want 1", len(result.Results))
			}
			if !result.Results[0].Passed {
				t.Fatalf("valid empty catalog was marked failed: %+v", result.Results[0])
			}
			if len(result.Results[0].Models) != 0 || len(result.AllModels) != 0 {
				t.Fatalf("empty catalog returned models: result=%+v all=%v", result.Results[0], result.AllModels)
			}
		})
	}
}
