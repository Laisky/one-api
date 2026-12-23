package gemini

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
)

// liveThinkingRules are the documented thinking settings of one Live model.
type liveThinkingRules struct {
	// levels lists the accepted values of thinkingLevel; none means that the model decides
	// itself. The first one that is not MINIMAL and all after it reason in the background.
	levels []string
	// noBudget means that thinkingBudget is rejected.
	noBudget bool
}

// liveThinkingModels holds the models that document their settings; others keep what the
// caller sends. Source, read 2026-12-22: https://aistudio.google.com/docs/live-api/thinking.
var liveThinkingModels = map[string]liveThinkingRules{
	"gemini-3.8-live":                   {noBudget: true},
	"gemini-3.8-live-extended-thinking": {levels: []string{"LOW", "MEDIUM", "HIGH"}, noBudget: true},
	"gemini-4-live":                     {levels: []string{"MINIMAL", "LOW", "MEDIUM", "HIGH"}},
	"gemini-live-1":                     {levels: []string{"MINIMAL", "LOW", "MEDIUM", "HIGH"}, noBudget: true},
}

// accepted names the levels for a refusal. It takes no parameters.
func (r liveThinkingRules) accepted() string {
	last := len(r.levels) - 1
	return "must be " + strings.Join(r.levels[:last], ", ") + " or " + r.levels[last]
}

// always reports whether the model reasons in the background without being asked to. It
// takes no parameters.
func (r liveThinkingRules) always() bool { return len(r.levels) > 0 && r.levels[0] != "MINIMAL" }

// prepareLiveThinking checks the thinking settings of the models that document them.
// Parameters: raw is thinkingConfig and model the mapped model. Returns: the settings;
// other configured models keep their provider-native ones.
func prepareLiveThinking(raw json.RawMessage, model string) (json.RawMessage, error) {
	const path = "setup.generationConfig.thinkingConfig"
	rules, documented := liveThinkingModels[model]
	if !documented {
		return raw, nil
	}
	if len(rules.levels) == 0 {
		return nil, refuseLive(path, "cannot be set for this model, which decides itself how long to think")
	}
	thinking, err := liveObject(raw)
	if err != nil {
		return nil, err
	}
	if rules.noBudget && thinking["thinkingBudget"] != nil {
		return nil, refuseLive(path+".thinkingBudget", "cannot be set for this model; use thinkingLevel")
	}
	value := thinking["thinkingLevel"]
	if value == nil {
		if rules.always() && thinking["includeThoughts"] == nil {
			return nil, refuseLive(path+".thinkingLevel", rules.accepted())
		}
		return raw, nil
	}
	var level string
	if json.Unmarshal(value, &level) != nil || !slices.Contains(rules.levels, strings.ToUpper(level)) {
		return nil, refuseLive(path+".thinkingLevel", rules.accepted())
	}
	thinking["thinkingLevel"], _ = json.Marshal(strings.ToUpper(level))
	result, err := json.Marshal(thinking)
	return result, errors.Wrap(err, "encode Live thinking config")
}

// liveNeedsAsyncFunctions reports whether a session reasons in the background, in which the
// model never waits for a function: it rejects BLOCKING ones. Parameters: generation is the
// checked generationConfig and model the mapped model. Returns: false for models without
// documented settings.
func liveNeedsAsyncFunctions(generation json.RawMessage, model string) bool {
	rules := liveThinkingModels[model]
	if rules.always() {
		return true
	}
	var config struct {
		Thinking struct {
			Level string `json:"thinkingLevel"`
		} `json:"thinkingConfig"`
	}
	if len(rules.levels) == 0 || json.Unmarshal(generation, &config) != nil {
		return false
	}
	return config.Thinking.Level != "" && config.Thinking.Level != "MINIMAL"
}
