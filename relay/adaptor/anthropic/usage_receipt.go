package anthropic

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// httpUsageReceipt tracks presence as well as values. A missing receipt is
// not an explicit zero-cost receipt; omitted fields in cumulative deltas must
// not erase earlier counts. input_tokens excludes cache buckets on Claude.
type httpUsageReceipt struct {
	// ordinary validates root counters independently from canonical iterations.
	ordinary   *httpUsageReceipt
	iterations []httpUsageIteration
	// settlement holds the separately priced parts, see settlementReceipts.
	settlement []model.UsageReceipt
	// model is the model the provider names on the message whose root counters
	// these are; requested is what the gateway asked for.
	model       string
	requested   requestedInference
	serviceTier string
	// speed and geo are the reported inference speed and location.
	speed, geo string
	input      *int
	output     *int
	cached     *int
	creation   *int
	write5m    *int
	write1h    *int
	// tools tracks provider-executed tool invocations for the same message.
	tools serverToolTally
}

type httpUsageUpdate struct {
	ServiceTier   *string              `json:"service_tier"`
	Speed         *string              `json:"speed"`
	InferenceGeo  *string              `json:"inference_geo"`
	Input         *int                 `json:"input_tokens"`
	Output        *int                 `json:"output_tokens"`
	Cached        *int                 `json:"cache_read_input_tokens"`
	Creation      *int                 `json:"cache_creation_input_tokens"`
	CacheCreation *cacheCreationUpdate `json:"cache_creation"`
	ServerToolUse json.RawMessage      `json:"server_tool_use"`
	Iterations    json.RawMessage      `json:"iterations"`
}

// cacheCreationUpdate splits the cache writes by lifetime.
type cacheCreationUpdate struct {
	Write5m *int `json:"ephemeral_5m_input_tokens"`
	Write1h *int `json:"ephemeral_1h_input_tokens"`
}

// apply validates and atomically merges an upstream cumulative usage object.
// Invalid, negative, or overflowing counters leave the previous receipt intact.
func (r *httpUsageReceipt) apply(raw json.RawMessage) error {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	var update httpUsageUpdate
	if err := json.Unmarshal(raw, &update); err != nil {
		return errors.Wrap(err, "decode Claude usage receipt")
	}
	// Root totals exclude compaction and other models' work. Keep their
	// validation state separate so a repeated root aggregate cannot contradict
	// a canonical iteration TTL sum.
	ordinary := *r
	if r.ordinary != nil {
		ordinary = *r.ordinary
	}
	ordinary.ordinary, ordinary.iterations = nil, nil
	ordinary.tools = r.tools
	baseline := ordinary
	iterations := r.iterations
	reported := !emptyJSONList(update.Iterations)
	if reported && fallbackAnswerModel(r.iterations) == "" && bytes.Contains(update.Iterations, []byte(iterationFallback)) {
		// A fallback took over after message_start: from here on the root counters
		// describe the answering attempt only and no longer accumulate the first.
		ordinary.input, ordinary.output, ordinary.cached = nil, nil, nil
		ordinary.creation, ordinary.write5m, ordinary.write1h = nil, nil, nil
	}
	if err := ordinary.applyCounters(update); err != nil {
		return err
	}
	if reported {
		if r.ordinary == nil {
			baseline = ordinary
		}
		var err error
		iterations, err = decodeHTTPUsageIterations(update.Iterations, latestHTTPUsageIterationBaseline(r.iterations, baseline))
		if err != nil {
			return err
		}
		// Canonical message counters seed the cumulative ordinary component;
		// omitted indexed cache fields retain independently verified root data.
		if err := applyHTTPUsageIterationComponent(&ordinary, iterations, update); err != nil {
			return err
		}
	}
	if len(iterations) == 0 {
		*r = ordinary
		return nil
	}
	// The visible totals are the answer plus the compaction that prepared it.
	// Cumulative root counters replace only the answer's work, so compaction
	// token and cache buckets stay independent, including one-hour TTLs.
	visible := []httpUsageReceipt{ordinary}
	for _, iteration := range iterations {
		if iteration.kind == iterationCompaction {
			visible = append(visible, iteration.receipt)
		}
	}
	next, err := sumHTTPUsageReceipts(visible)
	if err != nil {
		return err
	}
	next.model, next.requested, next.tools = ordinary.model, ordinary.requested, ordinary.tools
	next.serviceTier, next.speed, next.geo = ordinary.serviceTier, ordinary.speed, ordinary.geo
	next.ordinary, next.iterations = &ordinary, iterations
	if next.settlement, err = next.settlementReceipts(); err != nil {
		return err
	}
	*r = next
	return nil
}

