package helper

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestSanitizeHTTPClientConfigurationErrorDoesNotExposeProxyURL(t *testing.T) {
	const secret = "proxy-access-secret-123456"
	err := fmt.Errorf("invalid proxy url: %w", &url.Error{
		Op:  "parse",
		URL: "https://user:" + secret + "@proxy.example:bad",
		Err: errors.New("invalid port"),
	})
	got := sanitizeHTTPClientConfigurationError(err)
	if got == nil || got.Error() != "configure upstream HTTP client: invalid proxy URL" {
		t.Fatalf("sanitizeHTTPClientConfigurationError() = %v", got)
	}
	if strings.Contains(got.Error(), secret) || strings.Contains(got.Error(), "proxy.example") {
		t.Fatalf("sanitized configuration error exposes proxy details: %q", got)
	}
}

func TestSanitizeHTTPClientConfigurationErrorDoesNotExposeUnknownDetail(t *testing.T) {
	const secret = "proxy-access-secret-123456"
	got := sanitizeHTTPClientConfigurationError(fmt.Errorf("proxy resolver failed with %s", secret))
	if got == nil || got.Error() != "configure upstream HTTP client failed" {
		t.Fatalf("sanitizeHTTPClientConfigurationError() = %v", got)
	}
	if strings.Contains(got.Error(), secret) {
		t.Fatalf("sanitized configuration error exposes proxy credentials: %q", got)
	}
}

func TestSanitizeUpstreamRequestErrorOmitsURLCredentials(t *testing.T) {
	const secret = "catalog-access-secret-123456"
	err := &url.Error{Op: http.MethodGet, URL: "https://catalog.example/models?api_key=" + secret, Err: errors.New("connection reset")}
	got := sanitizeUpstreamRequestError(err)
	if got == nil || got.Error() != "upstream GET request failed" {
		t.Fatalf("sanitizeUpstreamRequestError() = %v", got)
	}
	if strings.Contains(got.Error(), secret) || strings.Contains(got.Error(), "catalog.example") {
		t.Fatalf("sanitized request error exposes URL credentials: %q", got)
	}
}
