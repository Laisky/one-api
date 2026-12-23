package quota_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/realtime"
)

// residencyCase is one kind of price that quota.Compute charges.
type residencyCase struct {
	name  string
	input quotautil.ComputeInput
	// standard is the charge without a surcharge, derived from the USD price.
	standard int64
}

// residencyCases returns one receipt per kind of price: tokens, a context tier,
// embedding modalities and units, a flat generation, and session time.
func residencyCases() []residencyCase {
	at := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	generation := adaptor.ModelConfig{CompletionRatio: 1, PerCall: &adaptor.PerCallPricingConfig{UsdPerThousandCalls: 40},
		PricingProvenance: &adaptor.PricingProvenance{State: adaptor.TariffStatePaid, Unit: adaptor.TariffUnitGeneration, Source: "https://example.test/tariff", VerifiedAt: "2026-10-05"}}
	configs := map[string]model.ModelConfigLocal{
		"tokens": {Ratio: 1, CompletionRatio: 5, CachedInputRatio: 0.1, Tiers: []model.ModelRatioTierLocal{{Ratio: 2, CompletionRatio: 4, InputTokenThreshold: 5_000}}},
		"tiered": {Ratio: 1, ServiceTiers: map[string]model.ServiceTierPricingLocal{"priority": {Multiplier: 2}}},
		"embed":  {Ratio: 1, Embedding: &model.EmbeddingPricingLocal{TextTokenRatio: 1, ImageTokenRatio: 2, UsdPerAudioSecond: 0.001}},
	}
	input := func(name string, usage relaymodel.Usage) quotautil.ComputeInput {
		return quotautil.ComputeInput{ModelName: name, ModelRatio: 1, GroupRatio: 1, ChannelModelConfigs: configs, RequestTime: at, Usage: &usage}
	}
	live := func(record realtime.Record) quotautil.ComputeInput {
		out := nativeLiveReceiptInput("gpt-live-1.1", record)
		out.RequestTime = at
		return out
	}
	fast := input("tiered", relaymodel.Usage{PromptTokens: 1_000, ServiceTier: "priority"})
	flat := input("music", relaymodel.Usage{PromptTokens: 10})
	flat.PricingAdaptor = &stubQuotaAdaptor{pricing: map[string]adaptor.ModelConfig{"music": generation}}
	return []residencyCase{
		// 800 + 200*0.1 + 100*5 = 1,320.
		{"tokens", input("tokens", relaymodel.Usage{PromptTokens: 1_000, CompletionTokens: 100, PromptCache: relaymodel.PromptCacheIncluded,
			PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: 200}}), 1_320},
		// 5,000*2 + 100*8 = 10,800.
		{"context tier", input("tokens", relaymodel.Usage{PromptTokens: 5_000, CompletionTokens: 100}), 10_800},
		// 1,000 tokens at twice the standard rate.
		{"processing tier", fast, 2_000},
		// 500 text + 500 image tokens at ratio 2 = 1,500.
		{"embedding modality", input("embed", relaymodel.Usage{PromptTokens: 1_000,
			PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: 500, ImageTokens: 500}}), 1_500},
		// 1,000 tokens + 10 s at $0.001 = 1,000 + 5,000.
		{"embedding unit", input("embed", relaymodel.Usage{PromptTokens: 1_000,
			PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: 1_000, AudioSeconds: 10}}), 6_000},
		// $40 per thousand calls = $0.04.
		{"generation", flat, 20_000},
		// 60 s at $0.05/min + 60 s standby at $0.02/min = $0.07.
		{"session time", live(realtime.Record{Duration: true, Seconds: 60, PausedSeconds: 60}), 35_000},
	}
}

// TestComputeSurchargesEveryPrice proves the regional surcharge covers every kind
// of price exactly once and leaves a provider-independent tool cost alone.
func TestComputeSurchargesEveryPrice(t *testing.T) {
	t.Parallel()
	for _, tc := range residencyCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.InDelta(t, tc.standard, quotautil.Compute(tc.input).TotalQuota, 1, "standard charge")
			regional := tc.input
			regional.ResidencyMultiplier = 1.1
			require.InDelta(t, float64(tc.standard)*1.1, float64(quotautil.Compute(regional).TotalQuota), 1)
			regional.GroupRatio = 2
			require.InDelta(t, float64(tc.standard)*2.2, float64(quotautil.Compute(regional).TotalQuota), 1, "with a group ratio")
			regional.GroupRatio = 0
			require.Zero(t, quotautil.Compute(regional).TotalQuota, "a free group stays free")
			tools := *tc.input.Usage
			tools.ToolsCost = 7
			regional.GroupRatio, regional.Usage = 1, &tools
			require.InDelta(t, float64(tc.standard)*1.1+7, float64(quotautil.Compute(regional).TotalQuota), 1, "tool cost is already priced")
		})
	}
}

