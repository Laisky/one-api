package controller

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Laisky/zap"
	"github.com/Laisky/zap/zapcore"
	"github.com/Laisky/zap/zaptest/observer"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/logger"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// outputMediaRequest returns a request context and meta for actual on a channel with
// one optional price entry, and the logs that billing writes. Parameters: channel is
// the channel type, group the group ratio and local the channel's entry for actual.
func outputMediaRequest(t *testing.T, channel int, actual string, group float64, local *dbmodel.ModelConfigLocal) (*gin.Context, *metalib.Meta, *observer.ObservedLogs) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	core, logs := observer.New(zapcore.DebugLevel)
	gmw.SetLogger(c, logger.Logger.WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core { return core })))
	c.Set(ctxkey.ChannelRatio, group)
	record := &dbmodel.Channel{Id: 1, Type: channel}
	if local != nil {
		require.NoError(t, record.SetModelPriceConfigs(map[string]dbmodel.ModelConfigLocal{actual: *local}))
	}
	c.Set(ctxkey.ChannelModel, record)
	return c, &metalib.Meta{ActualModelName: actual, OriginModelName: actual, ChannelType: channel,
		APIType: channeltype.ToAPIType(channel), StartTime: time.Now().UTC()}, logs
}

// settleOutputMedia applies the image and video charges and prices the receipt as
// settlement does. Parameters: c and meta come from outputMediaRequest, group is the
// group ratio and usage the provider's receipt, which is updated. Returns: the quota.
func settleOutputMedia(t *testing.T, c *gin.Context, meta *metalib.Meta, group float64, usage *relaymodel.Usage) int64 {
	t.Helper()
	applyOutputImageCharges(c, &usage, meta)
	applyOutputVideoCharges(c, &usage, meta)
	ratios, configs := getChannelModelPricingFromContext(c)
	channel, ok := c.MustGet(ctxkey.ChannelModel).(*dbmodel.Channel)
	require.True(t, ok)
	provider := resolvePricingAdaptor(meta)
	modelRatio := provider.GetModelRatio(meta.ActualModelName)
	if ratio := ratios[meta.ActualModelName]; ratio > 0 {
		modelRatio = ratio
	}
	return quotautil.Compute(quotautil.ComputeInput{
		Usage: usage, ModelName: meta.ActualModelName, ModelRatio: modelRatio, ChannelModelRatio: ratios, GroupRatio: group,
		ChannelModelConfigs: configs, ChannelCompletionRatio: channel.GetCompletionRatioFromConfigsWithContext(context.Background()),
		PricingAdaptor: provider, RequestTime: meta.StartTime,
	}).TotalQuota
}

