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
	// e2eSpeechKey and e2eLegacyAzureKey attribute upstream calls to the Azure
	// Speech instance and the Azure OpenAI instance of the same channel type.
	e2eSpeechKey      = "azure-speech-instance-key"
	e2eLegacyAzureKey = "azure-openai-instance-key"
	// e2eSpeechBase is a regional Azure Speech endpoint; the fake upstream's
	// dialer serves it locally.
	e2eSpeechBase = "https://eastus.tts.speech.microsoft.com"
	// e2eSpeechTariff is a positive operator character tariff for the
	// standard Speech target: 10 USD per million characters.
	e2eSpeechTariff = `{"azure-speech-openai":{"audio":{"input_unit":"characters","input_price_quantity":1000000,"input_price_usd":10}}}`
)

// e2eSpeechChannel is an existing-type Azure channel configured for Azure
// Speech, mapping the legacy public alias tts-1 to the standard Speech target.
// It also lists gpt-4o-mini to prove that a manually edited model list cannot
// make a Speech instance eligible for chat.
func e2eSpeechChannel(priority int64) e2eChannel {
	return e2eChannel{ID: 7102, Type: channeltype.Azure, Key: e2eSpeechKey, Priority: priority, BaseURL: e2eSpeechBase,
		Models: "tts-1,gpt-4o-mini", Config: `{"azure_service":"speech"}`, ModelMapping: `{"tts-1":"azure-speech-openai"}`, ModelConfigs: e2eSpeechTariff}
}

// e2eLegacyAzureChannel is an existing Azure OpenAI channel with no
// azure_service, exactly as rows created before this change are stored.
func e2eLegacyAzureChannel(priority int64) e2eChannel {
	return e2eChannel{ID: 7101, Type: channeltype.Azure, Key: e2eLegacyAzureKey, Priority: priority, BaseURL: e2eAzureBase,
		Models: "tts-1,gpt-4o-mini", Config: e2eAzureConfig}
}

