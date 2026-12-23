package openai

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// lowerResponseInput converts a Responses input array with options and returns
// the lowered Chat messages.
func lowerResponseInput(t *testing.T, input string, options ResponseFallbackConversionOptions) ([]model.Message, error) {
	t.Helper()
	var request ResponseAPIRequest
	require.NoError(t, json.Unmarshal([]byte(`{"model":"m","input":`+input+`}`), &request))
	chat, err := ConvertResponseAPIToChatCompletionRequestWithOptions(&request, nil, options)
	if err != nil {
		return nil, err
	}
	return chat.Messages, nil
}

// TestResponseFallbackKeepsClaudeContent proves files and cache breakpoints are
// lowered for a Claude upstream, in messages and in tool outputs, while every
// other upstream keeps its admission and wire form.
func TestResponseFallbackKeepsClaudeContent(t *testing.T) {
	t.Parallel()
	claude := ResponseFallbackConversionOptions{ClaudeContent: true}
	const control = `{"type":"ephemeral"}`
	cached := `[{"role":"user","content":[{"type":"input_text","text":"a","cache_control":` + control + `},{"type":"input_text","text":"b"}]}]`

	messages, err := lowerResponseInput(t, cached, claude)
	require.NoError(t, err)
	encoded, err := json.Marshal(messages[0].Content)
	require.NoError(t, err)
	require.JSONEq(t, `[{"type":"text","text":"a","cache_control":`+control+`},{"type":"text","text":"b"}]`, string(encoded))
	messages, err = lowerResponseInput(t, cached, ResponseFallbackConversionOptions{})
	require.NoError(t, err)
	require.Equal(t, "a\nb", messages[0].Content, "other upstreams keep the joined text")
	messages, err = lowerResponseInput(t, `[{"role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_text","text":"b"}]}]`, claude)
	require.NoError(t, err)
	require.Equal(t, "a\nb", messages[0].Content, "text without a breakpoint is unchanged")

	const file = `{"type":"input_file","filename":"r.pdf","file_data":"data:application/pdf;base64,JVBERg=="}`
	messages, err = lowerResponseInput(t, `[{"role":"user","content":[`+file+`]}]`, claude)
	require.NoError(t, err)
	want := []model.MessageContent{{Type: model.ContentTypeFile, Filename: "r.pdf", FileData: "data:application/pdf;base64,JVBERg=="}}
	require.Equal(t, want, messages[0].Content)
	_, err = lowerResponseInput(t, `[{"role":"user","content":[`+file+`]}]`, ResponseFallbackConversionOptions{})
	require.ErrorIs(t, err, ErrResponseFallbackNotRepresentable)

	call := `{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},`
	output := func(parts string) string {
		return `[{"role":"user","content":"go"},` + call + `{"type":"function_call_output","call_id":"c","output":[` + parts + `]}]`
	}
	messages, err = lowerResponseInput(t, output(file), claude)
	require.NoError(t, err)
	require.Equal(t, want, messages[2].ToolResultParts)
	require.Len(t, messages, 3, "a file needs no carrier message")
	for name, tc := range map[string]struct {
		parts   string
		options ResponseFallbackConversionOptions
	}{
		"other_upstream":           {file, ResponseFallbackConversionOptions{}},
		"other_upstream_reference": {`{"type":"input_file","file_id":"file-1"}`, ResponseFallbackConversionOptions{}},
		"malformed_file":           {`{"type":"input_file","filename":"r.pdf"}`, claude},
		"plain_text":               {`{"type":"input_text","text":"a"}`, claude},
	} {
		messages, err = lowerResponseInput(t, output(tc.parts), tc.options)
		require.NoError(t, err, name)
		require.Empty(t, messages[2].ToolResultParts, name)
		require.JSONEq(t, `[`+tc.parts+`]`, messages[2].Content.(string), name)
	}
	// Claude cannot read a stored file of another provider. The model is told so,
	// and the rest of the output keeps its form.
	const image = `{"type":"input_image","image_url":"data:image/png;base64,AAAA"}`
	for name, reference := range map[string]string{"file": `{"type":"input_file","file_id":"file-1"}`, "image": `{"type":"input_image","file_id":"file-1","detail":"high"}`} {
		messages, err = lowerResponseInput(t, output(`{"type":"input_text","text":"a"},`+reference), claude)
		require.NoError(t, err, name)
		require.Equal(t, "a\nThe file \"file-1\" is not available on this provider.", messages[2].Content, name)
		messages, err = lowerResponseInput(t, output(reference+","+image), claude)
		require.NoError(t, err, name)
		require.Len(t, messages[2].ToolResultParts, 2, name)
		require.Equal(t, "The file \"file-1\" is not available on this provider.", *messages[2].ToolResultParts[0].Text, name)
		require.Equal(t, "data:image/png;base64,AAAA", messages[2].ToolResultParts[1].ImageURL.Url, name)
	}

	messages, err = lowerResponseInput(t, output(`{"type":"input_text","text":"a","cache_control":`+control+`}`), claude)
	require.NoError(t, err)
	require.Equal(t, "a", messages[2].Content)
	require.JSONEq(t, control, string(messages[2].ToolResultParts[0].CacheControl))
}

// TestResponseFallbackClaudeAdmission proves what the Claude converter cannot
// represent is refused at admission, with a reason.
func TestResponseFallbackClaudeAdmission(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ item, want string }{
		"audio":        {`{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"a","format":"wav"}}]}`, "input_audio is not supported by Claude"},
		"video":        {`{"role":"user","content":[{"type":"input_video","video_url":"https://a.invalid/a.mp4"}]}`, "video is not supported by Claude"},
		"no_source":    {`{"role":"user","content":[{"type":"input_file","filename":"a.pdf"}]}`, "invalid media part"},
		"control":      {`{"role":"user","content":[{"type":"input_text","text":"a","cache_control":true}]}`, "cache_control must be an object"},
		"tool_control": {`{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"a","cache_control":true}]}`, "cache_control must be an object"},
	} {
		var input []any
		require.NoError(t, json.Unmarshal([]byte(`[`+tc.item+`]`), &input), name)
		err := ValidateResponseAPIFallbackFidelityWithOptions(input, false, ResponseFallbackConversionOptions{ClaudeContent: true})
		require.ErrorIs(t, err, ErrResponseFallbackNotRepresentable, name)
		require.ErrorContains(t, err, tc.want, name)
	}
}