// TestOutputImageWithoutExactPrice verifies that images of a chat answer whose price is
// not known exactly cost the model's dearest known price and are labeled, that images
// inside the receipt's tokens are not charged twice, and that free stays free.
func TestOutputImageWithoutExactPrice(t *testing.T) {
	const custom = "operator-image-model"
	tokens := &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4}
	// 100 prompt tokens and 10 completion tokens at ratio 2 and completion ratio 4.
	const textQuota = 100*2 + 10*2*4
	for _, tc := range []struct {
		name    string
		channel int
		actual  string
		group   float64
		local   *dbmodel.ModelConfigLocal
		images  int
		receipt relaymodel.Usage
		want    int64
		reason  string // BillingUpperBoundReason
		warn    bool
	}{
		{name: "priced image stays exact", channel: channeltype.OpenAI, actual: custom, group: 1, images: 2,
			local: &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4, Image: &dbmodel.ImagePricingLocal{PricePerImageUsd: 0.04}},
			want:  textQuota + 40000},
		{name: "default size missing in the operator's table", channel: channeltype.OpenAI, actual: custom, group: 1, images: 1,
			local: &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4, Image: &dbmodel.ImagePricingLocal{PricePerImageUsd: 0.04, DefaultSize: "2048x2048",
				SizeMultipliers: map[string]float64{"1024x1024": 1, "4096x4096": 3}, QualityMultipliers: map[string]float64{"standard": 1, "hd": 2}}},
			want: textQuota + 120000, reason: "output_image_tier_not_in_price_table", warn: true},
		{name: "default quality missing in the operator's matrix", channel: channeltype.OpenAI, actual: custom, group: 1.5, images: 1,
			local: &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4, Image: &dbmodel.ImagePricingLocal{PricePerImageUsd: 0.04, DefaultSize: "1024x1024", DefaultQuality: "auto",
				QualitySizeMultipliers: map[string]map[string]float64{"low": {"1024x1024": 0.5}, "high": {"1024x1024": 2, "1536x1024": 2.5}}}},
			want: textQuota*3/2 + 75000, reason: "output_image_tier_not_in_price_table", warn: true},
		{name: "no media price and no image tokens in the receipt", channel: channeltype.OpenAI, actual: custom, group: 1, images: 1, local: tokens,
			want: 100*2 + 3780*2*4, reason: "output_image_tokens_not_reported", warn: true},
		{name: "two images", channel: channeltype.OpenAI, actual: custom, group: 1, images: 2, local: tokens,
			want: 100*2 + 2*3780*2*4, reason: "output_image_tokens_not_reported", warn: true},
		{name: "thinking tokens do not count as image tokens", channel: channeltype.OpenAI, actual: custom, group: 1, images: 1, local: tokens,
			receipt: relaymodel.Usage{PromptTokens: 100, CompletionTokens: 5010, CompletionTokensDetails: &relaymodel.UsageCompletionTokensDetails{ReasoningTokens: 5000}},
			want:    100*2 + (5000+3780)*2*4, reason: "output_image_tokens_not_reported", warn: true},
		{name: "receipt counts the image tokens", channel: channeltype.OpenAI, actual: custom, group: 1, images: 1, local: tokens,
			receipt: relaymodel.Usage{PromptTokens: 100, CompletionTokens: 1130, CandidateImageTokens: 1120},
			want:    100*2 + 1130*2*4},
		{name: "receipt already exceeds the largest image", channel: channeltype.OpenAI, actual: custom, group: 1, images: 1, local: tokens,
			receipt: relaymodel.Usage{PromptTokens: 100, CompletionTokens: 4000},
			want:    100*2 + 4000*2*4},
		{name: "free group", channel: channeltype.OpenAI, actual: custom, group: 0, images: 3, local: tokens, want: 0},
		{name: "operator made the model free per call", channel: channeltype.OpenAI, actual: custom, group: 1, images: 1,
			local: &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4, PerCall: &dbmodel.PerCallPricingLocal{}}, want: textQuota},
		{name: "free provider model", channel: channeltype.OpenRouter, actual: "google/gemma-4-31b-it:free", group: 1, images: 1, want: 0},
		{name: "no image", channel: channeltype.OpenAI, actual: custom, group: 1, local: tokens, want: textQuota},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, meta, logs := outputMediaRequest(t, tc.channel, tc.actual, tc.group, tc.local)
			if tc.images > 0 {
				c.Set(ctxkey.OutputImageCount, tc.images)
			}
			usage := tc.receipt
			if usage.CompletionTokens == 0 {
				usage = relaymodel.Usage{PromptTokens: 100, CompletionTokens: 10}
			}
			prompt, completion := usage.PromptTokens, usage.CompletionTokens
			require.Equal(t, tc.want, settleOutputMedia(t, c, meta, tc.group, &usage))
			require.Equal(t, tc.reason, usage.BillingUpperBoundReason)
			require.Empty(t, usage.BillingEstimateReason, "a measured receipt never retains the reservation")
			require.Equal(t, []int{prompt, completion}, []int{usage.PromptTokens, usage.CompletionTokens}, "the public receipt is not rewritten")
			require.Equal(t, tc.warn, logs.FilterLevelExact(zapcore.WarnLevel).Len() > 0, "warnings: %v", logs.All())
		})
	}
}