// e2eSpeechResponder answers Speech synthesis with WAV bytes, Azure OpenAI
// speech with MP3 bytes, and Azure OpenAI chat with a usage receipt. speechStatus
// overrides the Speech status when non-zero.
func e2eSpeechResponder(speechStatus int) e2eResponder {
	return func(call e2eCall) e2eReply {
		switch {
		case call.Credential == e2eSpeechKey:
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

// TestAzureSpeechInstanceThroughRouting drives a configured Azure Speech
// instance of the existing Azure channel type through token auth, channel
// selection and the audio relay: alias -> standard SSML -> Speech endpoint,
// resource key header and output format -> binary reply, charged once at the
// operator character tariff.
func TestAzureSpeechInstanceThroughRouting(t *testing.T) {
	env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechChannel(0))
	before := env.ledger(t)

	res := env.post(t, "/v1/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy","response_format":"wav"}`)
	require.Equal(t, http.StatusOK, res.Code, res.Body)
	require.Equal(t, "RIFF-fixture-audio", res.Body)
	require.Equal(t, "audio/wav", res.Header.Get("Content-Type"))

	calls := env.upstream.callsFor(e2eSpeechKey)
	require.Len(t, calls, 1)
	call := calls[0]
	require.Equal(t, "/cognitiveservices/v1", call.Path)
	require.Equal(t, "application/ssml+xml", call.Header.Get("Content-Type"))
	require.Equal(t, "riff-24khz-16bit-mono-pcm", call.Header.Get("X-Microsoft-OutputFormat"))
	require.Empty(t, call.Header.Get("Authorization"), "no bearer token may reach Azure Speech")
	require.Empty(t, call.Header.Get("api-key"), "no Azure OpenAI key header may reach Azure Speech")
	var doc struct {
		Voice struct {
			Name string `xml:"name,attr"`
			Text string `xml:",chardata"`
		} `xml:"voice"`
	}
	require.NoError(t, xml.Unmarshal(call.Raw, &doc))
	require.Equal(t, "en-US-AlloyMultilingualNeural", doc.Voice.Name)
	require.Equal(t, "hello", doc.Voice.Text)
	require.Equal(t, 1, env.upstream.total())

	after := env.ledger(t)
	// 5 characters at 10 USD per million characters is 25 quota.
	require.Equal(t, int64(25), before.UserQuota-after.UserQuota)
	require.Equal(t, int64(25), before.TokenRemain-after.TokenRemain)
	cost, ok := env.requestCost(t, res.RequestID)
	require.True(t, ok)
	require.Equal(t, int64(25), cost)
}

// TestAzureSpeechInstanceNeverServesOtherEndpoints proves that a Speech
// instance listing a chat model is not eligible for chat, so chat reaches only
// the Azure OpenAI instance, and that with no other eligible channel the chat
// request reaches no provider at all.
func TestAzureSpeechInstanceNeverServesOtherEndpoints(t *testing.T) {
	t.Run("mixed pool routes chat to the Azure OpenAI instance", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechChannel(10), e2eLegacyAzureChannel(0))
		res := env.post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
		require.Equal(t, http.StatusOK, res.Code, res.Body)
		require.Empty(t, env.upstream.callsFor(e2eSpeechKey))
		legacy := env.upstream.callsFor(e2eLegacyAzureKey)
		require.Len(t, legacy, 1)
		require.Contains(t, legacy[0].Path, "/openai/deployments/gpt-4o-mini/chat/completions")
	})
	t.Run("speech-only pool refuses chat before any provider call", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechChannel(0))
		before := env.ledger(t)
		res := env.post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
		require.NotEqual(t, http.StatusOK, res.Code, res.Body)
		require.Zero(t, env.upstream.total())
		require.Equal(t, before.UserQuota, env.ledger(t).UserQuota)
	})
}

// TestAzureSpeechMixedPoolRetry runs the real relay retry orchestration over
// two instances of the Azure channel type in one process.
func TestAzureSpeechMixedPoolRetry(t *testing.T) {
	t.Run("capability refusal walks to the eligible Azure OpenAI instance", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechChannel(10), e2eLegacyAzureChannel(0))
		before := env.ledger(t)
		// Azure Speech cannot honor instructions; Azure OpenAI tts-1 may.
		res := env.post(t, "/v1/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy","instructions":"softly"}`)
		require.Equal(t, http.StatusOK, res.Code, res.Body)
		require.Equal(t, "ID3-fixture-audio", res.Body)
		require.Empty(t, env.upstream.callsFor(e2eSpeechKey), "a local refusal must not contact Azure Speech")
		legacy := env.upstream.callsFor(e2eLegacyAzureKey)
		require.Len(t, legacy, 1)
		require.Contains(t, legacy[0].Path, "/openai/deployments/tts-1/audio/speech")
		require.Empty(t, legacy[0].Header.Get("Ocp-Apim-Subscription-Key"))
		after := env.ledger(t)
		charged := before.UserQuota - after.UserQuota
		require.Positive(t, charged)
		cost, ok := env.requestCost(t, res.RequestID)
		require.True(t, ok)
		require.Equal(t, charged, cost, "only the served attempt is charged")
	})

	t.Run("definitive upstream rejection refunds and fails over", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(http.StatusTooManyRequests), e2eSpeechChannel(10), e2eLegacyAzureChannel(0))
		before := env.ledger(t)
		res := env.post(t, "/v1/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy"}`)
		require.Equal(t, http.StatusOK, res.Code, res.Body)
		require.Len(t, env.upstream.callsFor(e2eSpeechKey), 1)
		require.Len(t, env.upstream.callsFor(e2eLegacyAzureKey), 1)
		after := env.ledger(t)
		cost, ok := env.requestCost(t, res.RequestID)
		require.True(t, ok)
		require.Equal(t, before.UserQuota-after.UserQuota, cost, "the refused Speech reservation is refunded")
	})

	t.Run("pinned Speech channel never switches service", func(t *testing.T) {
		env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechChannel(10), e2eLegacyAzureChannel(0))
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", e2eUserID).Update("role", model.RoleAdminUser).Error)
		before := env.ledger(t)
		res := env.do(t, http.MethodPost, "/v1/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy","instructions":"softly"}`,
			http.Header{"Authorization": {"Bearer sk-" + env.key + "-7102"}})
		require.Equal(t, http.StatusBadRequest, res.Code, res.Body)
		require.Zero(t, env.upstream.total(), "a pinned Speech request must not fall back to Azure OpenAI")
		require.Equal(t, before.UserQuota, env.ledger(t).UserQuota)
	})
}

// TestAzureInstancesConcurrentIsolation sends Speech and chat requests in
// parallel through one gateway with a Speech and an Azure OpenAI instance of
// the same channel type, so shared adaptor or pricing state would surface as
// a cross-protocol call or a wrong charge.
func TestAzureInstancesConcurrentIsolation(t *testing.T) {
	env := newE2EEnv(t, e2eSpeechResponder(0), e2eSpeechChannel(10), e2eLegacyAzureChannel(0))
	const rounds = 4
	var wg sync.WaitGroup
	codes := make(chan int, rounds*2)
	for range rounds {
		wg.Add(2)
		go func() {
			defer wg.Done()
			codes <- env.post(t, "/v1/audio/speech", `{"model":"tts-1","input":"hello","voice":"alloy","response_format":"wav"}`).Code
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
	for _, call := range env.upstream.callsFor(e2eSpeechKey) {
		require.Equal(t, "/cognitiveservices/v1", call.Path)
	}
	for _, call := range env.upstream.callsFor(e2eLegacyAzureKey) {
		require.Contains(t, call.Path, "/chat/completions", "Speech traffic must never reach the Azure OpenAI instance")
	}
	require.Len(t, env.upstream.callsFor(e2eSpeechKey), rounds)
	require.Len(t, env.upstream.callsFor(e2eLegacyAzureKey), rounds)
}
