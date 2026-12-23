package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// benchStream returns a Chat Completions stream of the given number of text deltas with a
// receipt. Parameters: deltas is their number.
func benchStream(deltas int) string {
	const head = `{"id":"chatcmpl-bench","object":"chat.completion.chunk","created":1767225600,"model":"gpt-4o-mini",`
	return strings.Repeat("data: "+head+`"choices":[{"index":0,"delta":{"content":"token "},"finish_reason":null}]}`+"\n\n", deltas) +
		"data: " + head + `"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
		"data: " + head + `"choices":[],"usage":` + e2eChatUsageJSON(e2eUsage{Input: 10, Output: deltas}) + "}\n\ndata: [DONE]\n\n"
}

// BenchmarkRelay measures one request through the shipped router with a loopback provider:
// authentication, channel selection, admission, conversion, relay and settlement.
func BenchmarkRelay(b *testing.B) {
	stream := benchStream(500)
	channel := e2eChannel{ID: 939931, Type: channeltype.Groq, Key: "bench-key", BaseURL: "https://api.groq.com/openai", Models: "llama-3.3-70b-versatile"}
	for _, protocol := range e2eProtocols {
		for _, streamed := range []bool{false, true} {
			name := protocol + "/buffered"
			if streamed {
				name = protocol + "/stream500"
			}
			b.Run(name, func(b *testing.B) {
				t := &testing.T{}
				env := newE2EEnv(t, func(call e2eCall) e2eReply {
					if call.Stream() {
						return e2eReply{ContentType: "text/event-stream", Body: stream}
					}
					return e2eReply{Body: e2eChatJSON("llama-3.3-70b-versatile", e2eUsage{Input: 10, Output: 3})}
				}, channel)
				path, body := e2eClientRequest(protocol, "llama-3.3-70b-versatile", streamed, "")
				// The reservation covers the whole answer.
				body = strings.Replace(body, fmt.Sprint(e2eMaxTokens), "1000", 1)
				b.ReportAllocs()
				for b.Loop() {
					req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
					req.Header.Set("Authorization", "Bearer sk-"+env.key)
					req.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					env.engine.ServeHTTP(w, req)
					drainCriticalTasksForRouter(t)
					require.Equal(b, http.StatusOK, w.Code, w.Body.String())
				}
			})
		}
	}
}