// TestOutputMediaWithoutAnyPriceRetainsReservation verifies that media of a model whose
// catalog prices neither the media nor tokens keeps the reservation, with a label, and
// that a receipt without tokens does the same.
func TestOutputMediaWithoutAnyPriceRetainsReservation(t *testing.T) {
	c, meta, logs := outputMediaRequest(t, channeltype.OpenAI, "sora-2", 1, nil)
	c.Set(ctxkey.OutputImageCount, 1)
	usage := &relaymodel.Usage{PromptTokens: 100, CompletionTokens: 10}
	applyOutputImageCharges(c, &usage, meta)
	require.Equal(t, "output_image_unpriced_retained_reservation", usage.BillingEstimateReason)
	require.Zero(t, usage.ToolsCost)
	require.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())

	c, meta, logs = outputMediaRequest(t, channeltype.OpenAI, "operator-image-model", 1, &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4})
	c.Set(ctxkey.OutputImageCount, 1)
	usage = nil
	applyOutputImageCharges(c, &usage, meta)
	require.NotNil(t, usage)
	require.EqualValues(t, 3780*2*4, usage.ToolsCost)
	require.Equal(t, "output_image_tokens_not_reported", usage.BillingEstimateReason)
	require.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())
}

// TestOutputImageChannelBlockWithoutPrice verifies that a channel image block that only
// states multipliers does not make the provider's priced images free.
func TestOutputImageChannelBlockWithoutPrice(t *testing.T) {
	c, meta, logs := outputMediaRequest(t, channeltype.VertextAI, "gemini-2.5-flash-image", 1,
		&dbmodel.ModelConfigLocal{Image: &dbmodel.ImagePricingLocal{SizeMultipliers: map[string]float64{"1024x1024": 1, "2048x2048": 1.5}}})
	c.Set(ctxkey.OutputImageCount, 2)
	usage := &relaymodel.Usage{PromptTokens: 8, CompletionTokens: 2580, CandidateImageTokens: 2580}
	applyOutputImageCharges(c, &usage, meta)
	require.Equal(t, mustImageBaseQuota(t, 0.039, 0, 1.5, 1, 2), usage.ToolsCost)
	require.Equal(t, 2580, usage.ImageTokensBilledSeparately, "the per-image price replaces the image tokens")
	require.Equal(t, "output_image_price_missing_in_channel", usage.BillingUpperBoundReason)
	require.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())
}

// TestOutputVideoWithoutExactPrice verifies that video of a chat answer costs the
// dearest resolution when the provider reports an unknown one, and output tokens when
// the model has no price per second.
func TestOutputVideoWithoutExactPrice(t *testing.T) {
	const custom = "operator-video-model"
	perSecond := &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4, Video: &dbmodel.VideoPricingLocal{PerSecondUsd: 0.1, BaseResolution: "720p",
		ResolutionMultipliers: map[string]float64{"1080p": 2, "4k": 5}}}
	tokens := &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4}
	const textQuota = 100*2 + 10*2*4
	for _, tc := range []struct {
		name, actual, resolution string
		channel                  int
		group, seconds           float64
		local                    *dbmodel.ModelConfigLocal
		want                     int64
		reason, estimate         string
	}{
		{name: "known resolution", actual: custom, resolution: "1920x1080", group: 1, seconds: 4, local: perSecond, want: textQuota + 400000},
		{name: "resolution not reported", actual: custom, group: 1, seconds: 4, local: perSecond, want: textQuota + 200000},
		{name: "unknown resolution", actual: custom, resolution: "1440p", group: 1, seconds: 4, local: perSecond, want: textQuota + 1000000, reason: "video_resolution_not_in_price_table"},
		{name: "unknown resolution in a free group", actual: custom, resolution: "1440p", seconds: 4, local: perSecond},
		{name: "channel block without a price", actual: "sora-2", group: 1, seconds: 4,
			local: &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4, Video: &dbmodel.VideoPricingLocal{BaseResolution: "720p", ResolutionMultipliers: map[string]float64{"1080p": 2}}},
			want:  textQuota + 200000},
		{name: "no price per second", actual: custom, group: 1, seconds: 2.5, local: tokens, want: 100*2 + 14480*2*4, reason: "output_video_tokens_not_reported"},
		{name: "no price at all", channel: channeltype.Replicate, actual: "black-forest-labs/flux-1.1-pro", group: 1, seconds: 4, estimate: "output_video_unpriced_retained_reservation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, meta, logs := outputMediaRequest(t, max(tc.channel, channeltype.OpenAI), tc.actual, tc.group, tc.local)
			c.Set(ctxkey.OutputVideoSeconds, tc.seconds)
			c.Set(ctxkey.OutputVideoResolution, tc.resolution)
			usage := &relaymodel.Usage{PromptTokens: 100, CompletionTokens: 10}
			require.Equal(t, tc.want, settleOutputMedia(t, c, meta, tc.group, usage))
			require.Equal(t, tc.reason, usage.BillingUpperBoundReason)
			require.Equal(t, tc.estimate, usage.BillingEstimateReason)
			require.Equal(t, tc.reason != "" || tc.estimate != "", logs.FilterLevelExact(zapcore.WarnLevel).Len() > 0, "warnings: %v", logs.All())
		})
	}
}

