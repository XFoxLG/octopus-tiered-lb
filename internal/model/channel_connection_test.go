package model

import (
	"context"
	tm "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"io"
	"net/http"
	"strings"
	"testing"
)

func connectionFixture(protocol string) ChannelEndpoint {
	return ChannelEndpoint{ID: protocol, Protocol: protocol, URL: "https://example.com", URLMode: "base", Auth: "default"}
}
func connectionRequest(format tm.APIFormat) *tm.InternalLLMRequest {
	return &tm.InternalLLMRequest{Model: "test-model", RawAPIFormat: format, Messages: []tm.Message{{Role: "developer", Content: tm.MessageContent{Content: connectionString("rules")}}, {Role: "user", Content: tm.MessageContent{Content: connectionString("test")}}}}
}

func TestConnectionURLPathAndQuery(t *testing.T) {
	for _, tc := range []struct {
		protocol, base, mode, model, want string
		stream                            bool
	}{
		{"chat", "https://x.test", "base", "a?b..c", "https://x.test/v1/chat/completions", false},
		{"responses", "https://x.test/proxy/api/v3?tenant=a", "base", "m", "https://x.test/proxy/api/v3/responses?tenant=a", false},
		{"messages", "https://x.test/anthropic/v1", "base", "m", "https://x.test/anthropic/v1/messages", false},
		{"embeddings", "https://x.test/v1", "base", "m", "https://x.test/v1/embeddings", false},
		{"chat", "https://x.test/special/run?z=2&a=1", "full", "m", "https://x.test/special/run?z=2&a=1", false},
		{"chat", "https://x.test/proxy%2Ftenant/run?sig=a%2Fb", "full", "m", "https://x.test/proxy%2Ftenant/run?sig=a%2Fb", false},
		{"chat", "https://x.test/proxy%2Ftenant", "base", "m", "https://x.test/proxy%2Ftenant/chat/completions", false},
		{"gemini", "https://x.test", "base", "models/gemini-test", "https://x.test/v1beta/models/gemini-test:streamGenerateContent?alt=sse", true},
		{"gemini", "https://x.test/custom/{model}:generateContent?tenant=a", "full", "gemini-test", "https://x.test/custom/gemini-test:generateContent?tenant=a", false},
		{"cloudflare", "https://x.test/client/v4/accounts/A", "base", "@hf/org/model", "https://x.test/client/v4/accounts/A/ai/run/@hf/org/model", false},
	} {
		t.Run(tc.protocol+tc.base, func(t *testing.T) {
			e := connectionFixture(tc.protocol)
			e.URL = tc.base
			e.URLMode = tc.mode
			got, err := e.BuildURL(tc.model, tc.stream)
			if err != nil || got != tc.want {
				t.Fatalf("URL=%q err=%v want=%q", got, err, tc.want)
			}
		})
	}
}
func TestConnectionSelectionDoesNotMixLegacyOrSameURLs(t *testing.T) {
	a, b, c := connectionFixture("chat"), connectionFixture("messages"), connectionFixture("responses")
	second := a
	second.ID = "second-chat"
	second.URL = "https://other.test/route"
	ch := Channel{Type: outbound.OutboundTypeGemini, BaseUrls: []BaseUrl{{URL: "https://wrong.test"}}, ConnectionConfig: &ConnectionConfig{Version: 1, Selection: "same_protocol", Endpoints: []ChannelEndpoint{a, b, second, c}, Catalog: ModelCatalog{Format: "manual"}}}
	plans := ch.ResolveConnectionPlans(connectionRequest(tm.APIFormatAnthropicMessage), "raw")
	if len(plans) != 4 || plans[0].Endpoint.ID != "messages" || plans[1].Endpoint.ID != "chat" || plans[2].Endpoint.ID != "second-chat" {
		t.Fatalf("wrong order: %+v", plans)
	}
	selected := ch.WithConnectionPlan(plans[2])
	p, err := selected.ConnectionPlanFor(outbound.OutboundTypeOpenAIChat)
	if err != nil || p.Endpoint.ID != "second-chat" {
		t.Fatal("lost interface identity")
	}
	if ch.Type != outbound.OutboundTypeGemini || ch.SelectedEndpointID != "" {
		t.Fatal("mutated cached channel")
	}
	if _, err := selected.ConnectionPlanFor(outbound.OutboundTypeAnthropic); err == nil {
		t.Fatal("fell back to unrelated interface")
	}
}
func TestConnectionAuthAndStandardChatPreserveRole(t *testing.T) {
	for _, protocol := range []string{"chat", "responses", "messages", "gemini", "embeddings", "cloudflare"} {
		t.Run(protocol, func(t *testing.T) {
			e := connectionFixture(protocol)
			ch := Channel{CustomHeader: []CustomHeader{{HeaderKey: "api-key", HeaderValue: "old-secret"}}}
			p := ConnectionPlan{Endpoint: &e, AdapterType: e.AdapterType()}
			r := connectionRequest(tm.APIFormatOpenAIChatCompletion)
			if protocol == "embeddings" {
				return
			} // Embeddings use their dedicated request fixture in helper tests.
			req, err := ch.BuildConnectionRequest(context.Background(), p, p.Adapter(), r, "selected-secret")
			if err != nil {
				t.Fatal(err)
			}
			if req.Header.Get("api-key") != "" {
				t.Fatal("legacy credential leaked")
			}
			auth := req.Header.Get("Authorization")
			if protocol == "gemini" {
				if req.URL.Query().Get("key") != "" || req.Header.Get("x-goog-api-key") != "selected-secret" || auth != "" {
					t.Fatal("Gemini credential duplicated")
				}
			} else if protocol == "messages" {
				if req.Header.Get("x-api-key") != "selected-secret" || auth != "" {
					t.Fatal("Messages auth mismatch")
				}
			} else if auth != "Bearer selected-secret" {
				t.Fatal("missing bearer")
			}
			if EndpointIDFromRequest(req) != e.ID {
				t.Fatal("trace identity missing")
			}
			if protocol == "chat" {
				body, _ := io.ReadAll(req.Body)
				if !strings.Contains(string(body), `"role":"developer"`) {
					t.Fatalf("standard Chat role rewritten: %s", body)
				}
			}
		})
	}
}
func TestConnectionRejectsInvalidAndCrossProtocolPassthrough(t *testing.T) {
	base := connectionFixture("chat")
	for _, mutate := range []func(*ChannelEndpoint){func(e *ChannelEndpoint) { e.Protocol = "invalid"; e.ForwardMode = "raw" }, func(e *ChannelEndpoint) { e.URL = "https://user:password@x.test" }, func(e *ChannelEndpoint) { e.Headers = []CustomHeader{{HeaderKey: "X-Test", HeaderValue: "a\r\nb"}} }, func(e *ChannelEndpoint) {
		e.Protocol = "gemini"
		e.URLMode = "full"
		e.URL = "https://x.test/{model}?x={model}"
	}} {
		e := base
		mutate(&e)
		cfg := &ConnectionConfig{Version: 1, Selection: "same_protocol", Endpoints: []ChannelEndpoint{e}, Catalog: ModelCatalog{Format: "manual"}}
		if cfg.Validate() == nil {
			t.Fatalf("accepted invalid config %+v", e)
		}
	}
	base.ForwardMode = "passthrough"
	ch := Channel{ConnectionConfig: &ConnectionConfig{Version: 1, Selection: "same_protocol", Endpoints: []ChannelEndpoint{base}, Catalog: ModelCatalog{Format: "manual"}}}
	if len(ch.ResolveConnectionPlans(connectionRequest(tm.APIFormatAnthropicMessage), "")) != 0 {
		t.Fatal("passthrough crossed declared protocol")
	}
	if len(ch.ResolveConnectionPlans(connectionRequest(tm.APIFormatOpenAIChatCompletion), "")) != 1 {
		t.Fatal("same-format passthrough missing")
	}
}

