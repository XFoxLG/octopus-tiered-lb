package helper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/xurl"
)

func systemProbeLogs(t *testing.T) []appmodel.RelayLog {
	t.Helper()
	return relaylog.SnapshotCache()
}

func waitForSystemProbeLogs(t *testing.T, want int) []appmodel.RelayLog {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		logs := systemProbeLogs(t)
		if len(logs) >= want {
			return logs
		}
		if time.Now().After(deadline) {
			t.Fatalf("system probe logs = %d, want at least %d: %#v", len(logs), want, logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForSystemProbeLogsForChannel(t *testing.T, channelID, want int) []appmodel.RelayLog {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		allLogs := systemProbeLogs(t)
		channelLogs := make([]appmodel.RelayLog, 0, want)
		for _, entry := range allLogs {
			if entry.ChannelId == channelID {
				channelLogs = append(channelLogs, entry)
			}
		}
		if len(channelLogs) >= want {
			return channelLogs
		}
		if time.Now().After(deadline) {
			t.Fatalf("system probe logs for channel %d = %d, want at least %d: %#v", channelID, len(channelLogs), want, channelLogs)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSystemProbeModelSyncRecordsSuccessFailureAndRedactsSecrets(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	const successKey = "fixture-success-key"
	const failureKey = "fixture-failure-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.Header.Get("Authorization"), successKey) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{"id": "model-a"}},
			})
			return
		}
		http.Error(w, `{"error":"upstream denied"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)

	channel := appmodel.Channel{
		ID:       41,
		Name:     "sync-channel",
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
		Keys: []appmodel.ChannelKey{
			{ID: 101, Enabled: true, ChannelKey: successKey},
			{ID: 202, Enabled: true, ChannelKey: failureKey},
		},
	}
	result, err := FetchModelsPerKey(
		WithSystemProbeSource(context.Background(), SystemProbeSourceModelSync),
		channel,
	)
	if err != nil {
		t.Fatalf("FetchModelsPerKey() error = %v", err)
	}
	if len(result.Results) != 2 {
		t.Fatalf("results = %#v, want two key results", result.Results)
	}

	logs := waitForSystemProbeLogs(t, 2)
	if len(logs) != 2 {
		t.Fatalf("system probe logs = %d, want 2: %#v", len(logs), logs)
	}
	seen := map[int]appmodel.RelayLog{}
	for _, entry := range logs {
		if !entry.IsTest || entry.Diagnostics == nil || entry.Diagnostics.Probe == nil {
			t.Fatalf("missing system probe marker: %#v", entry)
		}
		probe := entry.Diagnostics.Probe
		if probe.Source != SystemProbeSourceModelSync || probe.TerminalKind != systemProbeCategoryModelsGet {
			t.Fatalf("probe source/category = %q/%q", probe.Source, probe.TerminalKind)
		}
		if probe.KeyID != 101 && probe.KeyID != 202 {
			t.Fatalf("probe key id = %d", probe.KeyID)
		}
		seen[probe.KeyID] = entry
		if entry.RequestAPIKeyName == successKey || entry.RequestAPIKeyName == failureKey ||
			strings.Contains(entry.Error, successKey) || strings.Contains(entry.Error, failureKey) {
			t.Fatalf("secret leaked in relay log: %#v", entry)
		}
	}
	if _, ok := seen[101]; !ok {
		t.Fatalf("success key log is missing: %#v", logs)
	}
	if _, ok := seen[202]; !ok {
		t.Fatalf("logs did not preserve both key identities: %#v", logs)
	}
	successProbe := seen[101].Diagnostics.Probe
	if seen[101].GenerationOutcome != appmodel.RelayLogGenerationSuccess ||
		seen[101].UpstreamOutcome != appmodel.RelayLogUpstreamSuccess ||
		successProbe.ReadState != "complete" ||
		!successProbe.TerminalObserved {
		t.Fatalf("successful JSON model fetch was recorded as incomplete: %#v", seen[101])
	}
	failureProbe := seen[202].Diagnostics.Probe
	if seen[202].GenerationOutcome != appmodel.RelayLogGenerationFailed ||
		seen[202].UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
		failureProbe.ReadState != "complete" ||
		!failureProbe.TerminalObserved {
		t.Fatalf("failed JSON model fetch lost its terminal read state: %#v", seen[202])
	}
}

func TestSystemProbeModelSyncUsesParsedErrorEnvelopeOutcome(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	const secret = "fixture-error-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":{"message":"quota exhausted","type":"insufficient_quota"}}`)
	}))
	t.Cleanup(server.Close)

	result, err := FetchModelsPerKeyShortTimeout(
		WithSystemProbeSource(context.Background(), SystemProbeSourceModelSync),
		appmodel.Channel{
			ID:       42,
			Name:     "sync-error-channel",
			Type:     outbound.OutboundTypeOpenAIChat,
			BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
			Keys:     []appmodel.ChannelKey{{ID: 102, Enabled: true, ChannelKey: secret}},
		},
	)
	if err != nil {
		t.Fatalf("FetchModelsPerKey() error = %v", err)
	}
	if len(result.Results) != 1 || result.Results[0].Passed {
		t.Fatalf("per-key result = %#v, want one failed result", result.Results)
	}

	logs := waitForSystemProbeLogs(t, 1)
	if len(logs) != 1 {
		t.Fatalf("system probe logs = %d, want exactly one: %#v", len(logs), logs)
	}
	entry := logs[0]
	if entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
		entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
		entry.Attempts[0].Status != appmodel.AttemptFailed {
		t.Fatalf("system probe outcome disagrees with model parser: %#v", entry)
	}
	if entry.RequestAPIKeyName == secret || strings.Contains(entry.Error, secret) {
		t.Fatalf("system probe log leaked the key: %#v", entry)
	}
}

