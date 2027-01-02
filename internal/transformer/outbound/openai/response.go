package openai

import (
	"bytes"
	"context"
	"fmt"
	"github.com/lingyuins/octopus/internal/transformer"
	"net/http"
	"net/url"
	"strings"

	"github.com/samber/lo"

	"github.com/lingyuins/octopus/internal/transformer/model"
)

// ResponseOutbound implements the Outbound interface for OpenAI Responses API.
type ResponseOutbound struct {
	// Stream state tracking
	streamID      string
	streamModel   string
	streamRefusal string
	initialized   bool
	imageItems    map[int]ResponsesItem
	imageDone     map[int]bool
	toolItems     map[int]ResponsesItem
}

func (o *ResponseOutbound) TransformRequest(ctx context.Context, request *model.InternalLLMRequest, baseUrl, key string) (*http.Request, error) {
	if request == nil {
		return nil, fmt.Errorf("request is nil")
	}
	if err := model.ValidateReasoningEffort(request.ReasoningEffort); err != nil {
		return nil, err
	}
	if _, err := normalizeOpenAICompatReasoningIntent(request.Model, request.ReasoningEffort, request.ReasoningBudget); err != nil {
		return nil, fmt.Errorf("resolve Responses reasoning control: %w", err)
	}

	// Convert to Responses API request format
	responsesReq, err := ConvertToResponsesRequest(request)
	if err != nil {
		return nil, fmt.Errorf("resolve Responses request: %w", err)
	}

	body, err := transformer.Marshal(responsesReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal responses api request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("api-key", key)
	}

	// Parse and set URL
	upstreamURL, err := BuildOpenAIUpstreamURL(baseUrl, "/v1/responses")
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

func (o *ResponseOutbound) TransformResponse(ctx context.Context, response *http.Response) (*model.InternalLLMResponse, error) {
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

	// Check for error response
	if response.StatusCode >= 400 {
		var errResp struct {
			Error model.ErrorDetail `json:"error"`
		}
		if err := transformer.Unmarshal(body, &errResp); err == nil && errResp.Error.Message != "" {
			return nil, &model.ResponseError{
				StatusCode: response.StatusCode,
				Detail:     errResp.Error,
			}
		}
		return nil, fmt.Errorf("HTTP error %d: %s", response.StatusCode, string(body))
	}

	var resp ResponsesResponse
	if err := transformer.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal responses api response: %w", err)
	}

	// Convert to internal response
	return convertToLLMResponseFromResponses(&resp), nil
}

