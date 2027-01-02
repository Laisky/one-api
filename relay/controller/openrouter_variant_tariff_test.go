package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/pricing"
)

// TestOpenRouterVariantsUseTheModelTariff proves that a name which only adds an
// OpenRouter routing suffix is charged at the price of the model it names, in every API
// format, at the operator's price when the channel has one, and that a suffix with its
// own price or on another provider is not touched.
func TestOpenRouterVariantsUseTheModelTariff(t *testing.T) {
	const (
		base = "openai/gpt-oss-120b"
		// 1,000 input tokens at 0.09 USD and 100 output tokens at 0.36 USD/M
		// (OpenRouter Google Vertex provider tariff). This exceeds the
		// independently reported 50-quota receipt, so the alias test
		// actually distinguishes catalog resolution from the receipt floor.
		catalog = int64(63)
		// The default price of an unknown model, 2.5 USD per million.
		unknown = int64(1375)
	)
	flat := func(ratio float64) model.ModelConfigLocal {
		return model.ModelConfigLocal{Ratio: ratio, CompletionRatio: 1}
	}
	for name, tc := range map[string]struct {
		channel int
		model   string
		prices  map[string]model.ModelConfigLocal
		charge  int64
	}{
		"online":           {model: base + ":online", charge: catalog},
		"nitro":            {model: base + ":nitro", charge: catalog},
		"floor":            {model: base + ":floor", charge: catalog},
		"exacto":           {model: base + ":exacto", charge: catalog},
		"two_suffixes":     {model: base + ":nitro:online", charge: catalog},
		"free_and_online":  {model: base + ":free:online", charge: 50}, // the reported cost
		"online_and_free":  {model: base + ":online:free", charge: 50},
		"unknown_model":    {model: "example/unlisted:online", charge: unknown},
		"unlisted_variant": {model: base + ":extended", charge: unknown},
		"operator_model":   {model: base + ":online", prices: map[string]model.ModelConfigLocal{base: flat(3)}, charge: 3300},
		"operator_variant": {model: base + ":online", prices: map[string]model.ModelConfigLocal{base: flat(3), base + ":online": flat(4)}, charge: 4400},
		"other_provider":   {channel: channeltype.OpenAICompatible, model: base + ":nitro", prices: map[string]model.ModelConfigLocal{base: flat(3)}, charge: unknown},
	} {
		for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
			t.Run(name+path, func(t *testing.T) {
				options := openRouterClaudeOptions(path, "", false)
				options.Body = strings.Replace(options.Body, options.Model, tc.model, 1)
				options.Model, options.Price = tc.model, nil
				options.Prepare = func(c *gin.Context) {
					require.NoError(t, c.MustGet(ctxkey.ChannelModel).(*model.Channel).SetModelPriceConfigs(tc.prices))
				}
				if tc.channel != 0 {
					options.Channel = tc.channel
				}
				options.Response, _ = chatToolAnswer("", `,"cost":0.0001`)
				run := runHostedHTTP(t, options)
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.Equal(t, tc.charge, run.Charge)
			})
		}
	}
}

// requireSameTariff proves that a provider prices two names alike: every price, limit and
// time window of their configurations is the same.
func requireSameTariff(t *testing.T, provider adaptor.Adaptor, name, other string) {
	t.Helper()
	want, known := pricing.ResolveUnwindowedModelConfig(name, nil, provider)
	require.True(t, known, name)
	got, known := pricing.ResolveUnwindowedModelConfig(other, nil, provider)
	require.True(t, known, other)
	require.Equal(t, want, got)
}

// TestOpenRouterVariantTariffIsShown proves that the published price, the output limit
// and the reasoning capabilities of a variant are those of the model too.
func TestOpenRouterVariantTariffIsShown(t *testing.T) {
	const base = "openai/gpt-oss-20b"
	provider := ResolveChannelPricingAdaptor(channeltype.OpenRouter)
	now := time.Now().UTC()
	requireSameTariff(t, provider, base, base+":online")
	require.Equal(t, pricing.DefaultMaxOutputTokens(base, nil, provider, now), pricing.DefaultMaxOutputTokens(base+":online", nil, provider, now))
	limits := map[string]model.ModelConfigLocal{base: {MaxTokens: 77}}
	limit, _ := pricing.ModelOutputLimits(base+":online", limits, provider, now)
	require.Equal(t, 77, limit)
	info := &metalib.Meta{ChannelType: channeltype.OpenRouter, APIType: channeltype.ToAPIType(channeltype.OpenRouter)}
	_, known := reasoningModelConfig(info, base+":online")
	require.True(t, known)
	require.NotContains(t, provider.GetModelList(), base+":online")
	// The model pages read the ratios of the provider directly.
	require.Equal(t, provider.GetModelRatio(base), provider.GetModelRatio(base+":online"))
	require.Equal(t, provider.GetCompletionRatio(base), provider.GetCompletionRatio(base+":online"))
}