func TestConnectionCatieTasksRequiresVersionTwoAndEquivalentOrigin(t *testing.T) {
	taskEndpoint := connectionFixture("chat")
	taskEndpoint.Transport = EndpointTransportCatieTasks
	taskEndpoint.TaskAPIURL = "https://example.com/v1/openai/tasks"
	taskEndpoint.ForwardMode = "convert"
	taskEndpoint.Auth = "bearer"

	valid := &ConnectionConfig{
		Version:   ConnectionConfigVersionTasks,
		Selection: "configured",
		Endpoints: []ChannelEndpoint{taskEndpoint},
		Catalog:   ModelCatalog{Format: "manual"},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid Catie Tasks endpoint rejected: %v", err)
	}

	for name, mutate := range map[string]func(*ConnectionConfig){
		"legacy version": func(config *ConnectionConfig) {
			config.Version = ConnectionConfigVersionDirect
		},
		"cross origin": func(config *ConnectionConfig) {
			config.Endpoints[0].TaskAPIURL = "https://other.example/v1/openai/tasks"
		},
		"cross port": func(config *ConnectionConfig) {
			config.Endpoints[0].TaskAPIURL = "https://example.com:8443/v1/openai/tasks"
		},
		"query": func(config *ConnectionConfig) {
			config.Endpoints[0].TaskAPIURL = "https://example.com/v1/openai/tasks?target=other"
		},
		"raw": func(config *ConnectionConfig) {
			config.Endpoints[0].ForwardMode = "raw"
		},
		"non bearer": func(config *ConnectionConfig) {
			config.Endpoints[0].Auth = "api_key"
		},
		"responses protocol": func(config *ConnectionConfig) {
			config.Endpoints[0].Protocol = "responses"
		},
		"version two without tasks": func(config *ConnectionConfig) {
			config.Endpoints[0].Transport = EndpointTransportDirect
			config.Endpoints[0].TaskAPIURL = ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			config := *valid
			config.Endpoints = append([]ChannelEndpoint(nil), valid.Endpoints...)
			mutate(&config)
			if config.Validate() == nil {
				t.Fatalf("accepted invalid Catie Tasks config: %+v", config.Endpoints[0])
			}
		})
	}
}

