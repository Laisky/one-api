package quota

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	modelcfg "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	billingratio "github.com/Laisky/one-api/relay/billing/ratio"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// legacyEmbeddingPromptCost is the pre-change settlement formula, kept verbatim
// as the reference that receipts without non-text request evidence must match.
func legacyEmbeddingPromptCost(promptTokens int, details *relaymodel.UsagePromptTokensDetails, cfg *adaptor.EmbeddingPricingConfig, groupRatio float64, fallbackTokenPrice float64) (float64, bool) {
	if cfg == nil || !cfg.HasData() || details == nil {
		return 0, false
	}
	hasDetailedUsage := details.TextTokens > 0 || details.ImageTokens > 0 || details.AudioTokens > 0 ||
		details.VideoTokens > 0 || details.DocumentTokens > 0 || details.ImageCount > 0 || details.AudioSeconds > 0 ||
		details.VideoFrames > 0 || details.DocumentPages > 0
	if !hasDetailedUsage {
		return 0, false
	}
	textRatio := cfg.TextTokenRatio
	if textRatio == 0 {
		if groupRatio == 0 {
			textRatio = 0
		} else {
			textRatio = fallbackTokenPrice / groupRatio
		}
	}
	imageRatio := resolveEmbeddingTokenRatio(cfg.ImageTokenRatio, textRatio)
	audioRatio := resolveEmbeddingTokenRatio(cfg.AudioTokenRatio, textRatio)
	videoRatio := resolveEmbeddingTokenRatio(cfg.VideoTokenRatio, textRatio)
	documentRatio := resolveEmbeddingTokenRatio(cfg.DocumentTokenRatio, textRatio)
	counted := max(details.TextTokens, 0) + max(details.ImageTokens, 0) +
		max(details.AudioTokens, 0) + max(details.VideoTokens, 0) + max(details.DocumentTokens, 0)
	remaining := max(promptTokens-counted, 0)
	cost := float64(max(details.TextTokens, 0))*textRatio*groupRatio +
		float64(max(details.ImageTokens, 0))*imageRatio*groupRatio +
		float64(max(details.AudioTokens, 0))*audioRatio*groupRatio +
		float64(max(details.VideoTokens, 0))*videoRatio*groupRatio +
		float64(max(details.DocumentTokens, 0))*documentRatio*groupRatio +
		float64(remaining)*documentRatio*groupRatio
	if details.ImageTokens == 0 && details.ImageCount > 0 && cfg.UsdPerImage > 0 {
		cost += float64(details.ImageCount) * cfg.UsdPerImage * billingratio.QuotaPerUsd * groupRatio
	}
	if details.AudioTokens == 0 && details.AudioSeconds > 0 && cfg.UsdPerAudioSecond > 0 {
		cost += details.AudioSeconds * cfg.UsdPerAudioSecond * billingratio.QuotaPerUsd * groupRatio
	}
	if details.VideoTokens == 0 && details.VideoFrames > 0 && cfg.UsdPerVideoFrame > 0 {
		cost += float64(details.VideoFrames) * cfg.UsdPerVideoFrame * billingratio.QuotaPerUsd * groupRatio
	}
	if details.DocumentPages > 0 && cfg.UsdPerDocumentPage > 0 {
		cost += float64(details.DocumentPages) * cfg.UsdPerDocumentPage * billingratio.QuotaPerUsd * groupRatio
	}
	return cost, true
}

// TestComputeEmbeddingPromptCostMatchesLegacyWithoutMediaEvidence verifies
// that a receipt without non-text request evidence settles bit-identically to
// the historical formula across randomized blocks, details and group ratios.
func TestComputeEmbeddingPromptCostMatchesLegacyWithoutMediaEvidence(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261124, 631))
	pick := func(values ...float64) float64 { return values[rng.IntN(len(values))] }
	for i := range 20000 {
		cfg := &adaptor.EmbeddingPricingConfig{
			TextTokenRatio: pick(0, 0.1, 0.35, 1.7), ImageTokenRatio: pick(0, 0.45, 3.3),
			AudioTokenRatio: pick(0, 6.5), VideoTokenRatio: pick(0, 12, 0.07), DocumentTokenRatio: pick(0, 0.9),
			UsdPerImage: pick(0, 0.00012), UsdPerAudioSecond: pick(0, 0.00016), UsdPerVideoFrame: pick(0, 0.00079),
			UsdPerDocumentPage: pick(0, 0.003),
		}
		details := &relaymodel.UsagePromptTokensDetails{
			TextTokens: rng.IntN(5000) - 50, ImageTokens: rng.IntN(3) * rng.IntN(4000), AudioTokens: rng.IntN(2) * rng.IntN(900),
			VideoTokens: rng.IntN(2) * rng.IntN(9000), DocumentTokens: rng.IntN(2) * rng.IntN(300),
			ImageCount: rng.IntN(3), AudioSeconds: float64(rng.IntN(40)) / 3, VideoFrames: rng.IntN(5), DocumentPages: rng.IntN(3),
		}
		if rng.IntN(5) == 0 {
			details = nil
		}
		prompt := rng.IntN(20000)
		group := pick(0, 1, 0.3, 2.5)
		fallback := pick(0.07, 0.1, 1.3) * group
		want, wantOK := legacyEmbeddingPromptCost(prompt, details, cfg, group, fallback)
		got, upper, gotOK := computeEmbeddingPromptCost(prompt, details, cfg, group, fallback, 0)
		require.Equal(t, wantOK, gotOK, "case %d", i)
		require.Equal(t, math.Float64bits(want), math.Float64bits(got), "case %d", i)
		require.False(t, upper, "case %d", i)
	}
}

