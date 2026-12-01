package gemini

import (
	"strings"

	crossThinking "github.com/lingyuins/octopus/internal/transformer/thinking"
	"github.com/lingyuins/octopus/internal/utils/log"
)

// Gemini thinking configuration reference:
//   https://ai.google.dev/gemini-api/docs/thinking
//   https://ai.google.dev/gemini-api/docs/gemini-3
//
// The API exposes two distinct levers:
//   - thinkingBudget: an int token cap accepted by Gemini 2.5 (0 disables
//     thinking, -1 lets the model decide dynamically, any positive value is a
//     hard cap). Gemini 3.x/4.x REJECT thinkingBudget.
//   - thinkingLevel: the level-based control used by Gemini 3.x/4.x. Gemini 4
//     does not support "minimal", and only Hydrogen/Neon support "xhigh".
//     Neither "none" nor "dynamic" are valid wire values — emitting them
//     triggers a 400. To express dynamic thinking we omit thinkingLevel and
//     rely on the server default. Where thinking cannot be disabled, "none" is
//     approximated with the family's lowest supported level and thoughts are
//     hidden from the response.
//
// Family-specific ranges / levels (as of 2026-12):
//   - Gemini 2.5 Flash:      0      .. 24576    (integer budget)
//   - Gemini 2.5 Flash-Lite: thinkingBudget ∈ {0} ∪ [512, 24576].
//   - Gemini 2.5 Pro:        128    .. 32768    (0 rejected by the API)
//   - Gemini 3 Flash:        thinkingLevel ∈ {minimal, low, medium, high}
//   - Gemini 3 Pro:          thinkingLevel ∈ {low, high}  (no minimal / medium)
//   - Gemini 3.1 Pro:        thinkingLevel ∈ {low, medium, high}
//   - Gemini 3.1 Flash-Lite: thinkingLevel ∈ {minimal, low, medium, high}
//   - Gemini 3.1 image:      thinkingLevel ∈ {minimal, high}
//   - Gemini 3.7/3.8 Flash:  thinkingLevel ∈ {low, medium, high}
//   - Gemini 3 Pro Image:    thinkingLevel ∈ {high}
//   - Gemini Robotics ER 2:  thinkingLevel ∈ {minimal, low, medium, high}
//   - Gemini Nano Banana 2.1: thinkingLevel ∈ {minimal, medium, high}
//   - Gemini 4:              thinkingLevel ∈ {low, medium, high}
//   - Gemini 4 Hydrogen/Neon: thinkingLevel ∈ {low, medium, high, xhigh}
//
// resolveThinkingConfig picks the right lever for a given model family and
// falls back through three priority tiers:
//   1. request.ReasoningBudget pointer (honors an explicit 0 or -1)
//   2. request.ReasoningEffort string ("low" / "medium" / "high" / "minimal")
//   3. model-family default (dynamic — Gemini decides)
//
// AdaptiveThinking selects the dynamic sentinel only when no explicit effort
// accompanies it. Anthropic adaptive thinking can carry output_config.effort;
// that effort must survive conversion to Gemini's level-based controls.

// thinkingDecision carries the resolved thinking configuration so callers can
// populate a GeminiThinkingConfig without re-deriving everything themselves.
//
// Interpretation for Gemini 3/4 families:
//   - UseLevel=true, Level=""      → omit thinkingLevel (server-side dynamic default)
//   - UseLevel=true, Level="..."   → emit a level accepted by that model family
//
// For Gemini 2.5 family:
//   - UseLevel=false, Budget=0     → disable thinking
//   - UseLevel=false, Budget=-1    → dynamic allocation
//   - UseLevel=false, Budget>0     → hard cap
type thinkingDecision struct {
	// Supported reports whether the target model family supports thinking at
	// all. When false the caller should omit ThinkingConfig entirely.
	Supported bool
	// UseLevel indicates that thinkingLevel (Gemini 3.x/4.x) should be used in
	// lieu of the integer thinkingBudget.
	UseLevel bool
	// Budget is the integer token budget (only meaningful when UseLevel is
	// false). 0 disables thinking, -1 requests dynamic allocation.
	Budget int32
	// Level is the string reasoning tier for Gemini 3.x (only meaningful
	// when UseLevel is true). An empty string means "let the server decide".
	Level string
	// IncludeThoughts mirrors the Gemini includeThoughts flag — surface
	// thoughts in the response when thinking is enabled.
	IncludeThoughts bool
}