func TestConnectionCatieTasksBuildsSubmissionRequestWithoutChangingBody(t *testing.T) {
	endpoint := connectionFixture("chat")
	endpoint.Transport = EndpointTransportCatieTasks
	endpoint.TaskAPIURL = "https://example.com/v1/openai/tasks"
	endpoint.Auth = "bearer"
	channel := Channel{}
	plan := ConnectionPlan{Endpoint: &endpoint, AdapterType: outbound.OutboundTypeOpenAIChat}
	request := connectionRequest(tm.APIFormatOpenAIChatCompletion)

	req, err := channel.BuildConnectionRequest(context.Background(), plan, plan.Adapter(), request, "task-secret")
	if err != nil {
		t.Fatal(err)
	}
	if req.Method != http.MethodPost || req.URL.String() != endpoint.TaskAPIURL {
		t.Fatalf("task submission request = %s %s", req.Method, req.URL)
	}
	if req.Header.Get("Authorization") != "Bearer task-secret" {
		t.Fatal("Bearer authentication was not applied")
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "task-secret") || !strings.Contains(string(body), `"messages"`) {
		t.Fatalf("task body changed or leaked credentials: %s", body)
	}
}

func TestConnectionMigrationPreservesLegacyBehavior(t *testing.T) {
	for _, kind := range []outbound.OutboundType{outbound.OutboundTypeOpenAIChat, outbound.OutboundTypeAnthropic, outbound.OutboundTypeGemini, outbound.OutboundTypeMimo, outbound.OutboundTypeCloudflare} {
		t.Run(kind.String(), func(t *testing.T) {
			ch := Channel{Type: kind, BaseUrls: []BaseUrl{{URL: "https://example.com", SuffixMode: "auto"}}, OutboundFormatOverride: "chat_only", CustomHeader: []CustomHeader{{HeaderKey: "X-Test", HeaderValue: "preserved"}}}
			preview := ch.PreviewConnectionMigration()
			if kind == outbound.OutboundTypeGemini {
				if preview.Automatic {
					t.Fatal("ambiguous Gemini model paths were silently migrated")
				}
				return
			}
			if !preview.Automatic {
				t.Fatalf("migration requires review: %s", preview.Reason)
			}
			if !ch.connectionMigrationEquivalent(preview.Config) {
				t.Fatal("not equivalent")
			}
		})
	}
	for _, ch := range []Channel{{Type: outbound.OutboundTypeOpenAIChat, BaseUrls: []BaseUrl{{URL: "https://x.test"}}}, {Type: outbound.OutboundTypeMimo, BaseUrls: []BaseUrl{{URL: "https://x.test"}}}, {Type: outbound.OutboundTypeOpenAIChat, BaseUrls: []BaseUrl{{URL: "https://x.test"}, {URL: "https://x.test"}}}} {
		if ch.PreviewConnectionMigration().Automatic {
			t.Fatal("ambiguous legacy channel auto-migrated")
		}
	}
}

