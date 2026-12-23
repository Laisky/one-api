package controller

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// speechTariff is a positive operator character tariff for a Speech target.
var speechTariff = &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: 10}}

// azureRouteFixture starts a TLS upstream with the given handler, routes the
// shared HTTP client to it and returns the server and its call counter.
func azureRouteFixture(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	old := client.HTTPClient
	client.HTTPClient = srv.Client()
	t.Cleanup(func() { client.HTTPClient = old })
	return srv, &calls
}

// azureRouteRequest builds an audio relay context for an Azure channel with the
// given config, mapping "alias" to actual. Returns: the context, recorder and
// request id.
func azureRouteRequest(t *testing.T, actual, path, body, base, config string, rate *model.ModelConfigLocal) (*gin.Context, *httptest.ResponseRecorder, string) {
	t.Helper()
	c, w, id := protocolContext(t, channeltype.Azure, actual, path, body, base, 1000, 1, false, rate)
	ch, _ := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
	useChannelConfig(t, c, ch, config)
	return c, w, id
}

// azureObserved is one upstream request as the provider saw it.
type azureObserved struct{ uri, apiKey, ocp, media, auth, body string }

// observeAzure returns a handler that records each request and answers with
// MP3 audio, which both the legacy TTS and the Speech request below ask for.
func observeAzure(obs chan<- azureObserved) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		obs <- azureObserved{r.URL.RequestURI(), r.Header.Get("api-key"), r.Header.Get("Ocp-Apim-Subscription-Key"), r.Header.Get("Content-Type"), r.Header.Get("Authorization"), string(raw)}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-fixture-audio"))
	}
}

// TestAzureSpeechRouteRefusesBeforeDispatch asserts that a request routed to
// Azure Speech but unservable as configured refuses locally, before any
// provider call and without charging, so the retry loop may try another
// eligible channel. Nothing falls back to an Azure OpenAI deployment URL.
func TestAzureSpeechRouteRefusesBeforeDispatch(t *testing.T) {
	speech := `{"model":"alias","input":"hello","voice":"alloy","response_format":"wav"}`
	for _, tc := range []struct {
		name, path, config string
		mode, code         int
	}{
		{name: "plain HTTP Speech endpoint", path: "/v1/audio/speech", config: `{"azure_speech_endpoint":"http://eastus.tts.speech.microsoft.com"}`, mode: relaymode.AudioSpeech, code: http.StatusServiceUnavailable},
		{name: "unrecognized host without synthesis path", path: "/v1/audio/speech", config: `{"azure_speech_endpoint":"https://speech.contoso.internal"}`, mode: relaymode.AudioSpeech, code: http.StatusServiceUnavailable},
		{name: "endpoint with a query", path: "/v1/audio/speech", config: `{"azure_speech_endpoint":"https://eastus.tts.speech.microsoft.com?key=x"}`, mode: relaymode.AudioSpeech, code: http.StatusServiceUnavailable},
		{name: "Speech target asked to transcribe", path: "/v1/audio/transcriptions", config: `{"azure_speech_endpoint":"https://eastus.tts.speech.microsoft.com"}`, mode: relaymode.AudioTranscription, code: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, 1000, false)
			srv, calls := azureRouteFixture(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
			c, _, _ := azureRouteRequest(t, azure.SpeechOpenAIVoices, tc.path, speech, srv.URL, tc.config, speechTariff)
			// A transcription request names its model in a multipart form; map
			// the default model so it, too, resolves to the Speech target.
			c.Set(ctxkey.ModelMapping, map[string]string{"alias": azure.SpeechOpenAIVoices, "whisper-1": azure.SpeechOpenAIVoices})
			err := RelayAudioHelper(c, tc.mode)
			drainCriticalTasks(t)
			require.NotNil(t, err)
			require.Equal(t, tc.code, err.StatusCode)
			require.True(t, adaptor.IsChannelCapabilityRefusal(err.RawError), err.Message)
			require.Zero(t, calls.Load())
			require.Equal(t, int64(1000), reloadUserQuota(t))
		})
	}
}

