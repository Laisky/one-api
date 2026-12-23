package azure

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// TestPricingCatalogsAreDisjoint is the collision guard for GetDefaultModelPricing.
// The merge unions the OpenAI and Anthropic catalogs with last-write-wins; if a
// model id ever appeared in both, one family's price would silently shadow the
// other. This test fails the moment such an overlap is introduced.
func TestPricingCatalogsAreDisjoint(t *testing.T) {
	t.Parallel()

	for name := range openai.ModelRatios {
		_, dup := anthropic.ModelRatios[name]
		require.Falsef(t, dup,
			"model %q exists in BOTH openai and anthropic catalogs; the Azure pricing merge would silently pick one price", name)
	}

	a := &Adaptor{}
	merged := a.GetDefaultModelPricing()
	// These native additions have no independently verified numeric Foundry
	// tariff. Their deliberate exclusion must not mask any other lost entry.
	excluded := []string{"gpt-6.3-astra", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6-cyber", "gpt-6.2-cyber", "gpt-image-2.6-sunburst", "gpt-image-2.6-flare",
		"gpt-live-1.2", "gpt-live-1.1", "gpt-live-1",
		"gpt-5.5-cyber-preview", "gpt-rosalind-research", "gpt-rosalind-discovery", "gpt-6-rosalind", "omni-moderation-csam-latest",
		"gpt-6-astra-law", "gpt-6.2-astra-law", "gpt-6.3-astra-law", "gpt-6-astra-healthcare", "gpt-6-luna-healthcare",
		"gpt-6.1-sol-healthcare", "gpt-6.1-terra-healthcare", "gpt-6.2-astra-healthcare", "gpt-6.2-sol-healthcare", "gpt-6.3-astra-healthcare"}
	for _, name := range excluded {
		require.Contains(t, openai.ModelRatios, name)
		require.NotContains(t, merged, name)
	}
	require.Equal(t, len(openai.ModelRatios)+len(anthropic.ModelRatios)+len(FoundryFastClaudeModels)-len(excluded), len(merged),
		"merged pricing must retain both catalogs except the explicitly unverified host tariffs, and add the fast-speed deployments")
}

// TestEveryAdvertisedModelBillsAtItsFamilyRate quantifies billing correctness for
// the ENTIRE advertised Azure catalog: every model resolves to a positive ratio,
// Claude models bill at the exact Anthropic rate, and everything else at the exact
// OpenAI rate. If Azure ever advertised a model it prices wrong, this catches it.
func TestEveryAdvertisedModelBillsAtItsFamilyRate(t *testing.T) {
	t.Parallel()

	a := &Adaptor{}
	oai := &openai.Adaptor{}
	ant := &anthropic.Adaptor{}

	for _, name := range a.GetModelList() {
		modelRatio := a.GetModelRatio(name)
		completionRatio := a.GetCompletionRatio(name)

		if base, fast := FoundryFastClaudeModels[name]; fast {
			// Foundry's fast-speed deployments cost twice the standard model.
			require.InDeltaf(t, 2*ant.GetModelRatio(base), modelRatio, 1e-12,
				"fast Claude deployment %q must bill at twice the Anthropic model ratio", name)
			require.Equalf(t, ant.GetCompletionRatio(base), completionRatio,
				"fast Claude deployment %q must keep the Anthropic completion ratio", name)
		} else if meta.IsClaudeModelName(name) {
			// Every Foundry Claude model is token-priced, so its ratio must be positive
			// AND must match the Anthropic catalog exactly.
			require.Greaterf(t, modelRatio, 0.0, "Claude model %q must have a positive model ratio", name)
			require.Equalf(t, ant.GetModelRatio(name), modelRatio,
				"Claude model %q must bill at the Anthropic model ratio", name)
			require.Equalf(t, ant.GetCompletionRatio(name), completionRatio,
				"Claude model %q must bill at the Anthropic completion ratio", name)
		} else {
			// GPT-on-Azure must bill IDENTICALLY to the OpenAI adaptor. We assert parity
			// (not positivity) because the OpenAI catalog legitimately prices some models
			// at token-ratio 0 (e.g. realtime models billed via per-second audio config).
			require.Equalf(t, oai.GetModelRatio(name), modelRatio,
				"OpenAI model %q must bill at the OpenAI model ratio", name)
			require.Equalf(t, oai.GetCompletionRatio(name), completionRatio,
				"OpenAI model %q must bill at the OpenAI completion ratio", name)
		}
	}
}

