package controller

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestGPT61TerraServiceTierAdmission checks the final native Responses provider
// body before upstream dispatch. OpenAI sells Terra at Standard, Fast and Flex, so
// those are forwarded as requested, an open choice is stated or forwarded, and
// Ultrafast, which Terra does not have, is refused.
func TestGPT61TerraServiceTierAdmission(t *testing.T) {
	for requested, sent := range map[string]string{
		"": `"default"`, "default": `"default"`, "auto": `"auto"`, "fast": `"fast"`, "priority": `"priority"`, "flex": `"flex"`,
		"ultrafast": "", "scale": "",
	} {
		t.Run(requested, func(t *testing.T) {
			body := `{"model":"gpt-6.1-terra","input":"hello"}`
			if requested != "" {
				body = `{"model":"gpt-6.1-terra","input":"hello","service_tier":"` + requested + `"}`
			}
			payload, err := admittedResponseBody(t, channeltype.OpenAI, "gpt-6.1-terra", body)
			if sent == "" {
				require.ErrorContains(t, err, "no price for model gpt-6.1-terra")
				require.True(t, adaptor.IsUnbillableRequestControl(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, sent, string(payload["service_tier"]))
		})
	}
}

// TestGPT61TerraForwardsTwelveHourCache ensures the 12-hour cache lifetime, which
// has its own price, reaches OpenAI unchanged from every position it may take.
func TestGPT61TerraForwardsTwelveHourCache(t *testing.T) {
	for key, body := range map[string]string{
		"prompt_cache_options": `{"model":"gpt-6.1-terra","input":"hello","prompt_cache_options":{"ttl":"12h"}}`,
		"input":                `{"model":"gpt-6.1-terra","input":[{"role":"user","content":[{"type":"input_text","text":"hello","prompt_cache_breakpoint":{"ttl":"12h"}}]}]}`,
		"tools":                `{"model":"gpt-6.1-terra","input":"hello","tools":[{"type":"function","name":"search","description":"Look up a string","parameters":{"type":"object","properties":{}},"prompt_cache_breakpoint":{"ttl":"12h"}}]}`,
	} {
		payload, err := admittedResponseBody(t, channeltype.OpenAI, "gpt-6.1-terra", body)
		require.NoError(t, err, key)
		require.Contains(t, string(payload[key]), `"ttl":"12h"`, key)
	}
}