func (o *ResponseOutbound) TransformStream(ctx context.Context, eventData []byte) (*model.InternalLLMResponse, error) {
	if len(eventData) == 0 {
		return nil, nil
	}

	// Handle [DONE] marker
	if bytes.HasPrefix(eventData, []byte("[DONE]")) {
		return &model.InternalLLMResponse{
			Object:           "[DONE]",
			SawTerminalEvent: true,
		}, nil
	}

	// Initialize state if needed
	if !o.initialized {
		o.initialized = true
	}

	// Parse the streaming event
	var streamEvent ResponsesStreamEvent
	if err := transformer.Unmarshal(eventData, &streamEvent); err != nil {
		return nil, fmt.Errorf("failed to unmarshal stream event: %w", err)
	}

	resp := &model.InternalLLMResponse{
		ID:      o.streamID,
		Model:   o.streamModel,
		Object:  "chat.completion.chunk",
		Created: 0,
	}

	switch streamEvent.Type {
	case "response.created", "response.in_progress":
		if streamEvent.Response != nil {
			o.streamID = streamEvent.Response.ID
			o.streamModel = streamEvent.Response.Model
			resp.ID = o.streamID
			resp.Model = o.streamModel
		}
		resp.Choices = []model.Choice{
			{
				Index: 0,
				Delta: &model.Message{
					Role: "assistant",
				},
			},
		}

	case "response.output_text.delta":
		resp.Choices = []model.Choice{
			{
				Index: 0,
				Delta: &model.Message{
					Role: "assistant",
					Content: model.MessageContent{
						Content: lo.ToPtr(streamEvent.Delta),
					},
				},
			},
		}

	case "response.refusal.delta":
		o.streamRefusal += streamEvent.Delta
		resp.Choices = []model.Choice{{
			Index: 0,
			Delta: &model.Message{
				Role:    "assistant",
				Refusal: streamEvent.Delta,
			},
		}}

	case "response.refusal.done":
		if o.streamRefusal == "" && streamEvent.Refusal != "" {
			o.streamRefusal = streamEvent.Refusal
			resp.Choices = []model.Choice{{
				Index: 0,
				Delta: &model.Message{
					Role:    "assistant",
					Refusal: streamEvent.Refusal,
				},
			}}
		}

	case "response.function_call_arguments.delta":
		item := o.toolItems[streamEvent.OutputIndex]
		name := ""
		if streamEvent.ItemID != nil {
			item.ID = *streamEvent.ItemID
		}
		if streamEvent.CallID != "" {
			item.CallID = streamEvent.CallID
		}
		if streamEvent.Name != "" {
			if item.Name != "" && item.Name != streamEvent.Name {
				return nil, fmt.Errorf("Responses tool name changed at output_index %d", streamEvent.OutputIndex)
			}
			if item.Name == "" {
				name = streamEvent.Name
			}
			item.Name = streamEvent.Name
		}
		item.Arguments += streamEvent.Delta
		o.rememberToolItem(streamEvent.OutputIndex, item)
		item = o.toolItems[streamEvent.OutputIndex]
		resp.Choices = []model.Choice{
			{
				Index: 0,
				Delta: &model.Message{
					Role: "assistant",
					ToolCalls: []model.ToolCall{
						{
							Index:        streamEvent.OutputIndex,
							ID:           item.CallID,
							Type:         "function",
							ResponseItem: responseToolItemMetadata(item),
							Function: model.FunctionCall{
								Name:      name,
								Arguments: streamEvent.Delta,
							},
						},
					},
				},
			},
		}

	case "response.output_item.added":
		if streamEvent.Item != nil && streamEvent.Item.Type == "function_call" {
			o.rememberToolItem(streamEvent.OutputIndex, *streamEvent.Item)
			resp.Choices = []model.Choice{
				{
					Index: 0,
					Delta: &model.Message{
						Role: "assistant",
						ToolCalls: []model.ToolCall{
							{
								Index:        streamEvent.OutputIndex,
								ID:           streamEvent.Item.CallID,
								Type:         "function",
								ResponseItem: responseToolItemMetadata(*streamEvent.Item),
								Function: model.FunctionCall{
									Name: streamEvent.Item.Name,
								},
							},
						},
					},
				},
			}
		} else if streamEvent.Item != nil && streamEvent.Item.Type == "image_generation_call" {
			if err := o.validateImageIdentity(streamEvent.OutputIndex, streamEvent.Item.ID); err != nil {
				return nil, err
			}
			item := *streamEvent.Item
			item.Status = lo.ToPtr("in_progress")
			o.rememberImageItem(streamEvent.OutputIndex, item)
			resp.Choices = []model.Choice{{Index: 0, Delta: &model.Message{
				Role: "assistant", ImageGenerationCalls: []model.GeneratedImage{responsesImageMetadata(item, streamEvent.OutputIndex)},
			}}}
		} else {
			return nil, nil
		}

	case "response.image_generation_call.partial_image":
		if streamEvent.PartialImageB64 == "" || streamEvent.PartialImageIndex == nil || *streamEvent.PartialImageIndex < 0 {
			return nil, fmt.Errorf("invalid Responses partial image: missing image data or partial_image_index")
		}
		item := o.imageItems[streamEvent.OutputIndex]
		item.Type = "image_generation_call"
		if streamEvent.ItemID != nil {
			if err := o.validateImageIdentity(streamEvent.OutputIndex, *streamEvent.ItemID); err != nil {
				return nil, err
			}
			item.ID = *streamEvent.ItemID
		}
		item.Result = &streamEvent.PartialImageB64
		item.Status = lo.ToPtr("in_progress")
		if streamEvent.OutputFormat != nil {
			item.OutputFormat = streamEvent.OutputFormat
		}
		if streamEvent.Background != nil {
			item.Background = streamEvent.Background
		}
		if streamEvent.Quality != nil {
			item.Quality = streamEvent.Quality
		}
		if streamEvent.Size != nil {
			item.Size = streamEvent.Size
		}
		o.rememberImageItem(streamEvent.OutputIndex, item)
		part := responsesImageContent(item, streamEvent.OutputIndex)
		part.GeneratedImage.PartialImageIndex = streamEvent.PartialImageIndex
		resp.Choices = []model.Choice{{Index: 0, Delta: &model.Message{
			Role: "assistant", Content: model.MessageContent{MultipleContent: []model.MessageContentPart{part}},
		}}}

	case "response.output_item.done":
		if streamEvent.Item != nil && streamEvent.Item.Type == "function_call" {
			tool, err := o.finishToolItem(streamEvent.OutputIndex, *streamEvent.Item)
			if err != nil {
				return nil, err
			}
			resp.Choices = []model.Choice{{Index: 0, Delta: &model.Message{Role: "assistant", ToolCalls: []model.ToolCall{tool}}}}
			break
		}
		if streamEvent.Item != nil && streamEvent.Item.Type == "message" {
			refusal := responsesRefusalText([]ResponsesItem{*streamEvent.Item})
			if refusal != "" && o.streamRefusal == "" {
				o.streamRefusal = refusal
				resp.Choices = []model.Choice{{Index: 0, Delta: &model.Message{
					Role: "assistant", Refusal: refusal,
				}}}
			}
			break
		}
		if streamEvent.Item == nil || streamEvent.Item.Type != "image_generation_call" {
			return nil, nil
		}
		part, ok, err := o.finishImageItem(streamEvent.OutputIndex, *streamEvent.Item)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		resp.Choices = []model.Choice{{Index: 0, Delta: &model.Message{Role: "assistant"}}}
		appendImageItemToMessage(resp.Choices[0].Delta, part)

	case "response.reasoning_summary_text.delta":
		resp.Choices = []model.Choice{
			{
				Index: 0,
				Delta: &model.Message{
					Role:             "assistant",
					ReasoningContent: lo.ToPtr(streamEvent.Delta),
				},
			},
		}

	case "response.completed":
		resp.SawTerminalEvent = true
		termination := model.TerminationMetadata{
			Cause:          model.TerminationCauseComplete,
			ProviderReason: "completed",
		}
		if streamEvent.Response != nil {
			termination = responsesTerminationForStatus(
				streamEvent.Response.Status,
				streamEvent.Response.IncompleteDetails,
				streamEvent.Response.Error,
			)
			refusal := responsesRefusalText(streamEvent.Response.Output)
			if termination.Cause == model.TerminationCauseUnknown &&
				strings.EqualFold(strings.TrimSpace(termination.ProviderReason), "incomplete") &&
				streamEvent.Response.IncompleteDetails != nil &&
				(strings.EqualFold(strings.TrimSpace(streamEvent.Response.IncompleteDetails.Reason), "completed") ||
					strings.EqualFold(strings.TrimSpace(streamEvent.Response.IncompleteDetails.Reason), "refusal")) {
				refusal = streamEvent.Response.IncompleteDetails.Reason
			}
			if refusal == "" {
				refusal = o.streamRefusal
			}
			if refusal != "" {
				termination = model.TerminationMetadata{
					Cause:          model.TerminationCauseRefusal,
					ProviderReason: "completed",
				}
				if o.streamRefusal == "" {
					resp.Choices = []model.Choice{{Index: 0, Delta: &model.Message{
						Role: "assistant", Refusal: refusal,
					}}}
					o.streamRefusal = refusal
				}
			}
			if !termination.HasCause() {
				termination = model.TerminationMetadata{
					Cause:          model.TerminationCauseComplete,
					ProviderReason: "completed",
				}
			}
			if streamEvent.Response.Usage != nil {
				resp.Usage = convertResponsesUsage(streamEvent.Response.Usage)
			}
		}
		resp.Termination = termination
		resp.Choices = []model.Choice{
			{
				Index:        0,
				FinishReason: convertResponsesFinishReason(termination.Cause),
				Termination:  termination,
			},
		}
		if err := o.appendTerminalImages(resp, streamEvent.Response); err != nil {
			return nil, err
		}
		if err := o.appendTerminalTools(resp, streamEvent.Response); err != nil {
			return nil, err
		}

	case "response.incomplete", "response.failed", "error":
		resp.SawTerminalEvent = true
		termination := terminationForResponsesStreamEvent(&streamEvent)
		if streamEvent.Response != nil && streamEvent.Response.Usage != nil {
			resp.Usage = convertResponsesUsage(streamEvent.Response.Usage)
		}
		resp.Termination = termination
		resp.Choices = []model.Choice{
			{
				Index:        0,
				FinishReason: convertResponsesFinishReason(termination.Cause),
				Termination:  termination,
			},
		}
		if err := o.appendTerminalImages(resp, streamEvent.Response); err != nil {
			return nil, err
		}
		if err := o.appendTerminalTools(resp, streamEvent.Response); err != nil {
			return nil, err
		}

	default:
		// Skip unhandled events
		return nil, nil
	}

	return resp, nil
}

