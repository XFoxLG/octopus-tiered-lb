package thinking

import "fmt"

// OpenAICompatEffort resolves an internal reasoning intent to the discrete
// reasoning_effort field available on OpenAI-compatible APIs. Numeric budgets
// cannot be represented exactly by that API, so they are reduced to the
// nearest shared semantic tier. Known Gemini level models are constrained to a
// level the named model supports because community gateways commonly map
// reasoning_effort onto Gemini thinkingLevel.
func OpenAICompatEffort(modelID, effort string, budget *int64) (string, error) {
	if budget != nil {
		switch {
		case *budget < BudgetAuto:
			return "", fmt.Errorf("reasoning budget %d is invalid; the minimum supported control value is %d", *budget, BudgetAuto)
		case *budget == BudgetAuto:
			return "", nil
		case *budget == BudgetNone:
			effort = EffortNone
		default:
			mapped, ok := BudgetToEffort(*budget)
			if !ok {
				return "", fmt.Errorf("reasoning budget %d cannot be mapped to an OpenAI-compatible effort", *budget)
			}
			effort = mapped
		}
	}

	normalized := NormalizeEffort(effort)
	if err := ValidateEffort(normalized); err != nil {
		return "", err
	}
	switch normalized {
	case "", "auto":
		return "", nil
	case EffortNone:
		if level, ok := GeminiThinkingLevelForEffort(modelID, EffortMinimal); ok {
			return level, nil
		}
		return EffortNone, nil
	}

	if level, ok := GeminiThinkingLevelForEffort(modelID, normalized); ok {
		return level, nil
	}
	return normalized, nil
}

func NumericBudgetToOpenAICompatEffort(budget int64) (string, error) {
	return OpenAICompatEffort("", "", &budget)
}
