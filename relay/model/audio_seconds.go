package model

import "encoding/json"

// AudioSeconds is the length of a recording in a provider's usage object. Mistral
// documents it as a number, null or an empty object
// (https://docs.mistral.ai/api/endpoint/chat), so zero means that the provider did not
// state the length.
type AudioSeconds float64

// UnmarshalJSON takes a positive number and leaves the receiver unchanged for every
// other value. Parameter data is the JSON value. Returns: always nil, because an
// unreadable length must not discard the token counts of a paid answer beside it. The
// settlement then measures the recording or charges a labeled upper bound.
func (s *AudioSeconds) UnmarshalJSON(data []byte) error {
	var seconds float64
	if json.Unmarshal(data, &seconds) == nil && seconds > 0 {
		*s = AudioSeconds(seconds)
	}
	return nil
}
