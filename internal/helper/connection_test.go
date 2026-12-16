package helper

import (
	"context"
	"fmt"
	m "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func configuredTestChannel(base string) m.Channel {
	return m.Channel{Model: "model-a", Keys: []m.ChannelKey{{Enabled: true, ChannelKey: "test-secret"}}, ConnectionConfig: &m.ConnectionConfig{Version: 1, Selection: "same_protocol", Endpoints: []m.ChannelEndpoint{{ID: "chat-one", Protocol: "chat", URL: base, URLMode: "base", Auth: "default"}}, Catalog: m.ModelCatalog{Format: "openai", EndpointID: "chat-one"}}}
}
func TestConnectionCatalogUsesSelectedInterfaceAndKey(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/custom/models" || r.Header.Get("Authorization") != "Bearer test-secret" || r.Header.Get("api-key") != "" {
			t.Errorf("wrong catalog request %s %+v", r.URL, r.Header)
		}
		fmt.Fprint(w, `{"data":[{"id":"model-a"}]}`)
	}))
	defer server.Close()
	ch := configuredTestChannel(server.URL + "/custom")
	ch.BaseUrls = []m.BaseUrl{{URL: "https://wrong.test"}}
	ch.ConnectionConfig.Endpoints = append([]m.ChannelEndpoint{{ID: "unrelated", Protocol: "messages", URL: "https://wrong.test", URLMode: "base", Auth: "default"}}, ch.ConnectionConfig.Endpoints...)
	names, err := fetchConnectionModels(server.Client(), context.Background(), ch)
	if err != nil || len(names) != 1 || names[0] != "model-a" {
		t.Fatalf("catalog=%v err=%v", names, err)
	}
	ch.ConnectionConfig.Catalog.Format = "manual"
	if _, err := fetchConnectionModels(server.Client(), context.Background(), ch); err == nil {
		t.Fatal("manual treated as empty catalog")
	}
	if calls != 1 {
		t.Fatal("manual called upstream")
	}
}
func TestConnectionCatalogRejectsMalformedAndRepeatingPages(t *testing.T) {
	for _, body := range []string{
		"",
		"upstream unavailable",
		`{"data":[`,
		`{"error":{"message":"unavailable"}}`,
		`{"data":null}`,
		`{"data":[{"id":"m"}],"has_more":true,"last_id":"m"}`,
	} {
		t.Run(body, func(t *testing.T) {
			count := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { count++; fmt.Fprint(w, body) }))
			defer srv.Close()
			ch := configuredTestChannel(srv.URL)
			if _, err := fetchConnectionModels(srv.Client(), context.Background(), ch); err == nil {
				t.Fatal("invalid catalog accepted")
			}
			if count > 2 {
				t.Fatal("unbounded pagination")
			}
		})
	}
}

