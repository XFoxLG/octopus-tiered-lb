package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/lingyuins/octopus/internal/pkg/geminicli"
	"net/http"
	"net/url"
	"sort"
	"strings"

	tm "github.com/lingyuins/octopus/internal/transformer/model"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/transformer/outbound/anthropic"
	oa "github.com/lingyuins/octopus/internal/transformer/outbound/openai"
)

// ConnectionConfig is authoritative when present. Legacy fields are retained only
// for rollback; no request may mix the two configuration generations.
type ConnectionConfig struct {
	Version   int               `json:"version"`
	Selection string            `json:"selection"`
	Endpoints []ChannelEndpoint `json:"endpoints"`
	Catalog   ModelCatalog      `json:"catalog"`
}

const (
	ConnectionConfigVersionDirect = 1
	ConnectionConfigVersionTasks  = 2
	ConnectionConfigVersionMedia  = 3

	EndpointTransportDirect            = "direct"
	EndpointTransportCatieTasks        = "catie_tasks"
	EndpointTransportLupiImageTasks    = "lupi_image_tasks"
	EndpointTransportPipiImageTasks    = "pipi_image_tasks"
	EndpointTransportSub2APIImageTasks = "sub2api_image_tasks"
)

type ChannelEndpoint struct {
	ID               string         `json:"id"`
	Protocol         string         `json:"protocol"`
	URL              string         `json:"url"`
	URLMode          string         `json:"url_mode"`
	Auth             string         `json:"auth"`
	Compatibility    string         `json:"compatibility,omitempty"`
	ForwardMode      string         `json:"forward_mode,omitempty"`
	Transport        string         `json:"transport,omitempty"`
	TaskAPIURL       string         `json:"task_api_url,omitempty"`
	BackgroundReplay bool           `json:"background_replay,omitempty"`
	Headers          []CustomHeader `json:"headers,omitempty"`
}

