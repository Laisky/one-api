package anthropic

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// usageCounters are the token counters of a receipt. Nil means that the provider did not
// state a counter, which is not an explicit zero. input excludes the cache buckets, and
// creation is the total of the cache writes, which write5m and write1h split by lifetime.
type usageCounters struct {
	input, output, cached, creation, write5m, write1h *int
}

// all returns the counters in a fixed order, for reading and writing.
func (u *usageCounters) all() [6]**int {
	return [...]**int{&u.input, &u.output, &u.cached, &u.creation, &u.write5m, &u.write1h}
}

// merge replaces the counters that update states. Parameters: update holds the newer ones.
func (u *usageCounters) merge(update usageCounters) {
	target := u.all()
	for index, value := range update.all() {
		if *value != nil {
			*target[index] = *value
		}
	}
}

// writes returns the cache writes by lifetime. A total without a split belongs to the
// five-minute default.
func (u usageCounters) writes() (write5m, write1h int) {
	if u.write5m == nil && u.write1h == nil {
		return deref(u.creation), 0
	}
	return deref(u.write5m), deref(u.write1h)
}

// updated merges a cumulative update. A repeated total does not erase a split that the
// provider stated before, because that would bill one-hour writes at the cheaper
// five-minute price. Parameters: update holds the stated counters. Returns: the new
// counters, or an error for a negative one, an overflowing sum or a contradicting split.
func (u usageCounters) updated(update usageCounters) (usageCounters, error) {
	u.merge(update)
	write5m, write1h := u.writes()
	total := 0
	for _, count := range []int{deref(u.input), deref(u.output), deref(u.cached), write5m, write1h} {
		if count < 0 {
			return usageCounters{}, errors.New("Claude usage contains a negative token count")
		}
		if count > math.MaxInt-total {
			return usageCounters{}, errors.New("Claude usage token total overflows")
		}
		total += count
	}
	if u.creation != nil && write5m+write1h != *u.creation {
		return usageCounters{}, errors.New("Claude cache creation total contradicts its TTL split")
	}
	return u, nil
}

// httpUsageReceipt is the verified usage of one message. Updates are cumulative, so a
// counter that a later one omits keeps its value.
type httpUsageReceipt struct {
	usageCounters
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
	// tools tracks provider-executed tool invocations for the same message.
	tools serverToolTally
}

// httpUsageUpdate is a usage object of the provider.
type httpUsageUpdate struct {
	ServiceTier   *string `json:"service_tier"`
	Speed         *string `json:"speed"`
	InferenceGeo  *string `json:"inference_geo"`
	Input         *int    `json:"input_tokens"`
	Output        *int    `json:"output_tokens"`
	Cached        *int    `json:"cache_read_input_tokens"`
	Creation      *int    `json:"cache_creation_input_tokens"`
	CacheCreation struct {
		Write5m *int `json:"ephemeral_5m_input_tokens"`
		Write1h *int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	ServerToolUse json.RawMessage `json:"server_tool_use"`
	Iterations    json.RawMessage `json:"iterations"`
}

// counters returns the token counters that the update states.
func (u *httpUsageUpdate) counters() usageCounters {
	return usageCounters{input: u.Input, output: u.Output, cached: u.Cached,
		creation: u.Creation, write5m: u.CacheCreation.Write5m, write1h: u.CacheCreation.Write1h}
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
		ordinary.usageCounters = usageCounters{}
	}
	if err := ordinary.applyUpdate(update); err != nil {
		return err
	}
	if reported {
		if r.ordinary == nil {
			baseline = ordinary
		}
		var err error
		if iterations, err = decodeHTTPUsageIterations(update.Iterations, latestHTTPUsageIterationBaseline(r.iterations, baseline)); err != nil {
			return err
		}
		// Canonical message counters seed the cumulative ordinary component;
		// omitted indexed cache fields retain independently verified root data.
		if err := ordinary.applyIterations(iterations, update.counters()); err != nil {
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
	visible := []usageCounters{ordinary.usageCounters}
	for _, iteration := range iterations {
		if iteration.kind == iterationCompaction {
			visible = append(visible, iteration.receipt.usageCounters)
		}
	}
	next := ordinary
	var err error
	if next.usageCounters, err = sumUsageCounters(visible); err != nil {
		return err
	}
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

// applyUpdate merges one ordinary usage object without its iterations. Parameters: update
// is the cumulative object. Returns: an error, which leaves the receipt as it was.
func (r *httpUsageReceipt) applyUpdate(update httpUsageUpdate) error {
	tools, err := parseServerToolUse(update.ServerToolUse)
	if err != nil {
		return err
	}
	counters, err := r.updated(update.counters())
	if err != nil {
		return err
	}
	r.usageCounters = counters
	r.tools = r.tools.withReceipts(tools)
	if update.ServiceTier != nil {
		r.serviceTier = *update.ServiceTier
	}
	r.speed = model.CostlierProcessing(r.speed, update.Speed)
	r.geo = model.CostlierProcessing(r.geo, update.InferenceGeo)
	return nil
}

// snapshot returns the last verified token receipt, or nil when no counters
// were reported. It returns a fresh value so clients cannot mutate the state.
func (r *httpUsageReceipt) snapshot() *model.Usage {
	if r.usageCounters == (usageCounters{}) {
		return nil
	}
	write5m, write1h := r.writes()
	usage := &model.Usage{
		PromptTokens: deref(r.input), CompletionTokens: deref(r.output),
		CacheWrite5mTokens: write5m, CacheWrite1hTokens: write1h,
		ServiceTier: r.serviceTier, Speed: r.speed, InferenceGeo: r.geo,
		// Messages input_tokens never counts cache reads or writes, whatever the
		// model is called (Claude, or another model served over Messages).
		PromptCache:        model.PromptCacheExcluded,
		SettlementReceipts: slices.Clone(r.settlement),
	}
	if cached := deref(r.cached); cached > 0 {
		usage.PromptTokensDetails = &model.UsagePromptTokensDetails{CachedTokens: cached}
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage
}

// complete reports whether the provider stated both input and output tokens.
func (r *httpUsageReceipt) complete() bool { return r.input != nil && r.output != nil }
