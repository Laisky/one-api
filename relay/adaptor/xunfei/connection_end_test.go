package xunfei

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// sparkEndpoint starts a fake Spark endpoint that answers with one frame and then goes
// on talking, stays silent, or ends properly. Parameters: t owns the server and rest is
// "talks", "silent" or "ends". Returns: the address, a channel that is closed after the
// first frame, and one that is closed when the gateway's connection has ended.
func sparkEndpoint(t *testing.T, rest string) (string, <-chan struct{}, <-chan struct{}) {
	t.Helper()
	answered, ended := make(chan struct{}), make(chan struct{})
	frame := func(status int, text, usage string) string {
		return fmt.Sprintf(`{"header":{"code":0},"payload":{"choices":{"status":%d,"text":[{"role":"assistant","content":%q}]}%s}}`, status, text, usage)
	}
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var request json.RawMessage
		if conn.ReadJSON(&request) != nil || conn.WriteMessage(websocket.TextMessage, []byte(frame(1, "The quick brown fox jumps.", ""))) != nil {
			return
		}
		close(answered)
		go func() {
			defer close(ended)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
		if rest == "ends" {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(frame(2, " Done.", `,"usage":{"text":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`)))
		}
		for rest == "talks" && conn.WriteMessage(websocket.TextMessage, []byte(frame(1, " word", ""))) == nil {
			time.Sleep(time.Millisecond)
		}
		<-ended
	}))
	t.Cleanup(server.CloseClientConnections)
	return "ws" + strings.TrimPrefix(server.URL, "http"), answered, ended
}

// requireNoReader waits until no goroutine reads a Spark connection. Parameter t is the
// test, which fails after five seconds.
func requireNoReader(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		var stacks bytes.Buffer
		return pprof.Lookup("goroutine").WriteTo(&stacks, 1) == nil && !strings.Contains(stacks.String(), "xunfei.xunfeiMakeRequest")
	}, 5*time.Second, 10*time.Millisecond, "the reader of the connection must end")
}

// TestConnectionEndsWithTheRequest proves that a client that leaves ends the provider
// connection, its reader and the handler, whether the provider goes on talking or is
// silent, and that the delivered part is still paid as an estimate. An answer that ends
// properly keeps its reported usage.
func TestConnectionEndsWithTheRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, rest := range []string{"talks", "silent", "ends"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", rest, stream), func(t *testing.T) {
				address, answered, ended := sparkEndpoint(t, rest)
				recorder := &closableRecorder{ResponseRecorder: httptest.NewRecorder(), closed: make(chan bool, 1)}
				c, _ := gin.CreateTestContext(recorder)
				ctx, leave := context.WithCancel(t.Context())
				defer leave()
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
				c.Set(ctxkey.Meta, &meta.Meta{ActualModelName: "Spark-Max", PromptTokens: 77, IsStream: stream})

				var usage *model.Usage
				var failure *model.ErrorWithStatusCode
				returned := make(chan struct{})
				go func() {
					defer close(returned)
					failure, usage = relayAnswer(c, model.GeneralOpenAIRequest{}, "generalv3.5", address, "app", stream)
				}()
				<-answered
				if rest != "ends" {
					time.Sleep(50 * time.Millisecond)
					leave()
					recorder.closed <- true
				}
				for name, done := range map[string]<-chan struct{}{"handler": returned, "connection": ended} {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						require.Fail(t, "the "+name+" must end with the request")
					}
				}
				requireNoReader(t)
				require.Nil(t, failure)
				usage = openai_compatible.CompleteDeliveredUsage(c, usage)
				require.NotNil(t, usage)
				if rest == "ends" {
					require.Equal(t, 11, usage.PromptTokens)
					require.Equal(t, 7, usage.CompletionTokens)
					require.Empty(t, usage.BillingEstimateReason)
					return
				}
				require.Equal(t, 77, usage.PromptTokens)
				require.GreaterOrEqual(t, usage.CompletionTokens, 6, "the delivered text is paid")
				require.NotEmpty(t, usage.BillingEstimateReason)
			})
		}
	}
}
