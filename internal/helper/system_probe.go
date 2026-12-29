package helper

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/op/relaylog"
	"github.com/lingyuins/octopus/internal/transformer/outbound"
	"github.com/lingyuins/octopus/internal/utils/log"
)

const (
	SystemProbeSourceModelSync   = "model_sync"
	SystemProbeSourceKeyHealth   = "key_health_check"
	systemProbeCategoryModelsGet = "models_get"
	systemProbeCategoryModelCall = "model_fallback"
	systemProbeEndpointModelSync = "system_probe_model_sync"
	systemProbeEndpointKeyHealth = "system_probe_key_health_check"
	systemProbeKeyUnknown        = "[unknown]"
)

type systemProbeContextKey struct{}
type systemProbeSemanticOutcomeContextKey struct{}
type systemProbeResponseContextKey struct{}

// Keep the transport body available to parsers when Client.Timeout wraps it.
// Each HTTP request owns its response state, including paginated catalog reads.
type systemProbeResponseState struct {
	mu   sync.Mutex
	body *systemProbeBody
}

type systemProbeSemanticOutcome struct {
	mu           sync.Mutex
	completed    bool
	evidence     *appmodel.ChannelProbeEvidence
	err          error
	observations []systemProbeObservation
}

func withSystemProbeSemanticOutcome(ctx context.Context, outcome *systemProbeSemanticOutcome) context.Context {
	return context.WithValue(ctx, systemProbeSemanticOutcomeContextKey{}, outcome)
}

func systemProbeSemanticOutcomeFromContext(ctx context.Context) *systemProbeSemanticOutcome {
	if ctx == nil {
		return nil
	}
	outcome, _ := ctx.Value(systemProbeSemanticOutcomeContextKey{}).(*systemProbeSemanticOutcome)
	return outcome
}

func completeSystemProbeSemanticOutcome(outcome *systemProbeSemanticOutcome, evidence *appmodel.ChannelProbeEvidence, err error) {
	if outcome == nil {
		return
	}
	if err != nil && evidence != nil {
		if evidence.GenerationState == "" {
			evidence.GenerationState = "unknown"
		}
		if evidence.TerminalKind == "" {
			evidence.TerminalKind = "terminal_unconfirmed"
		}
	}
	outcome.mu.Lock()
	outcome.completed = true
	outcome.evidence = evidence
	outcome.err = err
	observations := append([]systemProbeObservation(nil), outcome.observations...)
	outcome.observations = nil
	outcome.mu.Unlock()

	for _, observation := range observations {
		recordSystemProbeObservation(observation)
	}
}

// WithSystemProbeSource marks requests made by a background probe task. The
// marker is opt-in so user-triggered and group probes retain their existing
// RelayLog behavior.
func WithSystemProbeSource(ctx context.Context, source string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, systemProbeContextKey{}, source)
}

func systemProbeSource(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	source, _ := ctx.Value(systemProbeContextKey{}).(string)
	switch source {
	case SystemProbeSourceModelSync, SystemProbeSourceKeyHealth:
		return source
	default:
		return ""
	}
}

type systemProbeTransport struct {
	base    http.RoundTripper
	channel appmodel.Channel
	source  string
}

type systemProbeObservation struct {
	req                  *http.Request
	channel              appmodel.Channel
	source               string
	semanticOutcome      *systemProbeSemanticOutcome
	startedAt            time.Time
	responseHeadersAt    time.Time
	statusCode           int
	transportErr         error
	responseBodyComplete bool
	responseBodyErr      error
	responseBodyClosed   bool
	responseParseErr     error
	parsePending         bool
	parseResultExpected  bool
}

type systemProbeBody struct {
	io.ReadCloser
	observation  systemProbeObservation
	mu           sync.Mutex
	inFlightRead int
	finished     bool
}

func instrumentSystemProbeClient(client *http.Client, channel appmodel.Channel, source string) *http.Client {
	if client == nil || source == "" {
		return client
	}
	clone := *client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone.Transport = &systemProbeTransport{
		base:    base,
		channel: channel,
		source:  source,
	}
	return &clone
}

func doSystemProbeRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	if systemProbeSource(req.Context()) == "" {
		return client.Do(req)
	}
	state := &systemProbeResponseState{}
	req = req.WithContext(context.WithValue(req.Context(), systemProbeResponseContextKey{}, state))
	return client.Do(req)
}

