package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// embeddingRelayCase is one embedding request and the provider's answer to it.
type embeddingRelayCase struct {
	channel int
	model   string
	config  model.ChannelConfig
	local   *model.ModelConfigLocal
	input   string
	header  http.Header
	answer  string
}

// embeddingRelayOutcome is what an embedding request produced.
type embeddingRelayOutcome struct {
	charge int64
	log    model.Log
	wire   string
	answer string
}

// runEmbeddingRelay relays one embedding request to a fixture provider and checks that
// balance, consume log and request cost agree. Parameters: tc is the case. Returns: the
// charge, the consume log, the body that the provider received and the client's answer.
func runEmbeddingRelay(t *testing.T, tc embeddingRelayCase) embeddingRelayOutcome {
	t.Helper()
	const balance = int64(10_000_000)
	xaiVideoSetup(t, balance, false)
	var wire string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		wire = string(raw)
		for name, values := range tc.header {
			w.Header()[name] = values
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, tc.answer)
	}))
	t.Cleanup(upstream.Close)
	previous := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = previous })
	if tc.channel == channeltype.VertextAI {
		vertexai.Cache.Set("vertexai-token-"+strconv.Itoa(fallbackChannelID), "vertex-fixture-token", time.Minute)
		t.Cleanup(func() { vertexai.Cache.Delete("vertexai-token-" + strconv.Itoa(fallbackChannelID)) })
	}
	c, writer, requestID := protocolContext(t, tc.channel, tc.model, "/v1/embeddings", `{"model":"alias","input":"`+tc.input+`"}`, upstream.URL, balance, 1, false, tc.local)
	c.Set(ctxkey.Config, tc.config)
	apiErr := RelayTextHelper(c)
	drainCriticalTasks(t)
	require.Nil(t, apiErr, "%+v", apiErr)
	out := embeddingRelayOutcome{charge: balance - reloadUserQuota(t), wire: wire, answer: writer.Body.String()}
	logQuota, costQuota := tariffRequestLedger(t, requestID)
	require.Equal(t, out.charge, logQuota)
	require.Equal(t, out.charge, costQuota)
	require.NoError(t, model.LOG_DB.Where("request_id = ?", requestID).First(&out.log).Error)
	return out
}

// TestCloudflareEmbeddingCharge verifies that an embedding is charged what Workers AI
// states in the cf-ai-neurons header, because its body has no usage, and that a count the
// provider does not state is charged as a labelled upper estimate. A neuron costs USD
// 0.011 per 1,000, which is 5.5 quota units.
func TestCloudflareEmbeddingCharge(t *testing.T) {
	const bare = `{"object":"list","model":"@cf/baai/bge-small-en-v1.5","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}]}`
	withUsage := strings.TrimSuffix(bare, "}") + `,"usage":{"prompt_tokens":4000,"total_tokens":4000}}`
	run := func(t *testing.T, header, answer string, local *model.ModelConfigLocal) embeddingRelayOutcome {
		var out embeddingRelayOutcome
		t.Run(header, func(t *testing.T) {
			tc := embeddingRelayCase{channel: channeltype.Cloudflare, model: "@cf/baai/bge-small-en-v1.5", config: model.ChannelConfig{UserID: "account-fixture"},
				input: strings.Repeat("Donaudampfschifffahrtsgesellschaft ", 400), answer: answer, local: local}
			if header != "" {
				tc.header = http.Header{"Cf-Ai-Neurons": {header}}
			}
			out = runEmbeddingRelay(t, tc)
		})
		return out
	}

	local := run(t, "", bare, nil)
	require.Equal(t, openai.EmbeddingUsageNotReported, local.log.Metadata["billing_estimate_reason"])
	require.Positive(t, local.charge)

	exact := run(t, "35.50", bare, nil)
	require.EqualValues(t, 196, exact.charge, "35.5 neurons are 195.25 quota units")
	require.NotContains(t, exact.log.Metadata, "billing_estimate_reason", "a stated cost is no estimate")
	require.EqualValues(t, 391, run(t, "71", bare, nil).charge, "the header decides, not the text")

	require.EqualValues(t, 40, run(t, "35.50", withUsage, nil).charge, "a token count in the body wins")
	require.EqualValues(t, 1, run(t, "0.00", bare, nil).charge, "a rounded cost is never free")
	operator := run(t, "35.50", bare, &model.ModelConfigLocal{Ratio: 0.1})
	require.InDelta(t, 1953, operator.charge, 1, "an operator's price applies to the tokens behind the cost")

	for _, invalid := range []string{"NaN", "-1", "+Inf", "many", "1e300"} {
		got := run(t, invalid, bare, nil)
		require.Equal(t, local.charge, got.charge, invalid)
		require.Equal(t, openai.EmbeddingUsageNotReported, got.log.Metadata["billing_estimate_reason"], invalid)
	}
}

