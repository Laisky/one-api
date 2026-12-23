package anthropic

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
)

// convertChatBody converts a Chat body for channelType and returns the encoded
// Claude request with the conversion error.
func convertChatBody(t *testing.T, channelType int, body string) (map[string]json.RawMessage, error) {
	t.Helper()
	var request model.GeneralOpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	converted, err := ConvertRequest(processingContext(t, channelType, body), request)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(converted)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &fields))
	return fields, nil
}

// TestConvertRequestKeepsReplayedAssistantParts proves refusals and signed
// thinking inside an assistant message reach Claude in their positions.
func TestConvertRequestKeepsReplayedAssistantParts(t *testing.T) {
	sent, err := convertChatBody(t, channeltype.Anthropic, `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"a"},
		{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig"},{"type":"refusal","refusal":"no"}]},
		{"role":"user","content":[{"type":"input_text","text":"b"}]}]}`)
	require.NoError(t, err)
	require.JSONEq(t, `[{"role":"user","content":[{"type":"text","text":"a"}]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig"},{"type":"text","text":"no"}]},
		{"role":"user","content":[{"type":"text","text":"b"}]}]`, string(sent["messages"]))
}

// TestConvertRequestRefusesLostContent proves a part that Claude has no block for
// is a 400 in every kind of message.
func TestConvertRequestRefusesLostContent(t *testing.T) {
	for name, tc := range map[string]struct{ messages, want string }{
		"system_image": {`{"role":"system","content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"https://a.invalid/a.png"}}]}`, "system prompts hold only text"},
		"system_file":  {`{"role":"system","content":[{"type":"file","file":{"file_data":"QQ=="}}]}`, "system prompts hold only text"},
		"tool_audio":   {`{"role":"tool","tool_call_id":"t","content":[{"type":"input_audio","input_audio":{"data":"a","format":"wav"}}]}`, "input_audio"},
		"tool_file_id": {`{"role":"tool","tool_call_id":"t","content":[{"type":"file","file":{"file_id":"f"}}]}`, "file_id"},
		"user_unknown": {`{"role":"user","content":[{"type":"text","text":"a"},{"type":"tool_reference"}]}`, "tool_reference"},
		"bad_control":  {`{"role":"user","content":[{"type":"text","text":"a","cache_control":true}]}`, "cache_control must be an object"},
	} {
		_, err := convertChatBody(t, channeltype.Anthropic, `{"model":"claude-opus-5-6","max_tokens":64,"messages":[`+tc.messages+`]}`)
		require.ErrorContains(t, err, tc.want, name)
		require.ErrorContains(t, err, "validation failed", name)
	}
	_, err := convertChatBody(t, channeltype.Anthropic, `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"a"}],"tools":[{"type":"function","function":{"name":"f"},"cache_control":1}]}`)
	require.ErrorContains(t, err, "cache_control must be an object")

	// ToolResultParts come from another converter, not from the checked content.
	_, err = ConvertRequest(processingContext(t, channeltype.Anthropic, `{}`), model.GeneralOpenAIRequest{Model: "claude-opus-5-6", MaxTokens: 64,
		Messages: []model.Message{{Role: "tool", ToolCallId: "t", Content: "x", ToolResultParts: []model.MessageContent{{Type: model.ContentTypeInputAudio}}}}})
	require.ErrorContains(t, err, "validation failed: content part 0 has a type Claude does not support")
}

// TestConvertRequestSystemPromptForm proves a system prompt stays one string
// unless a cache breakpoint needs its blocks.
func TestConvertRequestSystemPromptForm(t *testing.T) {
	const body = `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"system","content":" one "},{"role":"system","content":[{"type":"text","text":"  "},{"type":"text","text":"two"%s}]},{"role":"user","content":"a"}]}`
	sent, err := convertChatBody(t, channeltype.Anthropic, fmt.Sprintf(body, ""))
	require.NoError(t, err)
	require.JSONEq(t, `"one\n\ntwo"`, string(sent["system"]))
	sent, err = convertChatBody(t, channeltype.Anthropic, fmt.Sprintf(body, `,"cache_control":{"type":"ephemeral"}`))
	require.NoError(t, err)
	require.JSONEq(t, `[{"type":"text","text":" one "},{"type":"text","text":"two","cache_control":{"type":"ephemeral"}}]`, string(sent["system"]))
	sent, err = convertChatBody(t, channeltype.Anthropic, `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"a"}]}`)
	require.NoError(t, err)
	require.NotContains(t, sent, "system")
	require.NotContains(t, sent, "cache_control")
}

// TestConvertRequestAutomaticCaching proves the root control reaches platforms
// that serve it and becomes the equal explicit breakpoint on Amazon Bedrock.
func TestConvertRequestAutomaticCaching(t *testing.T) {
	const control = `{"type":"ephemeral","ttl":"1h"}`
	body := func(own, root string) string {
		return fmt.Sprintf(`{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"a"},
			{"role":"assistant","content":[{"type":"text","text":"b"%s},{"type":"thinking","thinking":"p","signature":"s"}]}]%s}`, own, root)
	}
	for _, channel := range []int{channeltype.Anthropic, channeltype.Azure, channeltype.VertextAI} {
		for _, root := range []string{`,"cache_control":` + control, `,"extra_body":{"cache_control":` + control + `}`, `,"cache_control":{"ttl":"1h","type":"ephemeral"},"extra_body":{"cache_control":` + control + `}`} {
			sent, err := convertChatBody(t, channel, body("", root))
			require.NoError(t, err)
			require.JSONEq(t, control, string(sent["cache_control"]))
			require.NotContains(t, string(sent["messages"]), "cache_control")
		}
	}
	sent, err := convertChatBody(t, channeltype.AwsClaude, body("", `,"cache_control":`+control))
	require.NoError(t, err)
	require.NotContains(t, sent, "cache_control")
	require.JSONEq(t, `[{"role":"user","content":[{"type":"text","text":"a"}]},{"role":"assistant","content":[{"type":"text","text":"b","cache_control":`+control+`},{"type":"thinking","thinking":"p","signature":"s"}]}]`, string(sent["messages"]))
	sent, err = convertChatBody(t, channeltype.AwsClaude, body(`,"cache_control":{"type":"ephemeral"}`, `,"cache_control":`+control))
	require.NoError(t, err)
	require.Contains(t, string(sent["messages"]), `"cache_control":{"type":"ephemeral"}`, "the block's own breakpoint wins")

	for name, root := range map[string]string{
		"scalar":   `,"cache_control":true`,
		"conflict": `,"cache_control":{"type":"ephemeral"},"extra_body":{"cache_control":` + control + `}`,
		"folded":   `,"Cache_Control":` + control,
	} {
		_, err = convertChatBody(t, channeltype.Anthropic, body("", root))
		require.ErrorContains(t, err, "cache_control", name)
		require.True(t, name == "scalar" || adaptor.IsUnbillableRequestControl(err), name)
	}
}