// ResponsesRequest represents the OpenAI Responses API request format.
type ResponsesRequest struct {
	Model             string                `json:"model"`
	Instructions      string                `json:"instructions,omitempty"`
	Input             ResponsesInput        `json:"input"`
	Tools             []ResponsesTool       `json:"tools,omitempty"`
	ToolChoice        *ResponsesToolChoice  `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool                 `json:"parallel_tool_calls,omitempty"`
	Stream            *bool                 `json:"stream,omitempty"`
	Text              *ResponsesTextOptions `json:"text,omitempty"`
	Store             *bool                 `json:"store,omitempty"`
	ServiceTier       *string               `json:"service_tier,omitempty"`
	PromptCacheKey    *string               `json:"prompt_cache_key,omitempty"`
	User              *string               `json:"user,omitempty"`
	Metadata          map[string]string     `json:"metadata,omitempty"`
	MaxOutputTokens   *int64                `json:"max_output_tokens,omitempty"`
	Temperature       *float64              `json:"temperature,omitempty"`
	TopP              *float64              `json:"top_p,omitempty"`
	Reasoning         *ResponsesReasoning   `json:"reasoning,omitempty"`
}

type ResponsesInput struct {
	Text  *string
	Items []ResponsesItem
}

func (i ResponsesInput) MarshalJSON() ([]byte, error) {
	if i.Text != nil {
		return transformer.Marshal(i.Text)
	}
	return transformer.Marshal(i.Items)
}

func (i *ResponsesInput) UnmarshalJSON(data []byte) error {
	var text string
	if err := transformer.Unmarshal(data, &text); err == nil {
		i.Text = &text
		return nil
	}
	var items []ResponsesItem
	if err := transformer.Unmarshal(data, &items); err == nil {
		i.Items = items
		return nil
	}
	return fmt.Errorf("invalid input format")
}

type ResponsesItem struct {
	ID       string          `json:"id,omitempty"`
	Type     string          `json:"type,omitempty"`
	Role     string          `json:"role,omitempty"`
	Content  *ResponsesInput `json:"content,omitempty"`
	Refusal  string          `json:"refusal,omitempty"`
	Status   *string         `json:"status,omitempty"`
	Text     *string         `json:"text,omitempty"`
	ImageURL *string         `json:"image_url,omitempty"`
	Detail   *string         `json:"detail,omitempty"`

	// Annotations for output_text content
	Annotations []ResponsesAnnotation `json:"annotations,omitempty"`

	// Function call fields
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`

	// Function call output
	Output *ResponsesInput `json:"output,omitempty"`

	// Image generation fields
	Result        *string            `json:"result,omitempty"`
	Background    *string            `json:"background,omitempty"`
	OutputFormat  *string            `json:"output_format,omitempty"`
	Quality       *string            `json:"quality,omitempty"`
	Size          *string            `json:"size,omitempty"`
	RevisedPrompt *string            `json:"revised_prompt,omitempty"`
	Error         *model.ErrorDetail `json:"error,omitempty"`

	// Reasoning fields
	Summary []ResponsesReasoningSummary `json:"summary,omitempty"`
}

type ResponsesReasoningSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type ResponsesAnnotation struct {
	Type       string  `json:"type"`
	StartIndex *int    `json:"start_index,omitempty"`
	EndIndex   *int    `json:"end_index,omitempty"`
	URL        *string `json:"url,omitempty"`
	Title      *string `json:"title,omitempty"`
	FileID     *string `json:"file_id,omitempty"`
	Filename   *string `json:"filename,omitempty"`
}

type ResponsesTool struct {
	Type              string         `json:"type,omitempty"`
	Name              string         `json:"name,omitempty"`
	Description       string         `json:"description,omitempty"`
	Parameters        map[string]any `json:"parameters,omitempty"`
	Strict            *bool          `json:"strict,omitempty"`
	Background        string         `json:"background,omitempty"`
	InputFidelity     string         `json:"input_fidelity,omitempty"`
	InputImageMask    map[string]any `json:"input_image_mask,omitempty"`
	Moderation        string         `json:"moderation,omitempty"`
	PartialImages     *int64         `json:"partial_images,omitempty"`
	OutputFormat      string         `json:"output_format,omitempty"`
	Quality           string         `json:"quality,omitempty"`
	Size              string         `json:"size,omitempty"`
	OutputCompression *int64         `json:"output_compression,omitempty"`
}

type ResponsesToolChoice struct {
	Mode *string `json:"mode,omitempty"`
	Type *string `json:"type,omitempty"`
	Name *string `json:"name,omitempty"`
}

func (t ResponsesToolChoice) MarshalJSON() ([]byte, error) {
	// If only Mode is set and it's a simple mode like "auto", "none", "required"
	if t.Mode != nil && t.Type == nil && t.Name == nil {
		return transformer.Marshal(*t.Mode)
	}
	// Otherwise, serialize as an object
	type Alias ResponsesToolChoice
	return transformer.Marshal(Alias(t))
}

type ResponsesTextOptions struct {
	Format    *ResponsesTextFormat `json:"format,omitempty"`
	Verbosity *string              `json:"verbosity,omitempty"`
}

type ResponsesTextFormat struct {
	Type   string                 `json:"type,omitempty"`
	Name   string                 `json:"name,omitempty"`
	Schema transformer.RawMessage `json:"schema,omitempty"`
	Strict *bool                  `json:"strict,omitempty"`
}

type ResponsesReasoning struct {
	Effort string `json:"effort,omitempty"`
}

// ResponsesResponse represents the OpenAI Responses API response format.
type ResponsesResponse struct {
	Object            string                      `json:"object"`
	ID                string                      `json:"id"`
	Model             string                      `json:"model"`
	CreatedAt         int64                       `json:"created_at"`
	Output            []ResponsesItem             `json:"output"`
	Status            *string                     `json:"status,omitempty"`
	IncompleteDetails *ResponsesIncompleteDetails `json:"incomplete_details,omitempty"`
	Usage             *ResponsesUsage             `json:"usage,omitempty"`
	Error             *ResponsesError             `json:"error,omitempty"`
}

