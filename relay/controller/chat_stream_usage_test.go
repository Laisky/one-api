package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestNativeChatStreamReportsUsage proves that providers with their own API answer a
// Chat caller as OpenAI does: every chunk names the model the caller asked for, and
// stream_options.include_usage adds one last chunk with the charged tokens and no
// choices. Without the option there is no such chunk.
func TestNativeChatStreamReportsUsage(t *testing.T) {
	gemini := func(text, finish string) string {
		return `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"` + text + `"}]}` + finish + `}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":100,"totalTokenCount":1100}}`
	}
	tencent := func(text, finish string) string {
		return `{"Id":"t1","Choices":[{"Delta":{"Role":"assistant","Content":"` + text + `"},"FinishReason":"` + finish + `"}],"Usage":{"PromptTokens":1000,"CompletionTokens":100,"TotalTokens":1100}}`
	}
	ali := func(text, finish string) string {
		return `{"request_id":"r1","output":{"choices":[{"finish_reason":"` + finish + `","message":{"role":"assistant","content":"` + text + `"}}]},"usage":{"input_tokens":1000,"output_tokens":100}}`
	}
	claude := []string{
		`{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"claude-haiku-4-5","content":[],"usage":{"input_tokens":1000,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":100}}`,
		`{"type":"message_stop"}`,
	}
	for name, tc := range map[string]struct {
		channel int
		model   string
		events  []string
	}{
		"gemini":    {channeltype.Gemini, "gemini-2.5-flash", []string{gemini("hel", ""), gemini("lo", `,"finishReason":"STOP"`)}},
		"tencent":   {channeltype.Tencent, "", []string{tencent("hel", ""), tencent("lo", "stop")}},
		"alibaba":   {channeltype.Ali, "", []string{ali("hel", "null"), ali("lo", "stop")}},
		"anthropic": {channeltype.Anthropic, "claude-haiku-4-5", claude},
	} {
		for _, asked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/include_usage=%t", name, asked), func(t *testing.T) {
				fields := ""
				if asked {
					fields = `,"stream_options":{"include_usage":true}`
				}
				options := chatToolOptions(tc.channel, "", true)
				if tc.model != "" {
					options.Model = tc.model
				}
				options.Body = fmt.Sprintf(`{"model":"alias","messages":[{"role":"user","content":"hello"}],"max_tokens":64,"stream":true%s}`, fields)
				options.Unmapped = false
				if tc.channel == channeltype.Tencent {
					options.Prepare = func(c *gin.Context) { c.Request.Header.Set("Authorization", "Bearer 1|id|key") }
				}
				options.Events = tc.events
				run := runHostedHTTP(t, options)
				require.Nil(t, run.Err, fmt.Sprint(run.Err))
				require.EqualValues(t, 1100, run.Charge)

				var text string
				var separate, reported []string
				lines := strings.Split(strings.TrimSpace(run.Reply), "\n")
				require.Equal(t, "data: [DONE]", strings.TrimSpace(lines[len(lines)-1]))
				for _, line := range lines {
					payload, ok := strings.CutPrefix(line, "data: {")
					if !ok {
						continue
					}
					var chunk struct {
						ID, Object, Model string
						Choices           []struct{ Delta struct{ Content string } }
						Usage             json.RawMessage
					}
					require.NoError(t, json.Unmarshal([]byte("{"+payload), &chunk), line)
					require.Equal(t, "chat.completion.chunk", chunk.Object)
					if tc.channel != channeltype.Anthropic {
						require.Equal(t, "alias", chunk.Model, line)
					}
					for _, choice := range chunk.Choices {
						text += choice.Delta.Content
					}
					if len(chunk.Usage) == 0 || string(chunk.Usage) == "null" {
						continue
					}
					reported = append(reported, string(chunk.Usage))
					if len(chunk.Choices) == 0 {
						require.Contains(t, line, `"choices":[]`)
						separate = append(separate, line)
					}
				}
				require.Equal(t, "hello", text)
				if !asked {
					require.Empty(t, separate)
					return
				}
				require.Len(t, reported, 1, "the usage is reported once")
				var usage struct {
					Prompt     int `json:"prompt_tokens"`
					Completion int `json:"completion_tokens"`
					Total      int `json:"total_tokens"`
				}
				require.NoError(t, json.Unmarshal([]byte(reported[0]), &usage))
				require.Equal(t, [3]int{1000, 100, 1100}, [3]int{usage.Prompt, usage.Completion, usage.Total})
			})
		}
	}
}
