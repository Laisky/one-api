package controller

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// TestGeminiLiveCachedConversation settles a gemini-live-1 session at Google's prices,
// which discount implicitly cached input by 95%: 1,000 text and 3,000 audio input tokens, of
// which 800 and 2,000 are cached, 50 text and 200 audio output tokens.
func TestGeminiLiveCachedConversation(t *testing.T) {
	receipt := []byte(`{"serverContent":{"turnComplete":true},"usageMetadata":{"promptTokenCount":4000,"responseTokenCount":250,"totalTokenCount":4250,"cachedContentTokenCount":2800,` +
		`"promptTokensDetails":[{"modality":"TEXT","tokenCount":1000},{"modality":"AUDIO","tokenCount":3000}],` +
		`"cacheTokensDetails":[{"modality":"TEXT","tokenCount":800},{"modality":"AUDIO","tokenCount":2000}],` +
		`"responseTokensDetails":[{"modality":"TEXT","tokenCount":50},{"modality":"AUDIO","tokenCount":200}]}}`)
	outcome := playLiveSession(t, liveBudgetOptions{Group: 1, NoEntry: true, Model: "gemini-live-1"}, true, `{"setup":{}}`,
		liveAvatarStep{input: liveTextInput("Say hello."), frames: [][]byte{liveSays, receipt}})
	// Fresh: 200 text at 0.375 and 1,000 audio at 1.5 quota. Cached: 800 at 0.01875 and 2,000
	// at 0.075. Output: 50 at 2.25 and 200 at 6.
	require.EqualValues(t, 75+1500+15+150+113+1200, outcome.charge) // 112.5 is rounded up with the sum.
	require.Equal(t, true, outcome.row.Metadata["realtime_billing_complete"])
	require.NotContains(t, outcome.row.Metadata, "billing_estimate_reason")
}

// TestGeminiLiveTranscription settles sessions of the model that only transcribes, on both
// Google hosts: speech costs 1.25 and text 7.5 quota per token. Without a receipt the final
// text is charged like any other output, and the interim text, which Google does not bill, is
// not.
func TestGeminiLiveTranscription(t *testing.T) {
	interim := []byte(`{"serverContent":{"interimInputTranscription":{"text":"` + strings.Repeat("maybe ", 5_000) + `"}}}`)
	final := []byte(`{"serverContent":{"inputTranscription":{"text":"` + strings.Repeat("0123456789", 1_000) + `"}}}`)
	done := []byte(`{"serverContent":{"generationComplete":true}}`)
	receipt := liveModalityReceipt(liveModalities{Audio: 50}, liveModalities{Text: 10})
	for name, vertex := range map[string]bool{"developer": false, "vertex": true} {
		t.Run(name, func(t *testing.T) {
			options := liveBudgetOptions{Group: 1, NoEntry: true, Vertex: vertex, Model: "gemini-transcribe-live-1"}
			const setup = `{"setup":{"inputAudioTranscription":{"mode":"SMART"}}}`
			paid := playLiveSession(t, options, true, setup, liveAvatarStep{input: liveAudioInput(2), frames: [][]byte{interim, final, done, receipt}})
			require.EqualValues(t, 138, paid.charge) // 62.5 and 75.
			require.Equal(t, true, paid.row.Metadata["realtime_billing_complete"])

			cut := playLiveSession(t, options, true, setup, liveAvatarStep{input: liveAudioInput(2), frames: [][]byte{interim, final}})
			require.GreaterOrEqual(t, cut.charge, int64(75_000), "10,000 bytes of text")
			require.LessOrEqual(t, cut.charge, int64(75_000+1_000), "and a little input")
			require.Equal(t, false, cut.row.Metadata["realtime_billing_complete"])
		})
	}
}

// TestGeminiLiveInteractionsModelIsRefused connects with the model that Google serves only
// over its Live Interactions API, even with prices of the operator. The caller is told why
// before anything is dialed or reserved.
func TestGeminiLiveInteractionsModelIsRefused(t *testing.T) {
	for name, vertex := range map[string]bool{"developer": false, "vertex": true} {
		t.Run(name, func(t *testing.T) {
			const balance = int64(1_000_000)
			recorder := newLiveRecorder(balance, balance, nil)
			env := newLiveBudgetEnv(t, liveBudgetOptions{UserQuota: balance, TokenQuota: balance, Group: 1, Vertex: vertex, Model: "gemini-live-duplex-1",
				Entry: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 3, Audio: &model.AudioPricingLocal{PromptRatio: 4, CompletionRatio: 5}}}, recorder.serve)
			_, response, err := websocket.DefaultDialer.Dial(env.gateway, http.Header{"Authorization": []string{"Bearer caller-fixture"}})
			require.ErrorIs(t, err, websocket.ErrBadHandshake)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			require.Equal(t, http.StatusBadRequest, response.StatusCode)
			require.Contains(t, string(body), "Live Interactions API, which this gateway does not support")
			require.Contains(t, string(body), "gemini-live-1")
			env.finish()
			user, token := env.balances()
			require.Equal(t, balance, user)
			require.Equal(t, balance, token)
			require.Zero(t, env.dials.Load())
		})
	}
}