// TestPlanEmbeddingPromptUnattributedTokens verifies the shared rule prices
// tokens a receipt does not attribute at the highest modality price the
// request could incur, flags it, and keeps the flat price when no block or
// no higher price exists.
func TestPlanEmbeddingPromptUnattributedTokens(t *testing.T) {
	block := &adaptor.EmbeddingPricingConfig{TextTokenRatio: 1, ImageTokenRatio: 4, VideoTokenRatio: 9}
	image := relaymodel.EmbeddingInputImage
	for _, tc := range []struct {
		name    string
		prompt  int
		details *relaymodel.UsagePromptTokensDetails
		cfg     *adaptor.EmbeddingPricingConfig
		present relaymodel.EmbeddingInputModalities
		ok      bool
		cost    float64
		upper   bool
	}{
		{name: "no_details_image", prompt: 100, cfg: block, present: image, ok: true, cost: 400, upper: true},
		{name: "no_details_video_and_image", prompt: 100, cfg: block, present: image | relaymodel.EmbeddingInputVideo, ok: true, cost: 900, upper: true},
		{name: "no_details_text_only", prompt: 100, cfg: block, ok: false},
		{name: "no_block", prompt: 100, present: image, ok: false},
		{name: "no_higher_price", prompt: 100, cfg: &adaptor.EmbeddingPricingConfig{TextTokenRatio: 1}, present: image, ok: false},
		{name: "remaining_image", prompt: 100, details: &relaymodel.UsagePromptTokensDetails{TextTokens: 10}, cfg: block, present: image, ok: true, cost: 10 + 90*4, upper: true},
		{name: "remaining_text_only_legacy", prompt: 100, details: &relaymodel.UsagePromptTokensDetails{TextTokens: 10}, cfg: block, ok: true, cost: 100},
		{name: "attributed", prompt: 100, details: &relaymodel.UsagePromptTokensDetails{TextTokens: 10, ImageTokens: 90}, cfg: block, present: image, ok: true, cost: 10 + 90*4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, ok := PlanEmbeddingPrompt(tc.prompt, tc.details, tc.cfg, 1, tc.present)
			require.Equal(t, tc.ok, ok)
			if !ok {
				return
			}
			require.Equal(t, tc.upper, plan.UpperBound)
			cost, upper, ok := computeEmbeddingPromptCost(tc.prompt, tc.details, tc.cfg, 2, 2, tc.present)
			require.True(t, ok)
			require.Equal(t, tc.upper, upper)
			require.InDelta(t, tc.cost*2, cost, 1e-9)
		})
	}
	_, upper, ok := computeEmbeddingPromptCost(100, nil, block, 0, 0, image)
	require.True(t, ok)
	require.False(t, upper, "a free group never reports an upper-bound charge")
}

// TestComputeFlagsUnattributedEmbeddingReceipt verifies Compute reports the
// upper-bound reason for an image request whose receipt has no breakdown and
// leaves text-only receipts unflagged and flat.
func TestComputeFlagsUnattributedEmbeddingReceipt(t *testing.T) {
	configs := map[string]modelcfg.ModelConfigLocal{"m": {Ratio: 1, Embedding: &modelcfg.EmbeddingPricingLocal{TextTokenRatio: 1, ImageTokenRatio: 3}}}
	input := ComputeInput{ModelName: "m", ModelRatio: 1, GroupRatio: 1, ChannelModelConfigs: configs, RequestTime: time.Now().UTC()}
	input.Usage = &relaymodel.Usage{PromptTokens: 1000, EmbeddingMedia: &relaymodel.EmbeddingMediaItems{Images: 1}}
	result := Compute(input)
	require.EqualValues(t, 3000, result.TotalQuota)
	require.Equal(t, EmbeddingUpperBoundReason, result.UpperBoundReason)
	input.Usage = &relaymodel.Usage{PromptTokens: 1000}
	result = Compute(input)
	require.EqualValues(t, 1000, result.TotalQuota)
	require.Empty(t, result.UpperBoundReason)
}