func TestSystemProbeConnectionCatalogUsesParseOutcome(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"error":{"message":"private upstream error","type":"rate_limit_error"}}`)
	}))
	t.Cleanup(server.Close)

	channel := configuredTestChannel(server.URL)
	channel.ID = 804
	channel.Name = "connection-catalog-error"
	channel.Keys = []m.ChannelKey{{ID: 904, Enabled: true, ChannelKey: "sk-configured-probe"}}
	result, err := FetchModelsPerKey(
		WithSystemProbeSource(context.Background(), SystemProbeSourceModelSync),
		channel,
	)
	if err != nil {
		t.Fatalf("FetchModelsPerKey() error = %v", err)
	}
	if len(result.Results) != 1 || result.Results[0].Passed {
		t.Fatalf("per-key result = %#v, want one failed key result", result.Results)
	}

	deadline := time.Now().Add(2 * time.Second)
	var logs []m.RelayLog
	for time.Now().Before(deadline) {
		logs = relaylog.SnapshotCache()
		if len(logs) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(logs) != 1 {
		t.Fatalf("system probe logs = %d, want one entry: %#v", len(logs), logs)
	}
	entry := logs[0]
	if entry.GenerationOutcome != m.RelayLogGenerationFailed ||
		entry.UpstreamOutcome != m.RelayLogUpstreamFailed ||
		entry.Attempts[0].Status != m.AttemptFailed {
		t.Fatalf("connection catalog parser failure was logged as success: %#v", entry)
	}
	if strings.Contains(entry.Error, "private upstream error") ||
		strings.Contains(entry.Error, "rate_limit_error") ||
		strings.Contains(entry.Error, "sk-configured-probe") {
		t.Fatalf("system probe error leaked response or key: %#v", entry)
	}
}

func TestConnectionImageCatalogUsesGETAndKeepsGenerationSeparate(t *testing.T) {
	for _, tc := range []struct {
		name, protocol, transport, basePath, catalogPath, auth string
	}{
		{"generation root", "image_generation", "", "", "/v1/models", "default"},
		{"edit v1", "image_edit", "", "/v1", "/v1/models", "bearer"},
		{"custom prefix", "image_generation", "", "/proxy/v1", "/proxy/v1/models", "api_key"},
		{"explicit catalog", "image_generation", "", "", "/catalog?tenant=images", "default"},
		{"lupi tasks", "image_generation", m.EndpointTransportLupiImageTasks, "", "/v1/models", "bearer"},
		{"pipi tasks", "image_edit", m.EndpointTransportPipiImageTasks, "/v1", "/v1/models", "bearer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodGet || r.URL.RequestURI() != tc.catalogPath {
					t.Errorf("catalog requested %s %s", r.Method, r.URL.RequestURI())
				}
				wantAuth, wantAPIKey := "Bearer test-secret", ""
				if tc.auth == "api_key" {
					wantAuth, wantAPIKey = "", "test-secret"
				}
				if r.Header.Get("Authorization") != wantAuth || r.Header.Get("api-key") != wantAPIKey || r.Header.Get("X-Catalog-Fixture") != "preserved" {
					t.Error("catalog did not use the selected image endpoint authentication and headers")
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":[{"id":"gpt-image-2"},{"id":"gpt-image-2.5"}]}`)
			}))
			defer srv.Close()
			endpoint := m.ChannelEndpoint{ID: "images", Protocol: tc.protocol, URL: srv.URL + tc.basePath, URLMode: "base", Auth: tc.auth, Transport: tc.transport, Headers: []m.CustomHeader{{HeaderKey: "X-Catalog-Fixture", HeaderValue: "preserved"}}}
			catalog := m.ModelCatalog{Format: "openai", EndpointID: endpoint.ID}
			if tc.name == "explicit catalog" {
				catalog.URL = srv.URL + tc.catalogPath
			}
			ch := m.Channel{Keys: []m.ChannelKey{{Enabled: true, ChannelKey: "test-secret"}}, ConnectionConfig: &m.ConnectionConfig{Version: m.ConnectionConfigVersionMedia, Selection: "configured", Endpoints: []m.ChannelEndpoint{endpoint}, Catalog: catalog}}
			names, err := fetchModelsWithClient(srv.Client(), context.Background(), ch)
			if err != nil || !reflect.DeepEqual(names, []string{"gpt-image-2", "gpt-image-2.5"}) {
				t.Fatalf("catalog=%v err=%v", names, err)
			}
			if calls != 1 || !reflect.DeepEqual(ch.ConnectionConfig.Endpoints[0], endpoint) || ch.ConnectionConfig.Catalog != catalog {
				t.Fatal("catalog lookup changed the generation config or submitted more than one request")
			}
		})
	}
}