// TestUnreportedEmbeddingUsageIsAnUpperEstimate verifies on an OpenAI-compatible channel
// that a missing token count is charged with a margin over the gateway's own count, which
// can be lower than the count of the provider's tokenizer.
func TestUnreportedEmbeddingUsageIsAnUpperEstimate(t *testing.T) {
	tc := embeddingRelayCase{channel: channeltype.OpenAICompatible, model: "embedding-fixture", local: &model.ModelConfigLocal{Ratio: 2},
		input: strings.Repeat("hello world ", 50), answer: `{"object":"list","model":"embedding-fixture","data":[{"object":"embedding","index":0,"embedding":[0.1]}]}`}
	out := runEmbeddingRelay(t, tc)
	require.Equal(t, openai.EmbeddingUsageNotReported, out.log.Metadata["billing_estimate_reason"])
	counted := openai.CountTokenInput(tc.input, tc.model)
	require.Positive(t, counted)
	require.EqualValues(t, 2*(counted+(counted+3)/4), out.charge)
}

// TestVertexEmbeddingRequestOmitsModel verifies that an embedding request to Vertex AI does
// not repeat the model in its parts: Vertex refuses the "models/..." form that the Gemini
// API requires (captured 2026-12-22).
func TestVertexEmbeddingRequestOmitsModel(t *testing.T) {
	out := runEmbeddingRelay(t, embeddingRelayCase{channel: channeltype.VertextAI, model: "gemini-embedding-001", input: "hello",
		config: model.ChannelConfig{VertexAIProjectID: providerMatrixVertexProject, Region: "us-central1"},
		answer: `{"embeddings":[{"values":[0.1,0.2]}]}`})
	require.JSONEq(t, `{"requests":[{"content":{"parts":[{"text":"hello"}]}}]}`, out.wire)
	require.Positive(t, out.charge)
}

// TestVertexEmbeddingFollowsReceipt verifies that the token count of the answer decides the
// charge and reaches the client, and that every vector keeps the index of its input.
func TestVertexEmbeddingFollowsReceipt(t *testing.T) {
	const receipt = `,"usageMetadata":{"promptTokenCount":4000,"totalTokenCount":4000,"trafficType":"ON_DEMAND","promptTokensDetails":[{"modality":"TEXT","tokenCount":4000}]}`
	tc := embeddingRelayCase{channel: channeltype.VertextAI, model: "gemini-embedding-001", input: "hello", local: &model.ModelConfigLocal{Ratio: 2},
		config: model.ChannelConfig{VertexAIProjectID: providerMatrixVertexProject, Region: "us-central1"},
		answer: `{"embeddings":[{"values":[0.1]},{"values":[0.2]},{"values":[0.3]}]` + receipt + `}`}
	out := runEmbeddingRelay(t, tc)
	require.EqualValues(t, 8000, out.charge)
	require.EqualValues(t, 4000, out.log.PromptTokens)
	var answer struct {
		Data  []struct{ Index int }
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		}
	}
	require.NoError(t, json.Unmarshal([]byte(out.answer), &answer))
	require.Equal(t, []struct{ Index int }{{0}, {1}, {2}}, answer.Data)
	require.Equal(t, 4000, answer.Usage.PromptTokens)
}
