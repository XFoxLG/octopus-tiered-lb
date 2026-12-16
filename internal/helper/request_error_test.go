package helper

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
)

func TestSanitizeUpstreamRequestErrorDoesNotExposeURLCredentials(t *testing.T) {
	const secret = "catalog-access-secret"
	requestURL, err := url.Parse("https://user:" + secret + "@catalog.example/models?api_key=" + secret)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "deadline",
			err:  &url.Error{Op: http.MethodGet, URL: requestURL.String(), Err: context.DeadlineExceeded},
			want: "upstream GET request deadline exceeded",
		},
		{
			name: "dns",
			err:  &url.Error{Op: http.MethodGet, URL: requestURL.String(), Err: &net.DNSError{Err: "no such host"}},
			want: "upstream GET request DNS lookup failed",
		},
		{
			name: "non-url transport error",
			err:  errors.New("transport rejected " + secret),
			want: "upstream request failed",
		},
		{
			name: "unknown method",
			err:  &url.Error{Op: "CUSTOM", URL: requestURL.String(), Err: errors.New("connection reset")},
			want: "upstream HTTP request failed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := sanitizeUpstreamRequestError(test.err)
			if got == nil || got.Error() != test.want {
				t.Fatalf("sanitizeUpstreamRequestError() = %v, want %q", got, test.want)
			}
			if strings.Contains(got.Error(), secret) || strings.Contains(got.Error(), "catalog.example") {
				t.Fatalf("sanitized error exposes request URL data: %q", got)
			}
		})
	}
}

func TestSanitizeHTTPClientConfigurationErrorIsGeneric(t *testing.T) {
	const proxySecret = "proxy-password-secret"
	tests := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "proxy URL parsing",
			err:  fmt.Errorf("invalid proxy url: %w", &url.Error{Op: "parse", URL: "https://user:" + proxySecret + "@proxy.example:bad", Err: errors.New("invalid port")}),
			want: "configure upstream HTTP client: invalid proxy URL",
		},
		{
			name: "empty proxy URL",
			err:  errors.New("proxy url is empty"),
			want: "configure upstream HTTP client: proxy URL is empty",
		},
		{
			name: "unsupported scheme",
			err:  errors.New("unsupported proxy scheme: socks-secret://" + proxySecret + "@proxy.example"),
			want: "configure upstream HTTP client: unsupported proxy scheme",
		},
		{
			name: "proxy resolver detail",
			err:  errors.New("proxy configuration lookup failed for " + proxySecret),
			want: "configure upstream HTTP client failed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := sanitizeHTTPClientConfigurationError(test.err)
			if got == nil || got.Error() != test.want {
				t.Fatalf("sanitizeHTTPClientConfigurationError() = %v, want %q", got, test.want)
			}
			if strings.Contains(got.Error(), proxySecret) || strings.Contains(got.Error(), "proxy.example") {
				t.Fatalf("sanitized configuration error exposes proxy details: %q", got)
			}
		})
	}
}

type requestErrorRoundTripper struct{}

func (requestErrorRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("fixture transport rejected %s", request.URL.String())
}

