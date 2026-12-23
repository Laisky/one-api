package controller

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	rmodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// TestRealtimeReceiptSettlementBoundary ensures the production controller does
// not apply its legacy full-price audio surcharge on top of receipt pricing.
func TestRealtimeReceiptSettlementBoundary(t *testing.T) {
	t.Parallel()
	ledger := realtime.NewLedger()
	require.NoError(t, ledger.Observe([]byte(`{"type":"response.done","response":{"id":"cached","usage":{"input_tokens":1000000,"output_tokens":0,"input_token_details":{"audio_tokens":1000000,"cached_tokens":1000000,"cached_tokens_details":{"audio_tokens":1000000}}}}}`)))
	usage := &rmodel.Usage{Realtime: ledger, PromptTokens: 1000000,
		PromptTokensDetails: &rmodel.UsagePromptTokensDetails{AudioTokens: 1000000, CachedTokens: 1000000}}
	input := quota.ComputeInput{Usage: usage, ModelName: "gpt-realtime", ModelRatio: 2, GroupRatio: 1, PricingAdaptor: &openai.Adaptor{}}
	result := computeRealtimeSessionQuota(input, nil)
	require.Empty(t, result.BillingIssues)
	require.Equal(t, int64(200000), result.TotalQuota) // $0.40/1M, not $28.40/1M
	require.Zero(t, usage.ToolsCost)
	require.Equal(t, result, computeRealtimeSessionQuota(input, nil))
	require.True(t, realtimeReceiptMetadata(usage, result)["realtime_billing_complete"].(bool))
	result.BillingIssues = []string{"missing response receipt"}
	require.False(t, realtimeReceiptMetadata(usage, result)["realtime_billing_complete"].(bool))
}

// TestRealtimeReceiptZeroTokenSettlement preserves legacy behavior without
// treating idle connections or duration-billed transcription as missing usage.
func TestRealtimeReceiptZeroTokenSettlement(t *testing.T) {
	t.Parallel()
	require.True(t, retainRealtimeEstimate(nil))
	require.True(t, retainRealtimeEstimate(&rmodel.Usage{}))
	ledger := realtime.NewLedger()
	usage := &rmodel.Usage{Realtime: ledger}
	require.False(t, retainRealtimeEstimate(usage))
	input := quota.ComputeInput{Usage: usage, ModelName: "gpt-realtime", ModelRatio: 2, GroupRatio: 1, PricingAdaptor: &openai.Adaptor{}}
	require.Zero(t, computeRealtimeSessionQuota(input, nil).TotalQuota)
	ledger.Records = []realtime.Record{{Model: "whisper-1", Duration: true, Seconds: 12.5}}
	result := computeRealtimeSessionQuota(input, nil)
	require.Empty(t, result.BillingIssues)
	require.Equal(t, int64(625), result.TotalQuota)
	require.Zero(t, result.PromptTokens+result.CompletionTokens)
	require.False(t, retainRealtimeEstimate(usage))
}

