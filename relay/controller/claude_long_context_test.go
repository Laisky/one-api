package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSurchargedLongContextIsRefused proves the beta that raises the price of prompts over
// 200,000 tokens is a 400 without a provider call or a charge on the platforms that bill
// it, in every format, as a header and as a member of a Messages body.
func TestSurchargedLongContextIsRefused(t *testing.T) {
	const beta = "context-1m-2025-08-07"
	for _, tc := range []struct {
		platform claudeWirePlatform
		model    string
	}{
		{claudeWireBedrock, "claude-sonnet-4-5"},
		{claudeWireBedrock, "claude-sonnet-4-5-20250929"},
		{claudeWireVertexGlobal, "claude-sonnet-4-5@20250929"},
	} {
		for _, format := range claudeWireFormats {
			for _, stream := range []bool{false, true} {
				for _, place := range []string{"header", "body"} {
					if place == "body" && format.name != claudeWireFormats[0].name {
						continue // only a Messages body has the member
					}
					t.Run(fmt.Sprintf("%s/%s/%s/%s/stream=%t", tc.platform.name, tc.model, format.name, place, stream), func(t *testing.T) {
						run := claudeWireCase{platform: tc.platform, format: format, model: tc.model, stream: stream, usage: claudeWireUsage("")}
						if place == "body" {
							run.members = fmt.Sprintf(`,"anthropic_beta":["context-management-2025-06-27",%q]`, beta)
						} else {
							run.prepare = claudeBetaHeaders("context-management-2025-06-27," + beta)
						}
						result := runClaudeWire(t, run)
						require.NotNil(t, result.apiErr)
						require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode, "%+v", result.apiErr)
						require.Contains(t, result.apiErr.Message, beta)
						require.NotContains(t, result.apiErr.Message, "context-management")
						require.Zero(t, result.calls)
						require.Zero(t, result.charged)
					})
				}
			}
		}
	}
}

// TestBedrockForwardsBetas proves the beta names of the header and of the body reach a
// model that has the long window at one price, once each, and leave the charge alone.
func TestBedrockForwardsBetas(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			run := runClaudeWire(t, claudeWireCase{platform: claudeWireBedrock, format: claudeWireFormats[0], model: "claude-opus-5-5",
				members: `,"anthropic_beta":["context-1m-2025-08-07"," context-1m-2025-08-07 "]`, stream: stream, usage: claudeWireUsage(""),
				prepare: claudeBetaHeaders("context-management-2025-06-27,context-1m-2025-08-07")})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			var sent struct {
				Betas []string `json:"anthropic_beta"`
			}
			require.NoError(t, json.Unmarshal(run.body, &sent))
			require.Equal(t, []string{"context-1m-2025-08-07", "context-management-2025-06-27"}, sent.Betas)
			require.EqualValues(t, claudeWireOpus55Quota, run.charged)
		})
	}
}
