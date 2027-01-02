package controller

import (
	"github.com/Laisky/one-api/relay/adaptor"
	awutils "github.com/Laisky/one-api/relay/adaptor/aws/utils"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// promptCacheContract is the resolved prompt-cache contract of one dispatch:
// whether the selected host bills OpenAI-style automatic cache writes that this
// gateway meters. Native OpenAI GPT-5.6+, OpenRouter GPT-5.6/GPT-6 and
// Bedrock Ergo have published implicit cache-write tariffs. Bedrock uses its
// native Converse controls, not OpenAI prompt-cache options.
//
// Every decision that depends on that contract reads this one value: complete
// admission under a flat channel override, the admission options passed to the
// shared quota estimator, and whether the client's prompt_cache_options reach
// the host. Resolving it in one place keeps the Chat, Responses, Claude
// Messages, MCP and WebSocket paths from disagreeing about a host. Its zero
// value describes every other host, which keeps its historical behavior.
type promptCacheContract struct {
	host promptCacheHost
	// extended reports that the host sells 12-hour cache writes for the model.
	extended bool
}

// promptCacheHost names which verified metered prompt-cache contract applies.
// The hosts share OpenAI's control surface but differ in how cache intent is
// read from a prepared payload (see decideTierAdmissionCacheWrites).
type promptCacheHost uint8

const (
	// promptCacheHostNone is every host without a metered contract.
	promptCacheHostNone promptCacheHost = iota
	// promptCacheHostNativeOpenAI is native OpenAI GPT-5.6+ (implicit 30m writes).
	promptCacheHostNativeOpenAI
	// promptCacheHostOpenRouter is OpenRouter GPT-5.6/GPT-6 (automatic writes).
	promptCacheHostOpenRouter
	// Bedrock Ergo implicit 30m writes use the standard write tariff bucket.
	promptCacheHostBedrockErgo
)

// resolvePromptCacheContract resolves the contract of the host identified by
// channelType for the mapped provider model ID modelName. It returns the zero
// contract for every host and model without a verified metered contract.
// Cache intent is always read from the prepared payload; the contract never
// enables request controls by itself, and a flat override stays flat because
// admission prices the resolved channel tariff without restoring provider tiers.
func resolvePromptCacheContract(channelType int, modelName string) promptCacheContract {
	switch {
	case channelType == channeltype.AwsClaude && awutils.IsErgoModel(modelName):
		return promptCacheContract{host: promptCacheHostBedrockErgo}
	case openai.ImplicitPromptCacheWrites(channelType, modelName):
		return promptCacheContract{host: promptCacheHostNativeOpenAI, extended: openai.ExtendedPromptCacheWrites(channelType, modelName)}
	case channelType == channeltype.OpenRouter && openrouter.ImplicitPromptCacheWrites(modelName):
		return promptCacheContract{host: promptCacheHostOpenRouter}
	default:
		return promptCacheContract{}
	}
}

// promptCacheContractFor resolves the contract of the dispatch described by m
// for modelName. OpenAI sells 12-hour writes only through the Responses API, so a
// dispatch to Chat Completions has no extended lifetime. It returns the zero
// contract when m is nil.
func promptCacheContractFor(m *metalib.Meta, modelName string) promptCacheContract {
	if m == nil {
		return promptCacheContract{}
	}
	contract := resolvePromptCacheContract(m.ChannelType, modelName)
	contract.extended = contract.extended && openai.ShouldForceResponseAPI(m)
	return contract
}

// completeAdmission reports whether admission must use the complete,
// cache-aware tier quote. Parameter cfg is the resolved (ratio-only) model
// configuration. It returns true when cfg declares context tiers or the host
// meters automatic cache writes, so a flat channel override still funds them.
// A price that depends only on the processing tier needs the prepared request
// but keeps the flat quote (see pricedByPreparedRequest).
func (p promptCacheContract) completeAdmission(cfg adaptor.ModelConfig) bool {
	return len(cfg.Tiers) > 0 || p.meteredAutomaticWrites()
}

// pricedByPreparedRequest reports whether the price depends on the exact request
// sent upstream, so the request must be prepared before quota is reserved: a
// complete quote reads its cache controls, and a processing tier has its own
// price. Parameter cfg is the resolved (ratio-only) model configuration.
func (p promptCacheContract) pricedByPreparedRequest(cfg adaptor.ModelConfig) bool {
	return p.completeAdmission(cfg) || len(cfg.ServiceTiers) > 0
}

// meteredAutomaticWrites reports whether the host bills automatic cache
// writes that this gateway meters. It returns false for promptCacheHostNone.
func (p promptCacheContract) meteredAutomaticWrites() bool {
	return p.host != promptCacheHostNone
}

// quoteOptions returns the quota estimator options for cache, the cache-write
// decision of the prepared payload, and outputCount generated choices (zero
// means one).
func (p promptCacheContract) quoteOptions(cache promptCacheAdmission, outputCount int) quotautil.AdmissionOptions {
	return p.quoteOptionsForOutputAllowance(cache, outputCount, false)
}

// quoteOptionsForOutputAllowance additionally opts in to flat-tariff admission
// when a provider's output-limit exception requires a conservative allowance.
func (p promptCacheContract) quoteOptionsForOutputAllowance(cache promptCacheAdmission, outputCount int, forceFlat bool) quotautil.AdmissionOptions {
	return quotautil.AdmissionOptions{
		CacheWrite5m:      cache.write5m,
		CacheWrite1h:      cache.write1h,
		CacheWrite12h:     cache.write12h,
		OutputCount:       outputCount,
		IncludeFlatTariff: p.meteredAutomaticWrites() || forceFlat,
	}
}

// forwardsPromptCacheOptions reports whether the host documents and meters
// OpenAI's root prompt_cache_options control, so the client's validated and
// sanitized value must reach it on every protocol path. It returns false for
// every other host, which keeps its historical forwarding behavior.
func (p promptCacheContract) forwardsPromptCacheOptions() bool {
	return p.meteredAutomaticWrites() && p.host != promptCacheHostBedrockErgo
}