func systemProbeResponseBody(response *http.Response) *systemProbeBody {
	if response == nil {
		return nil
	}
	if response.Request != nil {
		state, _ := response.Request.Context().Value(systemProbeResponseContextKey{}).(*systemProbeResponseState)
		if state != nil {
			state.mu.Lock()
			defer state.mu.Unlock()
			return state.body
		}
	}
	body, _ := response.Body.(*systemProbeBody)
	return body
}

func (t *systemProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	startedAt := time.Now()
	response, err := t.base.RoundTrip(req)
	headersAt := time.Now()
	if err != nil {
		recordSystemProbeObservation(systemProbeObservation{
			req:               req,
			channel:           t.channel,
			source:            t.source,
			startedAt:         startedAt,
			responseHeadersAt: headersAt,
			transportErr:      err,
		})
		return response, err
	}
	if response == nil {
		recordSystemProbeObservation(systemProbeObservation{
			req:               req,
			channel:           t.channel,
			source:            t.source,
			startedAt:         startedAt,
			responseHeadersAt: headersAt,
			transportErr:      fmt.Errorf("empty upstream response"),
		})
		return nil, fmt.Errorf("empty upstream response")
	}
	body := &systemProbeBody{
		ReadCloser: response.Body,
		observation: systemProbeObservation{
			req:               req,
			channel:           t.channel,
			source:            t.source,
			semanticOutcome:   systemProbeSemanticOutcomeFromContext(req.Context()),
			startedAt:         startedAt,
			responseHeadersAt: headersAt,
			statusCode:        response.StatusCode,
		},
	}
	response.Body = body
	if state, _ := req.Context().Value(systemProbeResponseContextKey{}).(*systemProbeResponseState); state != nil {
		state.mu.Lock()
		state.body = body
		state.mu.Unlock()
	}
	return response, nil
}

func (b *systemProbeBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	b.inFlightRead++
	b.mu.Unlock()

	n, err := b.ReadCloser.Read(p)

	b.mu.Lock()
	if err == io.EOF {
		b.observation.responseBodyComplete = true
	} else if err != nil {
		b.observation.responseBodyErr = err
	}
	b.inFlightRead--
	observation, terminal := b.finishLocked()
	b.mu.Unlock()
	if terminal {
		finishSystemProbeObservation(observation)
	}
	return n, err
}

func (b *systemProbeBody) Close() error {
	err := b.ReadCloser.Close()
	b.mu.Lock()
	if !b.observation.responseBodyComplete && b.observation.responseBodyErr == nil {
		b.observation.responseBodyClosed = true
	}
	observation, terminal := b.finishLocked()
	b.mu.Unlock()
	if terminal {
		finishSystemProbeObservation(observation)
	}
	return err
}

func (b *systemProbeBody) finishLocked() (systemProbeObservation, bool) {
	if b.finished || b.inFlightRead > 0 || b.observation.parsePending {
		return systemProbeObservation{}, false
	}
	if !b.observation.responseBodyComplete &&
		b.observation.responseBodyErr == nil &&
		!b.observation.responseBodyClosed {
		return systemProbeObservation{}, false
	}
	b.finished = true
	return b.observation, true
}

func beginSystemProbeBodyParsing(response *http.Response) {
	probeBody := systemProbeResponseBody(response)
	if probeBody == nil {
		return
	}
	probeBody.mu.Lock()
	probeBody.observation.parsePending = true
	probeBody.observation.parseResultExpected = true
	probeBody.mu.Unlock()
}

func completeSystemProbeBodyParsing(response *http.Response, parseErr error) {
	probeBody := systemProbeResponseBody(response)
	if probeBody == nil {
		return
	}
	probeBody.mu.Lock()
	probeBody.observation.responseParseErr = parseErr
	probeBody.observation.parsePending = false
	observation, terminal := probeBody.finishLocked()
	probeBody.mu.Unlock()
	if terminal {
		finishSystemProbeObservation(observation)
	}
}

func markSystemProbeBodyIncomplete(response *http.Response, readErr error) {
	probeBody := systemProbeResponseBody(response)
	if probeBody == nil || readErr == nil {
		return
	}
	probeBody.mu.Lock()
	probeBody.observation.responseBodyComplete = false
	probeBody.observation.responseBodyErr = readErr
	probeBody.mu.Unlock()
}

func finishSystemProbeObservation(observation systemProbeObservation) {
	if observation.semanticOutcome == nil ||
		systemProbeRequestCategory(observation.req) != systemProbeCategoryModelCall ||
		!observation.responseBodyComplete {
		recordSystemProbeObservation(observation)
		return
	}

	outcome := observation.semanticOutcome
	outcome.mu.Lock()
	if outcome.completed {
		outcome.mu.Unlock()
		recordSystemProbeObservation(observation)
		return
	}
	outcome.observations = append(outcome.observations, observation)
	outcome.mu.Unlock()
}

