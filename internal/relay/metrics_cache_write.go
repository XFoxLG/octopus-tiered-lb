package relay

import transformerModel "github.com/lingyuins/octopus/internal/transformer/model"

func cacheWriteTokensFromUsage(response *transformerModel.InternalLLMResponse) int {
	if response == nil || response.Usage == nil || !response.Usage.AnthropicUsage {
		return 0
	}
	return int(max(0, response.Usage.CacheCreationInputTokens))
}
