package openai_compatible

import (
	"bytes"
	"encoding/json"
	"io"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// decodeStreamReceipt decodes a chunk while retaining the presence of its usage counters.
// Missing JSON counters must not become measured zeros merely because Go's integer zero value
// is zero. Parameters: payload is the data of the event and chunk receives it. Returns:
// whether the chunk carries both counters, or a decoding error.
func decodeStreamReceipt(payload []byte, chunk *ChatCompletionsStreamResponse) (bool, error) {
	type plain ChatCompletionsStreamResponse
	envelope := struct {
		*plain
		Usage json.RawMessage `json:"usage"`
	}{plain: (*plain)(chunk)}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return false, errors.Wrap(err, "decode stream chunk")
	}
	raw := envelope.Usage
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false, nil
	}
	usage := new(model.Usage)
	if err := json.Unmarshal(raw, usage); err != nil {
		return false, errors.Wrap(err, "decode stream usage")
	}
	var fields struct {
		Input  *int `json:"prompt_tokens"`
		Output *int `json:"completion_tokens"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false, errors.Wrap(err, "decode stream usage counters")
	}
	complete := fields.Input != nil && fields.Output != nil && *fields.Input >= 0 && *fields.Output >= 0
	if complete {
		chunk.UsageRestated = usage.RestateFromTotal()
	} else {
		usage.BillingEstimateReason = "stream_usage_missing_counters"
	}
	chunk.Usage = usage
	return complete, nil
}

// NextStreamReceiptCompleteness treats new output after a measured snapshot as
// unmeasured work while ignoring empty control frames. A later full receipt can
// reconcile it; a transport EOF or [DONE] marker alone cannot manufacture usage.
// Parameters: previous is the state before the chunk and complete whether the chunk carries
// both counters. Returns: the state after it.
func NextStreamReceiptCompleteness(previous, complete bool, chunk *ChatCompletionsStreamResponse) bool {
	if chunk.Usage != nil {
		return complete
	}
	for i := range chunk.Choices {
		delta := &chunk.Choices[i].Delta
		if delta.StringContent() != "" || delta.Refusal != "" || len(delta.ToolCalls) > 0 || delta.ReasoningContent != nil || delta.Reasoning != nil || delta.Thinking != nil {
			return false
		}
	}
	return previous
}

// DecodeStreamReceipt is decodeStreamReceipt for native chat streams, which do not label a
// partial receipt. Parameters: reader yields the data of one event. Returns are the same.
func DecodeStreamReceipt(reader io.Reader, chunk *ChatCompletionsStreamResponse) (bool, error) {
	payload, err := io.ReadAll(reader)
	if err != nil {
		return false, errors.Wrap(err, "read stream chunk")
	}
	complete, err := decodeStreamReceipt(payload, chunk)
	if err == nil && !complete && chunk.Usage != nil {
		chunk.Usage.BillingEstimateReason = ""
	}
	return complete, err
}
