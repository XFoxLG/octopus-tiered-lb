package anthropic

import "github.com/lingyuins/octopus/internal/transformer/model"

// normalizeResponsesToolPairing removes incomplete Responses tool history for
// Anthropic, whose Messages protocol requires each tool_result to answer a
// preceding tool_use. Results are re-emitted directly after their calls so
// intervening request items cannot break that relationship.
func normalizeResponsesToolPairing(messages []model.Message) []model.Message {
	resultsByCallID := make(map[string]model.Message)
	for _, message := range messages {
		if message.Role != "tool" || message.ToolCallID == nil || *message.ToolCallID == "" {
			continue
		}
		resultsByCallID[*message.ToolCallID] = message
	}

	normalized := make([]model.Message, 0, len(messages))
	for index := 0; index < len(messages); index++ {
		message := messages[index]
		if message.Role == "tool" {
			continue
		}
		if message.Role != "assistant" || len(message.ToolCalls) == 0 {
			normalized = append(normalized, message)
			continue
		}

		if isPureToolCallMessage(message) {
			groupEnd := index + 1
			for groupEnd < len(messages) && isPureToolCallMessage(messages[groupEnd]) {
				groupEnd++
			}
			if groupEnd-index > 1 {
				pairedMessage, pairedResults := pairToolCallMessages(messages[index:groupEnd], resultsByCallID)
				if pairedMessage != nil {
					normalized = append(normalized, *pairedMessage)
					normalized = append(normalized, pairedResults...)
				}
				index = groupEnd - 1
				continue
			}
		}

		pairedMessage, pairedResults := pairToolCallMessages([]model.Message{message}, resultsByCallID)
		if pairedMessage != nil {
			normalized = append(normalized, *pairedMessage)
			normalized = append(normalized, pairedResults...)
		}
	}

	return normalized
}

func pairToolCallMessages(messages []model.Message, resultsByCallID map[string]model.Message) (*model.Message, []model.Message) {
	pairedCalls := make([]model.ToolCall, 0)
	pairedResults := make([]model.Message, 0)
	for _, message := range messages {
		for _, toolCall := range message.ToolCalls {
			if toolCall.ID == "" {
				continue
			}
			result, ok := resultsByCallID[toolCall.ID]
			if !ok {
				continue
			}
			pairedCalls = append(pairedCalls, toolCall)
			pairedResults = append(pairedResults, result)
		}
	}

	if len(pairedCalls) == 0 {
		for _, message := range messages {
			if hasNonToolAssistantContent(message) {
				message.ToolCalls = nil
				return &message, nil
			}
		}
		return nil, nil
	}

	pairedMessage := messages[0]
	pairedMessage.ToolCalls = pairedCalls
	return &pairedMessage, pairedResults
}

func isPureToolCallMessage(message model.Message) bool {
	return message.Role == "assistant" && len(message.ToolCalls) > 0 && !hasNonToolAssistantContent(message)
}

func hasNonToolAssistantContent(message model.Message) bool {
	return message.Content.Content != nil || len(message.Content.MultipleContent) > 0 ||
		message.Refusal != "" || message.ReasoningContent != nil || message.Reasoning != nil ||
		message.ReasoningSignature != nil || len(message.Images) > 0
}
