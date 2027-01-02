package controller

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

func TestCohereNativeTranscriptionHTTP(t *testing.T) {
	const balance int64 = 10000
	for _, tc := range []struct {
		name, model, overridePath string
		explicit, reject, free    bool
	}{
		{name: "legacy", model: "cohere-transcribe-03-2026", explicit: true},
		{name: "pro", model: "cohere-transcribe-2.0", explicit: true},
		{name: "nano_override", model: "cohere-transcribe-2.0-nano", overridePath: "/custom/transcription", explicit: true},
		{name: "arabic", model: "cohere-transcribe-arabic-07-2026", explicit: true},
		{name: "explicit_free", model: "cohere-transcribe-2.0", explicit: true, free: true},
		{name: "missing_price", model: "cohere-transcribe-2.0-nano", reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			calls := 0
			var wantCharge int64 = 100
			if tc.free {
				wantCharge = 0
			}
			base := serveProvider(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				path := "/v2/audio/transcriptions"
				if tc.overridePath != "" {
					path = tc.overridePath
				}
				require.Equal(t, path, r.URL.Path)
				require.NoError(t, r.ParseMultipartForm(1<<20))
				require.Equal(t, tc.model, r.FormValue("model"))
				require.Equal(t, "verbose_json", r.FormValue("response_format"))
				require.Equal(t, "auto", r.FormValue("language"))
				require.Equal(t, "word", r.FormValue("timestamp_granularities[]"))
				require.Equal(t, "clean", r.FormValue("transcript_mode"))
				file, _, err := r.FormFile("file")
				require.NoError(t, err)
				defer file.Close()
				audio, err := io.ReadAll(file)
				require.NoError(t, err)
				require.Equal(t, silentWAV(t, 2), audio)
				require.Equal(t, balance-wantCharge, reloadUserQuota(t))
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"text":"one","words":[{"word":"one","start":0.1,"end":0.2}]}`)
			})
			var form bytes.Buffer
			writer := multipart.NewWriter(&form)
			for k, v := range map[string]string{"model": "alias", "response_format": "verbose_json", "language": "auto", "timestamp_granularities[]": "word", "transcript_mode": "clean"} {
				require.NoError(t, writer.WriteField(k, v))
			}
			part, err := writer.CreateFormFile("file", "record.wav")
			require.NoError(t, err)
			_, err = part.Write(silentWAV(t, 2))
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			var local *model.ModelConfigLocal
			if tc.explicit {
				audio := &model.AudioPricingLocal{UsdPerSecond: .0001}
				if tc.free {
					audio = &model.AudioPricingLocal{InputUnit: "seconds", InputPriceQuantity: 1}
				}
				local = &model.ModelConfigLocal{Audio: audio}
			}
			c, w, id := protocolContext(t, channeltype.Cohere, tc.model, "/v1/audio/transcriptions", form.String(), base, balance, 1, false, local)
			c.Request.Header.Set("Content-Type", writer.FormDataContentType())
			c.Set(ctxkey.ContentType, writer.FormDataContentType())
			if tc.overridePath != "" {
				c.Set(ctxkey.Config, model.ChannelConfig{EndpointURLs: map[string]string{"audio_transcription": base + tc.overridePath}})
			}
			result := RelayAudioHelper(c, relaymode.AudioTranscription)
			drainCriticalTasks(t)
			if tc.reject {
				require.NotNil(t, result)
				require.True(t, adaptor.IsRequestPricingNotConfigured(result.RawError))
				require.Equal(t, 0, calls)
				require.Equal(t, balance, reloadUserQuota(t))
				return
			}
			require.Nil(t, result)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), `"words":[{"word":"one"`)
			require.Equal(t, 1, calls)
			require.Equal(t, balance-wantCharge, reloadUserQuota(t))
			if wantCharge > 0 {
				require.Equal(t, wantCharge, consumeLogQuota(t, id))
			}
			var token model.Token
			require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
			require.Equal(t, balance-wantCharge, token.RemainQuota)
		})
	}
}

func TestCohereAudioRejectsOtherOperations(t *testing.T) {
	xaiVideoSetup(t, 10000, false)
	for _, mode := range []int{relaymode.AudioTranslation, relaymode.AudioSpeech} {
		c, _, _ := protocolContext(t, channeltype.Cohere, "cohere-transcribe-2.0", "/v1/audio/speech", `{"model":"alias","input":"hello"}`, "https://example.invalid", 10000, 1, false, nil)
		err := RelayAudioHelper(c, mode)
		require.NotNil(t, err)
		require.Equal(t, http.StatusBadRequest, err.StatusCode)
		require.Equal(t, "unsupported_audio_operation", err.Code)
		require.Equal(t, int64(10000), reloadUserQuota(t))
	}
}