func TestConnectionMigrationPrefersStandardWhenEquivalent(t *testing.T) {
	ch := Channel{Type: outbound.OutboundTypeAnthropic, BaseUrls: []BaseUrl{{URL: "https://example.com", SuffixMode: "auto"}}, OutboundFormatOverride: "chat_only", CustomHeader: []CustomHeader{{HeaderKey: "X-Test", HeaderValue: "preserved"}}}
	preview := ch.PreviewConnectionMigration()
	if !preview.Automatic {
		t.Fatalf("standard Anthropic migration requires review: %s", preview.Reason)
	}
	if len(preview.Config.Endpoints) != 1 {
		t.Fatal("missing migrated endpoint")
	}
	e := preview.Config.Endpoints[0]
	if e.Auth != "default" || e.Compatibility != "" {
		t.Fatalf("standard values not preferred: auth=%q compatibility=%q", e.Auth, e.Compatibility)
	}
	if !ch.connectionMigrationEquivalent(preview.Config) {
		t.Fatal("standard migration is not equivalent")
	}
}

func TestConnectionMigrationFallsBackToLegacyWhenStandardDiffers(t *testing.T) {
	ch := Channel{Type: outbound.OutboundTypeOpenAIChat, BaseUrls: []BaseUrl{{URL: "https://example.com", SuffixMode: "auto"}}, OutboundFormatOverride: "chat_only", CustomHeader: []CustomHeader{{HeaderKey: "api-key", HeaderValue: "preserved"}}}
	preview := ch.PreviewConnectionMigration()
	if !preview.Automatic {
		t.Fatalf("legacy-compatible migration requires review: %s", preview.Reason)
	}
	e := preview.Config.Endpoints[0]
	if e.Auth != "legacy" || e.Compatibility != "legacy" {
		t.Fatalf("legacy fallback not preserved: auth=%q compatibility=%q", e.Auth, e.Compatibility)
	}
	if !ch.connectionMigrationEquivalent(preview.Config) {
		t.Fatal("legacy fallback is not equivalent")
	}
}

func TestConnectionRerankURLModes(t *testing.T) {
	base := connectionFixture("rerank")
	base.URL = "https://x.test"
	got, err := base.BuildURL("test-model", false)
	if err != nil || got != "https://x.test/v1/rerank" {
		t.Fatalf("rerank base URL=%q err=%v", got, err)
	}

	full := base
	full.URL = "https://x.test/custom/rerank?tenant=a"
	full.URLMode = "full"
	got, err = full.BuildURL("test-model", false)
	if err != nil || got != "https://x.test/custom/rerank?tenant=a" {
		t.Fatalf("rerank full URL=%q err=%v", got, err)
	}
}

func TestRerankEndpointIsExplicitAndStaysOutOfLLMPlans(t *testing.T) {
	rerank := connectionFixture("rerank")
	rerank.URL = "https://rerank.test"
	secondRerank := rerank
	secondRerank.ID = "rerank-selected"
	chat := connectionFixture("chat")
	embeddings := connectionFixture("embeddings")
	legacyBase := []BaseUrl{{URL: "https://legacy.test"}}

	onlyLLM := Channel{ConnectionConfig: &ConnectionConfig{Version: 1, Selection: "same_protocol", Endpoints: []ChannelEndpoint{chat, embeddings}, Catalog: ModelCatalog{Format: "manual"}}}
	if onlyLLM.ResolveRerankConnectionPlan() != nil {
		t.Fatal("chat/embedding endpoints fell back to rerank")
	}

	rerankChannel := Channel{
		SelectedEndpointID: "rerank-selected",
		BaseUrls:           legacyBase,
		ConnectionConfig:   &ConnectionConfig{Version: 1, Selection: "same_protocol", Endpoints: []ChannelEndpoint{rerank, secondRerank, chat, embeddings}, Catalog: ModelCatalog{Format: "manual"}},
	}
	plan := rerankChannel.ResolveRerankConnectionPlan()
	if plan == nil || plan.Endpoint == nil || plan.Endpoint.ID != "rerank-selected" {
		t.Fatalf("selected rerank endpoint not respected: %+v", plan)
	}

	chatOnly := rerankChannel
	chatOnly.SelectedEndpointID = "chat"
	if chatOnly.ResolveRerankConnectionPlan() != nil {
		t.Fatal("selected LLM endpoint silently fell back to rerank")
	}

	ch := Channel{ConnectionConfig: &ConnectionConfig{Version: 1, Selection: "same_protocol", Endpoints: []ChannelEndpoint{rerank, chat, embeddings}, Catalog: ModelCatalog{Format: "manual"}}}
	if plans := ch.ResolveConnectionPlans(connectionRequest(tm.APIFormatOpenAIChatCompletion), ""); len(plans) != 1 || plans[0].Endpoint.ID != "chat" {
		t.Fatalf("rerank leaked into chat plans: %+v", plans)
	}
	embeddingRequest := &tm.InternalLLMRequest{Model: "test-model", EmbeddingInput: &tm.EmbeddingInput{Multiple: []string{"test"}}}
	if plans := ch.ResolveConnectionPlans(embeddingRequest, ""); len(plans) != 1 || plans[0].Endpoint.ID != "embeddings" {
		t.Fatalf("rerank leaked into embedding plans: %+v", plans)
	}
}

