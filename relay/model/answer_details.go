package model

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
)

// AnswerDetails is a list with which a provider explains its answer, such as the tools it
// ran or the sources it found. Its elements differ between providers and are kept as they
// were received. A value of another kind is absent, so that it can neither make a paid
// answer unreadable nor carry anything but the documented list to the client.
type AnswerDetails json.RawMessage

// UnmarshalJSON implements json.Unmarshaler. Parameters: data is one JSON value. Returns:
// an error only when data is not JSON.
func (d *AnswerDetails) UnmarshalJSON(data []byte) error {
	*d = nil
	if !json.Valid(data) {
		return errors.New("answer details are not valid JSON")
	}
	if ErrorJSONKind(data) == '[' {
		*d = append(AnswerDetails(nil), data...)
	}
	return nil
}

// MarshalJSON implements json.Marshaler. Returns: the list as it was received, or null
// when there is none.
func (d AnswerDetails) MarshalJSON() ([]byte, error) {
	if len(d) == 0 {
		return []byte("null"), nil
	}
	return d, nil
}