func TestSystemProbeKeyHealthRecordsModelsAndFallbackSeparately(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	const secret = "fixture-health-key"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			http.Error(w, `{"error":"models unavailable"}`, http.StatusBadRequest)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"chat-1","object":"chat.completion","model":"model-a","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	channel := appmodel.Channel{
		ID:       51,
		Name:     "health-channel",
		Type:     outbound.OutboundTypeOpenAIChat,
		BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
		Keys:     []appmodel.ChannelKey{{ID: 303, Enabled: true, ChannelKey: secret}},
		Model:    "model-a",
	}
	summary, err := TestChannel(
		WithSystemProbeSource(context.Background(), SystemProbeSourceKeyHealth),
		channel,
	)
	if err != nil {
		t.Fatalf("TestChannel() error = %v", err)
	}
	if !summary.Passed {
		t.Fatalf("TestChannel() passed = false, want fallback success: %#v", summary)
	}

	logs := waitForSystemProbeLogsForChannel(t, channel.ID, 2)
	if len(logs) != 2 {
		t.Fatalf("system probe logs = %d, want GET and fallback POST: %#v", len(logs), logs)
	}
	seen := map[string]bool{}
	for _, entry := range logs {
		if !entry.IsTest || entry.Diagnostics == nil || entry.Diagnostics.Probe == nil {
			t.Fatalf("missing key health marker: %#v", entry)
		}
		probe := entry.Diagnostics.Probe
		if probe.Source != SystemProbeSourceKeyHealth || probe.KeyID != 303 {
			t.Fatalf("key health probe metadata = %#v", probe)
		}
		seen[probe.TerminalKind] = true
		if strings.Contains(entry.RequestAPIKeyName, secret) || strings.Contains(entry.Error, secret) {
			t.Fatalf("secret leaked in key health log: %#v", entry)
		}
	}
	if !seen[systemProbeCategoryModelsGet] || !seen[systemProbeCategoryModelCall] {
		t.Fatalf("GET /models and fallback categories were not distinct: %#v", logs)
	}
}