// ChannelEndpointConnectivity is a credential-free HEAD observation for one
// configured endpoint. It is runtime diagnostics and is stored outside the
// persisted channel configuration.
type ChannelEndpointConnectivity struct {
	EndpointID     string `json:"endpoint_id"`
	URLFingerprint string `json:"-"`
	ObservedAt     int64  `json:"observed_at"`
	ElapsedMS      int64  `json:"elapsed_ms"`
	StatusCode     int    `json:"status_code,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
}

func EndpointURLFingerprint(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ChannelEndpointRequestObservation projects one real relay attempt's observed
// network milestones for the channel detail page.
type ChannelEndpointRequestObservation struct {
	EndpointID     string                   `json:"endpoint_id"`
	Protocol       string                   `json:"protocol,omitempty"`
	Model          string                   `json:"model,omitempty"`
	Attempt        int                      `json:"attempt"`
	StartedAt      int64                    `json:"started_at,omitempty"`
	EndedAt        int64                    `json:"ended_at,omitempty"`
	HTTPStatus     int                      `json:"http_status,omitempty"`
	Status         string                   `json:"status,omitempty"`
	TerminalSource string                   `json:"terminal_source,omitempty"`
	ErrorCode      string                   `json:"error_code,omitempty"`
	Network        *RelayNetworkDiagnostics `json:"network,omitempty"`
}

type ChannelEndpointDiagnostics struct {
	Connectivity   []ChannelEndpointConnectivity       `json:"connectivity"`
	RecentRequests []ChannelEndpointRequestObservation `json:"recent_requests"`
}

type ModelCatalog struct {
	EndpointID string `json:"endpoint_id,omitempty"`
	Format     string `json:"format"`
	URL        string `json:"url,omitempty"`
}
type ConnectionPlan struct {
	Endpoint    *ChannelEndpoint
	AdapterType outbound.OutboundType
}

func (e ChannelEndpoint) AdapterType() outbound.OutboundType {
	if e.ForwardMode == "raw" {
		return outbound.OutboundTypeRaw
	}
	if e.ForwardMode == "passthrough" {
		return outbound.OutboundTypePassthrough
	}
	if e.Protocol == "chat" && (e.Compatibility == "mimo" || e.Compatibility == "legacy_mimo") {
		return outbound.OutboundTypeMimo
	}
	switch e.Protocol {
	case "chat":
		return outbound.OutboundTypeOpenAIChat
	case "responses":
		return outbound.OutboundTypeOpenAIResponse
	case "messages":
		return outbound.OutboundTypeAnthropic
	case "gemini":
		return outbound.OutboundTypeGemini
	case "embeddings":
		return outbound.OutboundTypeOpenAIEmbedding
	case "cloudflare":
		return outbound.OutboundTypeCloudflare
	case "volcengine":
		return outbound.OutboundTypeVolcengine
	case "codex":
		return outbound.OutboundTypeCodex
	case "rerank":
		// Rerank is media-only and intentionally has no LLM adapter identity.
		return -1
	case "image_generation", "image_edit":
		// Image endpoints are media-only and do not enter the LLM adapter pipeline.
		return -1
	default:
		return -1
	}
}

func isMediaConnectionProtocol(protocol string) bool {
	switch protocol {
	case "rerank", "image_generation", "image_edit":
		return true
	default:
		return false
	}
}

func (e ChannelEndpoint) EffectiveTransport() string {
	if strings.TrimSpace(e.Transport) == "" {
		return EndpointTransportDirect
	}
	return strings.ToLower(strings.TrimSpace(e.Transport))
}

func (config *ConnectionConfig) Validate() error {
	if config == nil {
		return nil
	}
	if config.Version != ConnectionConfigVersionDirect && config.Version != ConnectionConfigVersionTasks && config.Version != ConnectionConfigVersionMedia {
		return fmt.Errorf("unsupported connection config version")
	}
	if config.Selection != "same_protocol" && config.Selection != "configured" {
		return fmt.Errorf("invalid connection selection")
	}
	if len(config.Endpoints) == 0 || len(config.Endpoints) > 32 {
		return fmt.Errorf("connection config requires 1 to 32 endpoints")
	}
	ids := map[string]bool{}
	taskEndpoints := 0
	mediaTaskEndpoints := 0
	mediaProtocols := map[string]bool{}
	hasMediaFeature := false
	for _, e := range config.Endpoints {
		if e.ID == "" || len(e.ID) > 64 || ids[e.ID] {
			return fmt.Errorf("invalid or duplicate endpoint id")
		}
		ids[e.ID] = true
		protocolOnly := e
		protocolOnly.ForwardMode = ""
		if protocolOnly.AdapterType() < 0 && !isMediaConnectionProtocol(e.Protocol) {
			return fmt.Errorf("unsupported endpoint protocol: %s", e.Protocol)
		}
		if e.Protocol == "image_generation" || e.Protocol == "image_edit" {
			hasMediaFeature = true
			if mediaProtocols[e.Protocol] {
				return fmt.Errorf("only one %s endpoint may be configured per channel", e.Protocol)
			}
			mediaProtocols[e.Protocol] = true
			if e.URLMode != "base" {
				return fmt.Errorf("image endpoints require base URL mode")
			}
			if e.ForwardMode != "" && e.ForwardMode != "convert" {
				return fmt.Errorf("image endpoints require standard forwarding")
			}
			if e.Compatibility != "" {
				return fmt.Errorf("image endpoints do not support compatibility profiles")
			}
		}
		if e.URLMode != "base" && e.URLMode != "full" {
			return fmt.Errorf("invalid endpoint URL mode")
		}
		parsedURL, err := validateConnectionURL(e.URL)
		if err != nil {
			return err
		}
		switch e.EffectiveTransport() {
		case EndpointTransportDirect:
			if strings.TrimSpace(e.TaskAPIURL) != "" {
				return fmt.Errorf("direct endpoint cannot configure task API URL")
			}
		case EndpointTransportCatieTasks:
			taskEndpoints++
			if err := validateCatieTaskEndpoint(e, parsedURL); err != nil {
				return err
			}
		case EndpointTransportLupiImageTasks:
			mediaTaskEndpoints++
			if err := validateImageTaskEndpoint(e, parsedURL, EndpointTransportLupiImageTasks); err != nil {
				return err
			}
		case EndpointTransportPipiImageTasks:
			mediaTaskEndpoints++
			if err := validateImageTaskEndpoint(e, parsedURL, EndpointTransportPipiImageTasks); err != nil {
				return err
			}
		case EndpointTransportSub2APIImageTasks:
			mediaTaskEndpoints++
			hasMediaFeature = true
			if err := validateImageTaskEndpoint(e, parsedURL, EndpointTransportSub2APIImageTasks); err != nil {
				return err
			}
		default:
			return fmt.Errorf("invalid endpoint transport: %s", e.Transport)
		}
		if e.BackgroundReplay {
			hasMediaFeature = true
			if e.Protocol != "chat" || e.EffectiveTransport() != EndpointTransportDirect ||
				(e.URLMode != "base" && e.URLMode != "full") || (e.ForwardMode != "" && e.ForwardMode != "convert") ||
				e.Compatibility != "" {
				return fmt.Errorf("background replay requires a direct standard Chat endpoint using base or full URL mode")
			}
		}
		if strings.Contains(e.URL, "{model}") && (!strings.Contains(parsedURL.Path, "{model}") || strings.Contains(parsedURL.RawQuery, "{model}") || strings.Contains(parsedURL.Host, "{model}")) {
			return fmt.Errorf("model placeholder must occur only in the URL path")
		}
		if e.Compatibility != "" && e.Compatibility != "legacy" && e.Compatibility != "mimo" && e.Compatibility != "legacy_mimo" {
			return fmt.Errorf("invalid compatibility profile")
		}
		if strings.Contains(e.Compatibility, "mimo") && e.Protocol != "chat" {
			return fmt.Errorf("MiMo compatibility requires chat protocol")
		}
		switch e.Auth {
		case "default", "bearer", "api_key", "x_api_key", "google", "none", "legacy":
		default:
			return fmt.Errorf("invalid endpoint authentication")
		}
		if e.ForwardMode != "" && e.ForwardMode != "convert" {
			if (e.ForwardMode != "passthrough" && e.ForwardMode != "raw") || (e.Protocol != "chat" && e.Protocol != "responses" && e.Protocol != "messages") || e.URLMode != "base" {
				return fmt.Errorf("unsupported passthrough configuration")
			}
		}
		if mediaTaskEndpoints > 0 && (e.Protocol == "image_generation" || e.Protocol == "image_edit") {
			hasMediaFeature = true
		}
		if strings.Contains(e.URL, "{model}") && (e.URLMode != "full" || (e.Protocol != "gemini" && e.Protocol != "cloudflare")) {
			return fmt.Errorf("model placeholder is only allowed for native full URLs")
		}
		if e.URLMode == "full" && (e.Protocol == "gemini" || e.Protocol == "cloudflare") && !strings.Contains(e.URL, "{model}") {
			return fmt.Errorf("native full URL must contain {model}")
		}
		if len(e.Headers) > 32 {
			return fmt.Errorf("too many endpoint headers")
		}
		for _, h := range e.Headers {
			if !validConnectionHeader(h) {
				return fmt.Errorf("invalid endpoint header")
			}
		}
	}
	if config.Version == ConnectionConfigVersionDirect && (taskEndpoints != 0 || mediaTaskEndpoints != 0 || hasMediaFeature) {
		return fmt.Errorf("task transport requires connection config version %d", ConnectionConfigVersionTasks)
	}
	if config.Version == ConnectionConfigVersionTasks && taskEndpoints == 0 {
		return fmt.Errorf("connection config version %d requires at least one task endpoint", ConnectionConfigVersionTasks)
	}
	if config.Version == ConnectionConfigVersionTasks && (mediaTaskEndpoints != 0 || hasMediaFeature) {
		return fmt.Errorf("image endpoints and background replay require connection config version %d", ConnectionConfigVersionMedia)
	}
	if config.Version == ConnectionConfigVersionMedia && !hasMediaFeature {
		return fmt.Errorf("connection config version %d requires an image endpoint or background replay", ConnectionConfigVersionMedia)
	}
	switch config.Catalog.Format {
	case "manual", "openai", "anthropic", "gemini", "cloudflare":
	default:
		return fmt.Errorf("invalid model catalog format")
	}
	if config.Catalog.Format != "manual" && !ids[config.Catalog.EndpointID] {
		return fmt.Errorf("model catalog endpoint does not exist")
	}
	if config.Catalog.URL != "" {
		if _, err := validateConnectionURL(config.Catalog.URL); err != nil {
			return err
		}
	}
	return nil
}

func validateImageTaskEndpoint(e ChannelEndpoint, endpointURL *url.URL, transport string) error {
	if e.Protocol != "image_generation" && e.Protocol != "image_edit" {
		return fmt.Errorf("%s transport requires an image endpoint", transport)
	}
	if e.Protocol == "image_edit" && transport == EndpointTransportLupiImageTasks {
		return fmt.Errorf("Lupi image task transport supports generation endpoints only")
	}
	if e.URLMode != "base" || (e.ForwardMode != "" && e.ForwardMode != "convert") || e.Compatibility != "" {
		return fmt.Errorf("%s transport requires a standard image endpoint in base URL mode", transport)
	}
	if e.Auth != "default" && e.Auth != "bearer" {
		return fmt.Errorf("%s transport requires Bearer authentication", transport)
	}
	if strings.TrimSpace(e.TaskAPIURL) != "" {
		return fmt.Errorf("%s transport derives task URLs from the endpoint origin", transport)
	}
	if endpointURL == nil {
		return fmt.Errorf("invalid image endpoint URL")
	}
	return nil
}

func validateCatieTaskEndpoint(e ChannelEndpoint, endpointURL *url.URL) error {
	if e.Protocol != "chat" {
		return fmt.Errorf("Catie Tasks transport requires chat protocol")
	}
	if e.ForwardMode != "" && e.ForwardMode != "convert" {
		return fmt.Errorf("Catie Tasks transport requires convert forward mode")
	}
	if e.Compatibility != "" {
		return fmt.Errorf("Catie Tasks transport requires standard Chat compatibility")
	}
	if e.Auth != "default" && e.Auth != "bearer" {
		return fmt.Errorf("Catie Tasks transport requires Bearer authentication")
	}
	taskURL, err := validateConnectionURL(e.TaskAPIURL)
	if err != nil {
		return fmt.Errorf("invalid task API URL: %w", err)
	}
	if taskURL.RawQuery != "" || taskURL.ForceQuery {
		return fmt.Errorf("task API URL must not contain a query")
	}
	if !sameConnectionOrigin(endpointURL, taskURL) {
		return fmt.Errorf("task API URL must use the endpoint origin")
	}
	return nil
}

func sameConnectionOrigin(a, b *url.URL) bool {
	if a == nil || b == nil || !strings.EqualFold(a.Scheme, b.Scheme) || !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return connectionURLPort(a) == connectionURLPort(b)
}

func connectionURLPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

func validConnectionHeader(h CustomHeader) bool {
	if h.HeaderKey == "" || len(h.HeaderKey) > 128 || len(h.HeaderValue) > 8192 || strings.ContainsAny(h.HeaderValue, "\r\n") {
		return false
	}
	for _, c := range h.HeaderKey {
		if !strings.ContainsRune("!#$%&'*+-.^_`|~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ", c) {
			return false
		}
	}
	return !strings.EqualFold(h.HeaderKey, "Host") && !strings.EqualFold(h.HeaderKey, "Content-Length")
}
func validateConnectionURL(raw string) (*url.URL, error) {
	if len(raw) > 4096 {
		return nil, fmt.Errorf("endpoint URL too long")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("endpoint requires an HTTP(S) URL without credentials or fragment")
	}
	return u, nil
}