func recordSystemProbeObservation(observation systemProbeObservation) {
	if observation.source == "" || observation.req == nil {
		return
	}
	key, keyIndex := systemProbeKeyForRequest(observation.channel, observation.req)
	category := systemProbeRequestCategory(observation.req)
	bodyComplete := observation.responseBodyComplete &&
		observation.transportErr == nil &&
		observation.responseBodyErr == nil &&
		!observation.responseBodyClosed
	success := systemProbeStatusPassed(observation.source, category, observation.statusCode) &&
		bodyComplete
	parseFailed := observation.parseResultExpected && observation.responseParseErr != nil
	if parseFailed {
		success = false
	}
	semanticEvidence, semanticErr := systemProbeSemanticEvidence(observation.semanticOutcome)
	semanticFailed := systemProbeStatusPassed(observation.source, category, observation.statusCode) &&
		semanticEvidence != nil &&
		(semanticErr != nil || semanticEvidence.GenerationState != "completed")
	if semanticEvidence != nil {
		success = success && !semanticFailed
	}
	headersLatency := observation.responseHeadersAt.Sub(observation.startedAt)
	if headersLatency < 0 {
		headersLatency = 0
	}
	totalLatency := time.Since(observation.startedAt)
	errorText := ""
	if observation.transportErr != nil {
		errorText = "transport error"
	} else if observation.responseBodyClosed {
		errorText = "response body closed before EOF"
	} else if observation.responseBodyErr != nil {
		errorText = "response body read error"
	} else if parseFailed {
		errorText = "response parse error"
	} else if semanticFailed {
		errorText = "model response did not complete normally"
	} else if !success && observation.statusCode > 0 {
		errorText = fmt.Sprintf("upstream HTTP %d", observation.statusCode)
	}

	keyScope := systemProbeKeyScope(key, keyIndex)
	endpointURL := systemProbeEndpointURL(observation.req.URL, key.ChannelKey)
	now := time.Now()
	stream := false
	headersLatencyMS := headersLatency.Milliseconds()
	totalLatencyMS := totalLatency.Milliseconds()
	requestBudgetMS := int64(0)
	if deadline, ok := observation.req.Context().Deadline(); ok {
		requestBudgetMS = max(0, deadline.Sub(observation.startedAt).Milliseconds())
	}

	network := &appmodel.RelayNetworkDiagnostics{
		TimingSource:      "system_probe",
		PreparationAt:     observation.startedAt.UnixMilli(),
		DispatchAt:        observation.startedAt.UnixMilli(),
		ResponseHeadersAt: 0,
	}
	if observation.statusCode > 0 {
		network.ResponseHeadersAt = observation.responseHeadersAt.UnixMilli()
	}
	if bodyComplete {
		network.TerminalAt = now.UnixMilli()
	}
	evidence := &appmodel.ChannelProbeEvidence{
		Source:            observation.source,
		Transport:         "system",
		EndpointURL:       endpointURL,
		Protocol:          systemProbeProtocol(observation.channel, observation.req),
		Model:             systemProbeModel(observation.channel, category),
		KeyScope:          keyScope,
		KeyID:             key.ID,
		RequestStream:     &stream,
		RequestStartedAt:  observation.startedAt,
		ResponseHeadersMS: &headersLatencyMS,
		TerminalObserved:  bodyComplete,
		TerminalKind:      systemProbeTerminalKind(category, observation),
		GenerationState:   systemProbeGenerationState(success),
		ReadState:         systemProbeReadState(observation),
		ParseState:        "not_applicable",
		Network:           network,
	}
	if semanticEvidence != nil {
		evidence.GenerationState = semanticEvidence.GenerationState
		evidence.TerminalObserved = semanticEvidence.TerminalObserved
		evidence.ParseState = semanticEvidence.ParseState
	}
	if bodyComplete {
		evidence.ResponseCompleteMS = &totalLatencyMS
		evidence.TerminalMS = &totalLatencyMS
	}
	if requestBudgetMS > 0 {
		evidence.RequestBudgetMS = &requestBudgetMS
	}

	attemptStatus := appmodel.AttemptFailed
	if success {
		attemptStatus = appmodel.AttemptSuccess
	}
	endpointType := systemProbeEndpoint(observation.source)
	relayLog := appmodel.RelayLog{
		Time:              observation.startedAt.Unix(),
		RequestModelName:  category,
		RequestAPIKeyID:   0,
		RequestAPIKeyName: "[system probe]",
		ClientIP:          "system",
		EndpointType:      endpointType,
		ChannelId:         observation.channel.ID,
		ChannelName:       observation.channel.Name,
		ActualModelName:   category,
		UseTime:           int(totalLatencyMS),
		HTTPStatus:        observation.statusCode,
		GenerationOutcome: systemProbeGenerationState(success),
		UpstreamOutcome:   systemProbeUpstreamState(observation.source, category, observation.statusCode, observation.transportErr, observation.responseBodyErr, observation.responseBodyClosed, semanticFailed || parseFailed),
		IsTest:            true,
		Diagnostics: &appmodel.RelayDiagnostics{
			Version: appmodel.RelayDiagnosticsVersion,
			Probe:   evidence,
			Network: network,
			Attempts: []appmodel.RelayAttemptDiagnostics{{
				Attempt:   1,
				ChannelID: observation.channel.ID,
				Protocol:  evidence.Protocol,
				Model:     category,
				KeyID:     key.ID,
				StartedAt: observation.startedAt.UnixMilli(),
				EndedAt:   now.UnixMilli(),
				Network:   network,
			}},
		},
		Attempts: []appmodel.ChannelAttempt{{
			ChannelID:        observation.channel.ID,
			ChannelKeyID:     key.ID,
			ChannelName:      observation.channel.Name,
			ModelName:        category,
			AdapterType:      evidence.Protocol,
			AttemptNum:       1,
			Status:           attemptStatus,
			HTTPStatus:       observation.statusCode,
			RequestPrepared:  true,
			SendStarted:      true,
			RequestComplete:  observation.transportErr == nil,
			ResponseReceived: observation.statusCode > 0,
			ResponseComplete: bodyComplete,
			Duration:         int(totalLatencyMS),
			Msg:              errorText,
		}},
		TotalAttempts: 1,
		Error:         errorText,
	}
	// RelayLogAdd may wait for a congested persistence queue. Save asynchronously
	// so observability storage does not consume the probe's request budget.
	go func() {
		if _, err := relaylog.RelayLogAdd(context.Background(), relayLog); err != nil {
			log.Warnf("failed to save system probe log: %v", err)
		}
	}()
}

