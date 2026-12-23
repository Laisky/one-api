package xunfei

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestChatToolsAndMedia verifies what the Spark websocket API takes, for the Chat and the
// Claude conversion. The host of the provider is fixed, so the test never opens the
// connection. Pro, Max and Ultra get the declared functions; everything that would be
// dropped is refused as an error of the request.
func TestChatToolsAndMedia(t *testing.T) {
	const (
		ask      = `{"role":"user","content":"Weather in Paris?"}`
		picture  = `{"role":"user","content":[{"type":"text","text":"What is it?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}`
		called   = `,{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"sunny"}`
		tools    = `,"tools":[{"type":"function","function":{"name":"get_weather","description":"Get the weather","parameters":{"type":"object"}}}]`
		claude   = `,"tools":[{"name":"get_weather","description":"Get the weather","input_schema":{"type":"object"}}]`
		claudeIm = `{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}]}`
	)
	for name, tc := range map[string]struct {
		model, chat, claude string
		refusal             string
		functions           bool
	}{
		"plain":            {model: "Spark-Lite", chat: ask, claude: ask},
		"declared":         {model: "Spark-Max", chat: ask + "]" + tools, claude: ask + "]" + claude, functions: true},
		"none":             {model: "Spark-Max", chat: ask + "]" + tools + `,"tool_choice":"none"`, claude: ask + "]" + claude + `,"tool_choice":{"type":"none"}`},
		"forced":           {model: "Spark-Max", chat: ask + "]" + tools + `,"tool_choice":"required"`, claude: ask + "]" + claude + `,"tool_choice":{"type":"any"}`, refusal: "tool_choice"},
		"replayed":         {model: "Spark-Max", chat: ask + called + "]" + tools, refusal: "tool results"},
		"version_too_old":  {model: "Spark-Lite", chat: ask + "]" + tools, claude: ask + "]" + claude, refusal: "function tools"},
		"image":            {model: "Spark-Max", chat: picture, claude: claudeIm, refusal: "image_url"},
		"old_with_history": {model: "Spark-Lite", chat: ask + called, refusal: "function tools"},
	} {
		for protocol, messages := range map[string]string{"chat": tc.chat, "claude": tc.claude} {
			if messages == "" {
				continue
			}
			t.Run(name+"/"+protocol, func(t *testing.T) {
				gin.SetMode(gin.TestMode)
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				if json.Valid([]byte(`[` + messages + `]`)) {
					messages += "]" // the other cases close the list to add fields
				}
				body := []byte(`{"model":"` + tc.model + `","max_tokens":64,"messages":[` + messages + `}`)
				a := &Adaptor{}
				a.Init(&meta.Meta{ActualModelName: tc.model})
				var err error
				if protocol == "chat" {
					var request model.GeneralOpenAIRequest
					require.NoError(t, json.Unmarshal(body, &request), string(body))
					_, err = a.ConvertRequest(c, relaymode.ChatCompletions, &request)
				} else {
					var request model.ClaudeRequest
					require.NoError(t, json.Unmarshal(body, &request), string(body))
					_, err = a.ConvertClaudeRequest(c, &request)
				}
				if tc.refusal != "" {
					require.Error(t, err)
					require.True(t, adaptor.IsUnbillableRequestControl(err), "the caller gets HTTP 400: %+v", err)
					require.Contains(t, err.Error(), tc.refusal)
					return
				}
				require.NoError(t, err)
				wire := requestOpenAI2Xunfei(*a.request, "app", apiVersion2domain(a.chatVersion(tc.model)))
				require.Equal(t, 64, wire.Parameter.Chat.MaxTokens, "the limit of every client format is sent")
				require.Equal(t, []Message{{Role: "user", Content: "Weather in Paris?"}}, wire.Payload.Message.Text)
				if !tc.functions {
					require.Nil(t, wire.Payload.Functions)
					return
				}
				require.Len(t, wire.Payload.Functions.Text, 1)
				require.Equal(t, "get_weather", wire.Payload.Functions.Text[0].Name)
				require.Equal(t, map[string]any{"type": "object"}, wire.Payload.Functions.Text[0].Parameters)
			})
		}
	}
}
