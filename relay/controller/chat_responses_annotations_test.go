package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestChatKeepsAnnotationsOfAResponsesUpstream proves a Chat client gets the web sources
// that an upstream of the Responses API cites, buffered, streamed and as the last round of
// a gateway tool loop.
func TestChatKeepsAnnotationsOfAResponsesUpstream(t *testing.T) {
	const (
		usage = `"usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}`
		cited = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Zürich.","annotations":[{"type":"url_citation","start_index":0,"end_index":6,"url":"https://a.example","title":"A"}]}]}`
		call  = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"a\"}","status":"completed"}`
		want  = `"annotations":[{"type":"url_citation","url_citation":{"end_index":6,"start_index":0,"title":"A","url":"https://a.example"}}]`
	)
	answer := func(item string) string {
		return fmt.Sprintf(`{"id":"resp_1","object":"response","model":"gpt-5","status":"completed","output":[%s],%s}`, item, usage)
	}
	stream := `data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Zürich."}` + "\n\n" +
		`data: {"type":"response.completed","response":` + answer(cited) + "}\n\n"
	for _, tc := range []struct {
		name, tools string
		stream      bool
		replies     []string
	}{
		{"buffered", "", false, []string{answer(cited)}},
		{"streamed", "", true, []string{stream}},
		{"gateway_loop", `,"tools":[{"type":"wire-kb.lookup"}]`, false, []string{answer(call), answer(cited)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
			admit := admitClaudeMCPAliases("wire-kb.lookup")
			run := runClaudeWire(t, claudeWireCase{platform: claudeWirePlatform{name: "openai", channel: channeltype.OpenAI}, format: claudeWireFormats[1], model: "gpt-5",
				members: tc.tools, stream: tc.stream, replies: tc.replies, prepare: func(c *gin.Context, channel *model.Channel) { admit(c, channel) }})
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			require.Len(t, run.rounds, len(tc.replies))
			require.Contains(t, sentClaudeFields(t, run.body), "input", "the upstream speaks Responses")
			require.Contains(t, run.client, "Zürich.")
			require.Equal(t, 1, strings.Count(run.client, want), run.client)
		})
	}
}
