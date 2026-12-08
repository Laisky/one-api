package quota_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// usageSemanticsProvider prices every test model identically, so a billed
// difference between two names can only come from how the receipt is read.
func usageSemanticsProvider(models ...string) *stubQuotaAdaptor {
	pricing := map[string]adaptor.ModelConfig{}
	for _, name := range models {
		pricing[name] = adaptor.ModelConfig{Ratio: 3, CompletionRatio: 5, CachedInputRatio: 0.3, CacheWrite5mRatio: 3.75}
	}
	return &stubQuotaAdaptor{pricing: pricing}
}

// computeUsageSemantics bills usage under modelName with the shared pricing.
func computeUsageSemantics(provider *stubQuotaAdaptor, modelName string, usage *relaymodel.Usage) quotautil.ComputeResult {
	return quotautil.Compute(quotautil.ComputeInput{Usage: usage, ModelName: modelName, GroupRatio: 1, PricingAdaptor: provider})
}

// TestComputeFoldedClaudeWireReceiptBillsCacheOnce parses a Claude Messages
// body with the shared response observer, which folds cache reads and writes
// into PromptTokens, and requires the bill to equal the native Anthropic
// receipt's: every cache token charged once, whatever the model is called.
func TestComputeFoldedClaudeWireReceiptBillsCacheOnce(t *testing.T) {
	t.Parallel()
	const body = `{"type":"message","usage":{"input_tokens":100,"output_tokens":10,"cache_read_input_tokens":1000,"cache_creation_input_tokens":200}}`
	native := &relaymodel.Usage{
		PromptTokens:        100,
		CompletionTokens:    10,
		PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: 1000},
		CacheWrite5mTokens:  200,
	}
	// Anthropic semantics: 100 input + 1000 cache reads + 200 cache writes + 10 output.
	const want = int64(100*3 + 1000*0.3 + 200*3.75 + 10*3*5)
	for _, modelName := range []string{"claude-sonnet-5-5", "glm-4.6"} {
		t.Run(modelName, func(t *testing.T) {
			t.Parallel()
			provider := usageSemanticsProvider(modelName)
			folded := relaymodel.ParseResponseUsage([]byte(body), 0, nil)
			require.Equal(t, 1300, folded.PromptTokens, "the observer reports OpenAI semantics")
			require.Equal(t, want, computeUsageSemantics(provider, modelName, folded).TotalQuota)
			if modelName == "claude-sonnet-5-5" {
				require.Equal(t, want, computeUsageSemantics(provider, modelName, native).TotalQuota)
			}
		})
	}
}