func systemProbeRequestCategory(req *http.Request) string {
	if req != nil && req.Method == http.MethodGet && req.URL != nil && strings.HasSuffix(req.URL.Path, "/models") {
		return systemProbeCategoryModelsGet
	}
	if req != nil && req.Method == http.MethodPost {
		return systemProbeCategoryModelCall
	}
	if req == nil {
		return "unknown"
	}
	return strings.ToLower(req.Method)
}

func systemProbeStatusPassed(source, category string, statusCode int) bool {
	if source == SystemProbeSourceKeyHealth && category == systemProbeCategoryModelsGet {
		return statusCode == http.StatusOK || statusCode == http.StatusTooManyRequests
	}
	return statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices
}

func systemProbeEndpoint(source string) string {
	if source == SystemProbeSourceKeyHealth {
		return systemProbeEndpointKeyHealth
	}
	return systemProbeEndpointModelSync
}

func systemProbeGenerationState(passed bool) string {
	if passed {
		return appmodel.RelayLogGenerationSuccess
	}
	return appmodel.RelayLogGenerationFailed
}

func systemProbeUpstreamState(source, category string, statusCode int, requestErr, bodyReadErr error, bodyClosed, semanticFailed bool) string {
	if requestErr != nil || bodyReadErr != nil || bodyClosed || semanticFailed || !systemProbeStatusPassed(source, category, statusCode) {
		return appmodel.RelayLogUpstreamFailed
	}
	return appmodel.RelayLogUpstreamSuccess
}

func systemProbeSemanticEvidence(outcome *systemProbeSemanticOutcome) (*appmodel.ChannelProbeEvidence, error) {
	if outcome == nil {
		return nil, nil
	}
	outcome.mu.Lock()
	defer outcome.mu.Unlock()
	if !outcome.completed {
		return nil, nil
	}
	return outcome.evidence, outcome.err
}

func systemProbeReadState(observation systemProbeObservation) string {
	if observation.transportErr != nil {
		return "error"
	}
	if observation.responseBodyClosed {
		return "closed"
	}
	if observation.responseBodyErr != nil {
		return "error"
	}
	if observation.responseBodyComplete {
		return "complete"
	}
	if observation.statusCode > 0 {
		return "headers"
	}
	return "not_started"
}

