package controller

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// rerankParityCase builds a /v1/rerank case. Parameters: channelType and
// name select the channel and model, local is the optional channel entry,
// upstreamPath the provider path and receipt the provider's JSON answer.
// Returns: the case.
func rerankParityCase(channelType int, name string, local *dbmodel.ModelConfigLocal, upstreamPath, receipt string) displayParityCase {
	var configs map[string]dbmodel.ModelConfigLocal
	if local != nil {
		configs = map[string]dbmodel.ModelConfigLocal{name: *local}
	}
	return displayParityCase{channelType: channelType, models: name, configs: configs, clientModel: name,
		path: "/v1/rerank", upstreamPath: upstreamPath, respond: jsonUpstream(receipt),
		body: `{"model":"` + name + `","query":"display parity query","documents":["first parity document","second parity document",` +
			`"third parity document"],"top_n":1}`}
}

// TestModelsDisplayRerankTariffsMatchRelayCharge drives real /v1/rerank
// requests and requires rerank to bill the per-call tariff the display
// quotes, by the video relay's per-call rule: a channel per_call block
// replaces the provider's, a scalar ratio on a provider per-call model keeps
// the per-call unit (quota per call), and an entry without either keeps the
// provider's per-call tariff. Cohere bills each measured search unit as one
// call. Token-priced rerank models without a per_call block keep token
// billing. Each case pins the settled debit.
func TestModelsDisplayRerankTariffsMatchRelayCharge(t *testing.T) {
	const cohereModel, deepInfraModel = "rerank-v3.5", "Qwen/Qwen3-Reranker-8B"
	// The Cohere receipt bills two search units.
	cohereReceipt := `{"id":"rerank-parity","results":[{"index":0,"relevance_score":0.9}],` +
		`"meta":{"billed_units":{"search_units":2},"tokens":{"input_tokens":40}}}`
	deepInfraReceipt := `{"scores":[0.9,0.5,0.1]}`
	deepInfraPath := "/v1/inference/Qwen/Qwen3-Reranker-8B"
	perCall := func(units int64) func(displayParityResult) int64 {
		return func(res displayParityResult) int64 {
			require.NotNil(t, res.display.PerCallPricing, "a per-call rerank model must display a per-call tariff: %s", displayJSON(t, res.display))
			return int64(math.Ceil(float64(units)*res.display.PerCallPricing.UsdPerCall*ratio.QuotaPerUsd - 1e-9))
		}
	}
	perToken := func(res displayParityResult) int64 {
		require.Nil(t, res.display.PerCallPricing, "a token-priced rerank model must not display a per-call tariff")
		return int64(math.Ceil(float64(res.consume.PromptTokens) * res.display.InputPrice * ratio.MilliTokensUsd))
	}
	for _, tc := range []struct {
		name  string
		tc    displayParityCase
		quote func(displayParityResult) int64
		// want is the settled quota; zero means only display parity is pinned.
		want int64
	}{
		// Provider $2 per 1,000 searches: 2 units * 1000.
		{name: "cohere_provider_per_call", want: 2000, quote: perCall(2),
			tc: rerankParityCase(channeltype.Cohere, cohereModel, nil, "/v2/rerank", cohereReceipt)},
		// Metadata-only entry keeps the provider per-call tariff.
		{name: "cohere_metadata_entry", want: 2000, quote: perCall(2),
			tc: rerankParityCase(channeltype.Cohere, cohereModel, &dbmodel.ModelConfigLocal{MaxTokens: 4096}, "/v2/rerank", cohereReceipt)},
		// The entry's per_call block replaces the provider's: $5 per 1,000 searches.
		{name: "cohere_entry_per_call", want: 5000, quote: perCall(2),
			tc: rerankParityCase(channeltype.Cohere, cohereModel, &dbmodel.ModelConfigLocal{
				PerCall: &dbmodel.PerCallPricingLocal{UsdPerThousandCalls: 5}}, "/v2/rerank", cohereReceipt)},
		// A scalar ratio on a per-call model is quota per call: 2 units * 3000.
		{name: "cohere_scalar_ratio", want: 6000, quote: perCall(2),
			tc: rerankParityCase(channeltype.Cohere, cohereModel, &dbmodel.ModelConfigLocal{Ratio: 3000}, "/v2/rerank", cohereReceipt)},
		// The documented combined tariff keeps its per-call price.
		{name: "cohere_ratio_and_per_call", want: 2000, quote: perCall(2),
			tc: rerankParityCase(channeltype.Cohere, cohereModel, &dbmodel.ModelConfigLocal{Ratio: 1000,
				PerCall: &dbmodel.PerCallPricingLocal{UsdPerThousandCalls: 2}}, "/v2/rerank", cohereReceipt)},
		// A token-priced provider model with an entry per_call block bills per call: $5 per 1,000 calls.
		{name: "deepinfra_entry_per_call", want: 2500, quote: perCall(1),
			tc: rerankParityCase(channeltype.DeepInfra, deepInfraModel, &dbmodel.ModelConfigLocal{
				PerCall: &dbmodel.PerCallPricingLocal{UsdPerThousandCalls: 5}}, deepInfraPath, deepInfraReceipt)},
		// Token-priced controls keep token billing.
		{name: "deepinfra_provider_tokens", quote: perToken,
			tc: rerankParityCase(channeltype.DeepInfra, deepInfraModel, nil, deepInfraPath, deepInfraReceipt)},
		{name: "deepinfra_scalar_ratio_tokens", quote: perToken,
			tc: rerankParityCase(channeltype.DeepInfra, deepInfraModel, &dbmodel.ModelConfigLocal{Ratio: 7}, deepInfraPath, deepInfraReceipt)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := runDisplayParityRelay(t, tc.tc)
			requireDisplayParitySettled(t, res)
			if tc.want != 0 {
				require.Equal(t, tc.want, res.charge, "rerank must settle the per-call tariff: %s", displayJSON(t, res.display))
			}
			require.Equal(t, res.charge, tc.quote(res), "display must quote the relay charge: %s", displayJSON(t, res.display))
		})
	}
}