// resolveThinkingConfig computes the thinking decision for a given model plus
// the request's reasoning intent. modelID is matched case-insensitively.
func resolveThinkingConfig(modelID string, reasoningBudget *int64, reasoningEffort string, adaptive bool) thinkingDecision {
	fam := classifyGeminiFamily(modelID)
	if fam == geminiFamilyNoThinking {
		return thinkingDecision{Supported: false}
	}

	if adaptive {
		if effort := strings.TrimSpace(reasoningEffort); effort != "" {
			return decisionFromEffort(fam, modelID, effort)
		}
		return dynamicDecision(fam)
	}

	// Tier 1: explicit budget pointer. 0 and -1 are both meaningful signals
	// so a pointer-nil check is the only way to tell "unset" from "0".
	if reasoningBudget != nil {
		return decisionFromBudget(fam, *reasoningBudget)
	}

	// Tier 2: effort keyword.
	if effort := strings.ToLower(strings.TrimSpace(reasoningEffort)); effort != "" {
		return decisionFromEffort(fam, modelID, effort)
	}

	// Tier 3: family default.
	return defaultFamilyDecision(fam)
}

// geminiFamily is an internal classification that drives the thinking
// configuration. Values only need to be distinguishable — they are not
// serialised anywhere.
type geminiFamily int

const (
	geminiFamilyNoThinking  geminiFamily = iota // unsupported legacy variants such as Gemini 2.0 Flash-Lite
	geminiFamily25FlashLite                     // 2.5 Flash-Lite (budget 0 or 512..24576)
	geminiFamily25Flash                         // 2.5 flash (budget 0..24576)
	geminiFamily25Pro                           // 2.5 pro (budget 128..32768, 0 rejected)
	geminiFamily3Flash                          // 3.x flash: thinkingLevel ∈ {minimal, low, medium, high}
	geminiFamily3Pro                            // 3.0 pro: thinkingLevel ∈ {low, high}
	geminiFamily31Pro                           // 3.1 pro: thinkingLevel ∈ {low, medium, high}; cannot disable
	geminiFamily31FlashLite                     // 3.1 Flash-Lite: {minimal, low, medium, high}
	geminiFamily31Image                         // 3.1 image models: {minimal, high}
	geminiFamily3ProImage                       // 3 Pro Image: {high}
	geminiFamily3NoMinimal                      // 3.7/3.8: {low, medium, high}
	geminiFamilyRoboticsER2                     // Robotics ER 2: {minimal, low, medium, high}
	geminiFamilyNanoBanana                      // Nano Banana 2.1: {minimal, medium, high}
	geminiFamily4                               // 4.x default: thinkingLevel ∈ {low, medium, high}
	geminiFamily4XHigh                          // 4.x Hydrogen/Neon: also supports xhigh
)

