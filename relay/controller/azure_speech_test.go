package controller

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// speechAzureConfig returns an Azure channel config that opts in to Azure
// Speech with an explicit endpoint on the given test origin. The test origin is
// not an Azure host, so the synthesis path is spelled out as an operator must.
func speechAzureConfig(origin string) string {
	return `{"azure_speech_endpoint":"` + origin + `/cognitiveservices/v1"}`
}

// useChannelConfig binds the selected channel's config exactly as
// SetupContextForSelectedChannel does, so the relay metadata sees it.
func useChannelConfig(t *testing.T, c *gin.Context, ch *model.Channel, raw string) {
	t.Helper()
	ch.Config = raw
	cfg, err := ch.LoadConfig()
	require.NoError(t, err)
	c.Set(ctxkey.Config, cfg)
}

// TestAzureSpeechMigrationHTTP exercises the legacy public alias, real TLS wire
// format, quota reservation and settlement against an isolated upstream, on an
// Azure channel that opted in with an explicit azure_speech_endpoint.
func TestAzureSpeechMigrationHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, model, format, extra, wantVoice                                       string
		code                                                                        int
		status                                                                      int
		balance, wantCharge                                                         int64
		missingPrice, redirect, empty, disconnect, zeroPrice, wrongCodec, freeGroup bool
	}{
		{name: "standard", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", status: 200, balance: 1000, wantCharge: 25},
		{name: "hd", model: "azure-speech-openai-hd", format: "wav", wantVoice: "en-US-AlloyMultilingualNeuralHD", status: 200, balance: 1000, wantCharge: 25},
		{name: "unsupported format", model: "azure-speech-openai", format: "flac", code: 400, balance: 1000},
		{name: "unsupported instructions", model: "azure-speech-openai", format: "wav", extra: ",\"instructions\":\"softly\"", code: 400, balance: 1000},
		{name: "insufficient quota", model: "azure-speech-openai", format: "wav", code: 403, balance: 1},
		{name: "paid empty audio", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", code: 502, status: 200, balance: 1000, wantCharge: 25, empty: true},
		{name: "downstream write failure", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", code: 500, status: 200, balance: 1000, wantCharge: 25, disconnect: true},
		{name: "wrong concrete audio type", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", code: 502, status: 200, balance: 1000, wantCharge: 25, wrongCodec: true},
		{name: "free group", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", status: 200, balance: 1000, freeGroup: true},
		{name: "missing price amount", model: "azure-speech-openai", format: "wav", code: 503, balance: 1000, zeroPrice: true},
		{name: "missing tariff", model: "azure-speech-openai", format: "wav", code: 503, balance: 1000, missingPrice: true},
		{name: "upstream key rejection refunds", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", code: 401, status: 401, balance: 1000},
		{name: "upstream unavailable keeps the reservation", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", code: 503, status: 503, balance: 1000, wantCharge: 25},
		{name: "upstream limit refunds", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", code: 429, status: 429, balance: 1000},
		{name: "redirect is not followed", model: "azure-speech-openai", format: "wav", wantVoice: "en-US-AlloyMultilingualNeural", code: 502, status: 307, balance: 1000, redirect: true},
		{name: "unsupported voice", model: "azure-speech-openai", format: "wav", extra: ",\"speed\":1.25", code: 400, balance: 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, tc.balance, false)
			var calls atomic.Int32
			type spoken struct {
				Name string `xml:"name,attr"`
				Text string `xml:",chardata"`
			}
			type observed struct {
				path, auth, key, media, format string
				voice                          spoken
				err                            error
			}
			obs := make(chan observed, 2)
			sound := silentWAV(t, 1)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var doc struct {
					XMLName xml.Name `xml:"speak"`
					Voice   spoken   `xml:"voice"`
				}
				err := xml.NewDecoder(r.Body).Decode(&doc)
				obs <- observed{r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("Ocp-Apim-Subscription-Key"), r.Header.Get("Content-Type"), r.Header.Get("X-Microsoft-OutputFormat"), doc.Voice, err}
				if tc.redirect {
					w.Header().Set("Location", "/unexpected")
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				if tc.status != 200 {
					w.WriteHeader(max(400, tc.status))
					return
				}
				w.Header().Set("Content-Type", "audio/x-wav")
				if tc.wrongCodec {
					w.Header().Set("Content-Type", "audio/mpeg")
				}
				if !tc.empty {
					_, _ = w.Write(sound)
				}
			}))
			t.Cleanup(srv.Close)
			old := client.HTTPClient
			client.HTTPClient = srv.Client()
			t.Cleanup(func() { client.HTTPClient = old })
			var rate *model.ModelConfigLocal
			if !tc.missingPrice {
				rate = &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: 10}}
			}
			if tc.zeroPrice {
				rate.Audio.InputPriceUsd = 0
			}
			group := 1.0
			if tc.freeGroup {
				group = 0
			}
			c, w, id := protocolContext(t, channeltype.Azure, tc.model, "/v1/audio/speech", `{"model":"alias","input":"你<&🙂","voice":"alloy","response_format":"`+tc.format+`"`+tc.extra+`}`, srv.URL, tc.balance, group, false, rate)
			ch, _ := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
			useChannelConfig(t, c, ch, speechAzureConfig(srv.URL))
			if tc.disconnect {
				c.Writer = xaiDisconnectedWriter{ResponseWriter: c.Writer}
			}
			err := RelayAudioHelper(c, relaymode.AudioSpeech)
			drainCriticalTasks(t)
			SettleTerminalRetainedReservation(c)
			drainCriticalTasks(t)
			if tc.code == 0 {
				require.Nil(t, err)
				require.Equal(t, 200, w.Code)
				require.Equal(t, sound, w.Body.Bytes())
				require.Equal(t, "audio/wav", w.Header().Get("Content-Type"))
			} else {
				require.NotNil(t, err)
				require.Equal(t, tc.code, err.StatusCode)
				if tc.status == 0 && tc.code == 400 {
					// A parameter this protocol cannot honor is a local,
					// pre-dispatch refusal: another eligible channel may serve it.
					require.True(t, adaptor.IsChannelCapabilityRefusal(err.RawError))
				}
				if tc.status == 0 && (tc.missingPrice || tc.zeroPrice) {
					require.True(t, adaptor.IsRequestPricingNotConfigured(err.RawError))
				}
				if tc.status >= 400 {
					require.True(t, err.FromUpstream)
					require.False(t, err.IsOneAPIError())
					require.Equal(t, "azure_speech_upstream_error", err.Code)
					require.Equal(t, "Azure Speech rejected the synthesis request", err.Message)
				}
			}
			require.Equal(t, tc.balance-tc.wantCharge, reloadUserQuota(t))
			if tc.wantCharge != 0 || tc.status >= 400 {
				require.Equal(t, tc.wantCharge, requestCostQuota(t, id))
			}
			if tc.status == 0 {
				require.Zero(t, calls.Load())
				return
			}
			require.EqualValues(t, 1, calls.Load())
			got := <-obs
			require.NoError(t, got.err)
			require.Equal(t, "/cognitiveservices/v1", got.path)
			require.Empty(t, got.auth)
			require.Equal(t, "upstream-fixture-key", got.key)
			require.Equal(t, "application/ssml+xml", got.media)
			require.Equal(t, "riff-24khz-16bit-mono-pcm", got.format)
			require.Equal(t, tc.wantVoice, got.voice.Name)
			require.Equal(t, "你<&🙂", got.voice.Text)
		})
	}
}
