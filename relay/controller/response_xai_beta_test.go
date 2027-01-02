package controller

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

func TestGrokBetaSingleSample(t *testing.T) {
	for _, tc := range []struct {
		body    string
		allowed bool
	}{
		{body: "{}", allowed: true}, {body: "{\"n\":1}", allowed: true},
		{body: "{\"n\":2}"}, {body: "{\"N\":3}"}, {body: "{\"n\":0}"}, {body: "{\"n\":\"2\"}"}, {body: "{\"n\":null}"}, {body: "{"},
	} {
		t.Run(tc.body, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			m := &meta.Meta{ChannelType: channeltype.XAI, ActualModelName: adaptor.XAIGrok5BetaModel}
			err := admitXAIResponsesOnlyRequest(c, m)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestGrokBetaDoesNotUseChatFallback(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	m := &meta.Meta{ChannelType: channeltype.XAI, ActualModelName: adaptor.XAIGrok5BetaModel, Mode: relaymode.ResponseAPI}
	failure := relayResponseAPIThroughChat(c, m, &openai.ResponseAPIRequest{Model: adaptor.XAIGrok5BetaModel})
	require.NotNil(t, failure)
	require.Equal(t, http.StatusBadRequest, failure.StatusCode)
	require.ErrorIs(t, failure.RawError, adaptor.ErrModelRequiresResponsesTransport)
}

func TestGrokBetaOutputLimitException(t *testing.T) {
	m := &meta.Meta{ChannelType: channeltype.XAI, ActualModelName: adaptor.XAIGrok5BetaModel}
	require.False(t, xaiBetaIgnoresOutputLimit(m, &openai.ResponseAPIRequest{}))
	require.False(t, xaiBetaIgnoresOutputLimit(m, &openai.ResponseAPIRequest{Tools: []openai.ResponseAPITool{{Type: "function"}}}))
	for _, kind := range []string{"web_search", "x_search", "code_interpreter", "file_search"} {
		require.True(t, xaiBetaIgnoresOutputLimit(m, &openai.ResponseAPIRequest{Tools: []openai.ResponseAPITool{{Type: kind}}}))
	}
	require.True(t, xaiBetaIgnoresOutputLimit(m, &openai.ResponseAPIRequest{Input: openai.ResponseAPIInput{map[string]any{"type": "input_file", "file_id": "fixture"}}}))
	require.False(t, xaiBetaIgnoresOutputLimit(&meta.Meta{ChannelType: channeltype.XAI, ActualModelName: "grok-4.7"}, &openai.ResponseAPIRequest{Tools: []openai.ResponseAPITool{{Type: "web_search"}}}))
}

// TestGrokBetaTierAdmission verifies the exact normal and conservative uncapped
// quotes independently of the settlement implementation.
func TestGrokBetaTierAdmission(t *testing.T) {
	name := adaptor.XAIGrok5BetaModel
	c, _, _ := protocolContext(t, channeltype.XAI, name, "/v1/responses", "{}", "", 10_000_000, 1, false, nil)
	m := meta.GetByContext(c)
	m.OriginModelName, m.ActualModelName = name, name
	limit := 10
	for _, tc := range []struct {
		prompt int
		input  float64
	}{
		{255_999, 1}, {256_000, 2},
	} {
		req := &openai.ResponseAPIRequest{Model: name, Input: openai.ResponseAPIInput{"hello"}, MaxOutputTokens: &limit}
		quote, applies, err := quoteResponseTierAdmission(c, m, req, tc.prompt, nil)
		require.NoError(t, err)
		require.True(t, applies)
		require.Equal(t, int64(math.Ceil((float64(tc.prompt)*tc.input+float64(limit)*3*tc.input)*ratio.MilliTokensUsd)), quote)
	}
	for _, req := range []*openai.ResponseAPIRequest{
		{Model: name, Input: openai.ResponseAPIInput{"hello"}, MaxOutputTokens: &limit, Tools: []openai.ResponseAPITool{{Type: "web_search"}}},
		{Model: name, Input: openai.ResponseAPIInput{map[string]any{"type": "input_file", "file_id": "fixture"}}, MaxOutputTokens: &limit},
	} {
		quote, applies, err := quoteResponseTierAdmission(c, m, req, 10, nil)
		require.NoError(t, err)
		require.True(t, applies)
		require.Equal(t, int64(math.Ceil((576_000*2+576_000*6)*ratio.MilliTokensUsd)), quote)
		require.Equal(t, 10, *req.MaxOutputTokens, "reservation must not rewrite the caller's wire cap")
	}
}

// TestGrokBetaFlatOverrideStillReservesIgnoredCap pins the user-selected
// channel price: conservative funding must not resurrect provider tiers.
func TestGrokBetaFlatOverrideStillReservesIgnoredCap(t *testing.T) {
	name := adaptor.XAIGrok5BetaModel
	local := model.ModelConfigLocal{Ratio: 1.5 * ratio.MilliTokensUsd, CompletionRatio: 4}
	c, _, _ := protocolContext(t, channeltype.XAI, name, "/v1/responses", "{}", "", 10_000_000, 1, false, &local)
	m := meta.GetByContext(c)
	m.OriginModelName, m.ActualModelName = name, name
	limit := 10
	req := &openai.ResponseAPIRequest{Model: name, Input: openai.ResponseAPIInput{"hello"}, MaxOutputTokens: &limit, Tools: []openai.ResponseAPITool{{Type: "web_search"}}}
	quote, applies, err := quoteResponseTierAdmission(c, m, req, 10, nil)
	require.NoError(t, err)
	require.True(t, applies)
	require.Equal(t, int64(math.Ceil((576_000*1.5+576_000*6)*ratio.MilliTokensUsd)), quote)
}

// TestGrokBetaNativeWire uses the real Responses relay and a local fake
// upstream; encrypted reasoning is passed through and the one-sample input
// stays compatible. No provider key or network is used.
func TestGrokBetaNativeWire(t *testing.T) {
	name := adaptor.XAIGrok5BetaModel
	payload := "{\"model\":\"" + name + "\",\"max_output_tokens\":64,\"input\":[{\"type\":\"reasoning\",\"id\":\"rs_fixture\",\"encrypted_content\":\"opaque-test-fixture\",\"summary\":[]},{\"role\":\"user\",\"content\":\"hello\"}],\"reasoning\":{\"effort\":\"MAX\"},\"n\":1}"
	root := relayEffortWire(t, channeltype.XAI, effortResponses, name, payload, effortResponsesReply, "/v1/responses")
	require.Contains(t, string(root["input"]), "opaque-test-fixture")
	require.Contains(t, string(root["reasoning"]), "\"max\"")
	require.NotContains(t, root, "n")
}

// TestGrokBetaRejectsMultiSampleBeforeDispatch verifies the native relay, not
// only the raw payload helper, rejects a known unsupported request before any
// upstream request or quota reservation.
func TestGrokBetaRejectsMultiSampleBeforeDispatch(t *testing.T) {
	name := adaptor.XAIGrok5BetaModel
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "unexpected", http.StatusBadRequest)
	}))
	t.Cleanup(upstream.Close)
	old := client.HTTPClient
	client.HTTPClient = upstream.Client()
	t.Cleanup(func() { client.HTTPClient = old })
	c, _, _ := protocolContext(t, channeltype.XAI, name, "/v1/responses", "{\"model\":\"alias\",\"input\":\"hello\",\"n\":2}", upstream.URL, 10000, 1, false, nil)
	failure := RelayResponseAPIHelper(c)
	require.NotNil(t, failure)
	require.Equal(t, http.StatusBadRequest, failure.StatusCode)
	require.Zero(t, calls.Load())
	require.False(t, c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded))
}

// TestGrokBetaStreamingWire verifies the actual native stream path forwards
// the caller's documented sampling fields and SSE response, without paid calls.
func TestGrokBetaStreamingWire(t *testing.T) {
	name := adaptor.XAIGrok5BetaModel
	payload := "{\"model\":\"" + name + "\",\"stream\":true,\"max_output_tokens\":64,\"input\":\"hello\",\"temperature\":0.7,\"top_p\":0.95,\"reasoning\":{\"effort\":\"max\"}}"
	event := "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":" + effortResponsesReply + "}\n\n"
	root := relayEffortWire(t, channeltype.XAI, effortResponses, name, payload, event, "/v1/responses")
	require.JSONEq(t, "true", string(root["stream"]))
	require.JSONEq(t, "0.7", string(root["temperature"]))
	require.JSONEq(t, "0.95", string(root["top_p"]))
	var reasoning map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(root["reasoning"], &reasoning))
	require.JSONEq(t, "\"max\"", string(reasoning["effort"]))
}
