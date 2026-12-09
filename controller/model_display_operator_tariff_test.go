package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/quota"
)

// groqOperatorModel is the Groq model priced only by an operator tariff
// (groq.Adaptor.RequiresOperatorTariff); groqPublicModel is a sibling with a
// Groq contract tariff.
const (
	groqOperatorModel = "minimaxai/minimax-m2.7"
	groqPublicModel   = "llama-3.3-70b-versatile"
)

// aliNativeReceipt returns a DashScope-native text generation body with the
// usage of u. Parameters: u is the receipt. Returns: JSON.
func aliNativeReceipt(u displayTokenUsage) string {
	body, err := json.Marshal(map[string]any{"request_id": "ali-display-parity",
		"output": map[string]any{"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": "parity"}}}},
		"usage": map[string]any{"input_tokens": u.prompt, "output_tokens": u.completion, "total_tokens": u.prompt + u.completion}})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// aliParityCase builds a Chat Completions case on a native Ali (DashScope)
// channel. Parameters: models and configs describe the channel, clientModel
// the requested model and u the provider receipt. Returns: the case.
func aliParityCase(models string, configs map[string]dbmodel.ModelConfigLocal, clientModel string, u displayTokenUsage) displayParityCase {
	tc := chatParityCase(channeltype.Ali, models, nil, configs, clientModel, u)
	tc.upstreamPath = "/api/v1/services/aigc/text-generation/generation"
	tc.respond = jsonUpstream(aliNativeReceipt(u))
	return tc
}

// unlistedCase marks tc as a model billing refuses on its channel.
// Parameters: tc is the case. Returns: the case.
func unlistedCase(tc displayParityCase) displayParityCase {
	tc.unlisted = true
	return tc
}

// TestModelsDisplayOmitsModelsBillingRefuses pins the operator-tariff
// contract: a model its provider declares payable only through an operator
// tariff (adaptor.OperatorTariffPolicy) is refused by dispatch until the
// channel prices it completely, so neither the anonymous nor the logged-in
// display may quote it (the catalog fallback would show $2.5/M, the earlier
// display "Free"). Each case drives the real relay and requires the refusal
// to spend no provider call and no quota, while a priced sibling on the same
// channel stays listed.
func TestModelsDisplayOmitsModelsBillingRefuses(t *testing.T) {
	m := ratio.MilliTokensUsd
	small := displayTokenUsage{prompt: 1000, completion: 500}
	groqModels := groqOperatorModel + "," + groqPublicModel
	for _, tc := range []struct {
		name    string
		tc      displayParityCase
		sibling string
	}{
		{name: "groq_without_entry", sibling: groqPublicModel,
			tc: chatParityCase(channeltype.Groq, groqModels, nil, nil, groqOperatorModel, small)},
		{name: "groq_metadata_entry", sibling: groqPublicModel, tc: chatParityCase(channeltype.Groq, groqModels, nil,
			map[string]dbmodel.ModelConfigLocal{groqOperatorModel: {MaxTokens: 4096}}, groqOperatorModel, small)},
		{name: "groq_entry_without_completion_ratio", sibling: groqPublicModel, tc: chatParityCase(channeltype.Groq, groqModels, nil,
			map[string]dbmodel.ModelConfigLocal{groqOperatorModel: {Ratio: 0.3 * m}}, groqOperatorModel, small)},
		{name: "groq_entry_with_incomplete_tier", sibling: groqPublicModel, tc: chatParityCase(channeltype.Groq, groqModels, nil,
			map[string]dbmodel.ModelConfigLocal{groqOperatorModel: {Ratio: 0.3 * m, CompletionRatio: 4,
				Tiers: []dbmodel.ModelRatioTierLocal{{InputTokenThreshold: 2000, Ratio: 0.6 * m}}}}, groqOperatorModel, small)},
		{name: "groq_alias_to_operator_model", sibling: groqPublicModel, tc: chatParityCase(channeltype.Groq, "parity-cheap,"+groqPublicModel,
			map[string]string{"parity-cheap": groqOperatorModel}, nil, "parity-cheap", small)},
		{name: "ali_trial_model", sibling: "qwen-plus", tc: aliParityCase("qwen2.5-0.5b-instruct,qwen-plus", nil, "qwen2.5-0.5b-instruct", small)},
		{name: "ali_legacy_audio_model", sibling: "qwen-plus", tc: aliParityCase("qwen-audio-turbo,qwen-plus", nil, "qwen-audio-turbo", small)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, unlistedCase(tc.tc))
			require.Contains(t, res.listing, tc.sibling, "a priced sibling on the same channel stays listed")
			require.Equal(t, http.StatusServiceUnavailable, res.status, res.body)
			require.Contains(t, res.body, "model_pricing_not_configured")
			require.Zero(t, res.upstreamHit, "billing refuses the model before any provider call")
			require.Zero(t, res.charge, "a refused request is never charged")
			if res.consume != nil {
				require.Zero(t, res.consume.Quota, "a refused request's audit row settles no quota")
			}
		})
	}
}

