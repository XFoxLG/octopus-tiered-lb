package relay

import (
	appmodel "github.com/lingyuins/octopus/internal/model"
	"github.com/lingyuins/octopus/internal/transformer/model"
	crossThinking "github.com/lingyuins/octopus/internal/transformer/thinking"
)

// applyModelThinkingSuffix strips a recognised thinking suffix from the model
// name and turns it into an explicit reasoning override on the request.
//
// Grammar (CLIProxyAPI-compatible): model(level|budget|none|auto|-1), plus the
// provider/community `-xhigh` model-alias spelling. The suffix is a client-side
// override, so it wins over request-body reasoning fields and group defaults.
func applyModelThinkingSuffix(req *model.InternalLLMRequest) {
	if req == nil {
		return
	}
	cfg := crossThinking.ParseModelSuffix(req.Model)
	if !cfg.HasSuffix {
		return
	}
	req.Model = cfg.ModelName
	req.ReasoningExplicit = true
	req.ReasoningFromModelSuffix = true
	req.EnableThinking = nil
	req.AdaptiveThinking = false
	if cfg.Effort != "" {
		// Level suffix: let each outbound protocol translate the semantic tier.
		req.ReasoningEffort = cfg.Effort
		req.ReasoningBudget = nil
		return
	}
	// Numeric/control suffix: an explicit budget wins over any effort keyword.
	budget := cfg.Budget
	req.ReasoningBudget = &budget
	req.ReasoningEffort = ""
}

func applyModelThinkingSuffixForEndpoint(endpointType string, req *model.InternalLLMRequest) {
	if !appmodel.IsConversationEndpointType(endpointType) {
		return
	}
	applyModelThinkingSuffix(req)
}
