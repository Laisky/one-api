package anthropic_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// iterationJSON encodes one usage.iterations entry; an empty model is omitted as
// the provider does for its own message iterations.
func iterationJSON(kind, modelName string, n tokens) string {
	entry := strings.TrimPrefix(usageJSON(n, ""), "{")
	if modelName != "" {
		entry = fmt.Sprintf(`"model":%q,%s`, modelName, entry)
	}
	return fmt.Sprintf(`{"type":%q,%s`, kind, entry)
}

// iterationsMember returns the usage member that lists entries.
func iterationsMember(entries ...string) string {
	return `,"iterations":[` + strings.Join(entries, ",") + `]`
}

// sum adds two token bucket sets.
func (n tokens) sum(other tokens) tokens {
	return tokens{n.input + other.input, n.write5m + other.write5m, n.write1h + other.write1h, n.cached + other.cached, n.output + other.output}
}

// TestIterationsAreBilledAtTheirOwnModel settles responses whose provider work
// ran on several models. The root counters describe only the answer, so every
// advisor call, compaction and declined attempt must be charged on top, each at
// the price of the model that ran it, while the client keeps the provider's own
// counters.
func TestIterationsAreBilledAtTheirOwnModel(t *testing.T) {
	t.Parallel()
	const (
		executor = "claude-sonnet-5-6"
		advisor  = "claude-opus-5-6"
		declined = "claude-fable-5-2"
		answer   = "claude-opus-4-8"
	)
	first := tokens{input: 412, output: 89}
	second := tokens{input: 1348, cached: 412, output: 442}
	advice := tokens{input: 823, write5m: 300, cached: 70, output: 1612}
	refused := tokens{input: 5000, write5m: 700, write1h: 900, cached: 1100, output: 37}
	answered := tokens{input: 5100, write5m: 1700, cached: 200, output: 640}
	compacted := tokens{input: 18000, output: 3500}
	price := func(name string, n tokens) float64 { return claudeListPrices[name].cost(n) }

	for _, tc := range []struct {
		name string
		// requested is the billed model, responded the model the provider names.
		requested, responded string
		// root are the final root counters and opening the message_start ones.
		root, opening tokens
		openingModel  string
		iterations    []string
		geoFactor     float64
		extra         string
		want          float64
	}{
		{name: "advisor on another model", requested: executor, responded: executor, root: first.sum(second), opening: tokens{input: 412},
			iterations: []string{iterationJSON("message", "", first), iterationJSON("advisor_message", advisor, advice), iterationJSON("message", "", second)},
			want:       price(executor, first.sum(second)) + price(advisor, advice)},
		{name: "advisor on the executor's model", requested: advisor, responded: advisor, root: first, opening: tokens{input: 412},
			iterations: []string{iterationJSON("message", "", first), iterationJSON("advisor_message", advisor, advice)},
			want:       price(advisor, first.sum(advice))},
		{name: "advisor with a dated model name", requested: executor, responded: executor, root: first, opening: tokens{input: 412},
			iterations: []string{iterationJSON("message", "", first), iterationJSON("advisor_message", advisor+"-20261221", advice)},
			want:       price(executor, first) + price(advisor, advice)},
		{name: "advisor in a priced location", requested: executor, responded: executor, root: first, opening: tokens{input: 412},
			extra: `,"inference_geo":"us"`, geoFactor: 1.1,
			iterations: []string{iterationJSON("message", "", first), iterationJSON("advisor_message", advisor, advice)},
			want:       price(executor, first) + price(advisor, advice)},
		{name: "compaction on the billed model", requested: executor, responded: executor, root: second, opening: tokens{input: 1348, cached: 412},
			iterations: []string{iterationJSON("compaction", "", compacted), iterationJSON("message", "", second)},
			want:       price(executor, second.sum(compacted))},
		{name: "fallback answered before any output", requested: declined, responded: answer, root: answered, opening: tokens{input: 5100, write5m: 1700, cached: 200},
			iterations: []string{iterationJSON("message", declined, refused), iterationJSON("fallback_message", answer, answered)},
			want:       price(declined, refused) + price(answer, answered)},
		{name: "fallback answered after partial output", requested: declined, responded: answer, root: answered,
			opening: tokens{input: 5000, write5m: 700, write1h: 900, cached: 1100, output: 1}, openingModel: declined,
			iterations: []string{iterationJSON("message", declined, refused), iterationJSON("fallback_message", answer, answered)},
			want:       price(declined, refused) + price(answer, answered)},
		{name: "fallback chosen for the whole conversation", requested: declined, responded: answer, root: answered, opening: tokens{input: 5100, write5m: 1700, cached: 200},
			iterations: []string{iterationJSON("fallback_message", answer, answered)},
			want:       price(answer, answered)},
		{name: "fallback answered through a server tool loop", requested: declined, responded: answer, root: first.sum(answered), opening: tokens{input: 412},
			iterations: []string{iterationJSON("message", declined, refused), iterationJSON("message", answer, first), iterationJSON("fallback_message", answer, answered)},
			want:       price(declined, refused) + price(answer, first.sum(answered))},
		{name: "second fallback answered", requested: declined, responded: answer, root: answered, opening: tokens{input: 5100, write5m: 1700, cached: 200},
			iterations: []string{iterationJSON("message", declined, refused), iterationJSON("message", "claude-opus-5", advice), iterationJSON("fallback_message", answer, answered)},
			want:       price(declined, refused) + price("claude-opus-5", advice) + price(answer, answered)},
		{name: "root counters above the listed iterations", requested: executor, responded: executor, root: second, opening: tokens{input: 1348, cached: 412},
			iterations: []string{iterationJSON("message", executor, tokens{})},
			want:       price(executor, second)},
		{name: "empty iteration list", requested: executor, responded: executor, root: second, opening: tokens{input: 1348, cached: 412},
			want: price(executor, second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.geoFactor == 0 {
				tc.geoFactor = 1
			}
			if tc.openingModel == "" {
				tc.openingModel = tc.responded
			}
			final := usageJSON(tc.root, tc.extra+iterationsMember(tc.iterations...))
			delta := fmt.Sprintf(`{"input_tokens":%d,"output_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d%s}`,
				tc.root.input, tc.root.output, tc.root.cached, tc.root.write5m+tc.root.write1h, iterationsMember(tc.iterations...))
			for shape, message := range map[string]string{
				"buffered": bufferedMessage(tc.responded, final),
				"streamed": streamedMessage(tc.openingModel, usageJSON(tc.opening, tc.extra), delta),
			} {
				for _, native := range []bool{true, false} {
					usage, body := relayClaudeReceipt(t, tc.requested, message, native)
					result := settleClaudeUsage(tc.requested, usage)
					// Each separately priced part rounds up on its own.
					parts := float64(max(len(usage.SettlementReceipts), 1))
					require.GreaterOrEqual(t, float64(result.TotalQuota), tc.want*tc.geoFactor-1e-6, "%s native=%t", shape, native)
					require.LessOrEqual(t, float64(result.TotalQuota), tc.want*tc.geoFactor+parts+1e-6, "%s native=%t", shape, native)
					require.False(t, result.UnpricedUsage)
					if native {
						require.Equal(t, len(tc.iterations) > 0, strings.Contains(body, `"iterations":[{`), "the client keeps the provider's breakdown")
						require.Equal(t, strings.Count(message, `"advisor_message"`), strings.Count(body, `"advisor_message"`))
					}
				}
			}
			// The converted client sees the answer's own counters, plus the
			// compaction that prepared it as before.
			_, body := relayClaudeReceipt(t, tc.requested, bufferedMessage(tc.responded, final), false)
			var chat struct {
				Usage struct {
					Prompt     int `json:"prompt_tokens"`
					Completion int `json:"completion_tokens"`
				} `json:"usage"`
			}
			require.NoError(t, json.Unmarshal([]byte(body), &chat))
			visible := tc.root
			if strings.HasPrefix(tc.name, "compaction") {
				visible = visible.sum(compacted)
			}
			require.Equal(t, visible.input, chat.Usage.Prompt)
			require.Equal(t, visible.output, chat.Usage.Completion)
		})
	}
}

// TestIterationOfUnknownModelIsChargedAtTheHighestPrice requires work of a model
// without a known price to be charged at the costliest catalog price for its
// token mix, never below the requested model, and labelled as an estimate.
func TestIterationOfUnknownModelIsChargedAtTheHighestPrice(t *testing.T) {
	t.Parallel()
	root, advice := tokens{input: 1000, output: 10}, tokens{input: 2000, output: 3000}
	usage, _ := relayClaudeReceipt(t, "claude-sonnet-5-6", bufferedMessage("claude-sonnet-5-6",
		usageJSON(root, iterationsMember(iterationJSON("message", "", root), iterationJSON("advisor_message", "claude-unlisted-9", advice)))), true)
	result := settleClaudeUsage("claude-sonnet-5-6", usage)
	require.True(t, result.UnpricedUsage)
	// Claude Opus 4 ($15/$75) is the most expensive listed model.
	highest := claudeListPrice{input: 15, output: 75}.cost(advice)
	require.InDelta(t, claudeListPrices["claude-sonnet-5-6"].cost(root)+highest, float64(result.TotalQuota), 2)
}
