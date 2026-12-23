package openai

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
)

// gpt63Astra is the exact published native model ID; hosted deployments keep
// their separately configured request behavior and tariffs.
const gpt63Astra = "gpt-6.3-astra"

// persistentReasoningKey is the only experimental reasoning control with a
// published tariff: the model's ordinary token rates.
// https://developers.openai.com/api/docs/guides/persistent-reasoning
const persistentReasoningKey = "persistent"

// ValidateNativeResponseLaunchScope rejects GPT-6.3 Astra experimental reasoning
// controls without a published tariff. Persistent reasoning and every
// reasoning.mode are forwarded unchanged, because the provider bills them at
// ordinary token rates and the receipt settles them. Parameters: channel and name
// are the relay channel type and mapped model ID, and root the decoded raw
// Responses object, before provider extensions are lost to typed normalization.
// Returns: a client error, or nil when the request can be billed.
func ValidateNativeResponseLaunchScope(channel int, name string, root map[string]json.RawMessage) error {
	if channel != channeltype.OpenAI || normalizedModelName(name) != gpt63Astra {
		return nil
	}
	raw := bytes.TrimSpace(root["reasoning"])
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil
	}
	var reasoning struct {
		Experimental map[string]json.RawMessage `json:"experimental"`
	}
	if err := json.Unmarshal(raw, &reasoning); err != nil {
		return adaptor.UnbillableRequestControl(errors.Wrap(err, "decode GPT-6.3 Astra reasoning controls"))
	}
	for control := range reasoning.Experimental {
		if control != persistentReasoningKey {
			return adaptor.UnbillableRequestControl(errors.New("only persistent experimental reasoning is supported by this gateway"))
		}
	}
	return nil
}