// classifyGeminiFamily inspects the model ID to decide which thinking scheme
// applies. Matching is conservative: unknown models default to the 2.5 Flash
// tier because its [0, 24576] range is the safest superset for the integer
// budget lever. Unknown Gemini 3.x aliases retain the existing permissive
// level-family behavior until their exact capability is known.
//
// Ordering is important: newer Gemini families must be classified before the
// Gemini 2.5 Flash-Lite fallback, and image variants before their broader
// Gemini 3.1/Pro families.
func classifyGeminiFamily(modelID string) geminiFamily {
	id := strings.ToLower(modelID)
	if id == "" {
		return geminiFamily25Flash
	}
	if strings.Contains(id, "gemini-robotics-er-2") {
		return geminiFamilyRoboticsER2
	}
	if strings.Contains(id, "gemini-nano-banana-2.1") {
		return geminiFamilyNanoBanana
	}
	// Gemini 4 is level-only. The public model table currently exposes xhigh
	// only for the Hydrogen and Neon model names; other Gemini 4 names use high
	// as their strongest supported level.
	if strings.Contains(id, "gemini-4") {
		if strings.Contains(id, "gemini-4-hydrogen") || strings.Contains(id, "gemini-4-neon") {
			return geminiFamily4XHigh
		}
		return geminiFamily4
	}
	if strings.Contains(id, "gemini-3.8") || strings.Contains(id, "gemini-3.7") {
		return geminiFamily3NoMinimal
	}
	if strings.Contains(id, "gemini-3.1") {
		switch {
		case strings.Contains(id, "image"):
			return geminiFamily31Image
		case strings.Contains(id, "flash-lite"):
			return geminiFamily31FlashLite
		default:
			return geminiFamily31Pro
		}
	}
	if strings.Contains(id, "gemini-3-pro-image") {
		return geminiFamily3ProImage
	}
	if strings.Contains(id, "gemini-3-pro") {
		return geminiFamily3Pro
	}
	// Gemini 3.x general.
	if strings.Contains(id, "gemini-3") || strings.Contains(id, "-3-") || strings.HasSuffix(id, "-3") {
		switch {
		case strings.Contains(id, "3.5"), strings.Contains(id, "3.6"):
			if strings.Contains(id, "flash") {
				return geminiFamily3Flash
			}
			if strings.Contains(id, "pro") {
				return geminiFamily3Pro
			}
		case strings.Contains(id, "flash"):
			return geminiFamily3Flash
		case strings.Contains(id, "pro"):
			return geminiFamily3Pro
		default:
			// Keep the existing permissive behavior for unknown aliases.
			return geminiFamily3Flash
		}
	}
	if strings.Contains(id, "gemini-2.5-flash-lite") {
		return geminiFamily25FlashLite
	}
	// Preserve no-thinking behavior for other Flash-Lite variants whose
	// capability is not listed in Google's thinking model table.
	if strings.Contains(id, "flash-lite") {
		return geminiFamilyNoThinking
	}
	if strings.Contains(id, "pro") {
		return geminiFamily25Pro
	}
	return geminiFamily25Flash
}

// isThinkingLevelFamily reports whether the family uses thinkingLevel rather than
// the integer thinkingBudget.
func isThinkingLevelFamily(fam geminiFamily) bool {
	switch fam {
	case geminiFamily3Flash, geminiFamily3Pro, geminiFamily31Pro,
		geminiFamily31FlashLite, geminiFamily31Image, geminiFamily3ProImage,
		geminiFamily3NoMinimal, geminiFamilyRoboticsER2, geminiFamilyNanoBanana,
		geminiFamily4, geminiFamily4XHigh:
		return true
	}
	return false
}

func isGemini4Family(fam geminiFamily) bool {
	return fam == geminiFamily4 || fam == geminiFamily4XHigh
}

// dynamicDecision represents "let Gemini decide" — budget=-1 on 2.5 and an
// empty level (with includeThoughts) on Gemini 3/4 so the wire payload does not
// include the unsupported "dynamic" string.
func dynamicDecision(fam geminiFamily) thinkingDecision {
	if isThinkingLevelFamily(fam) {
		return thinkingDecision{Supported: true, UseLevel: true, Level: "", IncludeThoughts: true}
	}
	return thinkingDecision{Supported: true, Budget: -1, IncludeThoughts: true}
}

func defaultFamilyDecision(fam geminiFamily) thinkingDecision {
	// Without an explicit signal we mirror adaptive behaviour — let Gemini
	// pick its own budget rather than pin an arbitrary number.
	return dynamicDecision(fam)
}