// TestModelsDisplayOperatorTariffMatchesRelayCharge verifies that a channel
// which prices an operator-tariff-only model completely displays exactly the
// tariff the relay charges for it, tiers included.
func TestModelsDisplayOperatorTariffMatchesRelayCharge(t *testing.T) {
	m := ratio.MilliTokensUsd
	small := displayTokenUsage{prompt: 1000, completion: 500}
	long := displayTokenUsage{prompt: 5000, completion: 800}
	tiered := map[string]dbmodel.ModelConfigLocal{groqOperatorModel: {Ratio: 0.3 * m, CompletionRatio: 4,
		Tiers: []dbmodel.ModelRatioTierLocal{{InputTokenThreshold: 2000, Ratio: 0.6 * m, CompletionRatio: 3}}}}
	for _, tc := range []struct {
		name string
		tc   displayParityCase
		u    displayTokenUsage
	}{
		{name: "groq_flat_tariff", u: small, tc: chatParityCase(channeltype.Groq, groqOperatorModel, nil,
			map[string]dbmodel.ModelConfigLocal{groqOperatorModel: {Ratio: 0.3 * m, CompletionRatio: 4}}, groqOperatorModel, small)},
		{name: "groq_tiered_tariff_above_threshold", u: long, tc: chatParityCase(channeltype.Groq, groqOperatorModel, nil, tiered, groqOperatorModel, long)},
		{name: "groq_alias_to_priced_operator_model", u: small, tc: chatParityCase(channeltype.Groq, "parity-cheap",
			map[string]string{"parity-cheap": groqOperatorModel},
			map[string]dbmodel.ModelConfigLocal{groqOperatorModel: {Ratio: 0.3 * m, CompletionRatio: 4}}, "parity-cheap", small)},
		{name: "ali_trial_model_tariff", u: small, tc: aliParityCase("qwen2.5-0.5b-instruct",
			map[string]dbmodel.ModelConfigLocal{"qwen2.5-0.5b-instruct": {Ratio: 0.2 * m, CompletionRatio: 3}}, "qwen2.5-0.5b-instruct", small)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, tc.tc)
			requireDisplayParitySettled(t, res)
			require.Equal(t, res.charge, displayedTokenQuote(res.display, tc.u),
				"display must quote the operator tariff the relay charges (input %.4f output %.4f tiers %d)",
				res.display.InputPrice, res.display.OutputPrice, len(res.display.Tiers))
		})
	}
}

// TestModelsDisplayOmitsLiveModelsWithoutRealtimeTariff verifies the same
// rule for Live-only Google models: a Live session is refused before any
// provider work unless quota.ValidateRealtimeModelPricing accepts the channel's
// configuration, so the display lists such a model exactly when admission
// accepts it. On a Gemini Developer channel a Live-only model the catalog
// prices is admitted at its published price; a Live-only ID the catalog does
// not price needs an operator tariff, in which image pricing is optional but a
// positive input ratio and, for an audio-only model, audio output are not.
func TestModelsDisplayOmitsLiveModelsWithoutRealtimeTariff(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	const catalogued, operator, sibling = "gemini-3.1-flash-live-preview", "gemini-live-2.5-flash-native-audio", "gemini-2.5-flash"
	m := ratio.MilliTokensUsd
	group := fmt.Sprintf("live-display-%d", time.Now().UnixNano())
	textAudio := dbmodel.ModelConfigLocal{Ratio: 0.5 * m, CompletionRatio: 4, Audio: &dbmodel.AudioPricingLocal{PromptRatio: 6, CompletionRatio: 4}}
	for _, tc := range []struct {
		name    string
		live    string
		configs map[string]dbmodel.ModelConfigLocal
		// admitted pins the admission verdict the display must follow.
		admitted bool
	}{
		{name: "catalogued_without_entry", live: catalogued, admitted: true},
		{name: "catalogued_metadata_entry", live: catalogued, admitted: true,
			configs: map[string]dbmodel.ModelConfigLocal{catalogued: {MaxTokens: 4096}}},
		{name: "operator_without_entry", live: operator},
		{name: "operator_metadata_entry", live: operator,
			configs: map[string]dbmodel.ModelConfigLocal{operator: {MaxTokens: 4096}}},
		{name: "operator_zero_ratio_with_media_blocks", live: operator,
			configs: map[string]dbmodel.ModelConfigLocal{operator: {Audio: textAudio.Audio, Image: &dbmodel.ImagePricingLocal{PromptRatio: 6}}}},
		{name: "operator_text_only_tariff_for_audio_model", live: operator,
			configs: map[string]dbmodel.ModelConfigLocal{operator: {Ratio: 0.5 * m, CompletionRatio: 4}}},
		{name: "operator_text_audio_tariff_without_image", live: operator, admitted: true,
			configs: map[string]dbmodel.ModelConfigLocal{operator: textAudio}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := createDisplayChannel(t, "live-"+tc.name, channeltype.Gemini, tc.live+","+sibling, group, tc.configs)
			admitted := quota.ValidateRealtimeModelPricing(tc.live, tc.configs, displayProvider(t, ch), time.Now().UTC()) == nil
			require.Equal(t, tc.admitted, admitted, "Live admission verdict")
			listing := fetchModelsDisplay(t, 0, "").Data[channeltype.IdToName(ch.Type)+":"+ch.Name].Models
			require.Contains(t, listing, sibling, "a REST model on the same channel stays listed")
			_, listed := listing[tc.live]
			require.Equal(t, admitted, listed, "the display lists a Live model exactly when its session is admitted")
		})
	}
}
