package anthropic

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor"
)

// claudeSpeedField is the Messages API control that selects fast-mode inference.
const claudeSpeedField = "speed"

// claudeStandardSpeed is the only speed value the gateway can bill.
const claudeStandardSpeed = "standard"

// ValidateStandardSpeed rejects Claude fast mode before dispatch. Anthropic
// bills speed "fast" at a premium (for example 2x on Opus 5.5 through the
// Claude API and on Opus 5.6 through Vertex AI), but every bundled Claude
// tariff prices only standard speed, so forwarding the control would settle
// premium provider work at the standard rate.
//
// The root keys are scanned in decoded form, so escaped, case-folded and
// duplicated spellings cannot hide a fast value from this check while the raw
// body is forwarded verbatim. Parameters: body is the prepared raw JSON
// request. Returns: nil when speed is absent, null or "standard", and
// otherwise an adaptor.UnbillableRequestControl refusal (HTTP 400). A body
// that is not one JSON object returns nil, because the provider rejects it
// without performing billable work.
// Sources (verified 2026-12-21):
//   - https://platform.claude.com/docs/en/build-with-claude/fast-mode
//   - https://platform.claude.com/docs/en/api/messages/create
func ValidateStandardSpeed(body []byte) error {
	keys, err := common.ScanJSONRootKeys(body)
	if err != nil {
		return nil
	}
	matches := 0
	for _, key := range keys {
		if !common.JSONKeyMatches(key, claudeSpeedField) {
			continue
		}
		matches++
		if key != claudeSpeedField || matches > 1 {
			return adaptor.UnbillableRequestControl(errors.New("validation failed: ambiguous Claude speed control; send at most one lowercase \"speed\" field (fast mode is not supported)"))
		}
	}
	if matches == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return errors.Wrap(err, "validation failed: invalid Claude JSON")
	}
	return validateStandardSpeedValue(fields[claudeSpeedField])
}

// validateStandardSpeedValue checks one decoded speed value. Parameters: raw is
// the JSON value of the speed member. Returns: nil for null or "standard", and
// an adaptor.UnbillableRequestControl refusal naming fast mode otherwise.
func validateStandardSpeedValue(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var value string
	if err := json.Unmarshal(trimmed, &value); err != nil {
		return adaptor.UnbillableRequestControl(errors.Wrap(err, "validation failed: speed must be a string (fast mode is not supported)"))
	}
	if value == claudeStandardSpeed {
		return nil
	}
	return adaptor.UnbillableRequestControl(errors.New("validation failed: Claude fast mode is not supported because the gateway bills only standard speed; omit speed or set it to \"standard\""))
}