// decisionFromBudget honours caller-supplied budget values. 0 disables
// thinking on families that accept it; 2.5 Pro rejects 0 so we clamp it up
// to the family minimum rather than emit a request the API would 400. -1
// means dynamic; positive values are clamped to family-specific ranges.
//
// For Gemini 3.x/4.x the integer budget lever is not accepted by the API; we
// translate a positive budget into the closest thinkingLevel tier. Disable
// (budget=0) becomes the lowest supported level because Gemini 3/4 cannot be
// fully disabled. -1 (dynamic) collapses to an empty level (server default).
func decisionFromBudget(fam geminiFamily, budget int64) thinkingDecision {
	switch {
	case budget < 0:
		return dynamicDecision(fam)
	case budget == 0:
		switch fam {
		case geminiFamily25Pro:
			// Pro rejects thinkingBudget=0; pin to family minimum and
			// surface the override so operators can spot the silent bump.
			min := geminiBudgetBounds(fam).min
			log.Warnf("gemini: thinkingBudget=0 is not accepted by %s; clamping up to family minimum %d", familyDisplayName(fam), min)
			return thinkingDecision{Supported: true, Budget: min, IncludeThoughts: true}
		case geminiFamily3Flash:
			// Gemini 3 Flash supports "minimal" — the closest to disabled.
			return thinkingDecision{Supported: true, UseLevel: true, Level: "minimal", IncludeThoughts: false}
		case geminiFamily31FlashLite, geminiFamily31Image, geminiFamilyRoboticsER2, geminiFamilyNanoBanana:
			return thinkingDecision{Supported: true, UseLevel: true, Level: "minimal", IncludeThoughts: false}
		case geminiFamily3Pro:
			// Gemini 3 Pro only has low/high; approximate disabled with "low".
			log.Warnf("gemini: disable-thinking is not supported by %s; clamping up to 'low'", familyDisplayName(fam))
			return thinkingDecision{Supported: true, UseLevel: true, Level: "low", IncludeThoughts: false}
		case geminiFamily31Pro, geminiFamily3NoMinimal:
			// These models do not expose a lower tier than LOW.
			log.Warnf("gemini: %s cannot disable thinking; clamping up to 'low'", familyDisplayName(fam))
			return thinkingDecision{Supported: true, UseLevel: true, Level: "low", IncludeThoughts: false}
		case geminiFamily3ProImage:
			log.Warnf("gemini: %s only supports HIGH thinking; clamping to 'high'", familyDisplayName(fam))
			return thinkingDecision{Supported: true, UseLevel: true, Level: "high", IncludeThoughts: false}
		case geminiFamily4, geminiFamily4XHigh:
			// Gemini 4 has no "minimal" level. Keep the model's lowest
			// supported level while suppressing thoughts in the response.
			log.Warnf("gemini: %s cannot disable thinking; clamping up to 'low'", familyDisplayName(fam))
			return thinkingDecision{Supported: true, UseLevel: true, Level: "low", IncludeThoughts: false}
		default:
			return thinkingDecision{Supported: true, Budget: 0, IncludeThoughts: false}
		}
	default:
		if isThinkingLevelFamily(fam) {
			// Gemini 3/4 reject thinkingBudget; approximate the caller's
			// intent with a thinkingLevel tier, then coerce to the
			// sub-family's supported set.
			level := budgetToLevel64(budget)
			if isGemini4Family(fam) {
				level = budgetToGemini4Level(budget)
			}
			level = clampLevelToFamily(fam, level)
			return thinkingDecision{Supported: true, UseLevel: true, Level: level, IncludeThoughts: true}
		}
		b := int32(clampGeminiBudgetInt64(fam, budget))
		return thinkingDecision{Supported: true, Budget: b, IncludeThoughts: true}
	}
}

func decisionFromEffort(fam geminiFamily, modelID, effort string) thinkingDecision {
	if isThinkingLevelFamily(fam) {
		level := mapFamilyEffortToLevel(modelID, fam, effort)
		switch level {
		case "off":
			// Treat effort=off/none as budget=0 so the family-specific
			// disable-semantics in decisionFromBudget apply.
			return decisionFromBudget(fam, 0)
		case "":
			// Unknown / unspecified effort → dynamic.
			return dynamicDecision(fam)
		default:
			clamped := clampLevelToFamily(fam, level)
			return thinkingDecision{Supported: true, UseLevel: true, Level: clamped, IncludeThoughts: true}
		}
	}
	b := map25EffortToBudget(effort)
	if b == 0 {
		if fam == geminiFamily25Pro {
			// Pro rejects 0; promote to family minimum.
			min := geminiBudgetBounds(fam).min
			return thinkingDecision{Supported: true, Budget: min, IncludeThoughts: true}
		}
		return thinkingDecision{Supported: true, Budget: 0, IncludeThoughts: false}
	}
	if b < 0 {
		return dynamicDecision(fam)
	}
	return thinkingDecision{Supported: true, Budget: clampGeminiBudget(fam, b), IncludeThoughts: true}
}

func mapFamilyEffortToLevel(modelID string, fam geminiFamily, effort string) string {
	if level, ok := crossThinking.GeminiThinkingLevelForEffort(modelID, effort); ok {
		return level
	}
	if isGemini4Family(fam) {
		switch crossThinking.NormalizeEffort(effort) {
		case crossThinking.EffortNone:
			return "off"
		case crossThinking.EffortMinimal, crossThinking.EffortLow, crossThinking.EffortMedium, crossThinking.EffortHigh:
			return crossThinking.NormalizeEffort(effort)
		case crossThinking.EffortXHigh, crossThinking.EffortMax:
			return "xhigh"
		default:
			return ""
		}
	}
	return map3EffortToLevel(effort)
}

