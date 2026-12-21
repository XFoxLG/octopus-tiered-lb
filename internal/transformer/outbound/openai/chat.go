package openai

import (
	"bytes"
	"context"
	"fmt"
	"github.com/lingyuins/octopus/internal/transformer"
	"net/http"
	"net/url"
	"strings"

	"github.com/lingyuins/octopus/internal/transformer/model"
	crossThinking "github.com/lingyuins/octopus/internal/transformer/thinking"
)

type ChatOutbound struct{ PreserveRequest bool }

func (o *ChatOutbound) TransformRequest(ctx context.Context, request *model.InternalLLMRequest, baseUrl, key string) (*http.Request, error) {
	compatRequest := CloneRequestForOpenAICompat(request)
	if compatRequest == nil {
		return nil, fmt.Errorf("request is nil")
	}
	if !o.PreserveRequest {
		isMimoChannel := strings.Contains(strings.ToLower(strings.TrimSpace(baseUrl)), "xiaomimimo")
		if err := SanitizeRequestForOpenAICompat(compatRequest, baseUrl, isMimoChannel); err != nil {
			return nil, err
		}

		// Convert developer role to system role for compatibility
		for i := range compatRequest.Messages {
			if compatRequest.Messages[i].Role == "developer" {
				compatRequest.Messages[i].Role = "system"
			}
		}

		NormalizeMessagesForOpenAICompat(compatRequest.Messages)
	}

	if compatRequest.Stream != nil && *compatRequest.Stream {
		if compatRequest.StreamOptions == nil {
			compatRequest.StreamOptions = &model.StreamOptions{IncludeUsage: true}
		} else if !compatRequest.StreamOptions.IncludeUsage {
			compatRequest.StreamOptions.IncludeUsage = true
		}
	}

	// DeepSeek docs: SDK `extra_body` is a client-side bag; the HTTP body must
	// carry those keys at the top level (e.g. `thinking`). Nested `extra_body`
	// is rejected by the official API and by strict OpenAI-compat proxies.
	body, err := marshalOpenAICompatRequest(compatRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	if compatRequest.MaxTokens != nil && compatRequest.MaxCompletionTokens == nil {
		request.RecordOutboundMaxTokensField("max_tokens")
	} else if compatRequest.MaxCompletionTokens != nil && compatRequest.MaxTokens == nil {
		request.RecordOutboundMaxTokensField("max_completion_tokens")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("api-key", key)
	}

	upstreamURL, err := BuildOpenAIUpstreamURL(baseUrl, "/v1/chat/completions")
	if err != nil {
		return nil, err
	}
	parsedUrl, err := url.Parse(upstreamURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse built upstream url: %w", err)
	}
	req.URL = parsedUrl
	req.Method = http.MethodPost
	return req, nil
}

func CloneRequestForOpenAICompat(request *model.InternalLLMRequest) *model.InternalLLMRequest {
	if request == nil {
		return nil
	}

	cloned := *request
	if len(request.Messages) > 0 {
		cloned.Messages = append([]model.Message(nil), request.Messages...)
	}
	if request.StreamOptions != nil {
		streamOptions := *request.StreamOptions
		cloned.StreamOptions = &streamOptions
	}

	return &cloned
}

func SanitizeRequestForOpenAICompat(request *model.InternalLLMRequest, baseURL string, isMimoChannel bool) error {
	if request == nil {
		return nil
	}

	effort, err := normalizeOpenAICompatReasoningIntent(request.Model, request.ReasoningEffort, request.ReasoningBudget)
	if err != nil {
		return fmt.Errorf("resolve OpenAI-compatible reasoning control: %w", err)
	}
	request.ReasoningEffort = effort

	normalizeDeepSeekReasoningCompat(request, baseURL, isMimoChannel)

	// Only apply generic reasoning-effort normalization to non-provider-specific
	// reasoning-compatible targets. DeepSeek and Mimo already handle effort
	// mapping in the call above.
	if !isReasoningCompatRequest(baseURL, request, isMimoChannel) {
		// deepseek-* aliases on strict OpenAI-compat relays (FuturePPO etc.)
		// reject reasoning_effort even though the model id contains "deepseek".
		if looksLikeDeepSeekModelName(request.Model) {
			request.ReasoningEffort = ""
		} else {
			request.ReasoningEffort = crossThinking.NormalizeEffort(request.ReasoningEffort)
		}
	}

	preserveDeepSeekReasoning := shouldPreserveDeepSeekReasoning(baseURL, request, isMimoChannel)
	preserveClientReasoning := request.RawAPIFormat == model.APIFormatOpenAIChatCompletion
	if preserveDeepSeekReasoning && !preserveClientReasoning {
		attachStandaloneDeepSeekReasoningMessages(request)
	}

	for i := range request.Messages {
		sanitizeMessageForOpenAICompat(&request.Messages[i], preserveDeepSeekReasoning, preserveClientReasoning)
	}

	if !isReasoningCompatRequest(baseURL, request, isMimoChannel) {
		request.ExtraBody = nil
	}
	request.Include = nil
	return nil
}

// marshalOpenAICompatRequest serializes the OpenAI-compat chat body and flattens
// ExtraBody into top-level JSON keys. ExtraBody is an SDK-only concept.
func marshalOpenAICompatRequest(request *model.InternalLLMRequest) ([]byte, error) {
	if request == nil {
		return nil, fmt.Errorf("request is nil")
	}

	extraBody := request.ExtraBody
	request.ExtraBody = nil
	body, err := transformer.Marshal(request)
	request.ExtraBody = extraBody
	if err != nil {
		return nil, err
	}
	if len(extraBody) == 0 {
		return body, nil
	}

	var payload map[string]any
	if err := transformer.Unmarshal(body, &payload); err != nil {
		return nil, err
	}

	var extra map[string]any
	if err := transformer.Unmarshal(extraBody, &extra); err != nil {
		return nil, err
	}
	for key, value := range extra {
		payload[key] = value
	}
	delete(payload, "extra_body")

	return transformer.Marshal(payload)
}

func sanitizeMessageForOpenAICompat(msg *model.Message, preserveDeepSeekReasoning, preserveClientReasoning bool) {
	if msg == nil {
		return
	}
	// Chat clients own their historical reasoning fields, including an explicit
	// empty value. Do not merge messages or invent reasoning for later tool calls.
	// Signatures belong to their source protocol, never the Chat wire format.
	if preserveClientReasoning {
		msg.ReasoningSignature = nil
		return
	}

	reasoningContent := msg.GetReasoningContent()
	shouldKeepReasoning := shouldKeepDeepSeekReasoningContent(msg, preserveDeepSeekReasoning, reasoningContent)

	msg.ClearHelpFields()

	if shouldKeepReasoning {
		msg.ReasoningContent = &reasoningContent
	}
}

func shouldPreserveDeepSeekReasoning(baseURL string, request *model.InternalLLMRequest, isMimoChannel bool) bool {
	return isReasoningCompatRequest(baseURL, request, isMimoChannel)
}

func attachStandaloneDeepSeekReasoningMessages(request *model.InternalLLMRequest) {
	if request == nil || len(request.Messages) == 0 {
		return
	}

	mergedMessages := make([]model.Message, 0, len(request.Messages))
	pendingReasoning := ""
	lastReasoning := ""

	for _, msg := range request.Messages {
		reasoningContent := msg.GetReasoningContent()
		if isStandaloneDeepSeekReasoningMessage(msg, reasoningContent) {
			pendingReasoning += reasoningContent
			lastReasoning = pendingReasoning
			continue
		}

		if msg.Role == "assistant" && reasoningContent != "" {
			lastReasoning = reasoningContent
		}

		if msg.Role == "assistant" && len(msg.ToolCalls) > 0 && msg.GetReasoningContent() == "" {
			if pendingReasoning != "" {
				attached := pendingReasoning
				msg.ReasoningContent = &attached
				lastReasoning = attached
				pendingReasoning = ""
			} else if lastReasoning != "" {
				attached := lastReasoning
				msg.ReasoningContent = &attached
			}
		}

		mergedMessages = append(mergedMessages, msg)
		if msg.Role != "assistant" {
			pendingReasoning = ""
		}
	}

	request.Messages = mergedMessages
}

func isStandaloneDeepSeekReasoningMessage(msg model.Message, reasoningContent string) bool {
	return msg.Role == "assistant" &&
		reasoningContent != "" &&
		msg.Content.Content == nil &&
		len(msg.Content.MultipleContent) == 0 &&
		len(msg.ToolCalls) == 0 &&
		msg.ToolCallID == nil &&
		msg.Refusal == "" &&
		len(msg.Images) == 0
}

func shouldKeepDeepSeekReasoningContent(msg *model.Message, preserveDeepSeekReasoning bool, reasoningContent string) bool {
	if !preserveDeepSeekReasoning || msg == nil || reasoningContent == "" || msg.Role != "assistant" {
		return false
	}

	// DeepSeek requires reasoning_content to be passed back for assistant
	// messages that contain tool_calls when thinking mode is enabled. Assistant
	// messages without tool calls may include reasoning_content, but DeepSeek
	// ignores it in later non-tool-call turns.
	return true
}

func NormalizeMessagesForOpenAICompat(messages []model.Message) {
	for i := range messages {
		normalizeMessageForOpenAICompat(&messages[i])
	}
}

func normalizeMessageForOpenAICompat(msg *model.Message) {
	if len(msg.Content.MultipleContent) > 0 {
		if text, ok := flattenTextOnlyContent(msg.Content.MultipleContent); ok {
			msg.Content = model.MessageContent{
				Content: &text,
			}
		} else if msg.Role == "tool" && !hasImageContentPart(msg.Content.MultipleContent) {
			// v2.8.14：tool 消息里的图片必须保留（image_url 数组，与 axonhub 一致）。
			// 其余非文本部件（audio/file 等）维持原有扁平化兼容策略，避免对严格
			// OpenAI-compat 上游引入新风险。
			text := flattenTextContent(msg.Content.MultipleContent)
			msg.Content = model.MessageContent{
				Content: &text,
			}
		}
	}

	if msg.Content.Content == nil && len(msg.Content.MultipleContent) == 0 && msg.GetReasoningContent() == "" {
		empty := ""
		msg.Content.Content = &empty
	}
}

func hasImageContentPart(parts []model.MessageContentPart) bool {
	for _, part := range parts {
		if part.Type == "image_url" && part.ImageURL != nil && part.ImageURL.URL != "" {
			return true
		}
	}
	return false
}

func flattenTextOnlyContent(parts []model.MessageContentPart) (string, bool) {
	if len(parts) == 0 {
		return "", false
	}

	textParts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Type != "text" || part.Text == nil {
			return "", false
		}
		textParts = append(textParts, *part.Text)
	}

	return strings.Join(textParts, "\n"), true
}