// emptyJSONList reports whether raw is absent, null or an empty array.
func emptyJSONList(raw json.RawMessage) bool {
	compact := bytes.Join(bytes.Fields(raw), nil)
	return len(compact) == 0 || bytes.Equal(compact, []byte("null")) || bytes.Equal(compact, []byte("[]"))
}

// applyCounters validates one ordinary usage update without interpreting iterations.
// Parameters: update contains optional cumulative counters. Returns: an error
// without mutating the receiver when counters or TTL splits are invalid.
func (r *httpUsageReceipt) applyCounters(update httpUsageUpdate) error {
	toolCounters, err := parseServerToolUse(update.ServerToolUse)
	if err != nil {
		return err
	}
	next := *r
	if update.ServiceTier != nil {
		next.serviceTier = *update.ServiceTier
	}
	next.speed = model.CostlierProcessing(next.speed, update.Speed)
	next.geo = model.CostlierProcessing(next.geo, update.InferenceGeo)
	pairs := [][2]**int{{&next.input, &update.Input}, {&next.output, &update.Output}, {&next.cached, &update.Cached}, {&next.creation, &update.Creation}}
	if update.CacheCreation != nil {
		pairs = append(pairs, [2]**int{&next.write5m, &update.CacheCreation.Write5m}, [2]**int{&next.write1h, &update.CacheCreation.Write1h})
	}
	for _, pair := range pairs {
		value := *pair[1]
		if value == nil {
			continue
		}
		if *value < 0 {
			return errors.New("Claude usage contains a negative token count")
		}
		*pair[0] = value
	}
	// A repeated aggregate does not erase a previously reported TTL split.
	// Otherwise a final total-only delta could silently rebill one-hour writes
	// at the cheaper five-minute price.
	sum := 0
	values := []*int{next.input, next.output, next.cached}
	if next.write5m != nil || next.write1h != nil {
		values = append(values, next.write5m, next.write1h)
	} else {
		values = append(values, next.creation)
	}
	for _, v := range values {
		if count(v) > math.MaxInt-sum {
			return errors.New("Claude usage token total overflows")
		}
		sum += count(v)
	}
	if next.creation != nil && (next.write5m != nil || next.write1h != nil) &&
		count(next.write5m)+count(next.write1h) != *next.creation {
		return errors.New("Claude cache creation total contradicts its TTL split")
	}
	next.tools = next.tools.withReceipts(toolCounters)
	*r = next
	return nil
}

// count returns the value of a counter, 0 for one that was not reported.
func count(counter *int) int {
	if counter == nil {
		return 0
	}
	return *counter
}

// complete reports whether the provider stated both input and output tokens.
func (r *httpUsageReceipt) complete() bool { return r.input != nil && r.output != nil }

// snapshot returns the last verified token receipt, or nil when no counters
// were reported. It returns a fresh value so clients cannot mutate the state.
func (r *httpUsageReceipt) snapshot() *model.Usage {
	if r.input == nil && r.output == nil && r.cached == nil && r.creation == nil && r.write5m == nil && r.write1h == nil {
		return nil
	}
	// Messages input_tokens never counts cache reads or writes, whatever the
	// model is called (Claude, or another model served over Messages).
	tokens := r.tokenReceipt(false)
	usage := &model.Usage{ServiceTier: r.serviceTier, Speed: r.speed, InferenceGeo: r.geo, PromptCache: model.PromptCacheExcluded,
		PromptTokens: tokens.PromptTokens, CompletionTokens: tokens.CompletionTokens, TotalTokens: tokens.PromptTokens + tokens.CompletionTokens,
		CacheWrite5mTokens: tokens.CacheWrite5mTokens, CacheWrite1hTokens: tokens.CacheWrite1hTokens,
		SettlementReceipts: slices.Clone(r.settlement)}
	if tokens.CachedTokens > 0 {
		usage.PromptTokensDetails = &model.UsagePromptTokensDetails{CachedTokens: tokens.CachedTokens}
	}
	return usage
}