// TestAzureLegacyDeploymentNamedLikeSpeechTarget is the collision check: on a
// channel without azure_speech_endpoint (every existing row), a deployment
// that happens to be named like a Speech target keeps the Azure OpenAI TTS
// protocol exactly as on main: JSON to the deployment URL with the api-key
// header, never SSML or a Speech key header.
func TestAzureLegacyDeploymentNamedLikeSpeechTarget(t *testing.T) {
	for _, target := range []string{"tts-1", azure.SpeechOpenAIVoices, azure.SpeechOpenAIHDVoices} {
		t.Run(target, func(t *testing.T) {
			xaiVideoSetup(t, 1000, false)
			obs := make(chan azureObserved, 1)
			srv, calls := azureRouteFixture(t, observeAzure(obs))
			c, w, _ := azureRouteRequest(t, target, "/v1/audio/speech", `{"model":"alias","input":"hello","voice":"alloy"}`, srv.URL, `{"api_version":"2025-04-01-preview"}`, nil)
			err := RelayAudioHelper(c, relaymode.AudioSpeech)
			drainCriticalTasks(t)
			require.Nil(t, err)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "ID3-fixture-audio", w.Body.String())
			require.EqualValues(t, 1, calls.Load())
			got := <-obs
			require.Equal(t, "/openai/deployments/"+target+"/audio/speech?api-version=2025-04-01-preview", got.uri)
			require.Equal(t, "upstream-fixture-key", got.apiKey)
			require.Empty(t, got.ocp)
			require.Empty(t, got.auth)
			require.Equal(t, "application/json", got.media)
			require.Contains(t, got.body, `"input":"hello"`)
		})
	}
}

// TestAzureUnifiedChannelServesLegacyTTSAndSpeech proves one Azure channel
// with one key serves the existing Azure OpenAI TTS deployment and Azure
// Speech side by side, under concurrent traffic: each request takes its own
// URL, header and body, and only the Speech request uses the Speech protocol.
func TestAzureUnifiedChannelServesLegacyTTSAndSpeech(t *testing.T) {
	xaiVideoSetup(t, 100000, false)
	obs := make(chan azureObserved, 64)
	srv, calls := azureRouteFixture(t, observeAzure(obs))
	config := `{"api_version":"2025-04-01-preview","azure_speech_endpoint":"` + srv.URL + `/cognitiveservices/v1"}`
	const rounds = 8
	var wg sync.WaitGroup
	errs := make(chan error, 2*rounds)
	for round := range rounds {
		for _, target := range []string{"tts-1", azure.SpeechOpenAIVoices} {
			wg.Add(1)
			go func(round int, target string) {
				defer wg.Done()
				body := `{"model":"alias","input":"hello","voice":"alloy","response_format":"mp3"}`
				c, _, _ := protocolContext(t, channeltype.Azure, target, "/v1/audio/speech", body, srv.URL, 100000, 1, false, speechTariff)
				// Independent requests each own one request-cost row.
				c.Set(ctxkey.RequestId, fmt.Sprintf("azure-unified-%d-%s", round, target))
				ch, _ := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
				ch.Config = config
				cfg, err := ch.LoadConfig()
				if err != nil {
					errs <- err
					return
				}
				c.Set(ctxkey.Config, cfg)
				if relayErr := RelayAudioHelper(c, relaymode.AudioSpeech); relayErr != nil {
					errs <- relayErr.RawError
				}
			}(round, target)
		}
	}
	wg.Wait()
	drainCriticalTasks(t)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 2*rounds, calls.Load())
	legacy, speech := 0, 0
	for range 2 * rounds {
		select {
		case got := <-obs:
			switch got.uri {
			case "/openai/deployments/tts-1/audio/speech?api-version=2025-04-01-preview":
				legacy++
				require.Equal(t, "upstream-fixture-key", got.apiKey)
				require.Empty(t, got.ocp)
				require.Equal(t, "application/json", got.media)
			case "/cognitiveservices/v1":
				speech++
				require.Equal(t, "upstream-fixture-key", got.ocp, "Speech reuses the channel's one resource key")
				require.Empty(t, got.apiKey)
				require.Empty(t, got.auth)
				require.Equal(t, "application/ssml+xml", got.media)
				require.Contains(t, got.body, "<speak")
			default:
				t.Fatalf("unexpected upstream request %q", got.uri)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing upstream observation")
		}
	}
	require.Equal(t, rounds, legacy)
	require.Equal(t, rounds, speech)
}