// TestEstimateEmbeddingAdmission verifies the reservation: text-only requests
// keep the historical Compute price plus a model-ratio buffer, media items
// reserve their allowance at their modality price with the buffer at the
// highest applicable price, and per-unit-only blocks top the hold up to the
// unit allowance.
func TestEstimateEmbeddingAdmission(t *testing.T) {
	at := time.Now().UTC()
	tokenBlock := map[string]modelcfg.ModelConfigLocal{"m": {Ratio: 1, Embedding: &modelcfg.EmbeddingPricingLocal{TextTokenRatio: 1, ImageTokenRatio: 3}}}
	unitBlock := map[string]modelcfg.ModelConfigLocal{"m": {Ratio: 1, Embedding: &modelcfg.EmbeddingPricingLocal{TextTokenRatio: 1, UsdPerImage: 0.1}}}
	input := func(configs map[string]modelcfg.ModelConfigLocal, usage *relaymodel.Usage) ComputeInput {
		return ComputeInput{Usage: usage, ModelName: "m", ModelRatio: 1, GroupRatio: 2, ChannelModelConfigs: configs, RequestTime: at}
	}

	textOnly := EmbeddingAdmissionUsage(10, nil)
	require.Equal(t, &relaymodel.Usage{PromptTokens: 10, TotalTokens: 10}, textOnly)
	require.EqualValues(t, Compute(input(tokenBlock, textOnly)).TotalQuota+500*1*2, EstimateEmbeddingAdmission(input(tokenBlock, textOnly), 500))

	images := EmbeddingAdmissionUsage(10, &relaymodel.EmbeddingMediaItems{Images: 2})
	require.Equal(t, 10+2*EmbeddingImageTokenAllowance, images.PromptTokens)
	require.EqualValues(t, (10+2*EmbeddingImageTokenAllowance*3)*2+500*3*2, EstimateEmbeddingAdmission(input(tokenBlock, images), 500))

	// Unclassified items stay unattributed and reserve the largest allowance at the highest price.
	unknown := EmbeddingAdmissionUsage(0, &relaymodel.EmbeddingMediaItems{Unknown: 1})
	require.Equal(t, EmbeddingVideoTokenAllowance, unknown.PromptTokens)
	require.EqualValues(t, EmbeddingVideoTokenAllowance*3*2+500*3*2, EstimateEmbeddingAdmission(input(tokenBlock, unknown), 500))

	// A per-image USD price above the token allowance tops the hold up to it.
	unitUsd := 2 * 0.1 * billingratio.QuotaPerUsd * 2
	tokenQuota := float64(2*EmbeddingImageTokenAllowance) * 1 * 2
	require.EqualValues(t, int64(10*2+tokenQuota)+int64(math.Ceil(unitUsd-tokenQuota))+500*2, EstimateEmbeddingAdmission(input(unitBlock, images), 500))

	// Provider-measured items settle from their measured tokens: no unit top-up.
	measured := EmbeddingAdmissionUsage(10, &relaymodel.EmbeddingMediaItems{Images: 2})
	measured.EmbeddingMedia.Measured = true
	require.EqualValues(t, int64(10*2+tokenQuota)+500*2, EstimateEmbeddingAdmission(input(unitBlock, measured), 500))

	// Without a block every modality has the flat price.
	require.EqualValues(t, (10+2*EmbeddingImageTokenAllowance)*2+500*2, EstimateEmbeddingAdmission(input(nil, images), 500))
}

// TestComputeEmbeddingUnattributedUsesApplicableTariff verifies that request
// evidence narrows the prices for an incomplete receipt without repricing
// attributed tokens or receipts with no request evidence.
func TestComputeEmbeddingUnattributedUsesApplicableTariff(t *testing.T) {
	configs := map[string]modelcfg.ModelConfigLocal{"m": {Ratio: 1, Embedding: &modelcfg.EmbeddingPricingLocal{
		TextTokenRatio: 1, ImageTokenRatio: 3, DocumentTokenRatio: 10,
	}}}
	at := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		media  *relaymodel.EmbeddingMediaItems
		prompt int
		group  float64
		want   int64
		upper  bool
	}{
		{name: "text_and_image", media: &relaymodel.EmbeddingMediaItems{Images: 1}, prompt: 100, group: 1, want: 260, upper: true},
		{name: "document_present", media: &relaymodel.EmbeddingMediaItems{Images: 1, Documents: 1}, prompt: 100, group: 1, want: 680, upper: true},
		{name: "unknown_may_be_document", media: &relaymodel.EmbeddingMediaItems{Unknown: 1}, prompt: 100, group: 1, want: 680, upper: true},
		{name: "legacy_no_input_evidence", prompt: 100, group: 1, want: 680},
		{name: "complete_breakdown", media: &relaymodel.EmbeddingMediaItems{Images: 1}, prompt: 40, group: 1, want: 80},
		{name: "free_group", media: &relaymodel.EmbeddingMediaItems{Images: 1}, prompt: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			usage := &relaymodel.Usage{PromptTokens: tc.prompt, EmbeddingMedia: tc.media,
				PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{TextTokens: 20, ImageTokens: 20}}
			got := Compute(ComputeInput{Usage: usage, ModelName: "m", ModelRatio: 1, GroupRatio: tc.group,
				ChannelModelConfigs: configs, RequestTime: at})
			require.Equal(t, tc.want, got.TotalQuota)
			if tc.upper {
				require.Equal(t, EmbeddingUpperBoundReason, got.UpperBoundReason)
			} else {
				require.Empty(t, got.UpperBoundReason)
			}
		})
	}
}