func ProtocolForRequest(r *tm.InternalLLMRequest) string {
	if r == nil {
		return ""
	}
	if r.IsEmbeddingRequest() {
		return "embeddings"
	}
	switch r.RawAPIFormat {
	case tm.APIFormatOpenAIResponse:
		return "responses"
	case tm.APIFormatAnthropicMessage:
		return "messages"
	case tm.APIFormatGeminiContents:
		return "gemini"
	case tm.APIFormatOpenAIChatCompletion:
		return "chat"
	}
	return ""
}
func (c *Channel) ResolveConnectionPlans(r *tm.InternalLLMRequest, groupFormat string) []ConnectionPlan {
	if c.ConnectionConfig == nil {
		types := outbound.ResolveAttemptTypesForChannelDeclared(c.Type, r, groupFormat, c.OutboundFormatOverride, c.UpstreamProtocols)
		plans := make([]ConnectionPlan, 0, len(types))
		for _, t := range types {
			plans = append(plans, ConnectionPlan{AdapterType: t})
		}
		return plans
	}
	if c.ConnectionConfig.Validate() != nil {
		return nil
	}
	plans := []ConnectionPlan{}
	for i := range c.ConnectionConfig.Endpoints {
		e := &c.ConnectionConfig.Endpoints[i]
		if isMediaConnectionProtocol(e.Protocol) {
			continue
		}
		if c.SelectedEndpointID != "" && e.ID != c.SelectedEndpointID {
			continue
		}
		if r != nil && r.IsEmbeddingRequest() != (e.Protocol == "embeddings") {
			continue
		}
		if (e.ForwardMode == "raw" || e.ForwardMode == "passthrough") && (!outbound.IsLLMRequestFormat(r) || ProtocolForRequest(r) != e.Protocol) {
			continue
		}
		plans = append(plans, ConnectionPlan{Endpoint: e, AdapterType: e.AdapterType()})
	}
	if c.ConnectionConfig.Selection == "same_protocol" {
		p := ProtocolForRequest(r)
		sort.SliceStable(plans, func(i, j int) bool { return plans[i].Endpoint.Protocol == p && plans[j].Endpoint.Protocol != p })
	}
	return plans
}

