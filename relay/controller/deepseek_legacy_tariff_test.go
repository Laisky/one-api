package controller

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/pricing"
)

// TestDeepSeekLegacyNamesCostWhatFlashCosts proves that the two names DeepSeek announced
// the end of, but still answers with its Flash model, cost what Flash costs for Chat
// and Messages requests, that an operator's own price still decides, and that they are not offered.
func TestDeepSeekLegacyNamesCostWhatFlashCosts(t *testing.T) {
	charge := func(t *testing.T, name, path string, price *model.ModelConfigLocal) int64 {
		options := hostedHTTPOptions{Path: path, Channel: channeltype.DeepSeek, Model: name, Body: hostedHTTPBody(path, "[]", false), Price: price}
		options.Response, _ = chatToolAnswer("", `,"prompt_tokens_details":{"cached_tokens":600}`)
		run := runHostedHTTP(t, options)
		require.Nil(t, run.Err, fmt.Sprint(run.Err))
		require.Contains(t, run.Sent, `"`+name+`"`, "the provider receives the caller's name")
		return run.Charge
	}
	provider := ResolveChannelPricingAdaptor(channeltype.DeepSeek)
	for _, name := range []string{"deepseek-chat", "deepseek-reasoner"} {
		for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
			t.Run(name+path, func(t *testing.T) {
				flash := charge(t, "deepseek-flash", path, nil)
				require.Positive(t, flash)
				require.Equal(t, flash, charge(t, name, path, nil))
				require.Equal(t, chatToolTokens, charge(t, name, path, &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1, CachedInputRatio: 1}))
			})
		}
		require.Equal(t,
			pricing.ResolveTariff(pricing.TariffQuery{Model: "deepseek-flash", Provider: provider}),
			pricing.ResolveTariff(pricing.TariffQuery{Model: name, Provider: provider}))
		require.Equal(t, provider.GetModelRatio("deepseek-flash"), provider.GetModelRatio(name))
		require.Equal(t, provider.GetCompletionRatio("deepseek-flash"), provider.GetCompletionRatio(name))
		require.NotContains(t, provider.GetModelList(), name)
	}
}
