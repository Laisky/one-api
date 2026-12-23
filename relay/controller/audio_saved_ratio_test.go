package controller

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestSavedDefaultRatioKeepsThePublishedAudioPrice proves that a channel which stored
// the bare ratio of the price list, of today or of an earlier release, pays the same as a
// channel that stored nothing. The recording lasts two seconds.
func TestSavedDefaultRatioKeepsThePublishedAudioPrice(t *testing.T) {
	const speech = `"input":"hello"`
	for _, tc := range []struct {
		name, model, speech string
		channel             int
		ratio               float64
		want                int64
	}{
		// $0.111 and $0.04 per hour with a minimum of ten seconds
		// (https://groq.com/pricing). Releases before 2026-05-18 wrote the price of an hour
		// as if it were the price of 1M tokens.
		{"groq whisper", "whisper-large-v3", "", channeltype.Groq, 0.0555, 155},
		{"groq whisper turbo", "whisper-large-v3-turbo", "", channeltype.Groq, 0.02, 56},
		// $0.006, $0.003 and $0.0024 per minute. The ratio beside a duration price only
		// serves token receipts.
		{"openai whisper", "whisper-1", "", channeltype.OpenAI, 3, 100},
		{"mistral transcribe", "voxtral-mini-transcribe-2602", "", channeltype.Mistral, 0.05, 50},
		{"zai transcribe", "glm-asr-2512", "", channeltype.Zai, 0.015, 40},
		// CNY 16 per 1M tokens and CNY 2 per 10,000 characters (https://bigmodel.cn/pricing);
		// releases before 2026-11-19 shipped placeholders.
		{"zhipu transcribe", "glm-asr-2512", "", channeltype.Zhipu, 0.5 / 600 * ratio.QuotaPerRMB, 23},
		{"zhipu speech", "glm-tts", speech, channeltype.Zhipu, 0.2 / 3000 * ratio.QuotaPerRMB, 72},
		{"openai speech", "tts-1", speech, channeltype.OpenAI, 7.5, 38},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := audioCall{channel: tc.channel, model: tc.model, speech: tc.speech, answer: audioAnswer(http.StatusOK, "application/json", `{"text":"hello"}`)}
			if tc.speech != "" {
				call.answer = audioAnswer(http.StatusOK, "audio/mpeg", "ID3")
			}
			unsaved := call.relay(t)
			require.Nil(t, unsaved.err)
			require.Equal(t, tc.want, unsaved.charged, "the published price")

			for name, config := range map[string]model.ModelConfigLocal{
				"ratio":                  {Ratio: tc.ratio},
				"ratio and other fields": {Ratio: tc.ratio, CompletionRatio: 1, MaxTokens: 100},
			} {
				call.config = &config
				saved := call.relay(t)
				require.Nil(t, saved.err, name)
				require.Equal(t, tc.want, saved.charged, name)
				require.Equal(t, unsaved.held, saved.held, name)
			}
		})
	}
}

// TestOperatorAudioRatioHasOneUnit proves that a ratio which no price list ever had stays
// the operator's price: quota per token, with ten tokens per second of the billable
// duration, or per character of speech. The log names a catalogue price that is higher.
func TestOperatorAudioRatioHasOneUnit(t *testing.T) {
	for _, tc := range []struct {
		name, model, speech string
		channel             int
		ratio               float64
		want                int64
		unit                string
	}{
		{"below the catalogue", "whisper-large-v3", "", channeltype.Groq, 0.06, 6,
			"seconds at 10 tokens per second (operator ratio per token), cheaper than the catalogue price of 155 quota"},
		{"above the catalogue", "whisper-large-v3", "", channeltype.Groq, 2, 200,
			"seconds at 10 tokens per second (operator ratio per token)"},
		{"former default of another provider", "whisper-1", "", channeltype.OpenAI, 0.0555, 2,
			"seconds at 10 tokens per second (operator ratio per token), cheaper than the catalogue price of 100 quota"},
		{"speech", "voxtral-mini-tts-2603", `"input":"hello"`, channeltype.Mistral, 2, 10,
			"characters (operator ratio per unit), cheaper than the catalogue price of 40 quota"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := audioAnswer(http.StatusOK, "application/json", `{"text":"hello","audio_data":"SUQz"}`)
			got := audioCall{channel: tc.channel, model: tc.model, speech: tc.speech, answer: answer,
				config: &model.ModelConfigLocal{Ratio: tc.ratio}}.relay(t)
			require.Nil(t, got.err)
			require.Equal(t, tc.want, got.held)
			require.Equal(t, tc.want, got.charged)
			require.Contains(t, got.log.Content, "audio input unit "+tc.unit+", model rate")
			requireAudioLabel(t, got.log, "")
		})
	}
}
