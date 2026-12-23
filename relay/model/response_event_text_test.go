package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestResponseEventText checks the forms in which providers write a delta.
func TestResponseEventText(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"":                             "",
		`"plain \u00e9"`:               "plain é",
		`""`:                           "",
		`{"text":"b","delta":"c"}`:     "b",
		`{"delta":"c","other":"d"}`:    "c",
		`{"text":{"a":1}}`:             `{"a":1}`,
		`{"text":null,"delta":"c"}`:    "null",
		` {"other": 1} `:               `{"other": 1}`,
		`[1,2]`:                        "[1,2]",
		`12`:                           "12",
		`{"text":"","delta":"unused"}`: "",
	} {
		require.Equal(t, want, ResponseEventText(json.RawMessage(raw), "text", "delta"), raw)
	}
}
