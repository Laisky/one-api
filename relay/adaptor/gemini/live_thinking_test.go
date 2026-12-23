package gemini

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// liveSetupView is the part of a prepared setup that the tests of this file read.
type liveSetupView struct {
	Setup struct {
		Generation struct {
			Modalities []string `json:"responseModalities"`
			Thinking   struct {
				Level string `json:"thinkingLevel"`
			} `json:"thinkingConfig"`
		} `json:"generationConfig"`
		Transcription json.RawMessage `json:"inputAudioTranscription"`
		Tools         []struct {
			Functions []struct {
				Behavior string `json:"behavior"`
			} `json:"functionDeclarations"`
		} `json:"tools"`
	} `json:"setup"`
}

// viewLiveSetup prepares a setup. Parameters: t is the test, setup the caller's frame and
// model the mapped model. Returns: what the provider receives.
func viewLiveSetup(t *testing.T, setup, model string) (view liveSetupView) {
	t.Helper()
	frame, err := prepareLiveSetup([]byte(setup), model, "alias")
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(frame, &view))
	return view
}

// TestLiveThinkingLevels checks which thinking settings each model accepts, and that deeper
// thinking only takes functions the model does not wait for. The rules are those of
// https://aistudio.google.com/docs/live-api/thinking, read 2026-12-22.
func TestLiveThinkingLevels(t *testing.T) {
	t.Parallel()
	const bad = "must be MINIMAL, LOW, MEDIUM or HIGH"
	for _, tc := range []struct {
		model, thinking string
		level, refusal  string
		async           bool
	}{
		{model: "gemini-live-1"},
		{model: "gemini-live-1", thinking: `{"thinkingLevel":"minimal"}`, level: "MINIMAL"},
		{model: "gemini-live-1", thinking: `{"thinkingLevel":"low"}`, level: "LOW", async: true},
		{model: "gemini-live-1", thinking: `{"thinkingLevel":"HIGH","includeThoughts":true}`, level: "HIGH", async: true},
		{model: "gemini-live-1", thinking: `{"includeThoughts":true}`},
		{model: "gemini-live-1", thinking: `{"thinkingLevel":"XHIGH"}`, refusal: bad},
		{model: "gemini-live-1", thinking: `{"thinkingLevel":3}`, refusal: bad},
		{model: "gemini-live-1", thinking: `{"thinkingBudget":1024}`, refusal: "use thinkingLevel"},
		{model: "gemini-4-live", thinking: `{"thinkingLevel":"MEDIUM"}`, level: "MEDIUM", async: true},
		{model: "gemini-4-live", thinking: `{"thinkingLevel":"MINIMAL"}`, level: "MINIMAL"},
		{model: "gemini-4-live", thinking: `{"thinkingLevel":"none"}`, refusal: bad},
		{model: "gemini-3.8-live", thinking: `{"thinkingLevel":"LOW"}`, refusal: "decides itself"},
		{model: "gemini-3.8-live-extended-thinking", async: true},
		{model: "gemini-3.8-live-extended-thinking", thinking: `{"thinkingLevel":"MINIMAL"}`, refusal: "must be LOW, MEDIUM or HIGH"},
		{model: "gemini-3.8-live-extended-thinking", thinking: `{}`, refusal: "must be LOW, MEDIUM or HIGH"},
		{model: "custom-live", thinking: `{"thinkingLevel":"XHIGH","thinkingBudget":1}`, level: "XHIGH"},
	} {
		t.Run(tc.model+tc.thinking, func(t *testing.T) {
			t.Parallel()
			generation := ""
			if tc.thinking != "" {
				generation = `"generationConfig":{"thinkingConfig":` + tc.thinking + `},`
			}
			setup := func(behavior string) string {
				return `{"setup":{` + generation + `"tools":[{"functionDeclarations":[{"name":"lookup"` + behavior + `}]}]}}`
			}
			_, err := prepareLiveSetup([]byte(setup(`,"behavior":"BLOCKING"`)), tc.model, "alias")
			if tc.refusal != "" {
				require.ErrorContains(t, err, tc.refusal)
				return
			}
			view := viewLiveSetup(t, setup(""), tc.model)
			require.Equal(t, tc.level, view.Setup.Generation.Thinking.Level)
			behavior := view.Setup.Tools[0].Functions[0].Behavior
			if tc.async {
				require.Equal(t, "NON_BLOCKING", behavior)
				require.ErrorContains(t, err, "must be NON_BLOCKING")
				return
			}
			require.Empty(t, behavior, "the model's default is kept")
			require.NoError(t, err)
		})
	}
}

// TestLiveTranscriptionSetup checks the response modality of the models that only transcribe:
// it is TEXT, also when the caller names none.
func TestLiveTranscriptionSetup(t *testing.T) {
	t.Parallel()
	const settings = `{"languageCodes":["en-US"],"customVocabulary":["Kubernetes"],"mode":"SMART","sourceText":"draft"}`
	for _, model := range []string{"gemini-transcribe-live-1", "gemini-3.5-transcribe-live"} {
		view := viewLiveSetup(t, `{"setup":{"inputAudioTranscription":`+settings+`}}`, model)
		require.Equal(t, []string{"TEXT"}, view.Setup.Generation.Modalities)
		require.JSONEq(t, settings, string(view.Setup.Transcription))
		_, err := prepareLiveSetup([]byte(`{"setup":{"generationConfig":{"responseModalities":["AUDIO"]}}}`), model, "alias")
		require.ErrorContains(t, err, "only transcribes")
	}
	for _, model := range []string{"gemini-live-1", "gemini-4-live", "gemini-4-live-translate"} {
		require.Equal(t, []string{"AUDIO"}, viewLiveSetup(t, `{"setup":{}}`, model).Setup.Generation.Modalities)
		_, err := prepareLiveSetup([]byte(`{"setup":{"generationConfig":{"responseModalities":["TEXT"]}}}`), model, "alias")
		require.ErrorContains(t, err, "outputAudioTranscription")
	}
}
