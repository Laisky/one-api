package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRefusalText proves that a refusal is read as text and that values some gateways
// send for "no refusal" do not fail the message they are part of.
func TestRefusalText(t *testing.T) {
	for raw, want := range map[string]RefusalText{
		`"I cannot help."`: "I cannot help.", `"I c\u0061nnot"`: "I cannot", `null`: "", `false`: "", `true`: "", `{}`: "", `[]`: "", `0`: "", `""`: "",
	} {
		var message Message
		require.NoError(t, json.Unmarshal([]byte(`{"role":"assistant","content":"x","refusal":`+raw+`}`), &message), raw)
		require.Equal(t, want, message.Refusal, raw)
		require.Equal(t, "x", message.Content)
	}
	encoded, err := json.Marshal(Message{Role: "assistant", Refusal: "no"})
	require.NoError(t, err)
	require.JSONEq(t, `{"role":"assistant","refusal":"no"}`, string(encoded))
	encoded, err = json.Marshal(Message{Role: "assistant", Content: "x"})
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "refusal")
}
