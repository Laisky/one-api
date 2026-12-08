package controller

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	quotautil "github.com/Laisky/one-api/relay/quota"
)

// promptCacheContract is the resolved prompt-cache contract of one dispatch:
// whether the selected host bills OpenAI-style automatic cache writes that this
// gateway meters. Two hosts qualify today: native OpenAI GPT-5.6+ models whose
// implicit 30m writes are metered, and OpenRouter GPT-5.6/GPT-6 models whose
// automatic writes OpenRouter bills separately at its own published rate.
//
// Every decision that depends on that contract reads this one value: complete
// admission under a flat channel override, the admission options passed to the
// shared quota estimator, and whether the client's prompt_cache_options reach
// the host. Resolving it in one place keeps the Chat, Responses, Claude
// Messages, MCP and WebSocket paths from disagreeing about a host. Its zero
// value describes every other host, which keeps its historical behavior.
type promptCacheContract struct {
	host promptCacheHost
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
)

// resolvePromptCacheContract resolves the contract of the host identified by
// channelType for the mapped provider model ID modelName. It returns the zero
// contract for every host and model without a verified metered contract.
// Cache intent is always read from the prepared payload; the contract never
// enables request controls by itself, and a flat override stays flat because
// admission prices the resolved channel tariff without restoring provider tiers.
func resolvePromptCacheContract(channelType int, modelName string) promptCacheContract {
	switch {
	case openai.ImplicitPromptCacheWrites(channelType, modelName):
		return promptCacheContract{host: promptCacheHostNativeOpenAI}
	case channelType == channeltype.OpenRouter && openrouter.ImplicitPromptCacheWrites(modelName):
		return promptCacheContract{host: promptCacheHostOpenRouter}
	default:
		return promptCacheContract{}
	}
}

// promptCacheContractFor resolves the contract of the dispatch described by m
// for modelName. It returns the zero contract when m is nil.
func promptCacheContractFor(m *metalib.Meta, modelName string) promptCacheContract {
	if m == nil {
		return promptCacheContract{}
	}
	return resolvePromptCacheContract(m.ChannelType, modelName)
}

// completeAdmission reports whether admission must use the complete,
// cache-aware tier quote. Parameter cfg is the resolved (ratio-only) model
// configuration. It returns true when cfg declares context tiers or the host
// meters automatic cache writes, so a flat channel override still funds them.
func (p promptCacheContract) completeAdmission(cfg adaptor.ModelConfig) bool {
	return len(cfg.Tiers) > 0 || p.meteredAutomaticWrites()
}

// meteredAutomaticWrites reports whether the host bills automatic cache
// writes that this gateway meters. It returns false for promptCacheHostNone.
func (p promptCacheContract) meteredAutomaticWrites() bool {
	return p.host != promptCacheHostNone
}

// admissionOptions returns the shared quota estimator options for one quote.
// Parameters: write5m and write1h name the cache-write buckets the prepared
// payload permits, and outputCount is the number of generated choices (zero
// means one). The flat-tariff opt-in is derived from the contract, so no call
// site can forget it.
func (p promptCacheContract) admissionOptions(write5m, write1h bool, outputCount int) quotautil.AdmissionOptions {
	return quotautil.AdmissionOptions{
		CacheWrite5m:      write5m,
		CacheWrite1h:      write1h,
		OutputCount:       outputCount,
		IncludeFlatTariff: p.meteredAutomaticWrites(),
	}
}

// forwardsPromptCacheOptions reports whether the host documents and meters
// OpenAI's root prompt_cache_options control, so the client's validated and
// sanitized value must reach it on every protocol path. It returns false for
// every other host, which keeps its historical forwarding behavior.
func (p promptCacheContract) forwardsPromptCacheOptions() bool {
	return p.meteredAutomaticWrites()
}