func flattenTextContent(parts []model.MessageContentPart) string {
	if len(parts) == 0 {
		return ""
	}

	textParts := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.Type == "text" && part.Text != nil {
			textParts = append(textParts, *part.Text)
		}
	}

	return strings.Join(textParts, "\n")
}

func (o *ChatOutbound) TransformResponse(ctx context.Context, response *http.Response) (*model.InternalLLMResponse, error) {
	if response == nil {
		return nil, fmt.Errorf("response is nil")
	}

	body, err := transformer.ReadResponseBody(response)
	if err != nil {
		return nil, err
	}

	if len(body) == 0 {
		return nil, fmt.Errorf("response body is empty")
	}

	// Some compatible providers report failures inside an HTTP 200 body.
	if responseError := parseChatResponseError(body, response.StatusCode); responseError != nil {
		return nil, responseError
	}
	if response.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP error %d: %s", response.StatusCode, string(body))
	}

	var resp model.InternalLLMResponse
	if err := transformer.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	if len(resp.Choices) == 0 {
		return nil, fmt.Errorf("upstream chat response contains no choices")
	}
	normalizeOpenAICompatUsage(&resp)
	normalizeOpenAICompatFinishReasons(&resp)
	return &resp, nil
}

func (o *ChatOutbound) TransformStream(ctx context.Context, eventData []byte) (*model.InternalLLMResponse, error) {
	if bytes.HasPrefix(eventData, []byte("[DONE]")) {
		return &model.InternalLLMResponse{
			Object: "[DONE]",
		}, nil
	}

	if responseError := parseChatResponseError(eventData, 0); responseError != nil {
		return nil, responseError
	}

	var resp model.InternalLLMResponse
	if err := transformer.Unmarshal(eventData, &resp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal stream chunk: %w", err)
	}
	normalizeOpenAICompatUsage(&resp)
	normalizeOpenAICompatFinishReasons(&resp)
	return &resp, nil
}