// ResponsesIncompleteDetails explains why a Responses API result ended before
// completion. The most common reason is "max_tokens".
type ResponsesIncompleteDetails struct {
	Reason string `json:"reason,omitempty"`
}

type ResponsesUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	InputTokenDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens       int64 `json:"output_tokens"`
	OutputTokenDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens int64 `json:"total_tokens"`
}

type ResponsesError struct {
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

type ResponsesStreamEvent struct {
	Type              string             `json:"type"`
	SequenceNumber    int                `json:"sequence_number"`
	Response          *ResponsesResponse `json:"response,omitempty"`
	OutputIndex       int                `json:"output_index"`
	Item              *ResponsesItem     `json:"item,omitempty"`
	ItemID            *string            `json:"item_id,omitempty"`
	ContentIndex      *int               `json:"content_index,omitempty"`
	Delta             string             `json:"delta,omitempty"`
	Refusal           string             `json:"refusal,omitempty"`
	Text              string             `json:"text,omitempty"`
	Name              string             `json:"name,omitempty"`
	CallID            string             `json:"call_id,omitempty"`
	Arguments         string             `json:"arguments,omitempty"`
	SummaryIndex      *int               `json:"summary_index,omitempty"`
	Code              string             `json:"code,omitempty"`
	Message           string             `json:"message,omitempty"`
	PartialImageB64   string             `json:"partial_image_b64,omitempty"`
	PartialImageIndex *int               `json:"partial_image_index,omitempty"`
	Background        *string            `json:"background,omitempty"`
	OutputFormat      *string            `json:"output_format,omitempty"`
	Quality           *string            `json:"quality,omitempty"`
	Size              *string            `json:"size,omitempty"`
}

// Conversion functions

func ConvertToResponsesRequest(req *model.InternalLLMRequest) (*ResponsesRequest, error) {
	if req == nil {
		return nil, fmt.Errorf("request is nil")
	}
	reasoningEffort, err := normalizeOpenAICompatReasoningIntent(req.Model, req.ReasoningEffort, req.ReasoningBudget)
	if err != nil {
		return nil, fmt.Errorf("resolve reasoning effort: %w", err)
	}
	if reasoningEffort == "none" {
		reasoningEffort = ""
	}

	result := &ResponsesRequest{
		Model:             req.Model,
		Temperature:       req.Temperature,
		TopP:              req.TopP,
		Stream:            req.Stream,
		Store:             req.Store,
		ServiceTier:       req.ServiceTier,
		PromptCacheKey:    req.PromptCacheKey,
		User:              req.User,
		Metadata:          req.Metadata,
		MaxOutputTokens:   req.EffectiveMaxTokens(),
		ParallelToolCalls: req.ParallelToolCalls,
	}
	if result.MaxOutputTokens != nil {
		req.RecordOutboundMaxTokensField("max_output_tokens")
	}

	// Convert instructions from system messages
	result.Instructions = convertInstructionsFromMessages(req.Messages)

	// Convert input from messages
	result.Input = convertInputFromMessages(req.Messages, req.TransformOptions)

	// Convert tools
	if len(req.Tools) > 0 {
		result.Tools = convertToolsToResponses(req.Tools)
	}

	// Convert tool choice
	if req.ToolChoice != nil {
		result.ToolChoice = convertToolChoiceToResponses(req.ToolChoice)
	}

	// Convert text options
	if req.ResponseFormat != nil {
		result.Text = &ResponsesTextOptions{
			Format: &ResponsesTextFormat{
				Type: req.ResponseFormat.Type,
			},
		}
		if schema := req.ResponseFormat.JSONSchema; schema != nil {
			result.Text.Format.Name = schema.Name
			result.Text.Format.Schema = schema.Schema
			result.Text.Format.Strict = schema.Strict
		}
	}

	// Convert reasoning
	if reasoningEffort != "" {
		result.Reasoning = &ResponsesReasoning{
			Effort: reasoningEffort,
		}
	}

	return result, nil
}

func convertInstructionsFromMessages(msgs []model.Message) string {
	var instructions []string
	for _, msg := range msgs {
		if msg.Role != "system" && msg.Role != "developer" {
			continue
		}
		if msg.Content.Content != nil {
			instructions = append(instructions, *msg.Content.Content)
		}
		if len(msg.Content.MultipleContent) > 0 {
			var sb strings.Builder
			for _, p := range msg.Content.MultipleContent {
				if p.Type == "text" && p.Text != nil {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(*p.Text)
				}
			}
			if sb.Len() > 0 {
				instructions = append(instructions, sb.String())
			}
		}
	}
	return strings.Join(instructions, "\n")
}

func convertInputFromMessages(msgs []model.Message, transformOptions model.TransformOptions) ResponsesInput {
	if len(msgs) == 0 {
		return ResponsesInput{}
	}

	wasArrayFormat := transformOptions.ArrayInputs != nil && *transformOptions.ArrayInputs

	// Check for simple single user message
	nonSystemMsgs := make([]model.Message, 0)
	for _, msg := range msgs {
		if msg.Role != "system" && msg.Role != "developer" {
			nonSystemMsgs = append(nonSystemMsgs, msg)
		}
	}

	if !wasArrayFormat && len(nonSystemMsgs) == 1 && nonSystemMsgs[0].Content.Content != nil && nonSystemMsgs[0].Role == "user" {
		return ResponsesInput{Text: nonSystemMsgs[0].Content.Content}
	}

	var items []ResponsesItem
	for _, msg := range msgs {
		switch msg.Role {
		case "system", "developer":
			continue
		case "user":
			items = append(items, convertUserMessageToResponses(msg))
		case "assistant":
			items = append(items, convertAssistantMessageToResponses(msg)...)
		case "tool":
			items = append(items, convertToolMessageToResponses(msg))
		}
	}

	return ResponsesInput{Items: items}
}

func convertUserMessageToResponses(msg model.Message) ResponsesItem {
	var contentItems []ResponsesItem

	if msg.Content.Content != nil {
		contentItems = append(contentItems, ResponsesItem{
			Type: "input_text",
			Text: msg.Content.Content,
		})
	} else {
		for _, p := range msg.Content.MultipleContent {
			switch p.Type {
			case "text":
				if p.Text != nil {
					contentItems = append(contentItems, ResponsesItem{
						Type: "input_text",
						Text: p.Text,
					})
				}
			case "image_url":
				if p.ImageURL != nil {
					contentItems = append(contentItems, ResponsesItem{
						Type:     "input_image",
						ImageURL: &p.ImageURL.URL,
						Detail:   p.ImageURL.Detail,
					})
				}
			}
		}
	}

	return ResponsesItem{
		Role:    msg.Role,
		Content: &ResponsesInput{Items: contentItems},
	}
}

func convertAssistantMessageToResponses(msg model.Message) []ResponsesItem {
	var items []ResponsesItem

	// Handle tool calls
	for _, tc := range msg.ToolCalls {
		items = append(items, ResponsesItem{
			Type:      "function_call",
			CallID:    tc.ID,
			Name:      tc.Function.Name,
			Arguments: tc.Function.Arguments,
		})
	}

	// Handle content
	var contentItems []ResponsesItem
	if msg.Content.Content != nil {
		contentItems = append(contentItems, ResponsesItem{
			Type: "output_text",
			Text: msg.Content.Content,
		})
	} else {
		for _, p := range msg.Content.MultipleContent {
			if p.Type == "text" && p.Text != nil {
				contentItems = append(contentItems, ResponsesItem{
					Type: "output_text",
					Text: p.Text,
				})
			}
		}
	}

	if len(contentItems) > 0 {
		items = append(items, ResponsesItem{
			Type:    "message",
			Role:    msg.Role,
			Status:  lo.ToPtr("completed"),
			Content: &ResponsesInput{Items: contentItems},
		})
	}

	return items
}

func convertToolMessageToResponses(msg model.Message) ResponsesItem {
	var output ResponsesInput

	if msg.Content.Content != nil {
		output.Text = msg.Content.Content
	} else if len(msg.Content.MultipleContent) > 0 {
		for _, p := range msg.Content.MultipleContent {
			if p.Type == "text" && p.Text != nil {
				output.Items = append(output.Items, ResponsesItem{
					Type: "input_text",
					Text: p.Text,
				})
			}
		}
	}

	if output.Text == nil && len(output.Items) == 0 {
		output.Text = lo.ToPtr("")
	}

	return ResponsesItem{
		Type:   "function_call_output",
		CallID: lo.FromPtr(msg.ToolCallID),
		Output: &output,
	}
}

func convertToolsToResponses(tools []model.Tool) []ResponsesTool {
	result := make([]ResponsesTool, 0, len(tools))
	for _, tool := range tools {
		switch tool.Type {
		case "function":
			rt := ResponsesTool{
				Type:        "function",
				Name:        tool.Function.Name,
				Description: tool.Function.Description,
				Strict:      tool.Function.Strict,
			}
			if len(tool.Function.Parameters) > 0 {
				var params map[string]any
				if err := transformer.Unmarshal(tool.Function.Parameters, &params); err == nil {
					rt.Parameters = params
				}
			}
			result = append(result, rt)
		case "image_generation":
			rt := ResponsesTool{
				Type: "image_generation",
			}
			if tool.ImageGeneration != nil {
				rt.Background = tool.ImageGeneration.Background
				rt.InputFidelity = tool.ImageGeneration.InputFidelity
				rt.InputImageMask = tool.ImageGeneration.InputImageMask
				rt.Moderation = tool.ImageGeneration.Moderation
				rt.PartialImages = tool.ImageGeneration.PartialImages
				rt.OutputFormat = tool.ImageGeneration.OutputFormat
				rt.Quality = tool.ImageGeneration.Quality
				rt.Size = tool.ImageGeneration.Size
				rt.OutputCompression = tool.ImageGeneration.OutputCompression
			}
			result = append(result, rt)
		}
	}
	return result
}

func convertToolChoiceToResponses(tc *model.ToolChoice) *ResponsesToolChoice {
	if tc == nil {
		return nil
	}

	result := &ResponsesToolChoice{}
	if tc.ToolChoice != nil {
		result.Mode = tc.ToolChoice
	} else if tc.NamedToolChoice != nil {
		result.Type = &tc.NamedToolChoice.Type
		result.Name = &tc.NamedToolChoice.Function.Name
	}
	return result
}

func convertToLLMResponseFromResponses(resp *ResponsesResponse) *model.InternalLLMResponse {
	if resp == nil {
		return &model.InternalLLMResponse{
			Object: "chat.completion",
		}
	}

	result := &model.InternalLLMResponse{
		ID:      resp.ID,
		Object:  "chat.completion",
		Model:   resp.Model,
		Created: resp.CreatedAt,
	}
	result.Termination = responsesTerminationForStatus(resp.Status, resp.IncompleteDetails, resp.Error)

	var (
		contentParts     []model.MessageContentPart
		textContent      strings.Builder
		refusalContent   strings.Builder
		reasoningContent strings.Builder
		toolCalls        []model.ToolCall
	)

	for outputIndex, outputItem := range resp.Output {
		switch outputItem.Type {
		case "message":
			if outputItem.Content != nil {
				for _, item := range outputItem.Content.Items {
					if item.Type == "output_text" && item.Text != nil {
						textContent.WriteString(*item.Text)
					} else if item.Type == "refusal" {
						refusalContent.WriteString(item.Refusal)
					}
				}
			}
		case "refusal":
			refusalContent.WriteString(outputItem.Refusal)
		case "output_text":
			if outputItem.Text != nil {
				textContent.WriteString(*outputItem.Text)
			}
		case "function_call":
			toolCalls = append(toolCalls, model.ToolCall{
				ID:           outputItem.CallID,
				Type:         "function",
				Index:        outputIndex,
				ResponseItem: responseToolItemMetadata(outputItem),
				Function: model.FunctionCall{
					Name:      outputItem.Name,
					Arguments: outputItem.Arguments,
				},
			})
		case "reasoning":
			for _, summary := range outputItem.Summary {
				reasoningContent.WriteString(summary.Text)
			}
		case "image_generation_call":
			if outputItem.Result != nil && *outputItem.Result != "" {
				contentParts = append(contentParts, responsesImageContent(outputItem, outputIndex))
			}
		}
	}

	choiceTermination := result.Termination
	choice := model.Choice{
		Index: 0,
		Message: &model.Message{
			Role:      "assistant",
			ToolCalls: toolCalls,
		},
		Termination: choiceTermination,
	}
	if refusalContent.Len() > 0 {
		choice.Message.Refusal = refusalContent.String()
		if result.Termination.Cause == model.TerminationCauseUnspecified ||
			result.Termination.Cause == model.TerminationCauseComplete {
			result.Termination = model.TerminationMetadata{
				Cause:          model.TerminationCauseRefusal,
				ProviderReason: "completed",
			}
			choice.Termination = result.Termination
			choice.FinishReason = lo.ToPtr("stop")
			choiceTermination = result.Termination
		}
	}
	for index, item := range resp.Output {
		if item.Type == "image_generation_call" && (item.Result == nil || *item.Result == "") {
			choice.Message.ImageGenerationCalls = append(choice.Message.ImageGenerationCalls, responsesImageMetadata(item, index))
		}
	}

	// Set reasoning content if present
	if reasoningContent.Len() > 0 {
		choice.Message.ReasoningContent = lo.ToPtr(reasoningContent.String())
	}

	// Set message content
	if textContent.Len() > 0 {
		if len(contentParts) > 0 {
			textPart := model.MessageContentPart{
				Type: "text",
				Text: lo.ToPtr(textContent.String()),
			}
			contentParts = append([]model.MessageContentPart{textPart}, contentParts...)
			choice.Message.Content = model.MessageContent{
				MultipleContent: contentParts,
			}
		} else {
			choice.Message.Content = model.MessageContent{
				Content: lo.ToPtr(textContent.String()),
			}
		}
	} else if len(contentParts) > 0 {
		choice.Message.Content = model.MessageContent{
			MultipleContent: contentParts,
		}
	}

	// A completed Responses result containing function calls is a tool-call turn
	// for Chat Completions clients. Do not override an actual incomplete/failed
	// status, which can contain a partial tool call that is not safe to execute.
	if len(toolCalls) > 0 && (choiceTermination.Cause == model.TerminationCauseUnspecified || choiceTermination.Cause == model.TerminationCauseComplete) {
		choice.Termination.Cause = model.TerminationCauseToolCall
	}
	choice.FinishReason = convertResponsesFinishReason(choice.Termination.Cause)

	if result.Termination.Cause == model.TerminationCauseUnspecified && choice.Termination.Cause == model.TerminationCauseToolCall {
		result.Termination = choice.Termination
	}

	result.Choices = []model.Choice{choice}
	result.Usage = convertResponsesUsage(resp.Usage)

	return result
}

func terminationForResponsesStreamEvent(streamEvent *ResponsesStreamEvent) model.TerminationMetadata {
	if streamEvent == nil {
		return model.TerminationMetadata{
			Cause:          model.TerminationCauseError,
			ProviderReason: "error",
		}
	}

	if streamEvent.Response != nil {
		termination := responsesTerminationForStatus(
			streamEvent.Response.Status,
			streamEvent.Response.IncompleteDetails,
			streamEvent.Response.Error,
		)
		isFailureEvent := streamEvent.Type == "response.failed" || streamEvent.Type == "error"
		if isFailureEvent {
			termination.UpstreamStreamError = true
			termination.Cause = model.TerminationCauseError
			termination.ProviderReason = streamEvent.Type
			if streamEvent.Response.Error != nil {
				termination.Detail = streamEvent.Response.Error.Message
				termination.ProviderCode = streamEvent.Response.Error.Code
			}
			if termination.ProviderCode == "" {
				termination.ProviderCode = streamEvent.Code
			}
			if termination.Detail == "" {
				termination.Detail = streamEvent.Message
			}
		}
		termination.NoRetry = (isFailureEvent || termination.Cause == model.TerminationCauseError) &&
			isResponsesContentPolicyError(termination.ProviderCode)
		if termination.HasCause() {
			return termination
		}
		if streamEvent.Response.Error != nil {
			return model.TerminationMetadata{
				Cause:          model.TerminationCauseError,
				ProviderReason: streamEvent.Type,
				ProviderCode:   streamEvent.Response.Error.Code,
				NoRetry:        termination.NoRetry,
				Detail:         streamEvent.Response.Error.Message,
			}
		}
	}

	switch streamEvent.Type {
	case "response.incomplete":
		return model.TerminationMetadata{
			Cause:          model.TerminationCauseTokenLimit,
			ProviderReason: "incomplete",
		}
	case "response.failed", "error":
		providerCode := streamEvent.Code
		if providerCode == "" && streamEvent.Response != nil && streamEvent.Response.Error != nil {
			providerCode = streamEvent.Response.Error.Code
		}
		return model.TerminationMetadata{
			Cause:               model.TerminationCauseError,
			ProviderReason:      streamEvent.Type,
			ProviderCode:        providerCode,
			NoRetry:             isResponsesContentPolicyError(providerCode),
			Detail:              streamEvent.Message,
			UpstreamStreamError: true,
		}
	default:
		return model.TerminationMetadata{
			Cause:          model.TerminationCauseUnknown,
			ProviderReason: streamEvent.Type,
		}
	}
}

func responsesTerminationForStatus(status *string, incompleteDetails *ResponsesIncompleteDetails, responseError *ResponsesError) model.TerminationMetadata {
	reason, message := "", ""
	if incompleteDetails != nil {
		reason = incompleteDetails.Reason
	}
	if responseError != nil {
		message = responseError.Message
	}
	termination := model.TerminationFromResponsesStatus(status, reason, message)
	if responseError != nil {
		termination.ProviderCode = responseError.Code
		termination.NoRetry = termination.Cause == model.TerminationCauseError &&
			isResponsesContentPolicyError(responseError.Code)
	}
	return termination
}

func isResponsesContentPolicyError(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "content_filter", "content_policy_violation", "moderation_blocked":
		return true
	default:
		return false
	}
}