// map25EffortToBudget resolves an effort keyword to a Gemini 2.5 integer
// budget through the shared cross-protocol table (medium 8192 / high 24576).
//
// Two values intentionally keep Gemini-local semantics instead of the shared
// numbers:
//   - "none" → 0 disables thinking on the families that accept 0.
//   - "minimal" → 0 because Gemini 2.5 has no sub-1024 tier and the historical
//     behavior treated minimal as the closest thing to disabled.
//
// Unknown efforts return -1 (dynamic), matching the previous default.
func map25EffortToBudget(effort string) int32 {
	switch crossThinking.NormalizeEffort(effort) {
	case crossThinking.EffortNone:
		return 0
	case crossThinking.EffortMinimal:
		return 0
	}
	if budget, ok := crossThinking.EffortToBudget(effort); ok {
		return int32(budget)
	}
	return -1
}

// map3EffortToLevel maps the OpenAI reasoning_effort keyword to a Gemini 3.x
// thinkingLevel tier. The returned string is pre-clamp — callers should run
// it through clampLevelToFamily for sub-family restrictions. Special return
// values:
//
//	"off"                → caller should invoke the family-specific disable path
//	""                   → unknown / unspecified; caller should emit dynamic
//	"minimal".."high"    → native Gemini 3 levels
//	"xhigh" / "max"      → "high"; Gemini 3 has no tier above high, so an
//	                       OpenAI xhigh/max client still gets maximum depth
func map3EffortToLevel(effort string) string {
	switch crossThinking.NormalizeEffort(effort) {
	case crossThinking.EffortNone:
		return "off"
	case crossThinking.EffortMinimal, crossThinking.EffortLow, crossThinking.EffortMedium, crossThinking.EffortHigh:
		return crossThinking.NormalizeEffort(effort)
	case crossThinking.EffortXHigh, crossThinking.EffortMax:
		return crossThinking.EffortHigh
	}
	return ""
}

// clampLevelToFamily coerces a thinkingLevel string to one supported by the
// given Gemini 3/4 sub-family. Unknown levels are returned unchanged so that
// caller-supplied values reach the upstream (Gemini will surface the 400
// rather than this project silently rewriting).
//
//	geminiFamily3Flash : {minimal, low, medium, high}  (no coercion)
//	geminiFamily3Pro   : {low, high}                   (minimal→low, medium→high)
//	geminiFamily31Pro  : {low, medium, high}           (minimal→low)
//	geminiFamily31FlashLite : {minimal, low, medium, high}
//	geminiFamily31Image : {minimal, high}
//	geminiFamily3ProImage : {high}
//	geminiFamily3NoMinimal : {low, medium, high}       (minimal→low)
//	geminiFamilyRoboticsER2 : {minimal, low, medium, high}
//	geminiFamilyNanoBanana : {minimal, medium, high}   (low→minimal)
//	geminiFamily4      : {low, medium, high}            (minimal/xhigh→low/high)
//	geminiFamily4XHigh : {low, medium, high, xhigh}    (minimal→low)
func clampLevelToFamily(fam geminiFamily, level string) string {
	switch fam {
	case geminiFamily3Flash:
		return level
	case geminiFamilyRoboticsER2:
		switch level {
		case "minimal", "low", "medium", "high":
			return level
		case "xhigh":
			return "high"
		}
	case geminiFamilyNanoBanana:
		switch level {
		case "minimal", "low":
			return "minimal"
		case "medium":
			return "medium"
		case "high", "xhigh":
			return "high"
		}
	case geminiFamily3Pro:
		switch level {
		case "minimal", "low":
			return "low"
		case "medium", "high":
			return "high"
		}
	case geminiFamily31Pro:
		switch level {
		case "minimal", "low":
			return "low"
		case "medium":
			return "medium"
		case "high":
			return "high"
		}
	case geminiFamily31FlashLite:
		return level
	case geminiFamily31Image:
		switch level {
		case "minimal":
			return "minimal"
		case "low", "medium", "high", "xhigh":
			return "high"
		}
	case geminiFamily3ProImage:
		return "high"
	case geminiFamily3NoMinimal:
		switch level {
		case "minimal", "low":
			return "low"
		case "medium":
			return "medium"
		case "high", "xhigh":
			return "high"
		}
	case geminiFamily4:
		switch level {
		case "minimal", "low":
			return "low"
		case "medium":
			return "medium"
		case "high", "xhigh":
			return "high"
		}
	case geminiFamily4XHigh:
		switch level {
		case "minimal", "low":
			return "low"
		case "medium", "high", "xhigh":
			return level
		}
	}
	return level
}