// normalizeOpenAICompatFinishReasons records the shared Chat terminal mapping
// on internal choices before relay policy sees them. Provider-compatible
// token-limit aliases are canonicalized to Chat's "length" on the wire without
// discarding the original value in Termination.ProviderReason.
func normalizeOpenAICompatFinishReasons(resp *model.InternalLLMResponse) {
	if resp == nil {
		return
	}
	for i := range resp.Choices {
		choice := &resp.Choices[i]
		termination := choice.Termination
		if !termination.HasCause() || termination.Cause == model.TerminationCauseUnknown ||
			termination.Cause == model.TerminationCauseComplete {
			if choice.FinishReason != nil {
				termination = model.TerminationFromOpenAICompatFinishReason(choice.FinishReason)
			}
		}
		message := choice.Message
		if message == nil {
			message = choice.Delta
		}
		if choice.FinishReason != nil && message != nil && message.Refusal != "" &&
			(termination.Cause == model.TerminationCauseComplete ||
				termination.Cause == model.TerminationCauseUnspecified) {
			termination.Cause = model.TerminationCauseRefusal
		}
		if !termination.HasCause() {
			continue
		}
		if !choice.Termination.HasCause() || choice.Termination.Cause == model.TerminationCauseUnknown ||
			(choice.Termination.Cause == model.TerminationCauseComplete &&
				termination.Cause == model.TerminationCauseRefusal) {
			choice.Termination = termination
		}
		if choice.Termination.Cause == model.TerminationCauseTokenLimit && choice.FinishReason != nil &&
			!strings.EqualFold(strings.TrimSpace(*choice.FinishReason), "length") {
			canonicalLength := "length"
			choice.FinishReason = &canonicalLength
		}
	}
}

