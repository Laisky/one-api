package openai

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
)

// gpt63Astra is the exact published native model ID; hosted deployments keep
// their separately configured request behavior and tariffs.
const gpt63Astra = "gpt-6.3-astra"

// ValidateNativeResponseLaunchScope rejects GPT-6.3 Astra controls for which
// the gateway does not have a verified admission and settlement path. The
// controller supplies the mapped model and decoded raw Responses object,
// before provider extensions are lost to typed normalization.
func ValidateNativeResponseLaunchScope(channel int, name string, root map[string]json.RawMessage) error {
	if channel != channeltype.OpenAI || normalizedModelName(name) != gpt63Astra {
		return nil
	}
	if responseContainsInputAudio(root["input"], true) {
		return unqualifiedAstraAudio()
	}
	if raw, exists := root["reasoning"]; exists {
		var reasoning struct {
			Mode         string          `json:"mode"`
			Experimental json.RawMessage `json:"experimental"`
		}
		if err := json.Unmarshal(raw, &reasoning); err != nil {
			return adaptor.UnbillableRequestControl(errors.Wrap(err, "decode GPT-6.3 Astra reasoning controls"))
		}
		if v := bytes.TrimSpace(reasoning.Experimental); len(v) != 0 && !bytes.Equal(v, []byte("null")) {
			return adaptor.UnbillableRequestControl(errors.New("GPT-6.3 Astra experimental reasoning is not supported by this gateway"))
		}
		if mode := strings.TrimSpace(reasoning.Mode); mode != "" && !strings.EqualFold(mode, "standard") {
			return adaptor.UnbillableRequestControl(errors.New("GPT-6.3 Astra only supports standard reasoning.mode on this gateway"))
		}
	}
	return nil
}

// responseContainsInputAudio checks both top-level items and documented
// message/tool-output content lists without interpreting user text as JSON.
func responseContainsInputAudio(raw json.RawMessage, inspectChildren bool) bool {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return false // malformed input is rejected by endpoint/provider validation
	}
	for _, item := range items {
		var part struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
			Output  json.RawMessage `json:"output"`
		}
		if err := json.Unmarshal(item, &part); err != nil {
			continue // scalar/non-content items cannot represent audio
		}
		if strings.EqualFold(strings.TrimSpace(part.Type), model.ContentTypeInputAudio) ||
			(inspectChildren && (responseContainsInputAudio(part.Content, false) || responseContainsInputAudio(part.Output, false))) {
			return true
		}
	}
	return false
}

// validateAstraChatAudio rejects audio before converting Chat Completions to
// Responses, where the legacy Chat input_audio shape would not be metered.
func validateAstraChatAudio(channel int, name string, messages []model.Message) error {
	if channel != channeltype.OpenAI || normalizedModelName(name) != gpt63Astra {
		return nil
	}
	for _, msg := range messages {
		for _, content := range msg.ParseContent() {
			if content.Type == model.ContentTypeInputAudio {
				return unqualifiedAstraAudio()
			}
		}
	}
	return nil
}

// unqualifiedAstraAudio marks media admission as unavailable independently of
// which API shape the caller submitted.
func unqualifiedAstraAudio() error {
	return adaptor.UnbillableRequestControl(errors.New("GPT-6.3 Astra input_audio is not supported by this gateway"))
}
