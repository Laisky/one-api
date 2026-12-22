package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAudioSecondsDecoding proves that a stated length is kept, that no other value
// makes the usage around it unreadable, and that only a stated length is written.
func TestAudioSecondsDecoding(t *testing.T) {
	for raw, want := range map[string]AudioSeconds{
		`19`: 19, `2.5`: 2.5, `null`: 0, `{}`: 0, `{"value":3}`: 0, `[]`: 0, `"19"`: 0, `false`: 0, `-4`: 0, `1e999`: 0,
	} {
		t.Run(raw, func(t *testing.T) {
			var usage Usage
			require.NoError(t, json.Unmarshal([]byte(`{"prompt_tokens":10,"prompt_audio_seconds":`+raw+`,"completion_tokens":5,"total_tokens":15}`), &usage))
			require.Equal(t, Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, PromptAudioSeconds: want}, usage)
			encoded, err := json.Marshal(usage)
			require.NoError(t, err)
			if want == 0 {
				require.NotContains(t, string(encoded), "prompt_audio_seconds")
				return
			}
			require.Contains(t, string(encoded), `"prompt_audio_seconds":`+raw)
		})
	}
}
