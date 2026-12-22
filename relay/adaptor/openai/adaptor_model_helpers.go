package openai

import (
	"maps"
	"strconv"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// extractGptVersion returns the numeric GPT major/minor version if present in the model name.
// It expects normalized lowercase model names and only parses names starting with "gpt-".
func extractGptVersion(modelName string) (float64, bool) {
	lower := normalizedModelName(modelName)
	if !strings.HasPrefix(lower, "gpt-") {
		return 0, false
	}

	remainder := strings.TrimPrefix(lower, "gpt-")
	cutIdx := strings.IndexFunc(remainder, func(r rune) bool {
		return !(r == '.' || (r >= '0' && r <= '9'))
	})
	if cutIdx == 0 {
		return 0, false
	}
	if cutIdx > 0 {
		remainder = remainder[:cutIdx]
	}

	version, err := strconv.ParseFloat(remainder, 64)
	if err != nil {
		return 0, false
	}

	return version, true
}

// legacyReasoningRejectsSystemRole reports whether modelName is one of the
// original o1-preview or o1-mini snapshots, which accept neither system nor
// developer messages (the reason the reasoning system filter was introduced),
// so their system messages are removed on every route. Parameter modelName is
// a requested or mapped model ID; matching ignores case and surrounding
// whitespace. It returns false for every later reasoning model, all of which
// accept instructions on the Responses API.
func legacyReasoningRejectsSystemRole(modelName string) bool {
	name := normalizedModelName(modelName)
	return strings.HasPrefix(name, "o1-preview") || strings.HasPrefix(name, "o1-mini")
}

// isModelSupportedReasoning checks if the model supports reasoning features.
func isModelSupportedReasoning(modelName string) bool {
	lower := normalizedModelName(modelName)
	if lower == "" {
		return false
	}

	// Preserve the existing explicit exclusion before consulting catalog metadata.
	if strings.HasPrefix(lower, "gpt-5-chat-latest") || lower == "gpt-5-chat" {
		return false
	}

	// Catalog metadata handles aliases whose names do not carry a GPT/o-series prefix,
	// such as the separately provisioned Daybreak models.
	if cfg, ok := ModelRatios[lower]; ok {
		for _, feature := range cfg.SupportedFeatures {
			if strings.EqualFold(feature, "reasoning") {
				return true
			}
		}
		if len(cfg.SupportedReasoningEfforts) > 0 || cfg.DefaultReasoningEffort != "" {
			return true
		}
	}

	// OpenAI o-series IDs are "o" followed by a version digit (o1, o3-mini,
	// o4-mini-deep-research). A bare "o" prefix also matched provider-prefixed
	// aggregator IDs such as "openai/gpt-4o-mini", whose system prompt and
	// sampling controls were then silently stripped as if they were o1.
	if isOpenAIOSeriesModel(lower) {
		return true
	}

	if version, ok := extractGptVersion(lower); ok && version >= 5 {
		return true
	}

	return false
}

// isOpenAIOSeriesModel reports whether lower is an OpenAI o-series reasoning
// ID: "o" immediately followed by a version digit. Parameters: lower is a
// trimmed, lowercased model ID. Returns: true for o1/o3/o4-style IDs only.
func isOpenAIOSeriesModel(lower string) bool {
	return len(lower) >= 2 && lower[0] == 'o' && lower[1] >= '0' && lower[1] <= '9'
}

// isWebSearchModel returns true when the upstream OpenAI model uses the web search surface.
func isWebSearchModel(modelName string) bool {
	return strings.Contains(modelName, "-search") || strings.Contains(modelName, "-search-preview")
}

func isDeepResearchModel(modelName string) bool {
	return strings.Contains(modelName, "deep-research")
}

// isMediumOnlyReasoningModel reports whether the model only accepts a single
// "medium" reasoning_effort level. The data-driven check examines
// SupportedReasoningEfforts on the ModelConfig; when the model is unknown the
// helper falls back to name-based heuristics for forward compatibility.
func isMediumOnlyReasoningModel(modelName string) bool {
	lower := normalizedModelName(modelName)
	if lower == "" {
		return false
	}

	if cfg, ok := ModelRatios[lower]; ok && len(cfg.SupportedReasoningEfforts) > 0 {
		if len(cfg.SupportedReasoningEfforts) != 1 {
			return false
		}
		return strings.EqualFold(cfg.SupportedReasoningEfforts[0], "medium")
	}

	if isOpenAIOSeriesModel(lower) {
		return true
	}

	if version, ok := extractGptVersion(lower); ok && version >= 5 {
		if strings.Contains(lower, "-chat") {
			return true
		}
	}

	return false
}

// defaultReasoningEffortForModel returns the default reasoning effort level
// for the model. Falls back to "medium" when the model config doesn't pin one.
func defaultReasoningEffortForModel(modelName string) string {
	if cfg, ok := ModelRatios[normalizedModelName(modelName)]; ok {
		if cfg.DefaultReasoningEffort != "" {
			return cfg.DefaultReasoningEffort
		}
		if len(cfg.SupportedReasoningEfforts) == 1 {
			return cfg.SupportedReasoningEfforts[0]
		}
	}
	return "medium"
}

// isReasoningEffortAllowedForModel reports whether `effort` is a permitted
// reasoning_effort value for the model. Data-driven against the model config
// when populated; falls back to name-based heuristics otherwise.
func isReasoningEffortAllowedForModel(modelName, effort string) bool {
	if effort == "" {
		return false
	}
	lowerModelName := normalizedModelName(modelName)
	normalizedEffort := strings.ToLower(strings.TrimSpace(effort))

	if cfg, ok := ModelRatios[lowerModelName]; ok && len(cfg.SupportedReasoningEfforts) > 0 {
		for _, allowed := range cfg.SupportedReasoningEfforts {
			if strings.EqualFold(allowed, normalizedEffort) {
				return true
			}
			// GPT-5.6 uses canonical "none" while legacy clients may still send "minimal".
			if normalizedEffort == "minimal" && strings.EqualFold(allowed, "none") {
				return true
			}
		}
		return false
	}

	if isDeepResearchModel(lowerModelName) || isMediumOnlyReasoningModel(lowerModelName) {
		return normalizedEffort == "medium"
	}
	switch normalizedEffort {
	case "low", "medium", "high":
		return true
	default:
		return false
	}
}

// statedReasoningEffort returns the effort that the caller asked for: the Chat member, or
// else the one of a reasoning object, which a request in the Responses format carries.
// Parameters: request is the Chat request. Returns: the effort, or nil when none is stated.
func statedReasoningEffort(request *model.GeneralOpenAIRequest) *string {
	if request.ReasoningEffort == nil && request.Reasoning != nil {
		return request.Reasoning.Effort
	}
	return request.ReasoningEffort
}

// normalizeReasoningEffortForModel returns the effort that a model accepts. Parameters:
// modelName is the model and effort the requested effort. Returns: the effort, or the
// model's default when none is requested or the model does not accept it.
func normalizeReasoningEffortForModel(modelName string, effort *string) *string {
	defaultEffort := defaultReasoningEffortForModel(modelName)
	if effort == nil {
		return stringRef(defaultEffort)
	}

	normalized := strings.ToLower(strings.TrimSpace(*effort))
	if normalized == "minimal" {
		if cfg, ok := ModelRatios[normalizedModelName(modelName)]; ok {
			for _, allowed := range cfg.SupportedReasoningEfforts {
				if strings.EqualFold(allowed, "none") {
					normalized = "none"
					break
				}
			}
		}
	}

	if !isReasoningEffortAllowedForModel(modelName, normalized) {
		return stringRef(defaultEffort)
	}
	return stringRef(normalized)
}

func stringRef(value string) *string {
	return &value
}

// ensureWebSearchTool adds the hosted web search tool to a request whose model or
// options need it, unless the caller declared one in any documented spelling.
// Parameters: request is changed in place.
func ensureWebSearchTool(request *model.GeneralOpenAIRequest) {
	for _, tool := range request.Tools {
		if _, ok := hostedSearchType(tool.Type); ok {
			return
		}
	}

	request.Tools = append(request.Tools, model.Tool{Type: "web_search"})
}

// normalizeClaudeToolChoice coerces Claude tool_choice payloads into the ChatCompletion
// format that upstream OpenAI-compatible adapters expect (type=function with function name).
func normalizeClaudeToolChoice(choice any) any {
	switch src := choice.(type) {
	case map[string]any:
		cloned := make(map[string]any, len(src))
		maps.Copy(cloned, src)

		typeVal, _ := cloned["type"].(string)
		switch strings.ToLower(typeVal) {
		case "tool":
			name, _ := cloned["name"].(string)
			var fn map[string]any
			if existing, ok := cloned["function"].(map[string]any); ok {
				fn = cloneMap(existing)
			} else {
				fn = map[string]any{}
			}
			if name != "" && fn["name"] == nil {
				fn["name"] = name
			}
			if len(fn) > 0 {
				cloned["function"] = fn
			}
			cloned["type"] = "function"
			delete(cloned, "name")
		case "function":
			if name, ok := cloned["name"].(string); ok && name != "" {
				fn, _ := cloned["function"].(map[string]any)
				if fn == nil {
					fn = map[string]any{}
				}
				if fn["name"] == nil {
					fn["name"] = name
				}
				cloned["function"] = fn
				delete(cloned, "name")
			}
		}
		return cloned
	default:
		return choice
	}
}

// cloneMap returns a shallow copy of the provided map.
func cloneMap(input map[string]any) map[string]any {
	if input == nil {
		return nil
	}
	cloned := make(map[string]any, len(input))
	maps.Copy(cloned, input)
	return cloned
}
