package helper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestChannelProbeValidatesModelListEnvelopeAndTrailingContent(t *testing.T) {
	tests := []struct {
		name    string
		field   string
		body    string
		wantErr bool
	}{
		{name: "OpenAI empty list", field: "data", body: `{"data":[]}`},
		{name: "Gemini empty list", field: "models", body: `{"models":[]}`},
		{name: "missing list", field: "data", body: `{}`, wantErr: true},
		{name: "null list", field: "data", body: `{"data":null}`, wantErr: true},
		{name: "non-array list", field: "data", body: `{"data":{}}`, wantErr: true},
		{name: "trailing garbage", field: "data", body: `{"data":[]} trailing`, wantErr: true},
		{name: "multiple JSON values", field: "data", body: `{"data":[]} {"data":[]}`, wantErr: true},
		{name: "error envelope", field: "data", body: `{"error":{"message":"quota exhausted"}}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			request, err := http.NewRequest(http.MethodGet, server.URL+"/models", nil)
			if err != nil {
				t.Fatal(err)
			}
			status, _, requestErr := doChannelProbeRequest(server.Client(), request, test.field)
			if status != http.StatusOK {
				t.Fatalf("status = %d, want HTTP 200", status)
			}
			if (requestErr != nil) != test.wantErr {
				t.Fatalf("doChannelProbeRequest() error = %v, wantErr=%t", requestErr, test.wantErr)
			}
		})
	}
}

func TestChannelProbePreviewRedactsRequestCredentialsAndJSONEscapes(t *testing.T) {
	const secret = `secret-with-"quote"-and-\slash-123456`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := json.Marshal(map[string]string{
			"header": r.Header.Get("X-Probe-Key"),
			"query":  r.URL.Query().Get("access_token"),
		})
		if err != nil {
			t.Errorf("marshal echoed credentials: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL+"/models?access_token="+url.QueryEscape(secret), nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Probe-Key", secret)
	_, preview, requestErr := doChannelProbeRequest(server.Client(), request, "data")
	if requestErr == nil {
		t.Fatal("doChannelProbeRequest() error = nil, want missing model list error")
	}
	encodedSecret, err := json.Marshal(secret)
	if err != nil {
		t.Fatal(err)
	}
	escapedSecret := string(encodedSecret[1 : len(encodedSecret)-1])
	if strings.Contains(preview, secret) || strings.Contains(preview, escapedSecret) {
		t.Fatalf("response preview exposes request credential: %q", preview)
	}
	if !strings.Contains(preview, "[redacted]") {
		t.Fatalf("response preview has no redaction marker: %q", preview)
	}
}

type probeErrorRoundTripper func(*http.Request) (*http.Response, error)

func (roundTrip probeErrorRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestChannelProbeTransportErrorOmitsCredentialsAndURL(t *testing.T) {
	const secret = "catalog-access-secret-123456"
	request, err := http.NewRequest(http.MethodGet, "https://catalog.example/models?api_key="+secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: probeErrorRoundTripper(func(request *http.Request) (*http.Response, error) {
		return nil, &url.Error{Op: http.MethodGet, URL: request.URL.String(), Err: context.DeadlineExceeded}
	})}
	_, _, requestErr := doChannelProbeRequest(client, request, "data")
	if requestErr == nil {
		t.Fatal("doChannelProbeRequest() error = nil, want transport failure")
	}
	if strings.Contains(requestErr.Error(), secret) || strings.Contains(requestErr.Error(), "catalog.example") {
		t.Fatalf("transport error exposes URL credentials: %q", requestErr)
	}
	if requestErr.Error() != "upstream GET request deadline exceeded" {
		t.Fatalf("transport error = %q, want sanitized deadline detail", requestErr)
	}
}