package relay

import (
	"math"
	"testing"

	"github.com/lingyuins/octopus/internal/price"
	tm "github.com/lingyuins/octopus/internal/transformer/model"
)

func TestCacheWriteTokensUsesAnthropicReportedUsage(t *testing.T) {
	for _, test := range []struct {
		response *tm.InternalLLMResponse
		want     int
	}{
		{nil, 0},
		{&tm.InternalLLMResponse{}, 0},
		{&tm.InternalLLMResponse{Usage: &tm.Usage{CacheCreationInputTokens: 240}}, 0},
		{&tm.InternalLLMResponse{Usage: &tm.Usage{AnthropicUsage: true, CacheCreationInputTokens: -1}}, 0},
		{&tm.InternalLLMResponse{Usage: &tm.Usage{AnthropicUsage: true, CacheCreationInputTokens: 240}}, 240},
	} {
		if got := cacheWriteTokensFromUsage(test.response); got != test.want {
			t.Fatalf("cache write tokens = %d, want %d", got, test.want)
		}
	}
}

func TestCacheWriteCostRemainsProviderSpecific(t *testing.T) {
	for _, anthropic := range []bool{true, false} {
		metrics := NewRelayMetrics(1, "claude-sonnet-4-5", "chat", "chat", "", "", nil)
		modelPrice := price.EffectiveLLMPrice("claude-sonnet-4-5", metrics.StartTime)
		if modelPrice == nil {
			t.Fatal("fixture price unavailable")
		}
		usage := &tm.Usage{PromptTokens: 1000, CompletionTokens: 100, CacheCreationInputTokens: 200, AnthropicUsage: anthropic, PromptTokensDetails: &tm.PromptTokensDetails{CachedTokens: 400}}
		metrics.SetInternalResponse(&tm.InternalLLMResponse{Usage: usage}, "claude-sonnet-4-5")
		want := (400*modelPrice.CacheRead + 600*modelPrice.Input) * 1e-6
		if anthropic {
			want = (400*modelPrice.CacheRead + 1000*modelPrice.Input + 200*modelPrice.CacheWrite) * 1e-6
		}
		if math.Abs(metrics.Stats.InputCost-want) > 1e-12 {
			t.Fatalf("provider-specific input cost = %v, want %v", metrics.Stats.InputCost, want)
		}
		if usage.CacheCreationInputTokens != 200 || usage.PromptTokensDetails.CachedTokens != 400 {
			t.Fatal("cost calculation mutated upstream evidence")
		}
	}
}
