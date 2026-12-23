package quota_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// arkEndpointCharge returns what a request to an Ark endpoint costs whose own price is
// almost zero, so that only the answering model's price is visible. Parameters: served is
// the model in the answer, usage what it reports, and at the time of the request.
func arkEndpointCharge(served string, usage relaymodel.Usage, at time.Time) quota.ComputeResult {
	usage.Answering = &relaymodel.AnsweringModels{Served: []string{served}}
	return quota.Compute(quota.ComputeInput{Usage: &usage, ModelName: "ep-20261201120000-abcde", ModelRatio: 1e-9, GroupRatio: 1,
		PricingAdaptor: &openai.Adaptor{ChannelType: channeltype.Doubao}, RequestTime: at})
}

// TestArkEndpointAnswersHavePrices proves that every model name Ark documents for an
// answer finds that model's price, in every documented spelling. An endpoint (ep-...) hides
// its model until the answer names it, so nothing else protects its charge. The models are
// those of https://docs.volcengine.com/docs/ark/model-list and of Ark's retirement notices,
// read on 2026-12-22, with the prices of https://docs.volcengine.com/docs/ark/model-pricing
// in CNY per million tokens.
func TestArkEndpointAnswersHavePrices(t *testing.T) {
	sunday := time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)
	for name, price := range map[string][2]float64{
		// Current model IDs.
		"doubao-seed-evolving": {6, 30}, "doubao-seed-2-2-turbo-261215": {3, 15}, "coze-2-2-turbo-261215": {3, 15},
		"doubao-seed-2-1-pro-260915": {6, 30}, "doubao-seed-2-1-pro-260628": {6, 30}, "doubao-seed-2-1-lite-260915": {.8, 2.7},
		"doubao-seed-2-1-turbo-260628": {3, 15}, "doubao-seed-2-0-pro-260215": {3.2, 16}, "doubao-seed-2-0-lite-260428": {.6, 3.6},
		"doubao-seed-2-0-mini-260428": {.2, 2}, "doubao-seed-character-260628": {.8, 2}, "doubao-seed-character-251128": {.8, 2},
		"doubao-seed-translation-250915": {1.2, 3.6}, "deepseek-v4-1-flash-261214": {1, 4}, "deepseek-v4-1-flash-261017": {1, 4},
		"deepseek-v4-1-flash-260910": {1, 4}, "deepseek-v4-1-flash-economy-261214": {.8, 3.2}, "deepseek-v4-1-flash-economy-261017": {.8, 3.2},
		"deepseek-v4-pro-ga-260813": {9, 27}, "deepseek-v4-flash-ga-260731": {3, 9}, "glm-5-4-261123": {8, 28},
		"glm-5-3-flash-260828": {.8, 2.8}, "glm-5-2-260617": {8, 28}, "kimi-k3-1-pro-261024": {13, 68},
		// Display names, plan names and other releases of the same models.
		"Doubao-Seed-2.1-pro": {6, 30}, "doubao-seed-2.2-turbo": {3, 15}, "doubao-seed-2-1-turbo": {3, 15}, "glm-5.4": {8, 28},
		"deepseek-v4.1-flash": {1, 4}, "deepseek-v4.1-flash-1214": {1, 4}, "kimi-k3.1-pro": {13, 68}, "doubao-seed-2-0-lite-260215": {.6, 3.6},
		"doubao-seed-2-0-mini-260215": {.2, 2}, "doubao-seed-2-2-turbo-270115": {3, 15},
		// Models whose service ended in 2025 and 2026, in both spellings of a version.
		"doubao-seed-1-6-250615": {.8, 8}, "doubao-seed-1.6-250615": {.8, 8}, "doubao-seed-1-6-251015": {.8, 8},
		"doubao-seed-1-6-flash-250828": {.15, 1.5}, "doubao-seed-1-6-vision-250815": {.8, 8}, "doubao-seed-1-6-lite-251015": {.3, 2.4},
		"doubao-1-5-pro-32k-250115": {.8, 2}, "doubao-1.5-pro-32k-250115": {.8, 2}, "doubao-1-5-pro-256k-250115": {5, 9},
		"doubao-1-5-lite-32k-250115": {.3, .6}, "doubao-1-5-vision-pro-32k-250115": {3, 9}, "doubao-pro-32k-241215": {.8, 2},
		"doubao-pro-256k-241115": {5, 5}, "doubao-pro-128k-240628": {5, 5}, "doubao-lite-32k-240828": {.6, .6}, "doubao-lite-128k-240828": {.8, .8},
	} {
		result := arkEndpointCharge(name, relaymodel.Usage{PromptTokens: 10000, CompletionTokens: 1000, TotalTokens: 11000}, sunday)
		// One CNY per million tokens is 500000/7 quota per million tokens.
		require.InDelta(t, (10000*price[0]+1000*price[1])/14, float64(result.TotalQuota), 1, name)
		require.Equal(t, name, result.ServedModel)
		require.Contains(t, result.UpperBoundReason, "served_model_price", name)
	}
	// Ark's Responses documentation says that the answer can repeat the endpoint.
	echoed := arkEndpointCharge("ep-20261201120000-abcde", relaymodel.Usage{PromptTokens: 10000, CompletionTokens: 1000, TotalTokens: 11000}, sunday)
	require.LessOrEqual(t, echoed.TotalQuota, int64(1))
	require.Empty(t, echoed.UpperBoundReason)
	embedding := quota.ComputeInput{PricingAdaptor: &openai.Adaptor{ChannelType: channeltype.Doubao}}
	require.True(t, embedding.HasModelPrice("doubao-embedding-vision-251215"))
	require.True(t, embedding.HasModelPrice("doubao-embedding-vision-250615"))
}

