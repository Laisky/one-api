package anthropic

import (
	"bytes"
	"cmp"
	"encoding/json"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// requestedInferenceKey stores the requestedInference of the dispatched body.
const requestedInferenceKey = "anthropic_requested_inference"

// requestedInference is what the dispatched request asked for. It resolves the
// parts of a response receipt the provider reports without a price modifier.
type requestedInference struct {
	// model is the requested provider model and speed its requested speed.
	model, speed string
	// longCacheWrites reports whether the request may write one-hour caches.
	longCacheWrites bool
}

// recordRequestedInference remembers the price-relevant controls of the final
// provider body for reading its receipt. Parameters: c is the request context,
// name the provider model and body the prepared JSON. It returns nothing.
func recordRequestedInference(c *gin.Context, name string, body []byte) {
	if c == nil {
		return
	}
	speed, _ := RequestedProcessing(body)
	c.Set(requestedInferenceKey, requestedInference{model: name, speed: speed, longCacheWrites: bytes.Contains(body, []byte(`"1h"`))})
}

// loadRequestedInference returns the controls recorded for the dispatched body,
// or the zero value when nothing was recorded. Parameters: c may be nil.
func loadRequestedInference(c *gin.Context) requestedInference {
	if c == nil {
		return requestedInference{}
	}
	stored, _ := c.Get(requestedInferenceKey)
	requested, _ := stored.(requestedInference)
	return requested
}

// settlementReceipts splits the response's work into parts that have their own
// price. It takes no parameters. Returns: nil when every token ran on the billed
// model and is part of the visible counters, otherwise parts that together cover
// every reported iteration exactly once, or an error for an overflowing sum.
//
// The iterations of a response run on several models: an advisor on its own
// model, attempts that declined before a fallback model answered, and the
// fallback model itself. Every reported iteration is charged at its own model's
// tariff.
func (r *httpUsageReceipt) settlementReceipts() ([]model.UsageReceipt, error) {
	answer := fallbackAnswerModel(r.iterations)
	rootModel := cmp.Or(answer, r.model)
	separate := answer != ""
	remaining := r.ordinary.tokenReceipt(false)
	remaining.Model, remaining.InferenceGeo = answer, r.geo
	remaining.Speed, remaining.SpeedAssumed = r.speedOf(answer, answer)
	var parts []model.UsageReceipt
	for index, iteration := range r.iterations {
		name := iteration.model
		if iteration.kind == iterationCompaction && name == "" {
			name = compactedModel(r.iterations[index+1:], answer)
		}
		inRoot := iteration.inRootCounters(answer)
		if inRoot && (name == "" || rootModel == "" || model.SameProviderModel(name, rootModel)) {
			continue
		}
		part := r.iterationReceipt(iteration, name, answer)
		if inRoot {
			subtractReceipt(&remaining, part)
		}
		separate = separate || inRoot || iteration.kind != iterationCompaction || part.Model != ""
		parts = append(parts, part)
	}
	if !separate {
		return nil, nil
	}
	var receipts []model.UsageReceipt
	var err error
	for _, part := range append([]model.UsageReceipt{remaining}, parts...) {
		if receipts, err = model.AppendUsageReceipt(receipts, part); err != nil {
			return nil, err
		}
	}
	return receipts, nil
}

// iterationReceipt prices the work of one iteration on its own. Parameters: iteration is
// the work, name the model that did it, or "" for the billed model, and answer the model
// whose fallback attempt answered, or "". Returns: the part to settle.
func (r *httpUsageReceipt) iterationReceipt(iteration httpUsageIteration, name, answer string) model.UsageReceipt {
	part := iteration.receipt.tokenReceipt(r.requested.longCacheWrites && iteration.kind != iterationCompaction)
	part.InferenceGeo = r.geo
	if name != "" && (answer != "" || !model.SameProviderModel(name, r.model)) {
		part.Model = name
	}
	if iteration.kind == iterationAdvisor {
		// The provider does not report the advisor's speed.
		part.Speed, part.SpeedAssumed = r.speed, true
	} else {
		part.Speed, part.SpeedAssumed = r.speedOf(name, answer)
	}
	return part
}

// speedOf returns the inference speed to price an attempt of name at, and
// whether the provider did not report it for that attempt. The root speed is
// that of the message's opening attempt. The gateway pins fallback entries of a
// fast request to standard speed (see pinFallbackSpeeds), so only the requested
// model can have run fast. Parameters: answer is the model whose fallback
// attempt answered, or empty.
func (r *httpUsageReceipt) speedOf(name, answer string) (string, bool) {
	if answer == "" || name == "" || r.model == "" || model.SameProviderModel(name, r.model) {
		return r.speed, false
	}
	if r.requested.speed != "" && r.requested.model != "" && !model.SameProviderModel(name, r.requested.model) {
		return "", false
	}
	if r.requested.speed != "" {
		return r.requested.speed, true
	}
	return r.speed, true
}

// compactedModel returns the model of the attempt a compaction iteration
// prepared: the next attempt after it. Parameters: following are the later
// iterations and answer the fallback model that answered. Returns: the model, or
// an empty string when the compaction ran on the billed model.
func compactedModel(following []httpUsageIteration, answer string) string {
	if answer == "" {
		return ""
	}
	for _, iteration := range following {
		if iteration.kind != iterationCompaction && iteration.kind != iterationAdvisor && iteration.model != "" {
			return iteration.model
		}
	}
	return answer
}

// tokenReceipt converts verified counters to a priceable part without a model,
// speed or location. Parameters: longWrites prices cache writes whose lifetime
// the provider left out as one-hour writes instead of the five-minute default.
func (r *httpUsageReceipt) tokenReceipt(longWrites bool) model.UsageReceipt {
	write5m, write1h := r.writes()
	if longWrites && r.write5m == nil && r.write1h == nil {
		write5m, write1h = 0, write5m
	}
	return model.UsageReceipt{PromptTokens: deref(r.input), CompletionTokens: deref(r.output), CachedTokens: deref(r.cached),
		CacheWrite5mTokens: write5m, CacheWrite1hTokens: write1h}
}

// subtractReceipt removes the tokens of part from total, never below zero.
func subtractReceipt(total *model.UsageReceipt, part model.UsageReceipt) {
	total.PromptTokens = max(total.PromptTokens-part.PromptTokens, 0)
	total.CompletionTokens = max(total.CompletionTokens-part.CompletionTokens, 0)
	total.CachedTokens = max(total.CachedTokens-part.CachedTokens, 0)
	total.CacheWrite5mTokens = max(total.CacheWrite5mTokens-part.CacheWrite5mTokens, 0)
	total.CacheWrite1hTokens = max(total.CacheWrite1hTokens-part.CacheWrite1hTokens, 0)
}

// RequestedProcessing returns the inference speed and location the root of a
// Claude Messages body asks for. Parameters: body is the JSON request. Returns:
// each value, empty when absent, null or not a string; validation is the
// speed policy's task.
func RequestedProcessing(body []byte) (speed, inferenceGeo string) {
	var fields struct {
		Speed        json.RawMessage `json:"speed"`
		InferenceGeo json.RawMessage `json:"inference_geo"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", ""
	}
	return jsonStringValue(fields.Speed), jsonStringValue(fields.InferenceGeo)
}

// jsonStringValue decodes raw as a JSON string and returns an empty string for
// every other value.
func jsonStringValue(raw json.RawMessage) string {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}
