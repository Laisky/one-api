package controller

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// cloudflareTextStream returns a Workers AI stream whose text deltas are deltas, each
// written as the provider writes it. Workers AI decodes a piece of text that is valid JSON,
// so "21" arrives as a number and "{}" as an object (captured 2026-12-22). Parameters:
// deltas holds the JSON values. Returns: the provider reply.
func cloudflareTextStream(deltas ...string) legacyWireReply {
	var body strings.Builder
	for _, delta := range append([]string{`""`}, deltas...) {
		body.WriteString(`data: {"id":"cf-1","object":"chat.completion.chunk","created":1,"model":"@cf/meta/llama-3.3-70b-instruct-fp8-fast","choices":[{"index":0,"delta":{"role":"assistant","content":` + delta + `},"logprobs":null,"finish_reason":null}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}` + "\n\n")
	}
	body.WriteString(`data: {"id":"cf-1","object":"chat.completion.chunk","created":1,"model":"@cf/meta/llama-3.3-70b-instruct-fp8-fast","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}` + "\n\ndata: [DONE]\n\n")
	return legacyWireReply{ContentType: "text/event-stream", Body: body.String()}
}

// TestCloudflareStreamKeepsJSONLikeText verifies that text which Workers AI delivers as a
// JSON number, boolean, list or object reaches the client of every format as that text, and
// that the charge follows the provider's receipt.
func TestCloudflareStreamKeepsJSONLikeText(t *testing.T) {
	bodies := map[string]string{
		"chat":      `{"model":"@cf/meta/llama-3.3-70b-instruct-fp8-fast","messages":[{"role":"user","content":"q"}],"max_tokens":64,"stream":true}`,
		"responses": `{"model":"@cf/meta/llama-3.3-70b-instruct-fp8-fast","input":"q","max_output_tokens":64,"stream":true}`,
		"messages":  `{"model":"@cf/meta/llama-3.3-70b-instruct-fp8-fast","messages":[{"role":"user","content":"q"}],"max_tokens":64,"stream":true}`,
	}
	for _, protocol := range toolLoopProtocols {
		charges := map[string]int64{}
		for _, tc := range []struct {
			name, want string
			deltas     []string
		}{
			{"strings", "It is 21 C.", []string{`"It is "`, `"21"`, `" C."`}},
			{"number", "It is 21 C.", []string{`"It is "`, `21`, `" C."`}},
			{"large number", "id 12345678901234567890", []string{`"id "`, `12345678901234567890`}},
			{"other values", "a true false [] {} [1,\"x\"] -1.5", []string{`"a "`, `true`, `" "`, `false`, `" "`, `[]`, `" "`, `{}`, `" "`, `[1,"x"]`, `" "`, `-1.5`}},
			{"whole answer", "42", []string{`42`}},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				out := runToolLoop(t, toolLoopRun{channel: channeltype.Cloudflare, model: "@cf/meta/llama-3.3-70b-instruct-fp8-fast", config: model.ChannelConfig{UserID: "account-fixture"},
					protocol: protocol, stream: true, body: bodies[protocol],
					reply: func(*http.Request, map[string]any) legacyWireReply { return cloudflareTextStream(tc.deltas...) }})
				require.Nil(t, out.apiErr, "%+v", out.apiErr)
				require.Equal(t, tc.want, parseToolLoopAnswer(t, protocol, true, out.writer.Body.String()).text)
				require.Positive(t, out.charge)
				charges[tc.name] = out.charge
			})
		}
		require.Equal(t, charges["strings"], charges["number"], "the receipt decides the charge")
	}
}
