package adaptor

import (
	"slices"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// ThinkingControls are the reasoning controls of a Chat request in one form: Chat's
// reasoning_effort, the reasoning object and Claude's thinking. It serves the providers
// that have a switch and a token budget but no effort levels, so every effort but "none"
// means on.
type ThinkingControls struct {
	// On is nil when the caller leaves the decision to the model.
	On *bool
	// Budget is the token budget of the reasoning, 0 when the caller stated none.
	Budget int
}

// ReadThinkingControls reads the reasoning controls of a request. A thinking object
// decides over an effort level about whether the model reasons. Parameters: request is
// the canonical Chat request and pricing the catalog of the provider; a listed model
// without the "reasoning" feature gets no control, because it would refuse one. Returns:
// the controls, which are zero when the caller stated none.
func ReadThinkingControls(request *model.GeneralOpenAIRequest, pricing map[string]ModelConfig) ThinkingControls {
	if config, listed := pricing[request.Model]; listed && !slices.Contains(config.SupportedFeatures, "reasoning") {
		return ThinkingControls{}
	}
	var controls ThinkingControls
	stated := request.ReasoningEffort
	if stated == nil && request.Reasoning != nil {
		stated = request.Reasoning.Effort
	}
	if stated != nil {
		if effort := strings.ToLower(strings.TrimSpace(*stated)); effort != "" && effort != "default" {
			controls.On = new(effort != "none")
		}
	}
	if request.Thinking == nil {
		return controls
	}
	if strings.EqualFold(request.Thinking.Type, "disabled") {
		return ThinkingControls{On: new(false)}
	}
	controls.On = new(true)
	if budget := request.Thinking.BudgetTokens; budget != nil {
		controls.Budget = *budget
	}
	return controls
}