// TestRealtimeSettlementCoversEveryUnsettledResponse checks the charge for responses
// without final usage: the receipts or one estimate for each started response, whichever is
// more, and one estimate on top for each response the provider never acknowledged. The
// receipts are worth 2,000 quota, and a huge estimate saturates instead of overflowing.
func TestRealtimeSettlementCoversEveryUnsettledResponse(t *testing.T) {
	t.Parallel()
	const receipt = `{"type":"response.done","response":{"id":"paid","usage":{"input_tokens":1000,"output_tokens":0,"input_token_details":{"text_tokens":1000}}}}`
	for _, tc := range []struct {
		name                  string
		started, unanswered   int
		group                 float64
		estimate, want, count int64
	}{
		{"settled", 0, 0, 1, 1234, 2000, 0},
		{"one_started", 1, 0, 1, 1234, 2000, 0},
		{"two_started", 2, 0, 1, 1234, 2468, 0},
		{"one_unanswered", 0, 1, 1, 1234, 3234, 1},
		{"three_unanswered", 0, 3, 1, 1234, 5702, 3},
		{"started_and_unanswered", 2, 2, 1, 1234, 4936, 2},
		{"free_group", 2, 2, 0, 1234, 0, 0},
		{"no_estimate", 1, 1, 1, 0, 2000, 1},
		{"saturated", 2, 1024, 1, math.MaxInt64 / 2, math.MaxInt64, 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ledger := realtime.NewLedger()
			require.NoError(t, ledger.Observe([]byte(receipt)))
			for i := range tc.started {
				require.NoError(t, ledger.Observe(fmt.Appendf(nil, `{"type":"response.created","response":{"id":"open%d"}}`, i)))
			}
			ledger.Unacknowledged = tc.unanswered
			ledger.Finish()
			got, metadata := prepareRealtimeReceiptSettlement(quota.ComputeInput{ModelName: "gpt-realtime", ModelRatio: 2, GroupRatio: tc.group,
				PricingAdaptor: &openai.Adaptor{}, Usage: &rmodel.Usage{Realtime: ledger}}, tc.estimate, nil)
			require.Equal(t, tc.want, got.TotalQuota)
			if tc.count == 0 {
				require.NotContains(t, metadata, "realtime_unacknowledged_responses")
				return
			}
			require.EqualValues(t, tc.count, metadata["realtime_unacknowledged_responses"])
			require.EqualValues(t, 2000, metadata["realtime_observed_quota"])
		})
	}
}

// TestRealtimeReceiptMetadataMarksUnattributedPricing verifies that a complete
// receipt with unknown input or output modality is labeled as priced at the dearest one.
// Parameters: t is the test handle. Returns: none.
func TestRealtimeReceiptMetadataMarksUnattributedPricing(t *testing.T) {
	t.Parallel()
	for _, tokens := range []realtime.Tokens{
		{Input: 1, Unallocated: 1},
		{Output: 1, OutputUnallocated: 1},
	} {
		ledger := realtime.NewLedger()
		ledger.Records = []realtime.Record{{Tokens: tokens}}
		metadata := realtimeReceiptMetadata(&rmodel.Usage{Realtime: ledger}, quota.ComputeResult{})
		require.Equal(t, true, metadata["realtime_pricing_upper_bound"])
		require.NotContains(t, metadata, "realtime_pricing_lower_bound")
		require.Equal(t, true, metadata["realtime_billing_complete"])
	}
}

// TestRealtimeReceiptVideoOutputBounds proves that explicitly labelled VIDEO output
// priced by video.output_token_ratio marks no bound, that unlabelled output is an upper
// bound, and that an unpriced video output is a lower bound. Parameters: t is the test
// handle. Returns: none.
func TestRealtimeReceiptVideoOutputBounds(t *testing.T) {
	t.Parallel()
	ledger := realtime.NewLedger()
	ledger.Records = []realtime.Record{{Tokens: realtime.Tokens{Input: 100, Text: 100, Output: 1000, OutputUnallocated: 1000, OutputVideo: 1000}}}
	metadata := realtimeReceiptMetadata(&rmodel.Usage{Realtime: ledger}, quota.ComputeResult{})
	require.NotContains(t, metadata, "realtime_pricing_lower_bound")
	require.NotContains(t, metadata, "realtime_pricing_upper_bound", "priced video output is exact")

	ledger.Records = []realtime.Record{{Tokens: realtime.Tokens{Input: 100, Text: 100, Output: 1000, OutputUnallocated: 1000, OutputVideo: 400}}}
	metadata = realtimeReceiptMetadata(&rmodel.Usage{Realtime: ledger}, quota.ComputeResult{})
	require.Equal(t, true, metadata["realtime_pricing_upper_bound"], "the unlabelled remainder costs the dearest rate")

	ledger.Records = []realtime.Record{{Tokens: realtime.Tokens{Input: 100, Text: 100, Output: 1000, OutputUnallocated: 1000, OutputVideo: 1000}}}
	metadata = realtimeReceiptMetadata(&rmodel.Usage{Realtime: ledger}, quota.ComputeResult{UnpricedUsage: true})
	require.Equal(t, true, metadata["realtime_pricing_lower_bound"], "unpriced video output stays a lower bound")
}
