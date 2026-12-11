package router

import (
	"encoding/xml"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

const (
	// e2eUnifiedKey, e2eSpeechOnlyKey and e2eLegacyAzureKey attribute upstream
	// calls to a unified Foundry channel, a standalone Speech channel and an
	// existing Azure OpenAI channel, all of the same Azure channel type.
	e2eUnifiedKey     = "azure-unified-resource-key"
	e2eSpeechOnlyKey  = "azure-speech-resource-key"
	e2eLegacyAzureKey = "azure-openai-resource-key"
	// e2eSpeechBase is a regional Azure Speech endpoint; the fake upstream's
	// dialer serves it locally.
	e2eSpeechBase = "https://eastus.tts.speech.microsoft.com"
	// e2eSpeechTariff is a positive operator character tariff for the
	// standard Speech target: 10 USD per million characters.
	e2eSpeechTariff = `{"azure-speech-openai":{"audio":{"input_unit":"characters","input_price_quantity":1000000,"input_price_usd":10}}}`
	// e2eSpeechMapping maps the public alias "voice" to the standard Speech target.
	e2eSpeechMapping = `{"voice":"azure-speech-openai"}`
)

// e2eUnifiedChannel is one Azure channel for a Foundry resource that serves
// Azure OpenAI chat, the legacy tts-1 deployment and Azure Speech with one
// key. Only "voice" maps to a Speech target; tts-1 stays a deployment.
func e2eUnifiedChannel(priority int64) e2eChannel {
	return e2eChannel{ID: 7102, Type: channeltype.Azure, Key: e2eUnifiedKey, Priority: priority, BaseURL: e2eAzureBase,
		Models: "gpt-4o-mini,tts-1,voice", ModelMapping: e2eSpeechMapping, ModelConfigs: e2eSpeechTariff,
		Config: `{"api_version":"2025-04-01-preview","azure_speech_endpoint":"` + e2eSpeechBase + `"}`}
}

// e2eSpeechOnlyChannel is a standalone Speech resource configured as another
// instance of the same Azure channel type, with its own key.
func e2eSpeechOnlyChannel(priority int64) e2eChannel {
	return e2eChannel{ID: 7103, Type: channeltype.Azure, Key: e2eSpeechOnlyKey, Priority: priority, BaseURL: e2eSpeechBase,
		Models: "voice", ModelMapping: e2eSpeechMapping, ModelConfigs: e2eSpeechTariff,
		Config: `{"azure_speech_endpoint":"` + e2eSpeechBase + `"}`}
}

// e2eLegacyAzureChannel is an existing Azure OpenAI channel stored exactly as
// rows created before this change: no azure_speech_endpoint.
func e2eLegacyAzureChannel(priority int64) e2eChannel {
	return e2eChannel{ID: 7101, Type: channeltype.Azure, Key: e2eLegacyAzureKey, Priority: priority, BaseURL: e2eAzureBase,
		Models: "tts-1,gpt-4o-mini,voice", Config: e2eAzureConfig}
}

// e2eSpeechResponder answers Speech synthesis with WAV bytes, Azure OpenAI
// speech with MP3 bytes, and Azure OpenAI chat with a usage receipt. speechStatus
// overrides the Speech status when non-zero.
func e2eSpeechResponder(speechStatus int) e2eResponder {
	return func(call e2eCall) e2eReply {
		switch {
		case call.Path == "/cognitiveservices/v1":
			if speechStatus != 0 {
				return e2eReply{Status: speechStatus, Body: `{"error":"limited"}`}
			}
			return e2eReply{ContentType: "audio/x-wav", Body: "RIFF-fixture-audio"}
		case strings.HasSuffix(call.Path, "/audio/speech"):
			return e2eReply{ContentType: "audio/mpeg", Body: "ID3-fixture-audio"}
		default:
			return e2eSuccess(call, "gpt-4o-mini", "", e2eUsage{Input: 10, Output: 5})
		}
	}
}

// TestAzureUnifiedChannelThroughRouting drives one unified Azure channel
// through token auth, channel selection and the relays: chat and the legacy
// tts-1 deployment keep the Azure OpenAI protocol, and the "voice" alias uses
// Azure Speech, all with the same channel and key. Only the Speech request is
// charged at the operator character tariff.
func TestAzureUnifiedChannelThroughRouting(t *testing.T) {
	env := newE2EEnv(t, e2eSpeechResponder(0), e2eUnifiedChannel(0))

	chat := env.post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
	require.Equal(t, http.StatusOK, chat.Code, chat.Body)
	legacyTTS := env.post(t, "/v1/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy"}`)
	require.Equal(t, http.StatusOK, legacyTTS.Code, legacyTTS.Body)
	require.Equal(t, "ID3-fixture-audio", legacyTTS.Body)

	before := env.ledger(t)
	res := env.post(t, "/v1/audio/speech", `{"model":"voice","input":"hello","voice":"alloy","response_format":"wav"}`)
	require.Equal(t, http.StatusOK, res.Code, res.Body)
	require.Equal(t, "RIFF-fixture-audio", res.Body)
	require.Equal(t, "audio/wav", res.Header.Get("Content-Type"))

	calls := env.upstream.callsFor(e2eUnifiedKey)
	require.Len(t, calls, 3, "all three requests used the one configured key")
	require.Equal(t, 3, env.upstream.total())
	require.Contains(t, calls[0].Path, "/openai/deployments/gpt-4o-mini/chat/completions")
	require.Equal(t, "/openai/deployments/tts-1/audio/speech", calls[1].Path)
	require.Equal(t, e2eUnifiedKey, calls[1].Header.Get("api-key"))
	speech := calls[2]
	require.Equal(t, "/cognitiveservices/v1", speech.Path)
	require.Equal(t, e2eUnifiedKey, speech.Header.Get("Ocp-Apim-Subscription-Key"))
	require.Equal(t, "application/ssml+xml", speech.Header.Get("Content-Type"))
	require.Equal(t, "riff-24khz-16bit-mono-pcm", speech.Header.Get("X-Microsoft-OutputFormat"))
	require.Empty(t, speech.Header.Get("Authorization"), "no bearer token may reach Azure Speech")
	require.Empty(t, speech.Header.Get("api-key"), "no Azure OpenAI key header may reach Azure Speech")
	var doc struct {
		Voice struct {
			Name string `xml:"name,attr"`
			Text string `xml:",chardata"`
		} `xml:"voice"`
	}
	require.NoError(t, xml.Unmarshal(speech.Raw, &doc))
	require.Equal(t, "en-US-AlloyMultilingualNeural", doc.Voice.Name)
	require.Equal(t, "hello", doc.Voice.Text)

	after := env.ledger(t)
	// 5 characters at 10 USD per million characters is 25 quota.
	require.Equal(t, int64(25), before.UserQuota-after.UserQuota)
	require.Equal(t, int64(25), before.TokenRemain-after.TokenRemain)
	cost, ok := env.requestCost(t, res.RequestID)
	require.True(t, ok)
	require.Equal(t, int64(25), cost)
}

// TestAzureLegacyRowWithSpeechNamedDeployment proves that an existing row
// whose deployment is named like a Speech target still uses the Azure OpenAI
// TTS protocol end to end: no Speech endpoint means no Speech dispatch.
func TestAzureLegacyRowWithSpeechNamedDeployment(t *testing.T) {
	legacy := e2eLegacyAzureChannel(0)
	legacy.ModelMapping = e2eSpeechMapping
	env := newE2EEnv(t, e2eSpeechResponder(0), legacy)
	res := env.post(t, "/v1/audio/speech", `{"model":"voice","input":"hello","voice":"alloy"}`)
	require.Equal(t, http.StatusOK, res.Code, res.Body)
	require.Equal(t, "ID3-fixture-audio", res.Body)
	calls := env.upstream.callsFor(e2eLegacyAzureKey)
	require.Len(t, calls, 1)
	require.Equal(t, "/openai/deployments/azure-speech-openai/audio/speech", calls[0].Path)
	require.Equal(t, e2eLegacyAzureKey, calls[0].Header.Get("api-key"))
	require.Empty(t, calls[0].Header.Get("Ocp-Apim-Subscription-Key"))
	require.Equal(t, "application/json", calls[0].Header.Get("Content-Type"))
}

// TestAzureSpeechRouteNeverServesOtherEndpoints proves that a model routed to
// Azure Speech is not eligible for chat, so chat for that alias reaches only
// an existing Azure OpenAI channel, and with no other eligible channel the
// chat request reaches no provider at all.
func TestAzureSpeechRouteNeverServesOtherEndpoints(t *testing.T) {
	chatVoice := `{"model":"voice","messages":[{"role":"user","content":"hi"}]}`
	t.Run("chat for a Speech alias routes to the Azure OpenAI channel", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechOnlyChannel(10), e2eLegacyAzureChannel(0))
		res := env.post(t, "/v1/chat/completions", chatVoice)
		require.Equal(t, http.StatusOK, res.Code, res.Body)
		require.Empty(t, env.upstream.callsFor(e2eSpeechOnlyKey))
		legacy := env.upstream.callsFor(e2eLegacyAzureKey)
		require.Len(t, legacy, 1)
		require.Contains(t, legacy[0].Path, "/openai/deployments/voice/chat/completions")
	})
	t.Run("speech-only pool refuses chat before any provider call", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechOnlyChannel(0))
		before := env.ledger(t)
		res := env.post(t, "/v1/chat/completions", chatVoice)
		require.NotEqual(t, http.StatusOK, res.Code, res.Body)
		require.Zero(t, env.upstream.total())
		require.Equal(t, before.UserQuota, env.ledger(t).UserQuota)
	})
	t.Run("standalone Speech resource synthesizes with its own key", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechOnlyChannel(0))
		res := env.post(t, "/v1/audio/speech", `{"model":"voice","input":"hello","voice":"alloy","response_format":"wav"}`)
		require.Equal(t, http.StatusOK, res.Code, res.Body)
		calls := env.upstream.callsFor(e2eSpeechOnlyKey)
		require.Len(t, calls, 1)
		require.Equal(t, "/cognitiveservices/v1", calls[0].Path)
	})
}

// TestAzureSpeechRouteRetry runs the real relay retry orchestration over a
// unified channel and an existing Azure OpenAI channel in one process.
func TestAzureSpeechRouteRetry(t *testing.T) {
	speechWithInstructions := `{"model":"voice","input":"hello","voice":"alloy","instructions":"softly"}`
	t.Run("capability refusal walks to the eligible Azure OpenAI channel", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eUnifiedChannel(10), e2eLegacyAzureChannel(0))
		before := env.ledger(t)
		// Azure Speech cannot honor instructions; the legacy deployment may.
		res := env.post(t, "/v1/audio/speech", speechWithInstructions)
		require.Equal(t, http.StatusOK, res.Code, res.Body)
		require.Equal(t, "ID3-fixture-audio", res.Body)
		require.Empty(t, env.upstream.callsFor(e2eUnifiedKey), "a local refusal must not contact Azure Speech")
		legacy := env.upstream.callsFor(e2eLegacyAzureKey)
		require.Len(t, legacy, 1)
		require.Equal(t, "/openai/deployments/voice/audio/speech", legacy[0].Path)
		require.Empty(t, legacy[0].Header.Get("Ocp-Apim-Subscription-Key"))
		after := env.ledger(t)
		charged := before.UserQuota - after.UserQuota
		require.Positive(t, charged)
		cost, ok := env.requestCost(t, res.RequestID)
		require.True(t, ok)
		require.Equal(t, charged, cost, "only the served attempt is charged")
	})

	t.Run("definitive upstream rejection refunds and fails over", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(http.StatusTooManyRequests), e2eUnifiedChannel(10), e2eLegacyAzureChannel(0))
		before := env.ledger(t)
		res := env.post(t, "/v1/audio/speech", `{"model":"voice","input":"hello","voice":"alloy"}`)
		require.Equal(t, http.StatusOK, res.Code, res.Body)
		require.Len(t, env.upstream.callsFor(e2eUnifiedKey), 1)
		require.Len(t, env.upstream.callsFor(e2eLegacyAzureKey), 1)
		after := env.ledger(t)
		cost, ok := env.requestCost(t, res.RequestID)
		require.True(t, ok)
		require.Equal(t, before.UserQuota-after.UserQuota, cost, "the refused Speech reservation is refunded")
	})

	t.Run("pinned channel never switches", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eUnifiedChannel(10), e2eLegacyAzureChannel(0))
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("role", model.RoleAdminUser).Error)
		before := env.ledger(t)
		res := env.do(t, http.MethodPost, "/v1/audio/speech", speechWithInstructions,
			http.Header{"Authorization": {"Bearer sk-" + env.key + "-7102"}})
		require.Equal(t, http.StatusBadRequest, res.Code, res.Body)
		require.Zero(t, env.upstream.total(), "a pinned Speech request must not fall back to another channel")
		require.Equal(t, before.UserQuota, env.ledger(t).UserQuota)
	})
}

// TestAzureUnifiedChannelConcurrentIsolation sends Speech and chat requests
// in parallel through one unified channel, so shared adaptor or pricing state
// would surface as a cross-protocol call or a wrong charge.
func TestAzureUnifiedChannelConcurrentIsolation(t *testing.T) {
	env := newE2EEnv(t, e2eSpeechResponder(0), e2eUnifiedChannel(0))
	const rounds = 4
	var wg sync.WaitGroup
	codes := make(chan int, rounds*2)
	for range rounds {
		wg.Add(2)
		go func() {
			defer wg.Done()
			codes <- env.post(t, "/v1/audio/speech", `{"model":"voice","input":"hello","voice":"alloy","response_format":"wav"}`).Code
		}()
		go func() {
			defer wg.Done()
			codes <- env.post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`).Code
		}()
	}
	wg.Wait()
	close(codes)
	for code := range codes {
		require.Equal(t, http.StatusOK, code)
	}
	speech, chat := 0, 0
	for _, call := range env.upstream.callsFor(e2eUnifiedKey) {
		switch {
		case call.Path == "/cognitiveservices/v1":
			speech++
			require.Equal(t, "application/ssml+xml", call.Header.Get("Content-Type"))
		case strings.Contains(call.Path, "/chat/completions"):
			chat++
			require.Empty(t, call.Header.Get("Ocp-Apim-Subscription-Key"))
		default:
			t.Fatalf("unexpected upstream path %q", call.Path)
		}
	}
	require.Equal(t, rounds, speech)
	require.Equal(t, rounds, chat)
}