func TestImageEndpointsAreMediaOnlyAndRequireVersionThree(t *testing.T) {
	generation := connectionFixture("image_generation")
	edit := connectionFixture("image_edit")
	edit.ID = "edit"
	config := &ConnectionConfig{
		Version:   ConnectionConfigVersionMedia,
		Selection: "configured",
		Endpoints: []ChannelEndpoint{generation, edit},
		Catalog:   ModelCatalog{Format: "manual"},
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("valid image endpoints rejected: %v", err)
	}

	channel := Channel{ConnectionConfig: config}
	if plans := channel.ResolveConnectionPlans(connectionRequest(tm.APIFormatOpenAIChatCompletion), ""); len(plans) != 0 {
		t.Fatalf("image endpoints leaked into chat plans: %+v", plans)
	}
	if channel.ResolveMediaConnectionPlan("image_generation").Endpoint.ID != generation.ID {
		t.Fatal("generation endpoint was not resolved")
	}
	if channel.ResolveMediaConnectionPlan("image_edit").Endpoint.ID != edit.ID {
		t.Fatal("edit endpoint was not resolved")
	}
	channel.SelectedEndpointID = "edit"
	if channel.ResolveMediaConnectionPlan("image_generation") != nil {
		t.Fatal("selected edit endpoint silently fell back to generation")
	}

	legacy := *config
	legacy.Version = ConnectionConfigVersionDirect
	if legacy.Validate() == nil {
		t.Fatal("accepted image endpoints in a published v1 config")
	}
}

func TestImageTaskTransportValidationIsProtocolSpecific(t *testing.T) {
	generation := connectionFixture("image_generation")
	generation.Transport = EndpointTransportLupiImageTasks
	config := &ConnectionConfig{
		Version:   ConnectionConfigVersionMedia,
		Selection: "configured",
		Endpoints: []ChannelEndpoint{generation},
		Catalog:   ModelCatalog{Format: "manual"},
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("valid Lupi generation task endpoint rejected: %v", err)
	}

	for name, mutate := range map[string]func(*ConnectionConfig){
		"lupi edit": func(cfg *ConnectionConfig) {
			cfg.Endpoints[0].Protocol = "image_edit"
		},
		"task transport on chat": func(cfg *ConnectionConfig) {
			cfg.Endpoints[0].Protocol = "chat"
		},
		"full URL": func(cfg *ConnectionConfig) {
			cfg.Endpoints[0].URLMode = "full"
		},
		"custom task URL": func(cfg *ConnectionConfig) {
			cfg.Endpoints[0].TaskAPIURL = "https://other.example/task"
		},
	} {
		t.Run(name, func(t *testing.T) {
			invalid := *config
			invalid.Endpoints = append([]ChannelEndpoint(nil), config.Endpoints...)
			mutate(&invalid)
			if invalid.Validate() == nil {
				t.Fatal("accepted invalid image task endpoint")
			}
		})
	}
}