func parseChatResponseError(payload []byte, statusCode int) error {
	var envelope struct {
		Error transformer.RawMessage `json:"error"`
	}
	if err := transformer.Unmarshal(payload, &envelope); err != nil {
		return nil // The normal response decoder reports malformed JSON.
	}
	errorPayload := bytes.TrimSpace(envelope.Error)
	if len(errorPayload) == 0 || bytes.Equal(errorPayload, []byte("null")) {
		return nil
	}

	var detail model.ErrorDetail
	var fields struct {
		Message   string                 `json:"message"`
		Type      string                 `json:"type"`
		Code      transformer.RawMessage `json:"code"`
		Param     string                 `json:"param"`
		RequestID string                 `json:"request_id"`
	}
	if err := transformer.Unmarshal(errorPayload, &fields); err == nil {
		detail = model.ErrorDetail{
			Message: fields.Message, Type: fields.Type,
			Param: fields.Param, RequestID: fields.RequestID,
		}
		codePayload := bytes.TrimSpace(fields.Code)
		if len(codePayload) > 0 && !bytes.Equal(codePayload, []byte("null")) {
			// Numeric provider codes must not hide the original error message.
			if err := transformer.Unmarshal(codePayload, &detail.Code); err != nil {
				detail.Code = string(codePayload)
			}
		}
	} else if err := transformer.Unmarshal(errorPayload, &detail.Message); err != nil {
		detail.Message = string(errorPayload)
	}
	if strings.TrimSpace(detail.Message) == "" {
		detail.Message = "upstream returned an error response"
	}
	if statusCode < http.StatusBadRequest {
		statusCode = 0
	}
	return &model.ResponseError{StatusCode: statusCode, Detail: detail}
}