func systemProbeTerminalKind(category string, observation systemProbeObservation) string {
	if observation.transportErr != nil {
		return "transport_error"
	}
	if observation.responseBodyClosed {
		return "response_body_closed"
	}
	if observation.responseBodyErr != nil {
		return "response_body_error"
	}
	return category
}

func systemProbeProtocol(channel appmodel.Channel, req *http.Request) string {
	if channel.ConnectionConfig != nil {
		if endpointID := appmodel.EndpointIDFromRequest(req); endpointID != "" {
			for _, endpoint := range channel.ConnectionConfig.Endpoints {
				if endpoint.ID == endpointID {
					return endpoint.Protocol
				}
			}
		}
		if channel.SelectedEndpointID != "" {
			for _, endpoint := range channel.ConnectionConfig.Endpoints {
				if endpoint.ID == channel.SelectedEndpointID {
					return endpoint.Protocol
				}
			}
		}
		for _, endpoint := range channel.ConnectionConfig.Endpoints {
			if endpoint.ID == channel.ConnectionConfig.Catalog.EndpointID {
				return endpoint.Protocol
			}
		}
	}
	switch channel.Type {
	case outbound.OutboundTypeOpenAIResponse:
		return "responses"
	case outbound.OutboundTypeAnthropic:
		return "messages"
	case outbound.OutboundTypeGemini:
		return "gemini"
	case outbound.OutboundTypeOpenAIChat:
		return "chat"
	default:
		return "unknown"
	}
}

func systemProbeModel(channel appmodel.Channel, category string) string {
	if category != systemProbeCategoryModelCall {
		return ""
	}
	return fallbackModelName(&channel)
}

func systemProbeKeyForRequest(channel appmodel.Channel, req *http.Request) (appmodel.ChannelKey, int) {
	if req == nil {
		return appmodel.ChannelKey{}, -1
	}
	tokens := make([]string, 0, 8)
	if authorization := strings.TrimSpace(req.Header.Get("Authorization")); authorization != "" {
		tokens = append(tokens,
			strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer ")),
			authorization,
		)
	}
	for _, header := range []string{"x-api-key", "api-key", "x-goog-api-key"} {
		if value := strings.TrimSpace(req.Header.Get(header)); value != "" {
			tokens = append(tokens, value)
		}
	}
	if req.URL != nil {
		if value := strings.TrimSpace(req.URL.Query().Get("key")); value != "" {
			tokens = append(tokens, value)
		}
	}
	for _, customHeader := range channel.CustomHeader {
		headerName := strings.TrimSpace(customHeader.HeaderKey)
		if headerName == "" {
			continue
		}
		if value := strings.TrimSpace(req.Header.Get(headerName)); value != "" {
			tokens = append(tokens, value, strings.TrimSpace(strings.TrimPrefix(value, "Bearer ")))
		}
	}
	for _, endpoint := range configuredProbeEndpoints(channel) {
		for _, customHeader := range endpoint.Headers {
			headerName := strings.TrimSpace(customHeader.HeaderKey)
			if headerName == "" {
				continue
			}
			if value := strings.TrimSpace(req.Header.Get(headerName)); value != "" {
				tokens = append(tokens, value, strings.TrimSpace(strings.TrimPrefix(value, "Bearer ")))
			}
		}
	}
	for _, token := range tokens {
		for index, key := range channel.Keys {
			if strings.TrimSpace(key.ChannelKey) == token {
				return key, index
			}
		}
	}
	if len(channel.Keys) == 1 {
		return channel.Keys[0], 0
	}
	return appmodel.ChannelKey{}, -1
}

func configuredProbeEndpoints(channel appmodel.Channel) []appmodel.ChannelEndpoint {
	if channel.ConnectionConfig == nil {
		return nil
	}
	return channel.ConnectionConfig.Endpoints
}

func systemProbeKeyScope(key appmodel.ChannelKey, index int) string {
	parts := make([]string, 0, 2)
	if index >= 0 {
		parts = append(parts, fmt.Sprintf("key_index:%d", index))
	}
	if key.ID > 0 {
		parts = append(parts, fmt.Sprintf("key_id:%d", key.ID))
	}
	if len(parts) == 0 {
		return systemProbeKeyUnknown
	}
	return strings.Join(parts, ",")
}

func systemProbeEndpointURL(endpoint *url.URL, key string) string {
	if endpoint == nil {
		return ""
	}
	return auditProbeEndpointURL(endpoint, key)
}