// ResolveRerankConnectionPlan resolves only an explicitly declared rerank
// endpoint. It never falls back to chat/embedding endpoints or legacy URLs.
func (c *Channel) ResolveRerankConnectionPlan() *ConnectionPlan {
	if c == nil || c.ConnectionConfig == nil || c.ConnectionConfig.Validate() != nil {
		return nil
	}
	for i := range c.ConnectionConfig.Endpoints {
		e := &c.ConnectionConfig.Endpoints[i]
		if e.Protocol != "rerank" {
			continue
		}
		if c.SelectedEndpointID != "" && e.ID != c.SelectedEndpointID {
			continue
		}
		return &ConnectionPlan{Endpoint: e, AdapterType: -1}
	}
	return nil
}

// ResolveMediaConnectionPlan resolves an explicitly configured media endpoint.
// It does not fall back to a legacy channel URL or to an unrelated protocol.
func (c *Channel) ResolveMediaConnectionPlan(protocol string) *ConnectionPlan {
	if c == nil || c.ConnectionConfig == nil || c.ConnectionConfig.Validate() != nil {
		return nil
	}
	if protocol != "image_generation" && protocol != "image_edit" {
		return nil
	}
	for i := range c.ConnectionConfig.Endpoints {
		e := &c.ConnectionConfig.Endpoints[i]
		if e.Protocol != protocol {
			continue
		}
		if c.SelectedEndpointID != "" && e.ID != c.SelectedEndpointID {
			continue
		}
		return &ConnectionPlan{Endpoint: e, AdapterType: -1}
	}
	return nil
}

