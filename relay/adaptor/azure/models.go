package azure

import (
	"maps"
	"slices"

	"github.com/Laisky/one-api/relay/adaptor/openai"
)

// This file records the model catalog available through the Azure AI Foundry
// channel. The channel exposes two upstream surfaces on one resource, and this
// adaptor supports both:
//
//   - Azure OpenAI models (GPT / o-series / embeddings / image / audio) via the
//     Azure OpenAI surface (/openai/deployments/{deployment}/...). These mirror
//     OpenAI's catalog, so they are sourced from openai.ModelList and priced by
//     the embedded openai.Adaptor.
//   - Anthropic Claude models via the native Anthropic Messages surface
//     (/anthropic/v1/messages). These are enumerated in FoundryClaudeModels and
//     priced by the anthropic adaptor.
//
// Claude sources rechecked 2026-09-28; the OpenAI catalog is unchanged:
//   - https://learn.microsoft.com/en-us/azure/ai-foundry/openai/concepts/models
//   - https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/claude-models
//   - https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/models-sold-directly-by-azure
//   - https://platform.claude.com/docs/en/build-with-claude/claude-in-microsoft-foundry
//   - https://platform.claude.com/docs/en/about-claude/pricing#microsoft-foundry
//
// Azure requires the request `model` field to be the user-chosen deployment name.
// one-api sends the (post-mapping) model name, so name the deployment after the
// model id below to get automatic routing and pricing; otherwise use the channel's
// model mapping plus a per-channel price override.

// FoundryClaudeModels enumerates the Anthropic Claude models sold directly by
// Azure in AI Foundry, served via the native Anthropic Messages API. Every id
// here has a matching entry in the anthropic adaptor's ModelRatios so pricing and
// the Claude-family routing predicate (meta.IsClaudeModelName) resolve correctly.
//
// The gated research preview "claude-mythos-preview" is intentionally omitted: it
// requires Microsoft Entra ID auth, is access-restricted, and has no published
// per-token price. Existing priced Mythos entries and the new 5.1 entry remain
// access-restricted and require Microsoft Entra ID. This catalog does not add
// Entra credential acquisition/refresh or certify availability for API-key users.
// First-party pricing applies to Foundry standard/global usage; regional/data-zone
// or negotiated prices require channel overrides. Legacy entries are retained.
var FoundryClaudeModels = []string{
	// Verified 2026-12-21: GA. Opus 5.6 is "Hosted on Anthropic" only (Global
	// Standard, 30-day data retention); Sonnet 5.6 is served by both hostings.
	// https://learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/claude-models
	"claude-opus-5-6",
	"claude-sonnet-5-6",
	// Verified 2026-10-12: GA on both Foundry hosting versions.
	"claude-haiku-5-5",
	// Generally available; Sonnet 5.5 is Global Standard at launch.
	"claude-sonnet-5-5",
	"claude-opus-5-5",
	"claude-opus-5",
	"claude-opus-4-8",
	"claude-opus-4-7",
	"claude-opus-4-6",
	"claude-opus-4-5",
	"claude-opus-4-1",
	"claude-sonnet-5",
	"claude-sonnet-4-6",
	"claude-sonnet-4-5",
	"claude-haiku-4-5",
	// Preview
	"claude-fable-5-1",
	"claude-fable-5",
	// Gated research preview (priced; Entra authentication required)
	"claude-mythos-5-1",
	"claude-mythos-5",

	"claude-fable-5-2",
	"claude-mythos-5-2",
}

// FoundryFastClaudeModels maps each fast-speed Claude deployment model to the
// model it accelerates. Foundry sells fast mode as separate deployments that take
// no speed field, instead of the request control of the Claude API, at twice every
// token rate of the standard model.
//
// Source (verified 2026-12-22):
// https://platform.claude.com/docs/en/build-with-claude/fast-mode#feature-availability
var FoundryFastClaudeModels = map[string]string{
	"claude-opus-5-5-fast":   "claude-opus-5-5",
	"claude-fable-5-2-fast":  "claude-fable-5-2",
	"claude-mythos-5-2-fast": "claude-mythos-5-2",
}

// FoundryPartnerModels documents the other model families "sold directly by Azure"
// in AI Foundry that are reachable through an OpenAI-compatible Chat Completions
// surface, and therefore route through this adaptor's embedded Azure OpenAI path.
//
// They are deliberately NOT included in ModelList: one-api has no first-party
// pricing for them, so advertising them would imply a (wrong) default price.
// Operators can still deploy and use them on an Azure channel by adding the model
// and setting a per-channel price. Families served through provider-native /
// proprietary surfaces (Cohere rerank/embed, Mistral OCR, Black Forest FLUX,
// Microsoft MAI image) are not handled by this adaptor and are excluded entirely.
var FoundryPartnerModels = []string{
	// xAI Grok
	"grok-4.3", "grok-4", "grok-code-fast-1",
	// DeepSeek
	"DeepSeek-V4-Pro", "DeepSeek-V4-Flash", "DeepSeek-V3.2", "DeepSeek-R1",
	// Meta Llama
	"Llama-4-Maverick-17B-128E-Instruct-FP8", "Llama-3.3-70B-Instruct",
	// Mistral AI
	"Mistral-Large-3",
	// Moonshot AI
	"Kimi-K2.6",
	// Microsoft
	"model-router",
}

// ModelList is the set of models this adaptor advertises for the Azure channel:
// the inherited historical OpenAI catalog plus the Azure AI Foundry Claude models.
// Native-only OpenAI IDs (openai.IsNativeOnlyModel) are excluded until Foundry
// publishes availability and pricing evidence for them.
var ModelList = buildAzureModelList()

// buildAzureModelList returns discovery IDs without native-only OpenAI models.
// It takes no arguments and preserves historical Azure membership.
func buildAzureModelList() []string {
	inherited := openai.InheritedModelList()
	models := make([]string, 0, len(inherited)+len(FoundryClaudeModels)+len(FoundryFastClaudeModels))
	models = append(models, inherited...)
	models = append(models, FoundryClaudeModels...)
	return append(models, slices.Sorted(maps.Keys(FoundryFastClaudeModels))...)
}
