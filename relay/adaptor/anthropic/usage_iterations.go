package anthropic

import (
	"encoding/json"
	"math"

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
	// updated records presence in this snapshot rather than inherited counters.
	updated httpUsageUpdate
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
	receipts := make([]httpUsageReceipt, len(entries))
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
		state := httpUsageIteration{kind: entry.Type, model: entry.Model, updated: entry.httpUsageUpdate}
		if index < len(previous) && previous[index].kind == entry.Type &&
			(entry.Model == "" || previous[index].model == "" || previous[index].model == entry.Model) {
			state.receipt = previous[index].receipt
			if state.model == "" {
				state.model = previous[index].model
			}
		}
		if err := state.receipt.applyCounters(entry.httpUsageUpdate); err != nil {
			return nil, errors.Wrapf(err, "Claude usage iteration %d", index)
		}
		if state.receipt.input == nil || state.receipt.output == nil {
			return nil, errors.Errorf("Claude usage iteration %d has incomplete token counters", index)
		}
		states[index], receipts[index] = state, state.receipt
	}
	// The billed total of a response is the sum of all its iterations.
	if _, err := sumHTTPUsageReceipts(receipts); err != nil {
		return nil, err
	}
	return states, nil
}

// fallbackAnswerModel returns the model whose fallback attempt produced the
// returned message. Parameters: states are the reported iterations. Returns: the
// model, or an empty string when no fallback answered.
func fallbackAnswerModel(states []httpUsageIteration) string {
	for index := len(states) - 1; index >= 0; index-- {
		if states[index].kind == iterationFallback {
			return states[index].model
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

// addHTTPUsageIterationCounter sums a present nonnegative count with overflow checks.
// Parameters: target owns the running total and value is a verified counter.
// Returns: an error without changing target when the canonical sum would overflow.
func addHTTPUsageIterationCounter(target **int, value *int) error {
	if value == nil {
		return nil
	}
	previous := count(*target)
	if *value < 0 || *value > math.MaxInt-previous {
		return errors.New("Claude usage iteration total overflows")
	}
	sum := previous + *value
	*target = &sum
	return nil
}

// sumHTTPUsageReceipts adds independent token and cache receipts exactly once.
// Parameters: receipts contain already validated counters and TTL splits.
// Returns: canonical totals, normalizing aggregate-only writes to the existing
// five-minute default, or an error before exposing an overflowing sum.
func sumHTTPUsageReceipts(receipts []httpUsageReceipt) (httpUsageReceipt, error) {
	input, output := 0, 0
	total := httpUsageReceipt{input: &input, output: &output}
	for _, receipt := range receipts {
		for _, pair := range [][2]**int{
			{&total.input, &receipt.input},
			{&total.output, &receipt.output},
			{&total.cached, &receipt.cached},
		} {
			if err := addHTTPUsageIterationCounter(pair[0], *pair[1]); err != nil {
				return httpUsageReceipt{}, err
			}
		}
		write5m, write1h := receipt.write5m, receipt.write1h
		if write5m == nil && write1h == nil {
			write5m = receipt.creation
		}
		if err := addHTTPUsageIterationCounter(&total.write5m, write5m); err != nil {
			return httpUsageReceipt{}, err
		}
		if err := addHTTPUsageIterationCounter(&total.write1h, write1h); err != nil {
			return httpUsageReceipt{}, err
		}
	}
	if err := total.applyCounters(httpUsageUpdate{}); err != nil {
		return httpUsageReceipt{}, err
	}
	return total, nil
}

// latestHTTPUsageIterationBaseline seeds a single message iteration from root evidence.
// Parameters: previous holds indexed receipts and ordinary is the latest verified
// root aggregate. Returns: an independent slice, mapping root counters only when
// exactly one iteration is part of them; multiple components stay separate.
func latestHTTPUsageIterationBaseline(previous []httpUsageIteration, ordinary httpUsageReceipt) []httpUsageIteration {
	states := append([]httpUsageIteration(nil), previous...)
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

// applyHTTPUsageIterationComponent overlays explicitly reported message counters.
// Parameters: ordinary retains cumulative root evidence, states carry current
// indexed field presence and root is the root update of the same snapshot, whose
// larger counters win over a smaller indexed sum. Returns: an atomic error for
// contradictions without treating inherited fields as new data.
func applyHTTPUsageIterationComponent(ordinary *httpUsageReceipt, states []httpUsageIteration, root httpUsageUpdate) error {
	answer := fallbackAnswerModel(states)
	var included []httpUsageReceipt
	// input to write1h report which counters the indexed components state.
	var input, output, cached, creation, write5m, write1h bool
	for _, state := range states {
		if !state.inRootCounters(answer) {
			continue
		}
		included = append(included, state.receipt)
		updated := state.updated
		input, output = input || updated.Input != nil, output || updated.Output != nil
		cached, creation = cached || updated.Cached != nil, creation || updated.Creation != nil
		if split := updated.CacheCreation; split != nil {
			write5m, write1h = write5m || split.Write5m != nil, write1h || split.Write1h != nil
		}
	}
	total, err := sumHTTPUsageReceipts(included)
	if err != nil {
		return err
	}
	// overlay returns a sum that the components state, nil for one below the root counter.
	overlay := func(stated bool, sum, reported *int) *int {
		if !stated || count(reported) > count(sum) {
			return nil
		}
		return sum
	}
	writes := count(total.write5m) + count(total.write1h)
	update := httpUsageUpdate{
		Input:    overlay(input, total.input, root.Input),
		Output:   overlay(output, total.output, root.Output),
		Cached:   overlay(cached, total.cached, root.Cached),
		Creation: overlay(creation, &writes, root.Creation),
	}
	if (write5m || write1h) && count(root.Creation) <= writes {
		update.CacheCreation = &cacheCreationUpdate{Write5m: overlay(write5m, total.write5m, nil), Write1h: overlay(write1h, total.write1h, nil)}
	}
	next := *ordinary
	// A new explicit TTL split replaces the older aggregate baseline. Omitted
	// splits and repeated aggregate-only updates still retain verified TTLs.
	if update.CacheCreation != nil && update.Creation == nil {
		next.creation = nil
	}
	if err := next.applyCounters(update); err != nil {
		return err
	}
	*ordinary = next
	return nil
}