func TestConnectionImageCatalogPerKeyPreservesAccessScope(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("catalog requested %s %s", r.Method, r.URL.Path)
		}
		switch r.Header.Get("Authorization") {
		case "Bearer image-key-one":
			fmt.Fprint(w, `{"data":[{"id":"image-one"}]}`)
		case "Bearer image-key-two":
			fmt.Fprint(w, `{"data":[{"id":"image-two"}]}`)
		default:
			t.Error("catalog used an unexpected key")
		}
	}))
	defer srv.Close()
	ch := m.Channel{
		Keys:             []m.ChannelKey{{ID: 11, Enabled: true, ChannelKey: "image-key-one"}, {ID: 12, Enabled: true, ChannelKey: "image-key-two"}},
		ConnectionConfig: &m.ConnectionConfig{Version: m.ConnectionConfigVersionMedia, Selection: "configured", Endpoints: []m.ChannelEndpoint{{ID: "images", Protocol: "image_generation", URL: srv.URL, URLMode: "base", Auth: "default"}}, Catalog: m.ModelCatalog{Format: "openai", EndpointID: "images"}},
	}
	result, err := fetchModelsPerKeyWithClient(context.Background(), srv.Client(), ch)
	if err != nil || len(result.Results) != 2 || calls != 2 {
		t.Fatalf("per-key result=%+v err=%v calls=%d", result, err, calls)
	}
	for i, want := range []string{"image-one", "image-two"} {
		row := result.Results[i]
		if !row.Passed || row.KeyID != ch.Keys[i].ID || !reflect.DeepEqual(row.Models, []string{want}) {
			t.Fatalf("key scope lost: %+v", row)
		}
	}
	if len(result.AllModels) != 2 {
		t.Fatalf("model union=%v", result.AllModels)
	}
}
func TestConnectionProbeMatchesGenerationAndRedactsHeaders(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	defer xurl.SetSSRFAllowPrivateForTest(false)
	paths := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer test-secret" || r.Header.Get("X-Private") != "private-value" {
			t.Errorf("wrong headers %+v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"OK private-value"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	ch := configuredTestChannel(srv.URL + "/service")
	ch.ConnectionConfig.Endpoints[0].Headers = []m.CustomHeader{{HeaderKey: "X-Private", HeaderValue: "private-value"}}
	ch.ConnectionConfig.Endpoints[0].ForwardMode = "passthrough"
	duplicate := ch.ConnectionConfig.Endpoints[0]
	duplicate.ID = "chat-two"
	duplicate.URL = srv.URL + "/other"
	ch.ConnectionConfig.Endpoints = append(ch.ConnectionConfig.Endpoints, duplicate)
	summary, err := testConfiguredChannel(context.Background(), ch)
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.Results) != 2 || !summary.Passed {
		t.Fatalf("bad results %+v", summary)
	}
	if strings.Join(paths, ",") != "/service/chat/completions,/other/chat/completions" {
		t.Fatalf("wrong paths %v", paths)
	}
	for i, row := range summary.Results {
		if row.EndpointID != ch.ConnectionConfig.Endpoints[i].ID || strings.Contains(row.ResponseBody, "private-value") {
			t.Fatalf("bad evidence %+v", row)
		}
	}
	ch.SkipModelTest = true
	if _, err := testConfiguredChannel(context.Background(), ch); err == nil {
		t.Fatal("skip model test ignored")
	}
}
func TestConnectionEmbeddingProbeAndNoCrossEndpointCapabilityApply(t *testing.T) {
	xurl.SetSSRFAllowPrivateForTest(true)
	defer xurl.SetSSRFAllowPrivateForTest(false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"m","usage":{"prompt_tokens":1,"total_tokens":1}}`)
	}))
	defer srv.Close()
	ch := configuredTestChannel(srv.URL)
	ch.ConnectionConfig.Endpoints[0].Protocol = "embeddings"
	r, _ := buildGroupProbeRequest(m.EndpointTypeEmbeddings, "m")
	out := sendProbeRequest(context.Background(), &ch, "test-secret", probeKeyScope{Index: 0}, outbound.OutboundTypeOpenAIEmbedding, r)
	if out.Verdict != m.ProbeVerdictPass {
		t.Fatalf("embedding rejected %+v", out)
	}
	run := &m.ChannelProbeRun{Results: []m.ChannelProbeResult{{EndpointID: "chat-one", Kind: m.ProbeKindCapability, Item: m.ProbeItemToolCalling, Verdict: m.ProbeVerdictPass}}}
	verdicts := CapabilityVerdicts(run)
	if len(verdicts) != 1 || verdicts[0].EndpointID != "chat-one" {
		t.Fatalf("endpoint capability evidence lost its scope: %+v", verdicts)
	}
	applied, err := ApplyChannelProbeRun(context.Background(), &ch, run)
	if err != nil || applied == nil || len(applied.AddedProtocols) != 0 {
		t.Fatalf("configured endpoint probe rewrote protocol config: applied=%+v err=%v", applied, err)
	}
}