func (c *Channel) WithConnectionPlan(p ConnectionPlan) *Channel {
	clone := *c
	clone.SelectedConnectionPlan = &p
	if p.Endpoint != nil {
		clone.SelectedEndpointID = p.Endpoint.ID
		clone.Type = p.AdapterType
	}
	return &clone
}
func (c *Channel) ConnectionPlanFor(t outbound.OutboundType) (ConnectionPlan, error) {
	if c.SelectedConnectionPlan != nil && c.SelectedConnectionPlan.AdapterType == t {
		return *c.SelectedConnectionPlan, nil
	}
	if c.ConnectionConfig == nil {
		return ConnectionPlan{AdapterType: t}, nil
	}
	for i := range c.ConnectionConfig.Endpoints {
		e := &c.ConnectionConfig.Endpoints[i]
		if e.AdapterType() == t && (c.SelectedEndpointID == "" || e.ID == c.SelectedEndpointID) {
			return ConnectionPlan{Endpoint: e, AdapterType: t}, nil
		}
	}
	return ConnectionPlan{}, fmt.Errorf("no configured endpoint for adapter %s", t)
}

// BuildURL joins paths through url.URL, preserving query strings. A full URL is
// never trimmed or given a guessed API prefix.
func (e ChannelEndpoint) BuildURL(modelName string, stream bool) (string, error) {
	u, err := validateConnectionURL(e.URL)
	if err != nil {
		return "", err
	}
	if e.EffectiveTransport() == EndpointTransportSub2APIImageTasks {
		if err := validateImageTaskEndpoint(e, u, EndpointTransportSub2APIImageTasks); err != nil {
			return "", err
		}
	}
	if (e.Protocol == "gemini" || e.Protocol == "cloudflare") && (strings.ContainsAny(modelName, "?#\\") || strings.Contains(modelName, "..")) {
		return "", fmt.Errorf("invalid model path")
	}
	if e.Protocol == "cloudflare" && e.Compatibility == "legacy" {
		modelName = "@cf/" + strings.TrimPrefix(strings.TrimSpace(modelName), "@cf/")
	} else if e.Protocol == "cloudflare" && !strings.HasPrefix(modelName, "@") {
		modelName = "@cf/" + modelName
	}
	if e.URLMode == "full" {
		if strings.Contains(u.Path, "{model}") {
			escaped := strings.ReplaceAll(u.EscapedPath(), "%7Bmodel%7D", escapeConnectionModel(strings.TrimPrefix(modelName, "models/")))
			u.Path, _ = url.PathUnescape(escaped)
			u.RawPath = escaped
		}
	}
	if e.URLMode == "base" {
		root := strings.TrimRight(u.EscapedPath(), "/")
		if root == "" {
			if e.Protocol == "gemini" {
				root = "/v1beta"
			} else if e.Protocol != "cloudflare" {
				root = "/v1"
			}
		}
		switch e.Protocol {
		case "chat":
			u.Path = root + "/chat/completions"
		case "responses", "volcengine", "codex":
			u.Path = root + "/responses"
		case "rerank":
			u.Path = root + "/rerank"
		case "image_generation":
			u.Path = root + "/images/generations"
			if e.EffectiveTransport() == EndpointTransportSub2APIImageTasks {
				u.Path += "/async"
			}
		case "image_edit":
			u.Path = root + "/images/edits"
			if e.EffectiveTransport() == EndpointTransportSub2APIImageTasks {
				u.Path += "/async"
			}
		case "messages":
			u.Path = root + "/messages"
		case "embeddings":
			u.Path = root + "/embeddings"
		case "gemini":
			u.Path = root + "/models/" + escapeConnectionModel(strings.TrimPrefix(modelName, "models/")) + ":generateContent"
		case "cloudflare":
			u.Path = root + "/ai/run/" + escapeConnectionModel(modelName)
		}
		u.RawPath = u.Path
		u.Path, _ = url.PathUnescape(u.RawPath)
	}
	if e.Protocol == "gemini" && stream {
		escaped := strings.TrimSuffix(u.EscapedPath(), ":generateContent")
		if !strings.HasSuffix(escaped, ":streamGenerateContent") {
			escaped += ":streamGenerateContent"
		}
		u.Path, _ = url.PathUnescape(escaped)
		u.RawPath = escaped
		q := u.Query()
		q.Set("alt", "sse")
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func escapeConnectionModel(name string) string {
	parts := strings.Split(name, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}
func (p ConnectionPlan) Adapter() tm.Outbound {
	if p.Endpoint != nil && p.Endpoint.Protocol == "chat" && p.Endpoint.Compatibility == "" && (p.Endpoint.ForwardMode == "" || p.Endpoint.ForwardMode == "convert") {
		return &oa.ChatOutbound{PreserveRequest: true}
	}
	return outbound.Get(p.AdapterType)
}
func (c *Channel) BuildConnectionRequest(ctx context.Context, p ConnectionPlan, adapter tm.Outbound, r *tm.InternalLLMRequest, key string) (*http.Request, error) {
	if p.Endpoint != nil && p.Endpoint.EffectiveTransport() == EndpointTransportCatieTasks {
		endpointURL, err := validateConnectionURL(p.Endpoint.URL)
		if err != nil {
			return nil, err
		}
		if err := validateCatieTaskEndpoint(*p.Endpoint, endpointURL); err != nil {
			return nil, err
		}
	}
	if p.Endpoint != nil && p.Endpoint.Protocol == "gemini" {
		if _, special := geminicli.ParseCodeAssistCredential(key); special {
			return nil, fmt.Errorf("Gemini CLI credentials require the legacy channel connection")
		}
	}
	var base string
	if p.Endpoint != nil {
		base = p.Endpoint.URL
	} else {
		base = c.GetNormalizedBaseUrlForProtocol(outbound.EndpointProtocolForAdapter(p.AdapterType))
	}
	ctx = anthropic.WithAutomaticCaching(ctx, c.AnthropicAutoCachingEnabled && anthropicAutoCachingEnabled())
	req, err := adapter.TransformRequest(ctx, r, base, key)
	if err != nil {
		return nil, err
	}
	if p.Endpoint != nil && p.Endpoint.ForwardMode != "raw" {
		if p.Endpoint.EffectiveTransport() == EndpointTransportCatieTasks {
			req.URL, err = url.Parse(p.Endpoint.TaskAPIURL)
			if err != nil {
				return nil, err
			}
		} else {
			target, err := p.Endpoint.BuildURL(r.Model, r.Stream != nil && *r.Stream)
			if err != nil {
				return nil, err
			}
			legacyQueryKey := req.URL.Query().Get("key")
			req.URL, err = url.Parse(target)
			if err != nil {
				return nil, err
			}
			if p.Endpoint.Protocol == "gemini" && p.Endpoint.Auth == "legacy" && legacyQueryKey != "" {
				q := req.URL.Query()
				q.Set("key", legacyQueryKey)
				req.URL.RawQuery = q.Encode()
			}
		}
	}
	c.ApplyConnectionHeaders(req, p, key)
	if p.Endpoint != nil {
		req = req.WithContext(WithEndpointID(req.Context(), p.Endpoint.ID))
	}
	return req, nil
}

// Called after inherited headers, too, so endpoint credentials cannot be silently
// replaced by a different channel-level auth header.
func (c *Channel) ApplyConnectionHeaders(req *http.Request, p ConnectionPlan, key string) {
	for _, h := range c.CustomHeader {
		if h.HeaderKey != "" {
			req.Header.Set(h.HeaderKey, h.HeaderValue)
		}
	}
	if p.Endpoint == nil {
		return
	}
	e := p.Endpoint
	auth := e.Auth
	if auth == "default" {
		switch e.Protocol {
		case "messages":
			auth = "x_api_key"
		case "gemini":
			auth = "google"
		default:
			auth = "bearer"
		}
	}
	if auth != "legacy" {
		for _, h := range []string{"Authorization", "api-key", "x-api-key", "x-goog-api-key"} {
			req.Header.Del(h)
		}
		if key != "" {
			switch auth {
			case "bearer":
				req.Header.Set("Authorization", "Bearer "+key)
			case "api_key":
				req.Header.Set("api-key", key)
			case "x_api_key":
				req.Header.Set("x-api-key", key)
			case "google":
				req.Header.Set("x-goog-api-key", key)
			}
		}
	}
	for _, h := range e.Headers {
		req.Header.Set(h.HeaderKey, h.HeaderValue)
	}
}

type endpointContextKey struct{}

func WithEndpointID(ctx context.Context, endpointID string) context.Context {
	if endpointID == "" {
		return ctx
	}
	return context.WithValue(ctx, endpointContextKey{}, endpointID)
}

// Validation follows declared interfaces; the retired brand field is not a
// gate for a new Chat interface added to a formerly native channel.
func (c *Channel) RequestRewriteType() outbound.OutboundType {
	if c.ConnectionConfig == nil {
		return c.Type
	}
	for _, e := range c.ConnectionConfig.Endpoints {
		if e.Protocol == "chat" || e.Protocol == "responses" {
			return outbound.OutboundTypeOpenAIChat
		}
	}
	return outbound.OutboundTypeGemini
}

func EndpointIDFromRequest(req *http.Request) string {
	id, _ := req.Context().Value(endpointContextKey{}).(string)
	return id
}
