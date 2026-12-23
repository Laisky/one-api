package controller

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/model"
)

// channelPayload is the body of a channel create or update request: the
// channel fields plus the tooling member, which clients send as a JSON object
// or as a JSON string holding one.
type channelPayload struct {
	*model.Channel
	Tooling json.RawMessage `json:"tooling"`
}

// channelPayloadMeta records which optional channel fields a create or update
// payload states explicitly, so an omitted field keeps its stored value while
// an explicit null clears it.
type channelPayloadMeta struct {
	HiddenModelsProvided   bool
	NullableFieldsProvided map[string]bool
}

// bindChannelPayload decodes a channel create or update request body.
// Parameters: c carries the request whose body is read reusably. Returns: the
// decoded channel, the raw tooling member (nil when absent), the presence of
// the optional nullable fields, and an error when the body is not valid JSON or
// its config holds an unusable webhook secret.
func bindChannelPayload(c *gin.Context) (*model.Channel, json.RawMessage, channelPayloadMeta, error) {
	payload := channelPayload{Channel: &model.Channel{}}
	if err := common.UnmarshalBodyReusable(c, &payload); err != nil {
		return nil, nil, channelPayloadMeta{}, errors.Wrap(err, "unmarshal channel payload")
	}

	requestBody, err := common.GetRequestBody(c)
	if err != nil {
		return nil, nil, channelPayloadMeta{}, errors.Wrap(err, "get request body")
	}
	rawFields := make(map[string]json.RawMessage)
	if len(requestBody) > 0 {
		if err := json.Unmarshal(requestBody, &rawFields); err != nil {
			return nil, nil, channelPayloadMeta{}, errors.Wrap(err, "unmarshal raw channel fields")
		}
	}
	_, hiddenModelsProvided := rawFields["hidden_models"]
	// Presence is recorded so an explicit null clears a field while an omitted field
	// keeps it; testing_model null selects auto-select instead of being ignored.
	nullableFieldNames := []string{"model_mapping", "model_configs", "system_prompt", "inference_profile_arn_map",
		model.ChannelTestingModelField}
	nullableProvided := make(map[string]bool, len(nullableFieldNames))
	for _, name := range nullableFieldNames {
		if _, ok := rawFields[name]; ok {
			nullableProvided[name] = true
		}
	}
	if err := payload.Channel.NormalizeLiveWebhookSecret(); err != nil {
		return nil, nil, channelPayloadMeta{}, errors.WithStack(err)
	}
	return payload.Channel, payload.Tooling, channelPayloadMeta{
		HiddenModelsProvided:   hiddenModelsProvided,
		NullableFieldsProvided: nullableProvided,
	}, nil
}

// parseToolingConfigPayload decodes the tooling member of a channel payload,
// which clients send either as a JSON object or as a JSON string holding one.
// Parameters: raw is the member as sent, nil when the payload omits it.
// Returns: the tooling config (nil when cleared), whether the payload stated
// the member at all, and an error when the stated value does not decode.
func parseToolingConfigPayload(raw json.RawMessage) (*model.ChannelToolingConfig, bool, error) {
	if raw == nil {
		return nil, false, nil
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, true, nil
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, true, nil
	}

	// Handle the common case where the tooling payload is provided as a JSON string.
	var toolingString string
	if err := json.Unmarshal(trimmed, &toolingString); err == nil {
		if strings.TrimSpace(toolingString) == "" {
			return nil, true, nil
		}
		if strings.EqualFold(strings.TrimSpace(toolingString), "null") {
			return nil, true, nil
		}

		var cfg model.ChannelToolingConfig
		if err := json.Unmarshal([]byte(toolingString), &cfg); err != nil {
			return nil, true, errors.Wrap(err, "unmarshal tooling config string")
		}
		return &cfg, true, nil
	}

	// Otherwise, treat the payload as a JSON object.
	var cfg model.ChannelToolingConfig
	if err := json.Unmarshal(trimmed, &cfg); err != nil {
		return nil, true, errors.Wrap(err, "unmarshal tooling config object")
	}
	return &cfg, true, nil
}
