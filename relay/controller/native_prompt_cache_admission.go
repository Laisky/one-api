package controller

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// promptCacheAdmission names the cache-write buckets that the tier quote of one
// dispatch must fund.
type promptCacheAdmission struct {
	write5m, write1h, write12h bool
}

// decideTierAdmissionCacheWrites returns the cache-write buckets that a tiered
// admission must fund: those of the structural cache_control objects, and those of
// a host that meters automatic writes. Parameters: m is the attempt metadata,
// modelName the mapped model and payload the exact provider body. Returns: the
// decision, or the refusal of an invalid control or of a lifetime without a price.
func decideTierAdmissionCacheWrites(m *metalib.Meta, modelName string, payload any) (promptCacheAdmission, error) {
	write5m, write1h, err := tierAdmissionCacheWrites(payload)
	if err != nil {
		return promptCacheAdmission{}, err
	}
	contract := promptCacheContractFor(m, modelName)
	if contract.host == promptCacheHostBedrockErgo {
		// Implicit caching is always on; Converse does not forward OpenAI cache controls.
		return promptCacheAdmission{write5m: true}, nil
	}
	if !contract.meteredAutomaticWrites() {
		return promptCacheAdmission{write5m: write5m, write1h: write1h}, nil
	}
	raw, err := tierAdmissionPayloadJSON(payload)
	if err != nil {
		return promptCacheAdmission{}, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return promptCacheAdmission{}, errors.Wrap(err, "decode prompt-cache admission payload")
	}
	if contract.host == promptCacheHostOpenRouter {
		writes, err := openRouterCacheWrites(root)
		if err != nil {
			return promptCacheAdmission{}, errors.Wrap(err, "inspect OpenRouter prompt-cache controls")
		}
		return promptCacheAdmission{write5m: write5m || write1h || writes}, nil
	}
	intent, err := promptCacheWriteIntent(root)
	if err != nil {
		return promptCacheAdmission{}, errors.Wrap(err, "inspect native OpenAI prompt-cache controls")
	}
	if intent.Extended && !contract.extended {
		return promptCacheAdmission{}, errors.WithStack(openai.ErrExtendedLifetimeUnsupported())
	}
	// The 30m lifetime bills through the 5m bucket. Breakpoints can mix lifetimes, so
	// an extended request funds both.
	return promptCacheAdmission{
		write5m: write5m || intent.Writes(), write1h: write1h, write12h: intent.Extended && intent.Writes(),
	}, nil
}

// openRouterCacheWrites reports whether a request to OpenRouter permits cache
// writes. OpenRouter turns cache_control, also inside the input of a Responses
// request, into an OpenAI breakpoint and drops its TTL, so every write has the 30m
// price, which the 5m bucket holds. It counts both OpenAI lifetimes together, so 12h
// is refused. Source read on 2026-11-22:
// https://openrouter.ai/docs/guides/best-practices/prompt-caching
// Parameters: root is the decoded provider body. Returns: the decision or the refusal.
func openRouterCacheWrites(root map[string]json.RawMessage) (bool, error) {
	intent, err := promptCacheWriteIntent(root)
	if err != nil {
		return false, err
	}
	if intent.Extended {
		return false, errors.WithStack(openai.ErrExtendedLifetimeUnsupported())
	}
	write5m, write1h, err := tierAdmissionCacheWrites(map[string]json.RawMessage{"messages": root["input"]})
	if err != nil {
		return false, err
	}
	return write5m || write1h || intent.Writes(), nil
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