func TestCatalogRequestTransportErrorIsRedactedInPerKeyAndSystemProbeResults(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })

	const querySecret = "catalog-query-secret-12345"
	channel := appmodel.Channel{
		ID:   804,
		Name: "catalog-transport-error",
		Keys: []appmodel.ChannelKey{{ID: 904, Enabled: true, ChannelKey: "catalog-key-secret-12345"}},
		ConnectionConfig: &appmodel.ConnectionConfig{
			Version:   appmodel.ConnectionConfigVersionDirect,
			Selection: "same_protocol",
			Endpoints: []appmodel.ChannelEndpoint{{
				ID:       "chat-one",
				Protocol: "chat",
				URL:      "https://catalog.example/v1",
				URLMode:  "base",
				Auth:     "default",
			}},
			Catalog: appmodel.ModelCatalog{
				Format:     "openai",
				EndpointID: "chat-one",
				URL:        "https://catalog.example/v1/models?access_token=" + querySecret,
			},
		},
	}
	client := &http.Client{Transport: requestErrorRoundTripper{}}

	result, err := fetchModelsPerKeyWithClient(
		WithSystemProbeSource(context.Background(), SystemProbeSourceModelSync),
		client,
		channel,
	)
	if err != nil {
		t.Fatalf("fetchModelsPerKeyWithClient() error = %v", err)
	}
	if len(result.Results) != 1 || result.Results[0].Passed {
		t.Fatalf("per-key result = %#v, want one failed catalog result", result)
	}
	if got := result.Results[0].Message; got != "upstream GET request failed" {
		t.Fatalf("per-key transport diagnostic = %q, want generic redacted error", got)
	}
	assertContainsNoProbeCredentials(t, result.Results[0].Message, querySecret, channel.Keys[0].ChannelKey)

	logs := waitForSystemProbeLogs(t, 1)
	if len(logs) != 1 {
		t.Fatalf("system probe logs = %d, want exactly 1", len(logs))
	}
	entry := logs[0]
	if entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
		entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
		entry.Diagnostics == nil ||
		entry.Diagnostics.Probe == nil {
		t.Fatalf("transport failure was not recorded as a failed probe: %#v", entry)
	}
	assertContainsNoProbeCredentials(
		t,
		entry.Error,
		querySecret,
		channel.Keys[0].ChannelKey,
		"access_token=",
	)
	assertContainsNoProbeCredentials(
		t,
		entry.Diagnostics.Probe.EndpointURL,
		querySecret,
		channel.Keys[0].ChannelKey,
		"access_token=",
	)
}

func TestChannelHealthTransportErrorRedactsURLAndAuthorizationFromSystemProbe(t *testing.T) {
	setupHelperDB(t)
	relaylog.SetCacheForTest(nil)
	t.Cleanup(func() { relaylog.SetCacheForTest(nil) })

	const querySecret = "health-query-secret-12345"
	const keySecret = "health-key-secret-12345"
	request, err := http.NewRequest(
		http.MethodGet,
		"https://catalog.example/v1/models?api_key="+querySecret,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+keySecret)
	request.Header.Set("X-Probe-Token", "header-secret-12345")

	channel := appmodel.Channel{
		ID:   805,
		Name: "key-health-transport-error",
		Type: outbound.OutboundTypeOpenAIChat,
		Keys: []appmodel.ChannelKey{{ID: 905, Enabled: true, ChannelKey: keySecret}},
	}
	client := instrumentSystemProbeClient(
		&http.Client{Transport: requestErrorRoundTripper{}},
		channel,
		SystemProbeSourceKeyHealth,
	)
	status, preview, requestErr := doChannelProbeRequest(client, request, "data")
	if requestErr == nil || status != 0 {
		t.Fatalf("doChannelProbeRequest() = status %d, err %v, want a transport failure", status, requestErr)
	}
	if requestErr.Error() != "upstream GET request failed" || preview != "" {
		t.Fatalf("transport result = status %d preview %q error %q", status, preview, requestErr)
	}
	assertContainsNoProbeCredentials(
		t,
		requestErr.Error(),
		querySecret,
		keySecret,
		"header-secret-12345",
		"api_key=",
	)

	logs := waitForSystemProbeLogs(t, 1)
	if len(logs) != 1 {
		t.Fatalf("system probe logs = %d, want exactly 1", len(logs))
	}
	entry := logs[0]
	if entry.GenerationOutcome != appmodel.RelayLogGenerationFailed ||
		entry.UpstreamOutcome != appmodel.RelayLogUpstreamFailed ||
		entry.Diagnostics == nil ||
		entry.Diagnostics.Probe == nil {
		t.Fatalf("key-health transport failure was not recorded as failed: %#v", entry)
	}
	assertContainsNoProbeCredentials(
		t,
		entry.Error,
		querySecret,
		keySecret,
		"header-secret-12345",
		"api_key=",
	)
	assertContainsNoProbeCredentials(
		t,
		entry.Diagnostics.Probe.EndpointURL,
		querySecret,
		keySecret,
		"header-secret-12345",
		"api_key=",
	)
}

func assertContainsNoProbeCredentials(t *testing.T, value string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(value, secret) {
			t.Fatalf("probe value exposes a request credential: %q", value)
		}
	}
}