// TestResidencyIsRecordedOnce proves the settled ratios an auditor multiplies by
// the group ratio include the surcharge, and that split receipts pay it once.
func TestResidencyIsRecordedOnce(t *testing.T) {
	t.Parallel()
	input := residencyCases()[0].input
	input.ResidencyMultiplier = 1.1
	result := quotautil.Compute(input)
	require.InDelta(t, 1.1, result.UsedModelRatio, 1e-9)
	require.InDelta(t, 1.1, result.ProcessingMultiplier, 1e-9)

	split := *input.Usage
	split.SettlementReceipts = []relaymodel.UsageReceipt{{PromptTokens: 1_000}, {CompletionTokens: 100}}
	input.Usage = &split
	require.InDelta(t, 1_650, float64(quotautil.Compute(input).TotalQuota), 2, "1,000 + 500, surcharged once")
}

// TestSplitReceiptPaysItsOwnModelResidency proves that a part another model produced,
// such as a fallback or an advisor, follows that model's surcharge whether the billed
// model pays one or not.
func TestSplitReceiptPaysItsOwnModelResidency(t *testing.T) {
	t.Parallel()
	const exempt, surcharged = "gpt-4.1", "gpt-6-sol"
	residency := func(name string) float64 {
		if name == surcharged {
			return 1.1
		}
		return 1
	}
	for _, tc := range []struct{ billed, worked string }{{exempt, surcharged}, {surcharged, exempt}} {
		price := model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1}
		input := quotautil.ComputeInput{ModelName: tc.billed, ModelRatio: 1, GroupRatio: 2, PricingAdaptor: &openai.Adaptor{},
			RequestTime:         time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
			ChannelModelConfigs: map[string]model.ModelConfigLocal{exempt: price, surcharged: price},
			ResidencyMultiplier: residency(tc.billed), ModelResidency: residency,
			Usage: &relaymodel.Usage{SettlementReceipts: []relaymodel.UsageReceipt{{Model: tc.billed, PromptTokens: 10_000}, {Model: tc.worked, PromptTokens: 100_000}}}}
		want := 2 * (10_000*residency(tc.billed) + 100_000*residency(tc.worked))
		require.InDelta(t, want, float64(quotautil.Compute(input).TotalQuota), 2, "%s billed, %s worked", tc.billed, tc.worked)
	}
}

// TestEmbeddingAdmissionIsSurcharged proves the hold of a regional embedding
// request, including its media top-up and buffer, covers the surcharge.
func TestEmbeddingAdmissionIsSurcharged(t *testing.T) {
	t.Parallel()
	for _, media := range []*relaymodel.EmbeddingMediaItems{nil, {Audios: 1}, {Unknown: 1}} {
		input := residencyCases()[4].input
		input.Usage = quotautil.EmbeddingAdmissionUsage(1_000, media)
		standard := quotautil.EstimateEmbeddingAdmission(input, 500)
		require.Positive(t, standard)
		input.ResidencyMultiplier = 1.1
		require.InDelta(t, float64(standard)*1.1, float64(quotautil.EstimateEmbeddingAdmission(input, 500)), 3)
	}
}

// TestRealtimeRecordPaysItsOwnModelResidency proves that a record of another model,
// such as input transcription, follows that model's surcharge instead of the
// session model's.
func TestRealtimeRecordPaysItsOwnModelResidency(t *testing.T) {
	t.Parallel()
	surcharged := func(name string) float64 {
		if name == "gpt-realtime-2.1" {
			return 1.1
		}
		return 1
	}
	charge := func(session, record string, residency func(string) float64) int64 {
		ledger := realtime.NewLedger()
		ledger.Records = []realtime.Record{{Model: record, Tokens: realtime.Tokens{Input: 100_000, Text: 100_000}}}
		input := quotautil.ComputeInput{ModelName: session, ModelRatio: 1, GroupRatio: 1, PricingAdaptor: &openai.Adaptor{},
			RequestTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC), Usage: &relaymodel.Usage{Realtime: ledger}, ModelResidency: residency}
		if residency != nil {
			input.ResidencyMultiplier = residency(session)
		}
		return quotautil.Compute(input).TotalQuota
	}
	exempt := charge("gpt-realtime-2.1", "gpt-realtime-mini", nil)
	require.Positive(t, exempt)
	require.Equal(t, exempt, charge("gpt-realtime-2.1", "gpt-realtime-mini", surcharged))
	standard := charge("gpt-realtime", "gpt-realtime-2.1", nil)
	require.InDelta(t, float64(standard)*1.1, float64(charge("gpt-realtime", "gpt-realtime-2.1", surcharged)), 1)
}