// TestArkBandsHoursAndAudio proves the parts of Ark's prices that depend on the prompt's
// length, on the time of day and on audio, for a model that only the answer names.
func TestArkBandsHoursAndAudio(t *testing.T) {
	monday := time.Date(2026, 12, 21, 0, 0, 0, 0, time.FixedZone("Beijing", 8*3600))
	for name, tc := range map[string]struct {
		served                         string
		prompt, cached, audio, written int
		clock                          time.Duration
		want                           float64 // CNY per million times tokens
	}{
		"first_band":     {"doubao-seed-2-0-pro-260215", 32000, 2000, 0, 1000, 0, 30000*3.2 + 2000*.64 + 1000*16},
		"second_band":    {"doubao-seed-2-0-pro-260215", 32001, 2001, 0, 1000, 0, 30000*4.8 + 2001*.96 + 1000*24},
		"third_band":     {"doubao-seed-2-0-pro-260215", 128001, 8001, 0, 1000, 0, 120000*9.6 + 8001*1.92 + 1000*48},
		"character_band": {"doubao-seed-character-260628", 40000, 10000, 0, 1000, 0, 30000*1.2 + 10000*.16 + 1000*6},
		"audio":          {"doubao-seed-2-2-turbo-261215", 10000, 0, 4000, 100, 0, 6000*3 + 4000*45 + 100*15},
		"audio_band":     {"doubao-seed-2-0-lite-260428", 40000, 0, 4000, 100, 0, 36000*.9 + 4000*13.5 + 100*5.4},
		"before_peak":    {"deepseek-v4-1-flash-261214", 10000, 1000, 0, 1000, 7*time.Hour + 59*time.Minute, 9000*1 + 1000*.02 + 1000*4},
		// Requests that start here can still be running at 09:00, when Ark's peak begins.
		"hour_before_peak": {"deepseek-v4-1-flash-261214", 10000, 1000, 0, 1000, 8 * time.Hour, 9000*2 + 1000*.04 + 1000*8},
		"noon":             {"deepseek-v4-1-flash-261214", 10000, 1000, 0, 1000, 12 * time.Hour, 9000*1 + 1000*.02 + 1000*4},
		"afternoon_peak":   {"deepseek-v4-1-flash-economy-261017", 10000, 1000, 0, 1000, 17*time.Hour + 59*time.Minute, 9000*1.6 + 1000*.032 + 1000*6.4},
		"evening":          {"deepseek-v4-1-flash-economy-261017", 10000, 1000, 0, 1000, 18 * time.Hour, 9000*.8 + 1000*.016 + 1000*3.2},
		"weekend":          {"deepseek-v4-1-flash-261214", 10000, 1000, 0, 1000, -14 * time.Hour, 9000*1 + 1000*.02 + 1000*4},
	} {
		t.Run(name, func(t *testing.T) {
			usage := relaymodel.Usage{PromptTokens: tc.prompt, CompletionTokens: tc.written, TotalTokens: tc.prompt + tc.written,
				PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: tc.cached, AudioTokens: tc.audio}}
			result := arkEndpointCharge(tc.served, usage, monday.Add(tc.clock))
			require.InDelta(t, tc.want/14, float64(result.TotalQuota), 1)
		})
	}
}
