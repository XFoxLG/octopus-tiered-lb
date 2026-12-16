package helper

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

func sanitizeUpstreamRequestError(err error) error {
	if err == nil {
		return nil
	}

	var requestErr *url.Error
	if !errors.As(err, &requestErr) {
		return fmt.Errorf("upstream request failed")
	}

	method := strings.ToUpper(strings.TrimSpace(requestErr.Op))
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodDelete:
	default:
		method = "HTTP"
	}

	reason := "failed"
	switch {
	case errors.Is(requestErr.Err, context.DeadlineExceeded):
		reason = "deadline exceeded"
	case errors.Is(requestErr.Err, context.Canceled):
		reason = "canceled"
	default:
		var timeoutErr net.Error
		var dnsErr *net.DNSError
		switch {
		case errors.As(requestErr.Err, &timeoutErr) && timeoutErr.Timeout():
			reason = "timed out"
		case errors.As(requestErr.Err, &dnsErr):
			reason = "DNS lookup failed"
		default:
			var operationErr *net.OpError
			if errors.As(requestErr.Err, &operationErr) {
				reason = "network operation failed"
			}
		}
	}

	return fmt.Errorf("upstream %s request %s", method, reason)
}

func sanitizeHTTPClientConfigurationError(err error) error {
	if err == nil {
		return nil
	}

	var parseErr *url.Error
	if errors.As(err, &parseErr) {
		return fmt.Errorf("configure upstream HTTP client: invalid proxy URL")
	}

	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "proxy url is empty"):
		return fmt.Errorf("configure upstream HTTP client: proxy URL is empty")
	case strings.Contains(message, "unsupported proxy scheme:"):
		return fmt.Errorf("configure upstream HTTP client: unsupported proxy scheme")
	case strings.Contains(message, "invalid socks proxy"),
		strings.Contains(message, "socks proxy must support cancellable dialing"):
		return fmt.Errorf("configure upstream HTTP client: invalid SOCKS proxy configuration")
	default:
		return fmt.Errorf("configure upstream HTTP client failed")
	}
}
