package model

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"
)

// RefusalText is the explanation a model gives when it declines to answer: the
// refusal field of a Chat message or stream delta. It is empty when the model
// answered, which providers write as null.
type RefusalText string

// UnmarshalJSON reads a refusal. A value that is no text, such as null or the
// boolean some gateways send, says that there is none, so it never fails an answer
// that is already paid for. Parameters: data is the JSON value. Returns: a wrapped
// error for a malformed string.
func (r *RefusalText) UnmarshalJSON(data []byte) error {
	*r = ""
	if data = bytes.TrimSpace(data); len(data) == 0 || data[0] != '"' {
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return errors.Wrap(err, "decode refusal")
	}
	*r = RefusalText(text)
	return nil
}