func TestSub2APIImageTaskTransportSupportsGenerationAndEditOnly(t *testing.T) {
	for _, protocol := range []string{"image_generation", "image_edit"} {
		endpoint := connectionFixture(protocol)
		endpoint.Transport = EndpointTransportSub2APIImageTasks
		config := &ConnectionConfig{
			Version: ConnectionConfigVersionMedia, Selection: "configured",
			Endpoints: []ChannelEndpoint{endpoint}, Catalog: ModelCatalog{Format: "manual"},
		}
		if err := config.Validate(); err != nil {
			t.Errorf("%s Sub2API endpoint rejected: %v", protocol, err)
		}
		for name, mutate := range map[string]func(*ChannelEndpoint){
			"full":         func(e *ChannelEndpoint) { e.URLMode = "full" },
			"raw":          func(e *ChannelEndpoint) { e.ForwardMode = "raw" },
			"non bearer":   func(e *ChannelEndpoint) { e.Auth = "api_key" },
			"chat":         func(e *ChannelEndpoint) { e.Protocol = "chat" },
			"custom tasks": func(e *ChannelEndpoint) { e.TaskAPIURL = "https://example.com/tasks" },
		} {
			t.Run(protocol+"/"+name, func(t *testing.T) {
				invalid := endpoint
				mutate(&invalid)
				invalidConfig := *config
				invalidConfig.Endpoints = []ChannelEndpoint{invalid}
				if invalidConfig.Validate() == nil {
					t.Fatal("invalid task endpoint accepted")
				}
			})
		}
	}

	endpoint := connectionFixture("image_generation")
	endpoint.Transport = EndpointTransportSub2APIImageTasks
	endpoint.TaskAPIURL = "https://other.example/tasks"
	config := &ConnectionConfig{
		Version: ConnectionConfigVersionMedia, Selection: "configured",
		Endpoints: []ChannelEndpoint{endpoint}, Catalog: ModelCatalog{Format: "manual"},
	}
	if err := config.Validate(); err == nil {
		t.Fatal("Sub2API image transport accepted a guessed/custom task URL")
	}
}

func TestImageCatalogSourceKeepsMediaRouting(t *testing.T) {
	for _, protocol := range []string{"image_generation", "image_edit"} {
		t.Run(protocol, func(t *testing.T) {
			endpoint := connectionFixture(protocol)
			config := &ConnectionConfig{
				Version: ConnectionConfigVersionMedia, Selection: "same_protocol",
				Endpoints: []ChannelEndpoint{endpoint}, Catalog: ModelCatalog{Format: "openai", EndpointID: endpoint.ID},
			}
			if err := config.Validate(); err != nil {
				t.Fatalf("image model catalog rejected: %v", err)
			}
			channel := Channel{ConnectionConfig: config}
			if plans := channel.ResolveConnectionPlans(connectionRequest(tm.APIFormatOpenAIChatCompletion), ""); len(plans) != 0 {
				t.Fatalf("catalog source leaked into chat generation: %+v", plans)
			}
			plan := channel.ResolveMediaConnectionPlan(protocol)
			if plan == nil || plan.Endpoint.ID != endpoint.ID {
				t.Fatal("image generation endpoint no longer resolves")
			}
			wantPath := "/v1/images/generations"
			if protocol == "image_edit" {
				wantPath = "/v1/images/edits"
			}
			got, err := plan.Endpoint.BuildURL("gpt-image-2", false)
			if err != nil || got != "https://example.com"+wantPath {
				t.Fatalf("generation URL=%q err=%v", got, err)
			}
		})
	}
}

func TestBackgroundReplayRequiresOptedInDirectStandardChat(t *testing.T) {
	chat := connectionFixture("chat")
	chat.BackgroundReplay = true
	config := &ConnectionConfig{
		Version:   ConnectionConfigVersionMedia,
		Selection: "configured",
		Endpoints: []ChannelEndpoint{chat},
		Catalog:   ModelCatalog{Format: "manual"},
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("valid background replay endpoint rejected: %v", err)
	}

	for name, mutate := range map[string]func(*ChannelEndpoint){
		"non-chat": func(e *ChannelEndpoint) { e.Protocol = "responses" },
		"raw":      func(e *ChannelEndpoint) { e.ForwardMode = "raw" },
		"mimo":     func(e *ChannelEndpoint) { e.Compatibility = "mimo" },
		"tasks": func(e *ChannelEndpoint) {
			e.Transport = EndpointTransportCatieTasks
			e.TaskAPIURL = "https://example.com/v1/openai/tasks"
			e.Auth = "bearer"
		},
	} {
		t.Run(name, func(t *testing.T) {
			invalid := *config
			invalid.Endpoints = append([]ChannelEndpoint(nil), config.Endpoints...)
			mutate(&invalid.Endpoints[0])
			if invalid.Validate() == nil {
				t.Fatal("accepted unsupported background replay configuration")
			}
		})
	}
}
