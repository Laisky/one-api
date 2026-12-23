package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// citedResponsesOutput is an answer of two messages whose text and sources have
// characters of several bytes, with a file citation that Chat cannot express.
const citedResponsesOutput = `[{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"q"}},
	{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Zürich é. ","annotations":[
		{"type":"url_citation","start_index":0,"end_index":6,"url":"https://a.example","title":"A"},
		{"type":"file_citation","file_id":"file_1","index":3,"filename":"f"}]}]},
	{"type":"message","id":"msg_2","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Two.","annotations":[
		{"type":"url_citation","start_index":0,"end_index":99,"url":"https://b.example","title":""}]}]}]`

// requireCitedText proves each source points at its text in the whole message.
func requireCitedText(t *testing.T, text string, annotations model.Annotations) {
	t.Helper()
	require.Equal(t, "Zürich é. Two.", text)
	require.Len(t, annotations, 2)
	for i, want := range []struct{ url, title, cited string }{{"https://a.example", "A", "Zürich"}, {"https://b.example", "", "Two."}} {
		citation := annotations[i].UrlCitation
		require.Equal(t, want.url, citation.Url)
		require.Equal(t, want.title, citation.Title)
		require.Equal(t, want.cited, string([]rune(text)[citation.StartIndex:citation.EndIndex]))
	}
}

// TestResponsesAnnotationsReachChat proves the web sources of a Responses upstream survive
// the conversion of a buffered answer to Chat, with offsets in the joined text.
func TestResponsesAnnotationsReachChat(t *testing.T) {
	var response ResponseAPIResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_1","status":"completed","output":`+citedResponsesOutput+`}`), &response))
	message := ConvertResponseAPIToChatCompletion(&response).Choices[0].Message
	requireCitedText(t, message.StringContent(), message.Annotations)

	encoded, err := json.Marshal(message)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"annotations":[{"type":"url_citation","url_citation":{`)
	require.NotContains(t, string(encoded), "file_1")
}

// TestAnnotationsCountTheTextOfToolItems proves the offsets of a source also count the
// text that Chat shows for an MCP call before the message.
func TestAnnotationsCountTheTextOfToolItems(t *testing.T) {
	output := strings.Replace(citedResponsesOutput, `[{"type":"web_search_call"`, `[{"type":"mcp_call","id":"mcp_1","server_label":"kb","name":"find","output":"Für dich"},{"type":"web_search_call"`, 1)
	var response ResponseAPIResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_1","status":"completed","output":`+output+`}`), &response))
	message := ConvertResponseAPIToChatCompletion(&response).Choices[0].Message
	text := []rune(message.StringContent())
	require.Contains(t, string(text), "Für dich")
	require.Len(t, message.Annotations, 2)
	for i, want := range []string{"Zürich", "Two."} {
		citation := message.Annotations[i].UrlCitation
		require.Equal(t, want, string(text[citation.StartIndex:citation.EndIndex]))
	}
}

// TestResponsesStreamAnnotationsReachChat proves a streamed answer gives the client every
// source exactly once, also when the terminal event does not repeat the output.
func TestResponsesStreamAnnotationsReachChat(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var items []json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(citedResponsesOutput), &items))
	for name, final := range map[string]string{"repeated_output": citedResponsesOutput, "empty_output": `[]`} {
		t.Run(name, func(t *testing.T) {
			events := []string{`{"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}`,
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"delta":"Zürich é. "}`,
				`{"type":"response.output_text.annotation.added","item_id":"msg_1","output_index":1,"annotation_index":0,"annotation":{"type":"url_citation","start_index":0,"end_index":6,"url":"https://a.example","title":"A"}}`,
				`{"type":"response.output_item.done","output_index":1,"item":` + string(items[1]) + `}`,
				`{"type":"response.output_text.delta","item_id":"msg_2","output_index":2,"delta":"Two."}`,
				`{"type":"response.output_item.done","output_index":2,"item":` + string(items[2]) + `}`,
				`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":` + final + `,"usage":{"input_tokens":5,"output_tokens":6,"total_tokens":11}}}`}
			var stream strings.Builder
			for _, event := range events {
				stream.WriteString("data: " + strings.ReplaceAll(strings.ReplaceAll(event, "\n", ""), "\t", "") + "\n\n")
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			apiErr, _, _ := ResponseAPIStreamHandler(c, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(stream.String()))}, relaymode.ChatCompletions)
			require.Nil(t, apiErr)
			var text string
			var annotations model.Annotations
			for line := range strings.SplitSeq(recorder.Body.String(), "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok || data == "[DONE]" {
					continue
				}
				var chunk ChatCompletionsStreamResponse
				require.NoError(t, json.Unmarshal([]byte(data), &chunk), data)
				for _, choice := range chunk.Choices {
					text += choice.Delta.StringContent()
					annotations = append(annotations, choice.Delta.Annotations...)
				}
			}
			requireCitedText(t, text, annotations)
		})
	}
}