// TestAzureSpeechTransportOutcome separates a transport failure before the
// request reached Azure Speech, which may be retried, from one after the
// request was fully written, whose billable outcome is unknown and must never
// be replayed. The first refunds the reservation and the second publishes it. The
// faults are real transport faults: a closed listener and a connection hijacked and
// closed by the server.
func TestAzureSpeechTransportOutcome(t *testing.T) {
	body := `{"model":"alias","input":"hello","voice":"alloy","response_format":"wav"}`

	t.Run("failure after the request was written is ambiguous", func(t *testing.T) {
		xaiVideoSetup(t, 1000, false)
		srv, calls := azureRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.Close()
		})
		c, _, id := azureRouteRequest(t, azure.SpeechOpenAIVoices, "/v1/audio/speech", body, srv.URL, speechAzureConfig(srv.URL), speechTariff)
		err := RelayAudioHelper(c, relaymode.AudioSpeech)
		drainCriticalTasks(t)
		SettleTerminalRetainedReservation(c)
		drainCriticalTasks(t)
		require.NotNil(t, err)
		require.Equal(t, http.StatusBadGateway, err.StatusCode)
		require.Equal(t, "azure_speech_outcome_unknown", err.Code)
		require.True(t, c.GetBool(ctxkey.AudioOutcomeAmbiguous))
		require.EqualValues(t, 1, calls.Load())
		require.Equal(t, int64(975), reloadUserQuota(t), "5 characters at $10 per million")
		require.EqualValues(t, 25, requestCostQuota(t, id))
	})

	t.Run("failure before the request was written is retryable", func(t *testing.T) {
		xaiVideoSetup(t, 1000, false)
		srv, calls := azureRouteFixture(t, func(w http.ResponseWriter, r *http.Request) {})
		base := srv.URL
		srv.Close()
		c, _, _ := azureRouteRequest(t, azure.SpeechOpenAIVoices, "/v1/audio/speech", body, base, speechAzureConfig(base), speechTariff)
		err := RelayAudioHelper(c, relaymode.AudioSpeech)
		drainCriticalTasks(t)
		require.NotNil(t, err)
		require.Equal(t, http.StatusBadGateway, err.StatusCode)
		require.Equal(t, "azure_speech_request_failed", err.Code)
		require.False(t, c.GetBool(ctxkey.AudioOutcomeAmbiguous))
		require.Zero(t, calls.Load())
		require.Equal(t, int64(1000), reloadUserQuota(t))
	})
}

// TestAzureInstanceReadinessPerModel asserts that readiness resolves the
// protocol per model like the relay: an existing row is evaluated exactly as
// before, and on a Speech-enabled channel only Speech-targeted models are
// judged by the Speech endpoint and character tariff.
func TestAzureInstanceReadinessPerModel(t *testing.T) {
	provider := ResolveChannelPricingAdaptor(channeltype.Azure)
	at := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	models := []string{"gpt-4o", "tts-1", "voice"}
	mapping := map[string]string{"voice": azure.SpeechOpenAIVoices}

	legacy := EvaluateChannelPricingReadiness(provider, models, mapping, nil, at)
	require.Equal(t, legacy, EvaluateChannelInstancePricingReadiness(channeltype.Azure, "", provider, models, mapping, nil, at),
		"a channel without azure_speech_endpoint is evaluated exactly as before")

	// gapsFor keeps the gaps of one model, in order.
	gapsFor := func(gaps []ChannelPricingGap, name string) []ChannelPricingGap {
		kept := make([]ChannelPricingGap, 0)
		for _, gap := range gaps {
			if gap.Model == name {
				kept = append(kept, gap)
			}
		}
		return kept
	}
	const regional = "https://eastus.tts.speech.microsoft.com"
	gaps := EvaluateChannelInstancePricingReadiness(channeltype.Azure, regional, provider, models, mapping, nil, at)
	for _, name := range []string{"gpt-4o", "tts-1"} {
		require.Equal(t, gapsFor(legacy, name), gapsFor(gaps, name), "%s keeps its original readiness", name)
	}
	voice := gapsFor(gaps, "voice")
	require.Len(t, voice, 1)
	require.Equal(t, PricingRequirementAzureSpeechTariff, voice[0].Requirement)

	priced := map[string]model.ModelConfigLocal{azure.SpeechOpenAIVoices: *speechTariff}
	require.Empty(t, gapsFor(EvaluateChannelInstancePricingReadiness(channeltype.Azure, regional, provider, models, mapping, priced, at), "voice"))

	voice = gapsFor(EvaluateChannelInstancePricingReadiness(channeltype.Azure, "https://speech.contoso.internal", provider, models, mapping, priced, at), "voice")
	require.Len(t, voice, 1)
	require.Equal(t, PricingRequirementAzureSpeechEndpoint, voice[0].Requirement)

	// The setting means nothing on another channel type.
	openaiProvider := ResolveChannelPricingAdaptor(channeltype.OpenAI)
	require.Equal(t, EvaluateChannelPricingReadiness(openaiProvider, models, mapping, nil, at),
		EvaluateChannelInstancePricingReadiness(channeltype.OpenAI, regional, openaiProvider, models, mapping, nil, at))
}