func normalizeOpenAICompatUsage(resp *model.InternalLLMResponse) {
	if resp == nil || resp.Usage == nil {
		return
	}

	usage := resp.Usage
	if usage.CompletionTokensDetails == nil {
		return
	}

	reasoningTokens := usage.CompletionTokensDetails.ReasoningTokens
	if reasoningTokens < 0 {
		usage.CompletionTokensDetails.ReasoningTokens = 0
		reasoningTokens = 0
	}

	if usage.CompletionTokens < reasoningTokens {
		usage.CompletionTokens = reasoningTokens
	}

	if usage.TotalTokens > 0 && usage.PromptTokens > 0 {
		minimumTotal := usage.PromptTokens + usage.CompletionTokens
		if usage.TotalTokens < minimumTotal {
			usage.TotalTokens = minimumTotal
		}
	}
}

func BuildOpenAIUpstreamURL(baseURL, endpointPath string) (string, error) {
	parsed, err := url.Parse(strings.TrimSuffix(baseURL, "/"))
	if err != nil {
		return "", fmt.Errorf("failed to parse base url: %w", err)
	}

	basePath := strings.TrimSuffix(parsed.Path, "/")
	normalizedPath := endpointPath
	if shouldPreserveVersionRoot(basePath, normalizedPath) {
		trimmed := strings.TrimPrefix(normalizedPath, "/v1")
		if trimmed == "" {
			trimmed = "/"
		}
		normalizedPath = trimmed
	}
	if strings.HasSuffix(basePath, "/v1") && strings.HasPrefix(normalizedPath, "/v1/") {
		normalizedPath = strings.TrimPrefix(normalizedPath, "/v1")
	}
	if looksLikeExplicitEndpoint(basePath, normalizedPath) {
		parsed.Path = basePath
	} else {
		parsed.Path = basePath + normalizedPath
	}

	return parsed.String(), nil
}

func shouldPreserveVersionRoot(basePath, endpointPath string) bool {
	if basePath == "" || !strings.HasPrefix(endpointPath, "/v1/") {
		return false
	}

	baseSegments := strings.Split(strings.Trim(basePath, "/"), "/")
	if len(baseSegments) == 0 {
		return false
	}

	last := strings.ToLower(strings.TrimSpace(baseSegments[len(baseSegments)-1]))
	if last == "v1" {
		return false
	}

	if len(last) >= 2 && last[0] == 'v' {
		allDigits := true
		for _, ch := range last[1:] {
			if ch < '0' || ch > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}

	return false
}

func looksLikeExplicitEndpoint(basePath, endpointPath string) bool {
	if basePath == "" {
		return false
	}

	baseSegments := strings.Split(strings.Trim(basePath, "/"), "/")
	endpointSegments := strings.Split(strings.Trim(endpointPath, "/"), "/")
	if len(baseSegments) == 0 || len(endpointSegments) == 0 {
		return false
	}

	return strings.EqualFold(baseSegments[len(baseSegments)-1], endpointSegments[len(endpointSegments)-1])
}

func cloneRequestForOpenAICompat(request *model.InternalLLMRequest) *model.InternalLLMRequest {
	return CloneRequestForOpenAICompat(request)
}

func sanitizeRequestForOpenAICompat(request *model.InternalLLMRequest, baseURL string, isMimoChannel bool) error {
	return SanitizeRequestForOpenAICompat(request, baseURL, isMimoChannel)
}

func normalizeMessagesForOpenAICompat(messages []model.Message) {
	NormalizeMessagesForOpenAICompat(messages)
}

func buildOpenAIUpstreamURL(baseURL, endpointPath string) (string, error) {
	return BuildOpenAIUpstreamURL(baseURL, endpointPath)
}
