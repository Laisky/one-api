package controller

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
)

// admittedResponseBody applies the native Responses admission of the production
// path to one client body: the processing tier is decided and the prepared body
// states it. Parameters: t is the test, channel and actual identify the upstream
// and body is the client's JSON. Returns: the decoded provider body, or the
// admission error.
func admittedResponseBody(t *testing.T, channel int, actual, body string) (map[string]json.RawMessage, error) {
	t.Helper()
	c, _, _ := protocolContext(t, channel, actual, "/v1/responses", body, "", 1_000_000, 1, false, nil)
	info := metalib.GetByContext(c)
	info.OriginModelName, info.ActualModelName = "alias", actual
	var request openai.ResponseAPIRequest
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	request.Model = actual
	prepared, err := prepareResponseTierBody(c, info, &request, resolvePricingAdaptor(info))
	if err != nil {
		return nil, err
	}
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(prepared, &wire))
	return wire, nil
}

// TestGPT6CyberNativeResponseTariff checks final HTTP admission after model
// mapping, preserving compatible-provider controls. gpt-6-cyber sells only
// standard processing, and both of its cache-write lifetimes have a price.
// Parameter t asserts; none return.
func TestGPT6CyberNativeResponseTariff(t *testing.T) {
	for _, tc := range []struct {
		name, controls, errorText string
	}{
		{"default", "", ""},
		{"explicit_standard", `,"service_tier":"default"`, ""},
		{"auto_is_standard", `,"service_tier":"auto"`, ""},
		{"fast", `,"service_tier":"fast"`, "no price"},
		{"priority", `,"service_tier":"priority"`, "no price"},
		{"flex", `,"service_tier":"flex"`, "no price"},
		{"scale", `,"service_tier":"scale"`, "no price"},
		{"short_cache", `,"prompt_cache_options":{"ttl":"30m"}`, ""},
		{"long_cache", `,"prompt_cache_options":{"ttl":"12h"}`, ""},
		{"tool_cache", `,"tools":[{"type":"function","name":"lookup","parameters":{},"prompt_cache_breakpoint":{"ttl":"12h"}}]`, ""},
		{"unknown_cache_lifetime", `,"prompt_cache_options":{"ttl":"24h"}`, `TTL "24h"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := admittedResponseBody(t, channeltype.OpenAI, "gpt-6-cyber", `{"model":"customer-alias","input":"hello"`+tc.controls+`}`)
			if tc.errorText != "" {
				require.ErrorContains(t, err, tc.errorText)
				require.True(t, adaptor.IsUnbillableRequestControl(err), "a refusal is a client error")
				return
			}
			require.NoError(t, err)
			require.Equal(t, `"gpt-6-cyber"`, string(payload["model"]))
			require.Equal(t, `"default"`, string(payload["service_tier"]))
			switch tc.name {
			case "long_cache":
				require.JSONEq(t, `{"ttl":"12h"}`, string(payload["prompt_cache_options"]))
			case "tool_cache":
				require.Contains(t, string(payload["tools"]), `"prompt_cache_breakpoint":{"ttl":"12h"}`)
			}
		})
	}
	for _, tier := range []string{"fast", "flex"} {
		payload, err := admittedResponseBody(t, channeltype.OpenAICompatible, "gpt-6-cyber", `{"model":"customer-alias","input":"hello","service_tier":"`+tier+`"}`)
		require.NoError(t, err)
		require.Equal(t, `"`+tier+`"`, string(payload["service_tier"]), "a compatible provider keeps its own tiers")
	}
}

// TestCyberWebSocketStandardProcessing serves the Cyber models over WebSocket at
// the standard tier, states that tier to OpenAI and refuses one that Cyber does not
// sell before the provider sees the frame. A turn has 2,000 uncached, 1,000 cached,
// 1,000 30-minute and 1,000 12-hour written input tokens and 100 output tokens.
// Parameter t reports failures; nothing returns.
func TestCyberWebSocketStandardProcessing(t *testing.T) {
	const details = `{"cached_tokens":1000,"cache_write_tokens":2000,"cache_write_tokens_details":{"ttl_30m_tokens":1000,"ttl_12h_tokens":1000}}`
	for name, charge := range map[string]int64{
		"gpt-6-cyber":   2000*10 + 1000*1 + 12_500 + 25_000 + 100*50,
		"gpt-6.2-cyber": 2000*20 + 1000*1 + 25_000 + 50_000 + 100*100,
	} {
		terminal := [][]string{{receiptTerminal("resp_cyber", "completed", 5000, 100, details, `,"service_tier":"default"`)}}
		t.Run(name, func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Model: name, Balance: receiptWSBalance}, []string{hostedCreate(name, "[]", "")}, terminal)
			require.Nil(t, run.Err)
			require.Len(t, run.Frames, 1)
			require.Equal(t, "default", frameServiceTier(t, run.Frames[0]))
			require.Equal(t, charge, run.Charge)
			require.NotEqual(t, true, run.Log.Metadata["billing_estimated"])
		})
		t.Run(name+"/fast", func(t *testing.T) {
			run := runHostedWS(t, hostedWSOptions{Model: name, Balance: receiptWSBalance}, []string{hostedCreate(name, "[]", `,"service_tier":"fast"`)}, terminal)
			require.Empty(t, run.Frames, "a refused tier must not reach the provider")
			require.NotNil(t, run.Err)
			require.Equal(t, http.StatusBadRequest, run.Err.StatusCode)
			require.Zero(t, run.Charge)
		})
	}
}