func TestSystemProbeBodyCloseAndReadOutcomes(t *testing.T) {
	setupHelperDB(t)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })
	xurl.SetSSRFAllowPrivateForTest(true)
	t.Cleanup(func() { xurl.SetSSRFAllowPrivateForTest(false) })

	assertSingleLog := func(t *testing.T) appmodel.RelayLog {
		t.Helper()
		logs := waitForSystemProbeLogs(t, 1)
		time.Sleep(30 * time.Millisecond)
		logs = systemProbeLogs(t)
		if len(logs) != 1 {
			t.Fatalf("system probe logs = %d, want exactly 1: %#v", len(logs), logs)
		}
		if logs[0].Diagnostics == nil || logs[0].Diagnostics.Probe == nil {
			t.Fatalf("missing system probe evidence: %#v", logs[0])
		}
		return logs[0]
	}

	t.Run("close before EOF fails without duplicate record", func(t *testing.T) {
		relaylog.SetCacheForTest(nil)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"data":[{"id":"model-a"}]}`)
		}))
		t.Cleanup(server.Close)

		channel := appmodel.Channel{
			ID:   61,
			Type: outbound.OutboundTypeOpenAIChat,
			BaseUrls: []appmodel.BaseUrl{{
				URL: server.URL,
			}},
			Keys: []appmodel.ChannelKey{{ID: 601, Enabled: true, ChannelKey: "fixture-close-key"}},
		}
		client := instrumentSystemProbeClient(server.Client(), channel, SystemProbeSourceModelSync)
		request, err := http.NewRequest(http.MethodGet, server.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("client.Do() error = %v", err)
		}
		if _, err := response.Body.Read(make([]byte, 1)); err != nil {
			t.Fatalf("first response body read error = %v, want partial data", err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("response body Close() error = %v", err)
		}
		_ = response.Body.Close()

		entry := assertSingleLog(t)
		probe := entry.Diagnostics.Probe
		if entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
			entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
			probe.ReadState != "closed" ||
			probe.TerminalObserved {
			t.Fatalf("early close outcome = generation %q, upstream %q, read %q, terminal %t",
				entry.GenerationOutcome, entry.UpstreamOutcome, probe.ReadState, probe.TerminalObserved)
		}
		if entry.Error != "response body closed before EOF" {
			t.Fatalf("early close error = %q, want explicit close-before-EOF error", entry.Error)
		}
	})

	t.Run("body read error fails", func(t *testing.T) {
		relaylog.SetCacheForTest(nil)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "128")
			_, _ = io.WriteString(w, `{"data":[]}`)
		}))
		t.Cleanup(server.Close)

		channel := appmodel.Channel{
			ID:       62,
			Type:     outbound.OutboundTypeOpenAIChat,
			BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
			Keys:     []appmodel.ChannelKey{{ID: 602, Enabled: true, ChannelKey: "fixture-read-error-key"}},
		}
		client := instrumentSystemProbeClient(server.Client(), channel, SystemProbeSourceModelSync)
		request, err := http.NewRequest(http.MethodGet, server.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("client.Do() error = %v", err)
		}
		_, readErr := io.ReadAll(response.Body)
		if readErr == nil {
			t.Fatal("response body read completed without the expected truncated-body error")
		}
		_ = response.Body.Close()

		entry := assertSingleLog(t)
		probe := entry.Diagnostics.Probe
		if entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
			entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
			probe.ReadState != "error" ||
			probe.TerminalObserved {
			t.Fatalf("body read error outcome = generation %q, upstream %q, read %q, terminal %t",
				entry.GenerationOutcome, entry.UpstreamOutcome, probe.ReadState, probe.TerminalObserved)
		}
		if entry.Error != "response body read error" {
			t.Fatalf("body read error text = %q, want generic read error", entry.Error)
		}
	})

	t.Run("429 key health succeeds after complete read", func(t *testing.T) {
		relaylog.SetCacheForTest(nil)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limited"}`)
		}))
		t.Cleanup(server.Close)

		channel := appmodel.Channel{
			ID:       63,
			Type:     outbound.OutboundTypeOpenAIChat,
			BaseUrls: []appmodel.BaseUrl{{URL: server.URL}},
			Keys:     []appmodel.ChannelKey{{ID: 603, Enabled: true, ChannelKey: "fixture-rate-limit-key"}},
		}
		client := instrumentSystemProbeClient(server.Client(), channel, SystemProbeSourceKeyHealth)
		request, err := http.NewRequest(http.MethodGet, server.URL+"/v1/models", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("client.Do() error = %v", err)
		}
		if _, err := io.ReadAll(response.Body); err != nil {
			t.Fatalf("response body read error = %v", err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("response body Close() error = %v", err)
		}

		entry := assertSingleLog(t)
		probe := entry.Diagnostics.Probe
		if entry.GenerationOutcome != appmodel.RelayLogGenerationSuccess ||
			entry.UpstreamOutcome != appmodel.RelayLogUpstreamSuccess ||
			probe.ReadState != "complete" ||
			!probe.TerminalObserved {
			t.Fatalf("429 key-health outcome = generation %q, upstream %q, read %q, terminal %t",
				entry.GenerationOutcome, entry.UpstreamOutcome, probe.ReadState, probe.TerminalObserved)
		}
	})

	t.Run("configured endpoint custom auth header preserves key ID", func(t *testing.T) {
		relaylog.SetCacheForTest(nil)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Fixture-Auth") != "fixture-configured-key" {
				http.Error(w, "missing fixture auth header", http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(w, `{"data":[]}`)
		}))
		t.Cleanup(server.Close)

		channel := appmodel.Channel{
			ID:                 64,
			Type:               outbound.OutboundTypeOpenAIChat,
			BaseUrls:           []appmodel.BaseUrl{{URL: server.URL}},
			Keys:               []appmodel.ChannelKey{{ID: 604, Enabled: true, ChannelKey: "fixture-configured-key"}},
			SelectedEndpointID: "selected",
			ConnectionConfig: &appmodel.ConnectionConfig{
				Version:   appmodel.ConnectionConfigVersionDirect,
				Selection: "same_protocol",
				Endpoints: []appmodel.ChannelEndpoint{
					{
						ID:       "selected",
						Protocol: "responses",
						URL:      server.URL,
						URLMode:  "base",
						Auth:     "default",
					},
					{
						ID:       "catalog",
						Protocol: "chat",
						URL:      server.URL,
						URLMode:  "base",
						Auth:     "default",
						Headers: []appmodel.CustomHeader{{
							HeaderKey:   "X-Fixture-Auth",
							HeaderValue: "fixture-configured-key",
						}},
					},
				},
				Catalog: appmodel.ModelCatalog{
					Format:     "openai",
					EndpointID: "catalog",
				},
			},
		}
		result, err := fetchModelsPerKeyWithClient(
			WithSystemProbeSource(context.Background(), SystemProbeSourceModelSync),
			server.Client(),
			channel,
		)
		if err != nil {
			t.Fatalf("fetchModelsPerKeyWithClient() error = %v", err)
		}
		if len(result.Results) != 1 || !result.Results[0].Passed {
			t.Fatalf("configured catalog fetch result = %#v, want one successful key result", result.Results)
		}

		entry := assertSingleLog(t)
		if got := entry.Diagnostics.Probe.KeyID; got != 604 {
			t.Fatalf("configured endpoint auth header mapped KeyID = %d, want 604", got)
		}
		if got := entry.Diagnostics.Probe.Protocol; got != "chat" {
			t.Fatalf("catalog probe protocol = %q, want actual catalog endpoint protocol chat", got)
		}
		if got := entry.Diagnostics.Attempts[0].Protocol; got != "chat" {
			t.Fatalf("catalog attempt protocol = %q, want actual catalog endpoint protocol chat", got)
		}
		if got := entry.Attempts[0].AdapterType; got != "chat" {
			t.Fatalf("catalog attempt adapter type = %q, want actual catalog endpoint protocol chat", got)
		}
	})
}
