package thinking

import "strings"

// Gemini model thinking levels follow Google's model-specific table:
// https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/thinking
//
// GeminiThinkingLevelForEffort maps a cross-protocol effort onto a level
// supported by the named model. The second result is false for model families
// whose thinking controls use a different contract, such as Gemini 2.5 budgets.
//
// The supported sets follow Google's model-specific thinking-level table. When
// a generic effort has no exact counterpart, it is mapped to the closest
// supported tier; xhigh/max use XHIGH only on Gemini 4 Hydrogen/Neon and
// otherwise cap at that model's strongest supported level.
func GeminiThinkingLevelForEffort(modelID, effort string) (string, bool) {
	profile, ok := geminiLevelProfileForModel(modelID)
	if !ok {
		return "", false
	}

	normalized := NormalizeEffort(effort)
	switch normalized {
	case EffortNone:
		return "off", true
	case EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax:
		return profile.resolve(normalized), true
	default:
		return "", false
	}
}

type geminiLevelProfile struct {
	levels []string
	xhigh  bool
}

func geminiLevelProfileForModel(modelID string) (geminiLevelProfile, bool) {
	id := strings.ToLower(strings.TrimSpace(modelID))
	switch {
	case strings.Contains(id, "gemini-4-hydrogen"),
		strings.Contains(id, "gemini-4-neon"):
		return geminiLevelProfile{levels: []string{"low", "medium", "high"}, xhigh: true}, true
	case strings.Contains(id, "gemini-4"):
		return geminiLevelProfile{levels: []string{"low", "medium", "high"}}, true
	case strings.Contains(id, "gemini-robotics-er-2"):
		return geminiLevelProfile{levels: []string{"minimal", "low", "medium", "high"}}, true
	case strings.Contains(id, "gemini-nano-banana-2.1"):
		return geminiLevelProfile{levels: []string{"minimal", "medium", "high"}}, true
	case strings.Contains(id, "gemini-3-pro-image"):
		return geminiLevelProfile{levels: []string{"high"}}, true
	case strings.Contains(id, "gemini-3.1") && strings.Contains(id, "image"):
		return geminiLevelProfile{levels: []string{"minimal", "high"}}, true
	case strings.Contains(id, "gemini-3.1") && strings.Contains(id, "flash-lite"):
		return geminiLevelProfile{levels: []string{"minimal", "low", "medium", "high"}}, true
	case strings.Contains(id, "gemini-3.1"):
		return geminiLevelProfile{levels: []string{"low", "medium", "high"}}, true
	case strings.Contains(id, "gemini-3.8"),
		strings.Contains(id, "gemini-3.7"):
		return geminiLevelProfile{levels: []string{"low", "medium", "high"}}, true
	case strings.Contains(id, "gemini-3.0-pro"):
		return geminiLevelProfile{levels: []string{"low", "high"}}, true
	case strings.Contains(id, "gemini-3.6"),
		strings.Contains(id, "gemini-3.5"),
		strings.Contains(id, "gemini-3.0-flash"),
		strings.Contains(id, "gemini-3-flash"):
		return geminiLevelProfile{levels: []string{"minimal", "low", "medium", "high"}}, true
	case strings.Contains(id, "gemini-3-pro"):
		return geminiLevelProfile{levels: []string{"low", "high"}}, true
	default:
		return geminiLevelProfile{}, false
	}
}

func (profile geminiLevelProfile) resolve(effort string) string {
	if effort == EffortXHigh || effort == EffortMax {
		if profile.xhigh {
			return EffortXHigh
		}
		return profile.levels[len(profile.levels)-1]
	}

	for _, level := range profile.levels {
		if level == effort {
			return level
		}
	}

	// Map unsupported requests to the next supported level. This preserves the
	// requested minimum/maximum semantics without emitting an invalid enum.
	switch effort {
	case EffortMinimal:
		return profile.levels[0]
	case EffortLow:
		for _, level := range profile.levels {
			if level == EffortMinimal {
				return level
			}
		}
		for _, level := range profile.levels {
			if level == EffortMedium {
				return level
			}
			if level == EffortHigh {
				return level
			}
		}
	case EffortMedium:
		for _, level := range profile.levels {
			if level == EffortHigh {
				return level
			}
		}
	case EffortHigh:
		return profile.levels[len(profile.levels)-1]
	}
	return effort
}
