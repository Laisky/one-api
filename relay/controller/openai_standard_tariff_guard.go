package controller

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/openai"
)

// normalizeNativeOpenAIControls validates the priced controls of a raw Responses
// body before root filtering. For a host whose promptCacheContract meters
// automatic writes it validates the prompt-cache controls (rejecting lifetimes
// the model does not price) and forwards a sanitized prompt_cache_options, so a
// client's explicit-only cache mode is honored; every other channel or model
// keeps the historical behavior of never forwarding prompt_cache_options. The
// processing tier is decided earlier, by openai.AdmitServiceTier. Parameters are
// the decoded root object (mutated in place), the mapped model ID and the relay
// channel type. It returns whether root changed, or an admission error.
func normalizeNativeOpenAIControls(root map[string]json.RawMessage, model string, channel int) (bool, error) {
	modelName := strings.ToLower(strings.TrimSpace(model))
	if err := openai.ValidateNativeResponseLaunchScope(channel, modelName, root); err != nil {
		return false, errors.Wrap(err, "validate native OpenAI request scope")
	}
	contract := resolvePromptCacheContract(channel, modelName)
	if contract.forwardsPromptCacheOptions() {
		intent, err := openai.InspectPromptCacheWriteIntentRoot(root)
		if err != nil {
			return false, errors.Wrap(err, "validate native OpenAI prompt-cache controls")
		}
		if intent.Extended && !contract.extended {
			return false, errors.WithStack(openai.ErrExtendedLifetimeUnsupported())
		}
	}
	changed, err := scopePromptCacheOptionsRoot(root, root[promptCacheOptionsRootKey], contract.forwardsPromptCacheOptions(), contract.extended)
	if err != nil {
		return false, errors.Wrap(err, "sanitize native OpenAI prompt_cache_options")
	}
	return changed, nil
}

// promptCacheOptionsRootKey is OpenAI's root prompt-cache control. The native
// Responses root allow-list admits it because normalizeNativeOpenAIControls
// removes it from every request whose cache writes this gateway cannot meter;
// converted routes apply the same rule through applyClientPromptCacheOptions.
const promptCacheOptionsRootKey = "prompt_cache_options"
