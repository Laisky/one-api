package controller

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// normalizeNativeOpenAIStandardTier enforces native OpenAI billing policies on
// a raw Responses body before root filtering. For a host whose
// promptCacheContract meters automatic writes it validates the prompt-cache
// controls (rejecting unmetered lifetimes such as 12h) and forwards a sanitized
// prompt_cache_options, so a client's explicit-only cache mode is honored;
// every other channel or model keeps the historical behavior of never
// forwarding prompt_cache_options. It pins models whose policy restricts
// service tiers to the policy's supported tier. Parameters are the decoded
// root object (mutated in place), the mapped model ID and the relay channel
// type. It returns whether root changed, or an admission error.
func normalizeNativeOpenAIStandardTier(root map[string]json.RawMessage, model string, channel int) (bool, error) {
	modelName := strings.ToLower(strings.TrimSpace(model))
	if err := openai.ValidateNativeResponseLaunchScope(channel, modelName, root); err != nil {
		return false, errors.Wrap(err, "validate native OpenAI request scope")
	}
	forward := resolvePromptCacheContract(channel, modelName).forwardsPromptCacheOptions()
	if forward {
		if _, err := openai.InspectPromptCacheWriteIntentRoot(root); err != nil {
			return false, errors.Wrap(err, "validate native OpenAI prompt-cache controls")
		}
	}
	changed, err := scopePromptCacheOptionsRoot(root, root[promptCacheOptionsRootKey], forward)
	if err != nil {
		return false, errors.Wrap(err, "sanitize native OpenAI prompt_cache_options")
	}
	if channel != channeltype.OpenAI {
		return changed, nil
	}
	policy, declared := openai.NativeModelBillingPolicy(channel, modelName)
	if !declared || !policy.RestrictsServiceTier() {
		return changed, nil
	}

	pinned, encodeErr := json.Marshal(policy.PinnedServiceTier())
	if encodeErr != nil {
		return false, errors.Wrap(encodeErr, "encode OpenAI pinned service_tier")
	}
	if current, ok := root["service_tier"]; ok && !bytes.Equal(bytes.TrimSpace(current), []byte("null")) {
		var requested string
		if err := json.Unmarshal(current, &requested); err != nil {
			return false, errors.Wrap(err, "decode OpenAI Standard service_tier")
		}
		if !policy.SupportsServiceTier(requested) {
			return false, adaptor.UnbillableRequestControl(errors.Errorf("%s Standard pricing does not support service_tier %q", modelName, requested))
		}
	}
	if bytes.Equal(bytes.TrimSpace(root["service_tier"]), pinned) {
		return changed, nil
	}
	root["service_tier"] = json.RawMessage(pinned)
	return true, nil
}

// promptCacheOptionsRootKey is OpenAI's root prompt-cache control. The native
// Responses root allow-list admits it because normalizeNativeOpenAIStandardTier
// removes it from every request whose cache writes this gateway cannot meter;
// converted routes apply the same rule through applyClientPromptCacheOptions.
const promptCacheOptionsRootKey = "prompt_cache_options"
