package controller

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
)

// claudeBetaHeaders returns a preparation that sends each value as an anthropic-beta
// header of its own.
func claudeBetaHeaders(values ...string) func(*gin.Context, *model.Channel) {
	return func(c *gin.Context, _ *model.Channel) {
		for _, value := range values {
			c.Request.Header.Add("anthropic-beta", value)
		}
	}
}

// TestVertexClaudeForwardsBetas proves the caller's beta names reach Claude on Vertex AI
// in every format, in the single header that Google reads, without the names that do
// nothing there, and that they leave the charge alone.
func TestVertexClaudeForwardsBetas(t *testing.T) {
	const thinking = `,"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}`
	for _, tc := range []struct {
		name    string
		members string
		headers []string
		want    []string
	}{
		{"none", "", nil, nil},
		{"several_headers", "", []string{"context-management-2025-06-27, Compact-2026-09-04", "context-management-2025-06-27", " task-budgets-2026-03-13 ,"},
			[]string{"context-management-2025-06-27,compact-2026-09-04,task-budgets-2026-03-13"}},
		{"unknown_name", "", []string{"future-feature-2027-01-01"}, []string{"future-feature-2027-01-01"}},
		{"long_context_at_the_standard_price", "", []string{"context-1m-2025-08-07"}, []string{"context-1m-2025-08-07"}},
		{"names_without_effect", "", []string{"claude-code-20250219,oauth-2025-04-20,prompt-caching-2024-07-31,extended-cache-ttl-2025-04-11,advanced-tool-use-2025-11-20"},
			[]string{"claude-code-20250219"}},
		{"only_names_without_effect", "", []string{"oauth-2025-04-20"}, nil},
		{"binding_controls", thinking, nil, []string{"thinking-binding-controls-2026-08-01"}},
	} {
		for _, format := range claudeWireFormats {
			if tc.members != "" && format.name != claudeWireFormats[0].name {
				continue // only the Messages format has the control
			}
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, format.name, stream), func(t *testing.T) {
					run := runClaudeWire(t, claudeWireCase{platform: claudeWireVertexGlobal, format: format, model: "claude-opus-5-5",
						members: tc.members, usage: claudeWireUsage(""), stream: stream, prepare: claudeBetaHeaders(tc.headers...)})
					require.Nil(t, run.apiErr, "%+v", run.apiErr)
					require.Equal(t, tc.want, run.headers.Values("anthropic-beta"))
					require.EqualValues(t, claudeWireOpus55Quota, run.charged)
				})
			}
		}
	}
}

// TestVertexClaudeRefusesBetas proves a beta that Vertex AI does not offer, or that would
// change a price the gateway does not know, is a 400 naming it in every format, without a
// provider call or a charge.
func TestVertexClaudeRefusesBetas(t *testing.T) {
	for _, tc := range []struct{ model, beta string }{
		{"claude-opus-5-6", "fast-mode-2026-02-01"},
		{"claude-opus-5-5", "code-execution-2025-08-25"},
		{"claude-opus-5-5", "web-fetch-2025-09-10"},
		{"claude-opus-5-5", "advisor-tool-2026-03-01"},
		{"claude-opus-5-5", "mcp-client-2026-11-21"},
		{"claude-opus-5-5", "files-api-2025-04-14"},
		{"claude-opus-5-5", "server-side-fallback-2026-07-01"},
		{"claude-opus-5-5", "message-threads-2026-08-12"},
		{"claude-sonnet-4-5@20250929", "context-1m-2025-08-07"},
		{"claude-sonnet-4@20250514", "context-1m-2025-08-07"},
	} {
		for _, format := range claudeWireFormats {
			t.Run(tc.model+"/"+tc.beta+"/"+format.name, func(t *testing.T) {
				run := runClaudeWire(t, claudeWireCase{platform: claudeWireVertexGlobal, format: format, model: tc.model,
					usage: claudeWireUsage(""), prepare: claudeBetaHeaders("context-management-2025-06-27," + tc.beta)})
				require.NotNil(t, run.apiErr)
				require.Equal(t, http.StatusBadRequest, run.apiErr.StatusCode, "%+v", run.apiErr)
				require.Contains(t, run.apiErr.Message, tc.beta)
				require.NotContains(t, run.apiErr.Message, "context-management")
				require.Zero(t, run.calls)
				require.Zero(t, run.charged)
			})
		}
	}
}
