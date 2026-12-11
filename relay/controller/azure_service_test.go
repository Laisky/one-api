package controller

import (
	"io"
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
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// speechTariff is a positive operator character tariff for a Speech target.
var speechTariff = &model.ModelConfigLocal{Audio: &model.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: 10}}

// azureServiceFixture starts a TLS upstream with the given handler, routes the
// shared HTTP client to it and returns the server and its call counter.
func azureServiceFixture(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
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

// azureServiceRequest builds an audio relay context for an Azure channel
// instance with the given config. Returns: the context and request id.
func azureServiceRequest(t *testing.T, actual, path, body, base, config string, rate *model.ModelConfigLocal) (*gin.Context, *httptest.ResponseRecorder, string) {
	t.Helper()
	c, w, id := protocolContext(t, channeltype.Azure, actual, path, body, base, 1000, 1, false, rate)
	ch, _ := c.MustGet(ctxkey.ChannelModel).(*model.Channel)
	useAzureService(t, c, ch, config)
	return c, w, id
}

// TestAzureServiceRefusesBeforeDispatch asserts that an instance whose service
// cannot serve the request refuses locally, before any provider call and
// without charging, so the retry loop may try another eligible channel.
func TestAzureServiceRefusesBeforeDispatch(t *testing.T) {
	speech := `{"model":"alias","input":"hello","voice":"alloy","response_format":"wav"}`
	for _, tc := range []struct {
		name, actual, path, config string
		mode, code                 int
	}{
		{name: "unknown service never falls back to Azure OpenAI", actual: azure.SpeechOpenAIVoices, path: "/v1/audio/speech", config: `{"azure_service":"speach"}`, mode: relaymode.AudioSpeech, code: http.StatusServiceUnavailable},
		{name: "legacy instance with a Speech target", actual: azure.SpeechOpenAIVoices, path: "/v1/audio/speech", config: `{"api_version":"2025-04-01-preview"}`, mode: relaymode.AudioSpeech, code: http.StatusServiceUnavailable},
		{name: "legacy instance with an HD Speech target", actual: azure.SpeechOpenAIHDVoices, path: "/v1/audio/speech", config: "", mode: relaymode.AudioSpeech, code: http.StatusServiceUnavailable},
		{name: "Speech instance asked to transcribe", actual: azure.SpeechOpenAIVoices, path: "/v1/audio/transcriptions", config: speechAzureConfig, mode: relaymode.AudioTranscription, code: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, 1000, false)
			srv, calls := azureServiceFixture(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
			c, _, _ := azureServiceRequest(t, tc.actual, tc.path, speech, srv.URL, tc.config, speechTariff)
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

// TestAzureLegacyInstanceSpeechUnchanged is the differential check: an Azure
// channel without azure_service still sends OpenAI-compatible JSON to the
// deployment URL with the api-key header, never SSML or a Speech key header.
func TestAzureLegacyInstanceSpeechUnchanged(t *testing.T) {
	xaiVideoSetup(t, 1000, false)
	type observed struct{ uri, apiKey, ocp, media, auth string }
	obs := make(chan observed, 1)
	srv, calls := azureServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		obs <- observed{r.URL.RequestURI(), r.Header.Get("api-key"), r.Header.Get("Ocp-Apim-Subscription-Key"), r.Header.Get("Content-Type"), r.Header.Get("Authorization")}
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3-fixture-audio"))
	})
	c, w, _ := azureServiceRequest(t, "tts-1", "/v1/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy"}`, srv.URL, `{"api_version":"2025-04-01-preview"}`, nil)
	err := RelayAudioHelper(c, relaymode.AudioSpeech)
	drainCriticalTasks(t)
	require.Nil(t, err)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "ID3-fixture-audio", w.Body.String())
	require.EqualValues(t, 1, calls.Load())
	got := <-obs
	require.Equal(t, "/openai/deployments/tts-1/audio/speech?api-version=2025-04-01-preview", got.uri)
	require.Equal(t, "upstream-fixture-key", got.apiKey)
	require.Empty(t, got.ocp)
	require.Empty(t, got.auth)
	require.Equal(t, "application/json", got.media)
}

// TestAzureSpeechTransportOutcome separates a transport failure before the
// request reached Azure Speech, which may be retried, from one after the
// request was fully written, whose billable outcome is unknown and must never
// be replayed. Both refund the reservation.
func TestAzureSpeechTransportOutcome(t *testing.T) {
	body := `{"model":"alias","input":"hello","voice":"alloy","response_format":"wav"}`

	t.Run("failure after the request was written is ambiguous", func(t *testing.T) {
		xaiVideoSetup(t, 1000, false)
		srv, calls := azureServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_ = conn.Close()
		})
		c, _, _ := azureServiceRequest(t, azure.SpeechOpenAIVoices, "/v1/audio/speech", body, srv.URL, speechAzureConfig, speechTariff)
		err := RelayAudioHelper(c, relaymode.AudioSpeech)
		drainCriticalTasks(t)
		require.NotNil(t, err)
		require.Equal(t, http.StatusBadGateway, err.StatusCode)
		require.Equal(t, "azure_speech_outcome_unknown", err.Code)
		require.True(t, c.GetBool(adaptor.AudioOutcomeAmbiguousKey))
		require.EqualValues(t, 1, calls.Load())
		require.Equal(t, int64(1000), reloadUserQuota(t), "the reservation is refunded")
	})

	t.Run("failure before the request was written is retryable", func(t *testing.T) {
		xaiVideoSetup(t, 1000, false)
		srv, calls := azureServiceFixture(t, func(w http.ResponseWriter, r *http.Request) {})
		base := srv.URL
		srv.Close()
		c, _, _ := azureServiceRequest(t, azure.SpeechOpenAIVoices, "/v1/audio/speech", body, base, speechAzureConfig, speechTariff)
		err := RelayAudioHelper(c, relaymode.AudioSpeech)
		drainCriticalTasks(t)
		require.NotNil(t, err)
		require.Equal(t, http.StatusBadGateway, err.StatusCode)
		require.Equal(t, "azure_speech_request_failed", err.Code)
		require.False(t, c.GetBool(adaptor.AudioOutcomeAmbiguousKey))
		require.Zero(t, calls.Load())
		require.Equal(t, int64(1000), reloadUserQuota(t))
	})
}

// TestAzurePricingAdaptorPerInstance asserts that two instances of the Azure
// channel type in one process resolve independent pricing views.
func TestAzurePricingAdaptorPerInstance(t *testing.T) {
	speech := &metalib.Meta{ChannelType: channeltype.Azure, Config: model.ChannelConfig{AzureService: azure.ServiceSpeech}}
	legacy := &metalib.Meta{ChannelType: channeltype.Azure, APIType: channeltype.ToAPIType(channeltype.Azure)}
	speechAdaptor := resolvePricingAdaptor(speech)
	legacyAdaptor := resolvePricingAdaptor(legacy)
	require.IsType(t, &azure.SpeechAdaptor{}, speechAdaptor)
	require.IsType(t, &azure.Adaptor{}, legacyAdaptor)
	require.Contains(t, speechAdaptor.GetModelList(), azure.SpeechOpenAIVoices)
	require.NotContains(t, legacyAdaptor.GetModelList(), azure.SpeechOpenAIVoices)
	// Resolving the Speech view must not change the legacy catalog.
	require.Equal(t, legacyAdaptor.GetModelList(), resolvePricingAdaptor(legacy).GetModelList())
}
