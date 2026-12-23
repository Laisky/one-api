package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestInputRecordings verifies that every form of a recording is found: OpenAI's object,
// the text of providers that take base64 or a link, and malformed parts, which still
// count as a recording because the provider may understand them.
func TestInputRecordings(t *testing.T) {
	var request GeneralOpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(`{"messages":[
		{"role":"system","content":"plain"},
		{"role":"user","content":[{"type":"text","text":"hi"},
			{"type":"input_audio","input_audio":{"data":"QUJD","format":"wav"}},
			{"type":"input_audio","input_audio":"https://example.com/a.mp3"},
			{"type":"input_audio","input_audio":{"data":7}},
			{"type":"input_audio"},
			{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`), &request))
	require.Equal(t, []string{"QUJD", "https://example.com/a.mp3", "", ""}, request.InputRecordings())
	require.True(t, request.RequestedAudio().Input)

	typed := &GeneralOpenAIRequest{Messages: []Message{{Role: "user", Content: []MessageContent{
		{Type: ContentTypeInputAudio, InputAudio: &InputAudio{Data: "QUJD"}}, {Type: ContentTypeInputAudio}, {Type: ContentTypeText}}}}}
	require.Equal(t, []string{"QUJD", ""}, typed.InputRecordings())

	silent := &GeneralOpenAIRequest{Messages: []Message{{Role: "user", Content: "hi"}}}
	require.Empty(t, silent.InputRecordings())
	require.False(t, silent.RequestedAudio().Input)
	require.Empty(t, (*GeneralOpenAIRequest)(nil).InputRecordings())
}
