package controller

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// promptCacheAdmission is one dispatch's admitted cache-write funding: the
// write buckets the tier quote must fund.
type promptCacheAdmission struct {
	write5m, write1h, write12h bool
}

// decideTierAdmissionCacheWrites computes the cache-write buckets a tiered
// admission must fund for one prepared dispatch. It merges structural
// cache_control controls with the independently documented native OpenAI and
// OpenRouter GPT-5.6+ automatic write contracts. A 12-hour lifetime is admitted
// only for OpenAI's Responses API, the only endpoint that sells it. Parameters: m
// is the attempt metadata, modelName the mapped model and payload the exact
// provider body. It returns the decision, or a validation/refusal error.
func decideTierAdmissionCacheWrites(m *metalib.Meta, modelName string, payload any) (promptCacheAdmission, error) {
	write5m, write1h, err := tierAdmissionCacheWrites(payload)
	if err != nil {
		return promptCacheAdmission{}, err
	}
	decision := promptCacheAdmission{write5m: write5m, write1h: write1h}
	contract := promptCacheContractFor(m, modelName)
	if contract.host == promptCacheHostOpenRouter {
		writes, err := inspectOpenRouterPromptCacheWrites(payload)
		if err != nil {
			return promptCacheAdmission{}, errors.Wrap(err, "inspect OpenRouter prompt-cache controls")
		}
		// OpenRouter translates cache_control into an OpenAI breakpoint but
		// drops its Anthropic TTL. All permitted writes use the 30m tariff,
		// stored in the legacy 5m bucket.
		return promptCacheAdmission{write5m: write5m || write1h || writes}, nil
	}
	if contract.host != promptCacheHostNativeOpenAI {
		return decision, nil
	}
	raw, err := tierAdmissionPayloadJSON(payload)
	if err != nil {
		return promptCacheAdmission{}, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return promptCacheAdmission{}, errors.New("native OpenAI prompt-cache payload must be a JSON object")
	}
	intent, err := promptCacheWriteIntent(root)
	if err != nil {
		return promptCacheAdmission{}, errors.Wrap(err, "inspect native OpenAI prompt-cache controls")
	}
	if intent.Extended && !contract.extended {
		return promptCacheAdmission{}, errors.WithStack(openai.ErrExtendedLifetimeUnsupported())
	}
	// The 30m lifetime bills through the legacy 5m write bucket. Breakpoints can
	// mix lifetimes, so an extended request funds both.
	decision.write5m = decision.write5m || intent.Writes()
	decision.write12h = intent.Extended && intent.Writes()
	return decision, nil
}

// promptCacheWriteIntent summarizes the prompt-cache controls of one provider
// request, including the breakpoints that Chat Completions carries in messages.
// Parameter root is the decoded provider body and is not modified. It returns the
// write intent, or a validation refusal.
func promptCacheWriteIntent(root map[string]json.RawMessage) (openai.PromptCacheWriteIntent, error) {
	intent, err := openai.InspectPromptCacheWriteIntentRoot(root)
	if err != nil {
		return openai.PromptCacheWriteIntent{}, err
	}
	messages, ok := root["messages"]
	if !ok {
		return intent, nil
	}
	chat, err := openai.InspectPromptCacheWriteIntentRoot(map[string]json.RawMessage{"input": messages})
	if err != nil {
		return openai.PromptCacheWriteIntent{}, err
	}
	intent.Breakpoints += chat.Breakpoints
	intent.Extended = intent.Extended || chat.Extended
	return intent, nil
}

// tierAdmissionPayloadJSON returns payload's JSON encoding without
// re-encoding exact provider bytes. Parameter payload is raw bytes or a
// parsed request. It returns the JSON or a wrapped encoding error.
func tierAdmissionPayloadJSON(payload any) ([]byte, error) {
	switch value := payload.(type) {
	case json.RawMessage:
		return value, nil
	case []byte:
		return value, nil
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, errors.Wrap(err, "encode native prompt-cache admission payload")
	}
	return encoded, nil
}
