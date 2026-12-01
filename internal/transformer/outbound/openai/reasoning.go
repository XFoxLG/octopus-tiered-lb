package openai

import crossThinking "github.com/lingyuins/octopus/internal/transformer/thinking"

// normalizeOpenAICompatReasoningIntent maps budgets and effort values onto the
// discrete control supported by OpenAI-compatible request bodies. Model-aware
// Gemini clamping avoids forwarding a level its public model contract rejects.
func normalizeOpenAICompatReasoningIntent(requestModel, effort string, budget *int64) (string, error) {
	return crossThinking.OpenAICompatEffort(requestModel, effort, budget)
}
