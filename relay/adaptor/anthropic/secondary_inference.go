package anthropic

import (
	"encoding/json"
	"strings"
)

// ToolTypeAdvisor is the server tool that lets the requested model consult
// another Claude model. Its tokens are billed at the consulted model's price and
// reported as usage iterations; the tool itself has no charge.
// https://platform.claude.com/docs/en/agents-and-tools/tool-use/advisor-tool
const ToolTypeAdvisor = "advisor_20260301"

// defaultFallbackModels names, per requested model, the costliest model that
// fallbacks "default" may retry on. The provider does not publish the routing, so
// the permitted fallback models bound it; a model without an entry has none.
// https://platform.claude.com/docs/en/build-with-claude/refusals-and-fallback/reference/fallback-models
var defaultFallbackModels = map[string]string{
	"claude-fable-5-2":  "claude-fable-5-1",
	"claude-fable-5-1":  "claude-opus-5",
	"claude-fable-5":    "claude-opus-5",
	"claude-opus-5-6":   "claude-opus-5",
	"claude-opus-5-5":   "claude-opus-5",
	"claude-opus-5":     "claude-opus-4-8",
	"claude-sonnet-5-6": "claude-sonnet-5",
	"claude-sonnet-5-5": "claude-sonnet-5",
}

// RequestedAttempt is work a request may have done on another model.
type RequestedAttempt struct {
	// Model is the provider model that would do the work.
	Model string
	// MaxTokens caps one attempt's output and MaxUses the number of attempts,
	// each 0 when the request states no usable limit.
	MaxTokens, MaxUses int
	// Caching is the prompt-cache switch of an advisor's own transcript, a JSON
	// object with the lifetime of its cache writes, or empty.
	Caching json.RawMessage
}

// RequestedInference is the inference a Messages body asks for besides standard
// processing on the requested model. Quota admission reserves its price.
type RequestedInference struct {
	// Speed and InferenceGeo are the requested processing controls.
	Speed, InferenceGeo string
	// Fallbacks lists the models that may answer a declined request, in order.
	Fallbacks []RequestedAttempt
	// Advisors lists the models an advisor tool may consult.
	Advisors []RequestedAttempt
}

// InspectRequestedInference reads the price-relevant controls of a Messages
// request for quota admission. It validates nothing: a malformed control is
// ignored here and refused by ProcessingPolicy or by the provider. Parameters:
// name is the requested provider model and body the JSON request. Returns: the
// requested work, empty when body is not a JSON object.
func InspectRequestedInference(name string, body []byte) RequestedInference {
	var fields struct {
		Speed        json.RawMessage `json:"speed"`
		InferenceGeo json.RawMessage `json:"inference_geo"`
		Fallbacks    json.RawMessage `json:"fallbacks"`
		Tools        json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &fields) != nil {
		return RequestedInference{}
	}
	requested := RequestedInference{Speed: jsonStringValue(fields.Speed), InferenceGeo: jsonStringValue(fields.InferenceGeo)}
	if jsonStringValue(fields.Fallbacks) == "default" {
		if model, ok := defaultFallbackModels[strings.ToLower(strings.TrimSpace(name))]; ok {
			requested.Fallbacks = append(requested.Fallbacks, RequestedAttempt{Model: model, MaxUses: 1})
		}
	}
	for _, entry := range jsonArray(fields.Fallbacks) {
		if attempt, ok := decodeAttempt(entry); ok {
			attempt.MaxUses = 1
			requested.Fallbacks = append(requested.Fallbacks, attempt)
		}
	}
	for _, tool := range jsonArray(fields.Tools) {
		if attempt, ok := AdvisorAttempt(tool); ok {
			requested.Advisors = append(requested.Advisors, attempt)
		}
	}
	return requested
}

// jsonArray returns the elements of raw, or nil when raw is not a JSON array.
func jsonArray(raw json.RawMessage) []json.RawMessage {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	return entries
}

// AdvisorAttempt reads an advisor tool declaration. Parameters: tool is one raw
// entry of tools. Returns: the consulted model with its limits, and false when
// tool is another tool or names no model.
func AdvisorAttempt(tool json.RawMessage) (RequestedAttempt, bool) {
	var declaration struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(tool, &declaration) != nil || !strings.EqualFold(strings.TrimSpace(declaration.Type), ToolTypeAdvisor) {
		return RequestedAttempt{}, false
	}
	return decodeAttempt(tool)
}

// decodeAttempt decodes the model and limits of a fallback entry or an advisor
// declaration. Parameters: raw is its JSON object. Returns: the attempt with
// unusable limits set to 0, and false when raw names no model.
func decodeAttempt(raw json.RawMessage) (RequestedAttempt, bool) {
	var fields struct {
		Model     json.RawMessage `json:"model"`
		MaxTokens json.RawMessage `json:"max_tokens"`
		MaxUses   json.RawMessage `json:"max_uses"`
		Caching   json.RawMessage `json:"caching"`
	}
	if json.Unmarshal(raw, &fields) != nil {
		return RequestedAttempt{}, false
	}
	attempt := RequestedAttempt{Model: strings.TrimSpace(jsonStringValue(fields.Model)),
		MaxTokens: positiveJSONInt(fields.MaxTokens), MaxUses: positiveJSONInt(fields.MaxUses), Caching: fields.Caching}
	return attempt, attempt.Model != ""
}

// positiveJSONInt decodes raw as a positive integer and returns 0 for every other
// value.
func positiveJSONInt(raw json.RawMessage) int {
	var value int
	if json.Unmarshal(raw, &value) != nil {
		return 0
	}
	return max(value, 0)
}