// TestOutputMediaImplausibleCounts verifies that a malformed provider count can neither
// overflow the charge nor turn it negative.
func TestOutputMediaImplausibleCounts(t *testing.T) {
	for _, seconds := range []float64{math.Inf(1), math.MaxFloat64, 1e300} {
		c, meta, _ := outputMediaRequest(t, channeltype.OpenAI, "operator-video-model", 1, &dbmodel.ModelConfigLocal{Ratio: 2, CompletionRatio: 4})
		c.Set(ctxkey.OutputVideoSeconds, seconds)
		c.Set(ctxkey.OutputImageCount, math.MaxInt)
		usage := &relaymodel.Usage{PromptTokens: 100, CompletionTokens: 10}
		applyOutputImageCharges(c, &usage, meta)
		applyOutputVideoCharges(c, &usage, meta)
		require.Positive(t, usage.ToolsCost, "seconds %v", seconds)
	}
}

// TestValidateOutputMediaTariff verifies that a request for images or video is refused
// before dispatch only when no price of the model could ever pay for them.
func TestValidateOutputMediaTariff(t *testing.T) {
	for _, tc := range []struct {
		name, actual string
		channel      int
		group        float64
		local        *dbmodel.ModelConfigLocal
		modalities   []string
		code         string
	}{
		{name: "text only", actual: "sora-2", group: 1, modalities: []string{"text", "audio"}},
		{name: "no modalities", actual: "sora-2", group: 1},
		{name: "unpriced image", actual: "sora-2", group: 1, modalities: []string{"text", " Image "}, code: "image_pricing_unavailable"},
		{name: "unpriced image in a free group", actual: "sora-2", modalities: []string{"image"}},
		{name: "priced video", actual: "sora-2", group: 1, modalities: []string{"video"}},
		{name: "unpriced video", channel: channeltype.Replicate, actual: "black-forest-labs/flux-1.1-pro", group: 1, modalities: []string{"video"}, code: "video_pricing_unavailable"},
		{name: "operator prices the image", actual: "sora-2", group: 1, modalities: []string{"image"},
			local: &dbmodel.ModelConfigLocal{Image: &dbmodel.ImagePricingLocal{PricePerImageUsd: 0.01}}},
		{name: "operator makes the model free", actual: "sora-2", group: 1, modalities: []string{"image"},
			local: &dbmodel.ModelConfigLocal{PerCall: &dbmodel.PerCallPricingLocal{}}},
		{name: "token price", actual: "gpt-4o", group: 1, modalities: []string{"image", "video"}},
		{name: "free provider model", channel: channeltype.OpenRouter, actual: "google/gemma-4-31b-it:free", group: 1, modalities: []string{"image"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, meta, _ := outputMediaRequest(t, max(tc.channel, channeltype.OpenAI), tc.actual, tc.group, tc.local)
			err := validateOutputMediaTariff(c, meta, tc.modalities)
			if tc.code == "" {
				require.Nil(t, err)
				return
			}
			require.NotNil(t, err)
			require.Equal(t, http.StatusServiceUnavailable, err.StatusCode)
			require.Equal(t, tc.code, err.Code)
		})
	}
}