// TestFoundryClaudeModelsHaveRealAnthropicPricing proves none of the curated
// Foundry Claude models silently fall back to a default price: each must be present
// in the merged pricing map AND match the Anthropic catalog exactly (input +
// completion ratios). This is the guarantee behind "Claude-on-Azure bills at
// Anthropic rates".
func TestFoundryClaudeModelsHaveRealAnthropicPricing(t *testing.T) {
	t.Parallel()

	a := &Adaptor{}
	merged := a.GetDefaultModelPricing()

	for _, name := range FoundryClaudeModels {
		require.Truef(t, meta.IsClaudeModelName(name),
			"FoundryClaudeModels entry %q must be recognized as a Claude model by the routing predicate", name)

		antCfg, inAnthropic := anthropic.ModelRatios[name]
		require.Truef(t, inAnthropic,
			"Foundry Claude model %q must have a real anthropic.ModelRatios entry (else it bills at the 3x default fallback)", name)

		mergedCfg, inMerged := merged[name]
		require.Truef(t, inMerged, "Foundry Claude model %q must be present in the merged Azure pricing map", name)
		require.Greaterf(t, mergedCfg.Ratio, 0.0, "Foundry Claude model %q must have a positive input ratio", name)
		require.Equalf(t, antCfg.Ratio, mergedCfg.Ratio,
			"Foundry Claude model %q input ratio must match the Anthropic catalog", name)
		require.Equalf(t, antCfg.CompletionRatio, mergedCfg.CompletionRatio,
			"Foundry Claude model %q completion ratio must match the Anthropic catalog", name)
	}
}

// TestGlobalFallbackPricingIsTheFoundryCatalog verifies an Azure adaptor, bound
// or not, contributes its own Foundry catalog to the global fallback layer
// rather than the embedded OpenAI adaptor's native catalog: no native-only IDs,
// no native GPT-5.6 Sol schedule, and the Foundry Claude models included.
// The only intentional difference from the channel catalog is the Azure audio
// lifecycle guidance, which must stay local. Parameter t reports a mismatch.
func TestGlobalFallbackPricingIsTheFoundryCatalog(t *testing.T) {
	t.Parallel()

	bound := &Adaptor{}
	bound.Init(&meta.Meta{ChannelType: channeltype.Azure})
	for _, provider := range []*Adaptor{{}, bound} {
		contribution := adaptor.GlobalFallbackPricing(provider)
		channelCatalog := provider.GetDefaultModelPricing()
		inherited := openai.InheritedModelRatios()
		for name := range azureAudioLifecycleNotices {
			require.Contains(t, inherited, name)
			require.Contains(t, channelCatalog, name)
			require.Contains(t, contribution, name)
			require.Equal(t, inherited[name].Description, contribution[name].Description,
				"the Azure-only lifecycle guidance must not leak into the shared catalog for %s", name)
			cfg := channelCatalog[name]
			require.Contains(t, cfg.Description, "[Azure OpenAI lifecycle:")
			cfg.Description = contribution[name].Description
			channelCatalog[name] = cfg
		}
		require.Equal(t, channelCatalog, contribution, "no other catalog metadata or tariff may change")
		for name := range contribution {
			require.False(t, openai.IsNativeOnlyModel(name), "%s is native-only", name)
		}
		for _, name := range []string{"gpt-5.6-sol", "gpt-5.6"} {
			require.Contains(t, contribution, name)
			require.Empty(t, contribution[name].TimeWindows, "%s must not carry native OpenAI's schedule", name)
		}
		hasClaude := false
		for name := range contribution {
			if meta.IsClaudeModelName(name) {
				hasClaude = true
				break
			}
		}
		require.True(t, hasClaude, "the Foundry Claude models are part of the contribution")
	}
}
