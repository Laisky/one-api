package realtime

import (
	"encoding/json"
	"math"
)

// GeminiAnswerTools counts the tools that Google ran for one generateContent request, with
// the rules of a Live turn: the unique queries that the answer reports and one more, at
// least four for Maps, one use for each prompt of Gemini 2, and one use of every priced tool
// when the answer has no usage receipt. It is not safe for concurrent use.
type GeminiAnswerTools struct {
	meter geminiToolMeter
	// candidates holds the evidence of each candidate, whose searches are separate.
	candidates map[int]*geminiToolTurn
	observed   bool
	receipted  bool
	hinted     bool
}

// NewGeminiAnswerTools returns the meter of one request. Parameters: plan holds the declared
// tools and their prices.
func NewGeminiAnswerTools(plan *GeminiToolPlan) *GeminiAnswerTools {
	return &GeminiAnswerTools{meter: geminiToolMeter{plan: plan}, candidates: make(map[int]*geminiToolTurn)}
}

// Observe reads one GenerateContentResponse: a whole answer or an event of a stream.
// Parameters: message is its JSON. Returns: none; a document that cannot be read counts as
// an answer without a receipt.
func (a *GeminiAnswerTools) Observe(message []byte) {
	a.observed = true
	var answer struct {
		Candidates []struct {
			Index     int             `json:"index"`
			Content   json.RawMessage `json:"content"`
			Grounding json.RawMessage `json:"groundingMetadata"`
			URLs      json.RawMessage `json:"urlContextMetadata"`
		} `json:"candidates"`
		Usage *struct {
			Total      int64 `json:"totalTokenCount"`
			ToolPrompt int64 `json:"toolUsePromptTokenCount"`
		} `json:"usageMetadata"`
	}
	if json.Unmarshal(message, &answer) != nil {
		return
	}
	if answer.Usage != nil {
		a.receipted = a.receipted || answer.Usage.Total > 0
		a.hinted = a.hinted || answer.Usage.ToolPrompt > 0
	}
	for _, candidate := range answer.Candidates {
		// A Live turn carries the same parts and metadata under other names.
		content := make(map[string]json.RawMessage, 3)
		for name, value := range map[string]json.RawMessage{"modelTurn": candidate.Content, "groundingMetadata": candidate.Grounding, "urlContextMetadata": candidate.URLs} {
			if present(value) {
				content[name] = value
			}
		}
		encoded, err := json.Marshal(map[string]any{"serverContent": content})
		if err != nil {
			continue // raw messages of a decoded document always encode again
		}
		var event geminiToolEvent
		if json.Unmarshal(encoded, &event) != nil || event.Content == nil {
			continue
		}
		turn := a.candidates[candidate.Index]
		if turn == nil {
			turn = &geminiToolTurn{}
			a.candidates[candidate.Index] = turn
		}
		a.meter.content(turn, event, a.meter.plan.Declared())
	}
}

// Uses returns the charged uses. It takes no parameters. Returns: the uses of declared
// tools, whether they are an upper bound for an answer without a receipt, and whether an
// answer was observed at all.
func (a *GeminiAnswerTools) Uses() (uses HostedUses, estimated, observed bool) {
	for _, turn := range a.candidates {
		if a.meter.plan.chargedPerPrompt() {
			uses = uses.Max(a.meter.uses(turn, false))
			continue
		}
		uses = uses.Add(a.meter.uses(turn, false))
	}
	if !a.receipted || a.hinted && uses.IsZero() {
		uses, estimated = uses.Max(a.meter.plan.Paid()), true
	}
	// Another tool than a declared one cannot have run.
	declared := a.meter.plan.Declared()
	return uses.combine(declared, func(used, allowed int64) int64 { return min(used, allowed*math.MaxInt64) }), estimated, a.observed
}