// geminiBudgetRange captures the min/max thinkingBudget values a given
// family accepts. Values outside the range cause Gemini to return 400.
type geminiBudgetRange struct {
	min int32
	max int32
}

// geminiBudgetBounds reports the valid [min, max] for a budget-driven
// family. Called from clampGeminiBudget and the zero-budget special case
// in decisionFromBudget.
func geminiBudgetBounds(fam geminiFamily) geminiBudgetRange {
	switch fam {
	case geminiFamily25Pro:
		return geminiBudgetRange{min: 128, max: 32768}
	case geminiFamily25FlashLite:
		return geminiBudgetRange{min: 512, max: 24576}
	case geminiFamily25Flash:
		return geminiBudgetRange{min: 0, max: 24576}
	default:
		// NoThinking and Gemini 3 never reach here; guard conservatively.
		return geminiBudgetRange{min: 0, max: 32768}
	}
}

// familyDisplayName is only used for diagnostic logging.
func familyDisplayName(fam geminiFamily) string {
	switch fam {
	case geminiFamily25Flash:
		return "gemini-2.5-flash"
	case geminiFamily25FlashLite:
		return "gemini-2.5-flash-lite"
	case geminiFamily25Pro:
		return "gemini-2.5-pro"
	case geminiFamily3Flash:
		return "gemini-3-flash"
	case geminiFamily3Pro:
		return "gemini-3-pro"
	case geminiFamily31Pro:
		return "gemini-3.1-pro"
	case geminiFamily31FlashLite:
		return "gemini-3.1-flash-lite"
	case geminiFamily31Image:
		return "gemini-3.1-image"
	case geminiFamily3ProImage:
		return "gemini-3-pro-image"
	case geminiFamily3NoMinimal:
		return "gemini-3.7/3.8"
	case geminiFamilyRoboticsER2:
		return "gemini-robotics-er-2"
	case geminiFamilyNanoBanana:
		return "gemini-nano-banana-2.1"
	case geminiFamily4:
		return "gemini-4"
	case geminiFamily4XHigh:
		return "gemini-4-hydrogen/neon"
	default:
		return "gemini-unknown"
	}
}

// budgetToLevel approximates an integer thinkingBudget as a Gemini 3
// thinkingLevel tier. Used when a client carries a budget across the
// 2.5 → 3 boundary. The returned level is pre-clamp — sub-family
// restrictions are applied by clampLevelToFamily afterwards.
func budgetToLevel(b int32) string {
	return budgetToLevel64(int64(b))
}

func budgetToLevel64(b int64) string {
	switch {
	case b <= 0:
		return "minimal"
	case b <= 2048:
		return "low"
	case b <= 8192:
		return "medium"
	default:
		return "high"
	}
}

// budgetToGemini4Level maps a carried token budget onto Gemini 4's level-only
// interface. It uses the shared effort boundaries; the family clamp below
// handles models that do not support xhigh.
func budgetToGemini4Level(b int64) string {
	if b <= 0 {
		return "minimal"
	}
	if b > crossThinking.ThresholdHigh {
		return "xhigh"
	}
	return budgetToLevel64(b)
}

// clampGeminiBudget caps positive budgets to the family's accepted range.
// Gemini responds with HTTP 400 when the value is outside [min, max], so
// honouring the bounds here is what keeps the upstream call alive.
func clampGeminiBudget(fam geminiFamily, b int32) int32 {
	r := geminiBudgetBounds(fam)
	if b > r.max {
		return r.max
	}
	if b < r.min {
		return r.min
	}
	return b
}

func clampGeminiBudgetInt64(fam geminiFamily, budget int64) int64 {
	r := geminiBudgetBounds(fam)
	if budget > int64(r.max) {
		return int64(r.max)
	}
	if budget < int64(r.min) {
		return int64(r.min)
	}
	return budget
}