func responsesRefusalText(output []ResponsesItem) string {
	var refusal strings.Builder
	for _, item := range output {
		if item.Type == "refusal" {
			refusal.WriteString(item.Refusal)
		}
		if item.Content != nil {
			for _, content := range item.Content.Items {
				if content.Type == "refusal" {
					refusal.WriteString(content.Refusal)
				}
			}
		}
	}
	return refusal.String()
}

func convertResponsesFinishReason(cause model.TerminationCause) *string {
	switch cause {
	case model.TerminationCauseUnspecified:
		return nil
	}
	return lo.ToPtr(model.OpenAICompatFinishReasonForTermination(cause))
}

func convertResponsesUsage(usage *ResponsesUsage) *model.Usage {
	if usage == nil {
		return nil
	}

	result := &model.Usage{
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		TotalTokens:      usage.TotalTokens,
	}

	if usage.InputTokenDetails.CachedTokens > 0 {
		result.PromptTokensDetails = &model.PromptTokensDetails{
			CachedTokens: usage.InputTokenDetails.CachedTokens,
		}
	}

	if usage.OutputTokenDetails.ReasoningTokens > 0 {
		result.CompletionTokensDetails = &model.CompletionTokensDetails{
			ReasoningTokens: usage.OutputTokenDetails.ReasoningTokens,
		}
	}

	return result
}
