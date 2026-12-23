package anthropic

import (
	"cmp"
	"encoding/json"
	"slices"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// Iteration kinds with their own accounting rules. Every other kind is part of
// the root counters.
const (
	// iterationCompaction summarizes a closed context outside the root counters.
	iterationCompaction = "compaction"
	// iterationAdvisor is a sub-inference on the advisor tool's own model,
	// never part of the root counters.
	iterationAdvisor = "advisor_message"
	// iterationFallback is the attempt of a fallback model that produced the
	// returned message; the root counters then describe that model only.
	iterationFallback = "fallback_message"
)

// httpUsageIteration keeps one chronological cumulative iteration receipt.
// Parameters: kind identifies the provider iteration, model the model that ran
// it when reported, and receipt retains counters.
// This private value has no public serialization or caller-controlled authority.
type httpUsageIteration struct {
	kind    string
	model   string
	receipt httpUsageReceipt
	// updated holds the counters of this snapshot without the inherited ones.
	updated usageCounters
}

// decodeHTTPUsageIterations validates one canonical cumulative snapshot.
// Parameters: raw is usage.iterations and previous retains partial indexed fields.
// Returns: independent iteration states, or an error without partial results.
// https://platform.claude.com/docs/en/build-with-claude/compaction-threshold#understanding-usage
func decodeHTTPUsageIterations(raw json.RawMessage, previous []httpUsageIteration) ([]httpUsageIteration, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, errors.Wrap(err, "decode Claude usage iterations")
	}
	states := make([]httpUsageIteration, len(entries))
	receipts := make([]usageCounters, len(entries))
	for index, rawEntry := range entries {
		var entry struct {
			Type  string `json:"type"`
			Model string `json:"model"`
			httpUsageUpdate
		}
		if err := json.Unmarshal(rawEntry, &entry); err != nil {
			return nil, errors.Wrapf(err, "decode Claude usage iteration %d", index)
		}
		if entry.Type == "" {
			return nil, errors.Errorf("Claude usage iteration %d has no type", index)
		}
		state := httpUsageIteration{kind: entry.Type, model: entry.Model, updated: entry.counters()}
		if index < len(previous) && previous[index].kind == entry.Type &&
			(entry.Model == "" || previous[index].model == "" || previous[index].model == entry.Model) {
			state.receipt = previous[index].receipt
			state.model = cmp.Or(state.model, previous[index].model)
		}
		if err := state.receipt.applyUpdate(entry.httpUsageUpdate); err != nil {
			return nil, errors.Wrapf(err, "Claude usage iteration %d", index)
		}
		if !state.receipt.complete() {
			return nil, errors.Errorf("Claude usage iteration %d has incomplete token counters", index)
		}
		states[index], receipts[index] = state, state.receipt.usageCounters
	}
	// The billed total of a response is the sum of all its iterations.
	if _, err := sumUsageCounters(receipts); err != nil {
		return nil, err
	}
	return states, nil
}

// fallbackAnswerModel returns the model whose fallback attempt produced the
// returned message. Parameters: states are the reported iterations. Returns: the
// model, or an empty string when no fallback answered.
func fallbackAnswerModel(states []httpUsageIteration) string {
	for _, state := range slices.Backward(states) {
		if state.kind == iterationFallback {
			return state.model
		}
	}
	return ""
}

// inRootCounters reports whether the provider sums iteration into the root usage
// counters. Compaction and advisor work never is, and once a fallback model
// answered the root describes only that model's attempt.
// Parameters: answer is the fallbackAnswerModel of the response.
func (i httpUsageIteration) inRootCounters(answer string) bool {
	switch i.kind {
	case iterationCompaction, iterationAdvisor:
		return false
	default:
		return answer == "" || i.model == "" || model.SameProviderModel(i.model, answer)
	}
}

// sumUsageCounters adds independent receipts exactly once. Parameters: receipts hold
// verified counters. Returns: the totals with the cache writes by lifetime only, or an
// error for an overflowing sum.
func sumUsageCounters(receipts []usageCounters) (usageCounters, error) {
	total := usageCounters{input: new(0), output: new(0)}
	for _, receipt := range receipts {
		if receipt.write5m == nil && receipt.write1h == nil {
			receipt.write5m = receipt.creation
		}
		receipt.creation = nil
		target := total.all()
		for index, value := range receipt.all() {
			if *value == nil {
				continue
			}
			sum := deref(*target[index]) + **value
			if sum < 0 {
				return usageCounters{}, errors.New("Claude usage iteration total overflows")
			}
			*target[index] = &sum
		}
	}
	return total.updated(usageCounters{})
}

// latestHTTPUsageIterationBaseline seeds a single message iteration from root evidence.
// Parameters: previous holds indexed receipts and ordinary is the latest verified
// root aggregate. Returns: an independent slice, mapping root counters only when
// exactly one iteration is part of them; multiple components stay separate.
func latestHTTPUsageIterationBaseline(previous []httpUsageIteration, ordinary httpUsageReceipt) []httpUsageIteration {
	states := slices.Clone(previous)
	answer := fallbackAnswerModel(states)
	rootIndex := -1
	for index, state := range states {
		if !state.inRootCounters(answer) {
			continue
		}
		if rootIndex >= 0 {
			return states
		}
		rootIndex = index
	}
	if rootIndex >= 0 {
		states[rootIndex].receipt = ordinary
	}
	return states
}

// applyIterations overlays the root counters with the sum of the iterations that they
// describe. Parameters: states are the iterations of a snapshot and root the root counters
// of the same snapshot, which win where they are larger than the sum. Returns: an error for
// a contradiction, which leaves the receipt as it was. Counters that the iterations
// inherited are not new data.
func (r *httpUsageReceipt) applyIterations(states []httpUsageIteration, root usageCounters) error {
	answer := fallbackAnswerModel(states)
	var included []usageCounters
	var update usageCounters
	for _, state := range states {
		if state.inRootCounters(answer) {
			included = append(included, state.receipt.usageCounters)
			update.merge(state.updated)
		}
	}
	total, err := sumUsageCounters(included)
	if err != nil {
		return err
	}
	total.creation = new(deref(total.write5m) + deref(total.write1h))
	if deref(root.input) > deref(total.input) {
		update.input = nil
	}
	if deref(root.output) > deref(total.output) {
		update.output = nil
	}
	if deref(root.cached) > deref(total.cached) {
		update.cached = nil
	}
	if deref(root.creation) > *total.creation {
		update.creation, update.write5m, update.write1h = nil, nil, nil
	}
	sums := total.all()
	for index, value := range update.all() {
		if *value != nil {
			*value = *sums[index]
		}
	}
	counters := r.usageCounters
	// A new explicit TTL split replaces the older aggregate baseline. Omitted
	// splits and repeated aggregate-only updates still retain verified TTLs.
	if update.creation == nil && (update.write5m != nil || update.write1h != nil) {
		counters.creation = nil
	}
	if counters, err = counters.updated(update); err != nil {
		return err
	}
	r.usageCounters = counters
	return nil
}
