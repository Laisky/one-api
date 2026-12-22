package controller

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/anthropic"
	"github.com/Laisky/one-api/relay/adaptor/deepseek"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// citedClaudeContent is a Claude answer with text around a search, non-ASCII text, two
// cited statements next to each other, a repeated source, a source without a title and
// citations of a document, which have no URL.
const citedClaudeContent = `[
	{"type":"text","text":"Météo 🌦: "},
	{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"météo"}},
	{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://example.com/paris","title":"Paris","encrypted_content":"opaque"}]},
	{"type":"text","text":"Il pleut à Paris 🌧️.","citations":[
		{"type":"web_search_result_location","url":"https://example.com/paris","title":"Paris ☔","encrypted_index":"a","cited_text":"pluie"},
		{"type":"web_search_result_location","url":"https://example.com/paris","title":"Paris ☔","encrypted_index":"b","cited_text":"averses"},
		{"type":"char_location","document_index":0,"document_title":"notes","start_char_index":0,"end_char_index":5,"cited_text":"pluie"}]},
	{"type":"text","text":"東京は晴れ。","citations":[
		{"type":"web_search_result_location","url":"https://example.com/tokyo?a=1&b=2","title":null,"encrypted_index":"c","cited_text":"晴れ"},
		{"type":"web_search_result_location","url":"https://example.com/japan","title":"Japan","encrypted_index":"d","cited_text":"晴れ"}]},
	{"type":"text","text":" Fin.","citations":[{"type":"page_location","document_index":0,"document_title":null,"start_page_number":1,"end_page_number":2,"cited_text":"fin"}]}
]`

// citedSources are the sources a client must see for citedClaudeContent, in order.
var citedSources = []citedSource{
	{"Il pleut à Paris 🌧️.", "https://example.com/paris", "Paris ☔"},
	{"東京は晴れ。", "https://example.com/tokyo?a=1&b=2", ""},
	{"東京は晴れ。", "https://example.com/japan", "Japan"},
}

// citedSource is one URL citation: the text it covers, its URL and its title.
type citedSource struct{ text, url, title string }

// citedText returns the characters of text from start up to and not including end.
func citedText(t *testing.T, text string, start, end int) string {
	t.Helper()
	characters := []rune(text)
	require.GreaterOrEqual(t, start, 0)
	require.LessOrEqual(t, start, end)
	require.LessOrEqual(t, end, len(characters), "the offsets count characters of the message")
	return string(characters[start:end])
}

// claudeContentMessage returns a complete provider message with the given content.
func claudeContentMessage(content, stop, usage string) string {
	return fmt.Sprintf(`{"id":"msg_wire","type":"message","role":"assistant","model":"claude-opus-4-6","content":%s,"stop_reason":%q,"stop_sequence":null,"usage":%s}`, content, stop, usage)
}

// claudeContentStream returns the provider events that stream the given content. A text
// block sends its text in two parts, one citation before them and the others after them.
func claudeContentStream(t *testing.T, content, stop, usage string) string {
	t.Helper()
	var stream strings.Builder
	send := func(event map[string]any) {
		data, err := json.Marshal(event)
		require.NoError(t, err)
		_, _ = fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", event["type"], data)
	}
	send(map[string]any{"type": "message_start", "message": json.RawMessage(claudeContentMessage("[]", "end_turn", usage))})
	var blocks []map[string]any
	require.NoError(t, json.Unmarshal([]byte(content), &blocks))
	for i, block := range blocks {
		var deltas []map[string]any
		switch block["type"] {
		case "text":
			text := []rune(block["text"].(string))
			citations, _ := block["citations"].([]any)
			for j, citation := range citations {
				if j == 1 {
					deltas = append(deltas, map[string]any{"type": "text_delta", "text": string(text[:len(text)/2])}, map[string]any{"type": "text_delta", "text": string(text[len(text)/2:])})
				}
				deltas = append(deltas, map[string]any{"type": "citations_delta", "citation": citation})
			}
			if len(citations) < 2 {
				deltas = append(deltas, map[string]any{"type": "text_delta", "text": string(text)})
			}
			block = map[string]any{"type": "text", "text": ""}
		case "tool_use", "server_tool_use":
			input, err := json.Marshal(block["input"])
			require.NoError(t, err)
			deltas = append(deltas, map[string]any{"type": "input_json_delta", "partial_json": string(input)})
			block["input"] = map[string]any{}
		}
		send(map[string]any{"type": "content_block_start", "index": i, "content_block": block})
		for _, delta := range deltas {
			send(map[string]any{"type": "content_block_delta", "index": i, "delta": delta})
		}
		send(map[string]any{"type": "content_block_stop", "index": i})
	}
	send(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": json.RawMessage(usage)})
	send(map[string]any{"type": "message_stop"})
	return stream.String()
}

// chatAnswer is a Chat answer put together from one message or from its chunks.
type chatAnswer struct {
	text, finish string
	annotations  []relaymodel.AnnotationItem
	calls        []relaymodel.Tool
}

// readChatAnswer reads the answer a Chat client received, buffered or streamed. It
// checks that a streamed citation never precedes the text it points at.
func readChatAnswer(t *testing.T, body string, stream bool) chatAnswer {
	t.Helper()
	documents := []string{body}
	if stream {
		documents = nil
		for _, event := range parseSSEEvents(body) {
			if event.data != "" && event.data != "[DONE]" {
				documents = append(documents, event.data)
			}
		}
	}
	var answer chatAnswer
	for _, document := range documents {
		type part struct {
			Content     string                      `json:"content"`
			Annotations []relaymodel.AnnotationItem `json:"annotations"`
			ToolCalls   []relaymodel.Tool           `json:"tool_calls"`
		}
		var decoded struct {
			Choices []struct {
				Message part   `json:"message"`
				Delta   part   `json:"delta"`
				Finish  string `json:"finish_reason"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal([]byte(document), &decoded), document)
		for _, choice := range decoded.Choices {
			received := choice.Message
			if stream {
				received = choice.Delta
			}
			answer.text += received.Content
			answer.finish += choice.Finish
			for _, annotation := range received.Annotations {
				require.LessOrEqual(t, annotation.UrlCitation.EndIndex, len([]rune(answer.text)), "the cited text comes first")
			}
			answer.annotations = append(answer.annotations, received.Annotations...)
			answer.calls = append(answer.calls, received.ToolCalls...)
		}
	}
	return answer
}

// requireChatSources asserts that annotations point at exactly the sources want, which
// are citedSources when none are given.
func requireChatSources(t *testing.T, answer chatAnswer, want ...citedSource) {
	t.Helper()
	got := make([]citedSource, 0, len(answer.annotations))
	for _, annotation := range answer.annotations {
		require.Equal(t, "url_citation", annotation.Type)
		citation := annotation.UrlCitation
		got = append(got, citedSource{citedText(t, answer.text, citation.StartIndex, citation.EndIndex), citation.Url, citation.Title})
	}
	if want == nil {
		want = citedSources
	}
	require.Equal(t, want, got)
}

// responsesOutputText is an output_text part with its annotations.
type responsesOutputText struct {
	Text        string `json:"text"`
	Annotations []struct {
		Type  string  `json:"type"`
		Start *int    `json:"start_index"`
		End   *int    `json:"end_index"`
		URL   string  `json:"url"`
		Title *string `json:"title"`
	} `json:"annotations"`
}

// sources returns the citations of the part in order, with the text they cover.
func (o responsesOutputText) sources(t *testing.T) []citedSource {
	t.Helper()
	var sources []citedSource
	for _, annotation := range o.Annotations {
		require.Equal(t, "url_citation", annotation.Type)
		require.NotNil(t, annotation.Start, "start_index is required")
		require.NotNil(t, annotation.End, "end_index is required")
		require.NotNil(t, annotation.Title, "title is required")
		sources = append(sources, citedSource{citedText(t, o.Text, *annotation.Start, *annotation.End), annotation.URL, *annotation.Title})
	}
	return sources
}

// responsesOutputTexts returns the text parts of an output item list.
func responsesOutputTexts(t *testing.T, output json.RawMessage) []responsesOutputText {
	t.Helper()
	var items []struct {
		Type    string                `json:"type"`
		Content []responsesOutputText `json:"content"`
	}
	require.NoError(t, json.Unmarshal(output, &items))
	var texts []responsesOutputText
	for _, item := range items {
		if item.Type == "message" {
			texts = append(texts, item.Content...)
		}
	}
	return texts
}

// citedClaudeCase returns a request with a web search whose answer is citedClaudeContent.
func citedClaudeCase(t *testing.T, format claudeWireFormat, stream bool) claudeWireCase {
	t.Helper()
	tc := chatClaudeSearchCase(t, claudeWireFirstParty, "claude-opus-4-6", `,"tools":[{"type":"web_search"}]`, stream)
	tc.format = format
	tc.replies = []string{claudeContentMessage(citedClaudeContent, "end_turn", chatClaudeSearchUsage)}
	if stream {
		tc.replies = []string{claudeContentStream(t, citedClaudeContent, "end_turn", chatClaudeSearchUsage)}
	}
	return tc
}

// TestClaudeCitationsReachChatClients proves the web sources Claude cites arrive as
// url_citation annotations that cover the cited text, buffered and streamed.
func TestClaudeCitationsReachChatClients(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			run := runClaudeWire(t, citedClaudeCase(t, claudeWireFormats[1], stream))
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			answer := readChatAnswer(t, run.client, stream)
			require.Equal(t, "Météo 🌦: \n\nIl pleut à Paris 🌧️.東京は晴れ。 Fin.", answer.text)
			require.Equal(t, "stop", answer.finish)
			requireChatSources(t, answer)
			require.Contains(t, run.client, `"annotations":[{"type":"url_citation","url_citation":{`)
			require.NotContains(t, run.client, "encrypted_index")
		})
	}
}

// TestClaudeCitationsReachResponsesClients proves the same for Responses clients. A
// stream also announces each citation after the text it covers and before the text is
// done, and every message item counts its offsets from its own first character.
func TestClaudeCitationsReachResponsesClients(t *testing.T) {
	t.Run("buffered", func(t *testing.T) {
		run := runClaudeWire(t, citedClaudeCase(t, claudeWireFormats[2], false))
		require.Nil(t, run.apiErr, "%+v", run.apiErr)
		response := requireResponsesJSONConformance(t, []byte(run.client))
		texts := responsesOutputTexts(t, response["output"])
		require.Len(t, texts, 1)
		require.Equal(t, "Météo 🌦: \n\nIl pleut à Paris 🌧️.東京は晴れ。 Fin.", texts[0].Text)
		require.Equal(t, citedSources, texts[0].sources(t))
	})
	t.Run("streamed", func(t *testing.T) {
		run := runClaudeWire(t, citedClaudeCase(t, claudeWireFormats[2], true))
		require.Nil(t, run.apiErr, "%+v", run.apiErr)
		response := requireResponsesStreamConformance(t, run.client)
		texts := responsesOutputTexts(t, response["output"])
		require.Len(t, texts, 2, "the search separates two messages")
		require.Equal(t, "Météo 🌦: ", texts[0].Text)
		require.Empty(t, texts[0].Annotations)
		require.Equal(t, citedSources, texts[1].sources(t))
		require.Equal(t, 3, strings.Count(run.client, "event: response.output_text.annotation.added\n"))
	})
}

// TestClaudeCitationsCountFromTheirOwnText proves the offsets follow the text the client
// receives: a buffered part drops the white space around its text, and a streamed
// message that starts after a search neither counts nor repeats what the first one cited.
func TestClaudeCitationsCountFromTheirOwnText(t *testing.T) {
	const content = `[
		{"type":"text","text":"\n\nPremière 🌦.","citations":[{"type":"web_search_result_location","url":"https://example.com/a","title":"A","encrypted_index":"a","cited_text":"a"}]},
		{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"b"}},
		{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]},
		{"type":"text","text":"Deuxième.\n","citations":[{"type":"web_search_result_location","url":"https://example.com/b","title":"B","encrypted_index":"b","cited_text":"b"}]}
	]`
	first, second := "https://example.com/a", "https://example.com/b"
	tc := citedClaudeCase(t, claudeWireFormats[2], false)
	tc.replies = []string{claudeContentMessage(content, "end_turn", chatClaudeSearchUsage)}
	run := runClaudeWire(t, tc)
	require.Nil(t, run.apiErr, "%+v", run.apiErr)
	texts := responsesOutputTexts(t, requireResponsesJSONConformance(t, []byte(run.client))["output"])
	require.Len(t, texts, 1)
	require.Equal(t, "Première 🌦.\n\nDeuxième.", texts[0].Text)
	require.Equal(t, []citedSource{{"Première 🌦.", first, "A"}, {"Deuxième.", second, "B"}}, texts[0].sources(t))

	tc = citedClaudeCase(t, claudeWireFormats[2], true)
	tc.replies = []string{claudeContentStream(t, content, "end_turn", chatClaudeSearchUsage)}
	run = runClaudeWire(t, tc)
	require.Nil(t, run.apiErr, "%+v", run.apiErr)
	texts = responsesOutputTexts(t, requireResponsesStreamConformance(t, run.client)["output"])
	require.Len(t, texts, 2)
	require.Equal(t, []citedSource{{"\n\nPremière 🌦.", first, "A"}}, texts[0].sources(t))
	require.Equal(t, []citedSource{{"Deuxième.\n", second, "B"}}, texts[1].sources(t))
}

// TestClaudeCitationsStreamedBeforeTheirText replays the event order of Claude's own
// streams: a cited block announces its sources before its text, which arrives in pieces.
func TestClaudeCitationsStreamedBeforeTheirText(t *testing.T) {
	var stream strings.Builder
	send := func(kind, fields string) {
		fmt.Fprintf(&stream, "event: %s\ndata: {\"type\":%q%s}\n\n", kind, kind, fields)
	}
	index := 0
	block := func(start string, deltas ...string) {
		send("content_block_start", fmt.Sprintf(`,"index":%d,"content_block":%s`, index, start))
		for _, delta := range deltas {
			send("content_block_delta", fmt.Sprintf(`,"index":%d,"delta":%s`, index, delta))
		}
		send("content_block_stop", fmt.Sprintf(`,"index":%d`, index))
		index++
	}
	text := func(piece string) string { return fmt.Sprintf(`{"type":"text_delta","text":%q}`, piece) }
	cite := func(name string) string {
		return fmt.Sprintf(`{"type":"citations_delta","citation":{"type":"web_search_result_location","cited_text":"原文","url":"https://example.com/%s","title":"来源 %s","encrypted_index":"opaque"}}`, name, name)
	}
	send("message_start", `,"message":{"id":"msg_wire","type":"message","role":"assistant","model":"claude-haiku-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":11,"output_tokens":1}}`)
	block(`{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}`, `{"type":"input_json_delta","partial_json":""}`, `{"type":"input_json_delta","partial_json":"{\"query\":\"上海天气\"}"}`)
	block(`{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}`)
	block(`{"type":"text","text":""}`, text("根据搜索结果，"))
	block(`{"citations":[],"type":"text","text":""}`, cite("a"), text("上海今天"), text("多云🌥️"))
	block(`{"type":"text","text":""}`, text("，"))
	block(`{"citations":[],"type":"text","text":""}`, cite("b"), cite("c"), text("最高"), text("12°C"))
	block(`{"type":"text","text":""}`, text("。"))
	send("message_delta", `,"delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":`+chatClaudeSearchUsage)
	send("message_stop", "")

	want := []citedSource{
		{"上海今天多云🌥️", "https://example.com/a", "来源 a"},
		{"最高12°C", "https://example.com/b", "来源 b"}, {"最高12°C", "https://example.com/c", "来源 c"},
	}
	for _, format := range claudeWireFormats[1:] {
		t.Run(format.name, func(t *testing.T) {
			tc := citedClaudeCase(t, format, true)
			tc.replies = []string{stream.String()}
			run := runClaudeWire(t, tc)
			require.Nil(t, run.apiErr, "%+v", run.apiErr)
			if format.name == claudeWireFormats[2].name {
				texts := responsesOutputTexts(t, requireResponsesStreamConformance(t, run.client)["output"])
				require.Len(t, texts, 1)
				require.Equal(t, "根据搜索结果，上海今天多云🌥️，最高12°C。", texts[0].Text)
				require.Equal(t, want, texts[0].sources(t))
				return
			}
			answer := readChatAnswer(t, run.client, true)
			require.Equal(t, "根据搜索结果，上海今天多云🌥️，最高12°C。", answer.text)
			requireChatSources(t, answer, want...)
		})
	}
}

// TestClaudeCitationsSurviveGatewayTools proves the final answer of a gateway tool loop
// keeps its citations in both formats, buffered and streamed.
func TestClaudeCitationsSurviveGatewayTools(t *testing.T) {
	usage := claudeWireUsage(`,"server_tool_use":{"web_search_requests":1}`)
	for _, format := range claudeWireFormats[1:] {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", format.name, stream), func(t *testing.T) {
				calls := registerClaudeMCPTools(t, claudeMCPTool{server: "wire-kb", name: "lookup"})
				run := runClaudeWire(t, claudeWireCase{platform: claudeWireFirstParty, format: format, model: "claude-opus-4-6", stream: stream,
					members: `,"tools":[{"type":"wire-kb.lookup"},{"type":"web_search"}]`,
					replies: []string{
						claudeContentMessage(`[{"type":"text","text":"Je cherche."},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}]`, "tool_use", usage),
						claudeContentMessage(citedClaudeContent, "end_turn", usage)},
					prepare: func(_ *gin.Context, channel *model.Channel) {
						require.NoError(t, channel.SetToolingConfig(&model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{
							"web_search": {QuotaPerCall: claudeToolPolicyPerSearch}, "wire-kb.lookup": {}}}))
					}})
				require.Nil(t, run.apiErr, "%+v", run.apiErr)
				require.Len(t, calls.list(), 1)
				require.Len(t, run.rounds, 2)
				if format.name == claudeWireFormats[1].name {
					// The gateway answers a Chat tool loop in one piece, streamed or not.
					requireChatSources(t, readChatAnswer(t, run.client, false))
					return
				}
				var response map[string]json.RawMessage
				if stream {
					response = requireResponsesStreamConformance(t, run.client)
				} else {
					response = requireResponsesJSONConformance(t, []byte(run.client))
				}
				texts := responsesOutputTexts(t, response["output"])
				require.Len(t, texts, 1)
				require.Equal(t, citedSources, texts[0].sources(t))
			})
		}
	}
}

// TestClaudeDocumentCitationsAreHarmless proves citations without a URL, which OpenAI has
// no annotation for, change nothing in the answer of any platform.
func TestClaudeDocumentCitationsAreHarmless(t *testing.T) {
	const content = `[{"type":"text","text":"Oui.","citations":[
		{"type":"char_location","document_index":0,"document_title":"notes","start_char_index":0,"end_char_index":5,"cited_text":"pluie"},
		{"type":"content_block_location","document_index":0,"document_title":null,"start_block_index":0,"end_block_index":1,"cited_text":"pluie"},
		{"type":"search_result_location","source":"kb-1","title":"KB","search_result_index":0,"start_block_index":0,"end_block_index":1,"cited_text":"pluie"},
		{"type":"location_of_the_future","url":7},
		"unexpected"]}]`
	for _, platform := range []claudeWirePlatform{claudeWireFirstParty, claudeWireBedrock} {
		for _, format := range claudeWireFormats[1:] {
			for _, stream := range []bool{false, true} {
				if stream && platform.channel == channeltype.AwsClaude {
					continue // scripted replies have no Bedrock framing; see the adaptor's tests
				}
				t.Run(fmt.Sprintf("%s/%s/stream=%t", platform.name, format.name, stream), func(t *testing.T) {
					reply := claudeContentMessage(content, "end_turn", claudeWireUsage(""))
					if stream {
						reply = claudeContentStream(t, content, "end_turn", claudeWireUsage(""))
					}
					run := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: "claude-opus-4-6", stream: stream, replies: []string{reply}})
					require.Nil(t, run.apiErr, "%+v", run.apiErr)
					require.NotContains(t, run.client, "url_citation")
					if format.name == claudeWireFormats[1].name {
						require.Equal(t, "Oui.", readChatAnswer(t, run.client, stream).text)
						return
					}
					if stream {
						requireResponsesStreamConformance(t, run.client)
					} else {
						requireResponsesJSONConformance(t, []byte(run.client))
					}
					require.Contains(t, run.client, "Oui.")
				})
			}
		}
	}
}

// TestCitationsAreNotReplayedToProviders proves annotations a client sends back with the
// history stay out of every converted request: they describe an answer, and providers
// refuse message members they do not know.
func TestCitationsAreNotReplayedToProviders(t *testing.T) {
	const history = `{"model":%q,"max_tokens":16,"messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":"ok","annotations":[{"type":"url_citation","url_citation":{"start_index":0,"end_index":2,"url":"https://example.com","title":"T"}}]},
		{"role":"user","content":"more"}],"response_format":{"type":"text"}}`
	for _, tc := range []struct {
		name, model string
		meta        metalib.Meta
		provider    adaptor.Adaptor
	}{
		{"openai", "gpt-4o-search-preview", metalib.Meta{APIType: apitype.OpenAI, ChannelType: channeltype.OpenAI}, &openai.Adaptor{ChannelType: channeltype.OpenAI}},
		{"openai_responses", "gpt-5.5", metalib.Meta{APIType: apitype.OpenAI, ChannelType: channeltype.OpenAI}, &openai.Adaptor{ChannelType: channeltype.OpenAI}},
		{"compatible", "chat-model", metalib.Meta{APIType: apitype.OpenAI, ChannelType: channeltype.OpenAICompatible, BaseURL: "https://llm.example.com"}, &openai.Adaptor{ChannelType: channeltype.OpenAICompatible}},
		{"deepseek", "deepseek-chat", metalib.Meta{APIType: apitype.DeepSeek, ChannelType: channeltype.DeepSeek}, &deepseek.Adaptor{}},
		{"claude", "claude-opus-4-6", metalib.Meta{APIType: apitype.Anthropic, ChannelType: channeltype.Anthropic}, &anthropic.Adaptor{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.meta.Mode, tc.meta.OriginModelName, tc.meta.ActualModelName = relaymode.ChatCompletions, tc.model, tc.model
			body := string(outboundChatBody(t, fmt.Sprintf(history, tc.model), &tc.meta, tc.provider))
			require.Contains(t, body, `"ok"`, "the message itself is sent")
			require.NotContains(t, body, "annotations")
		})
	}
}

// TestResponsesCitationsCanBeReplayedToClaude proves the output items of a cited answer
// are valid input of the next turn: Claude receives their text without the annotations.
func TestResponsesCitationsCanBeReplayedToClaude(t *testing.T) {
	first := runClaudeWire(t, citedClaudeCase(t, claudeWireFormats[2], false))
	require.Nil(t, first.apiErr, "%+v", first.apiErr)
	var response struct {
		Output []json.RawMessage `json:"output"`
	}
	require.NoError(t, json.Unmarshal([]byte(first.client), &response))
	input, err := json.Marshal(append(response.Output, json.RawMessage(`{"type":"message","role":"user","content":"more"}`)))
	require.NoError(t, err)
	next := citedClaudeCase(t, claudeWireFormats[2], false)
	next.format.body = `{"model":"alias","max_output_tokens":2000,"input":` + string(input)
	second := runClaudeWire(t, next)
	require.Nil(t, second.apiErr, "%+v", second.apiErr)
	require.Contains(t, string(second.body), "東京は晴れ。")
	require.NotContains(t, string(second.body), "annotations")
	require.NotContains(t, string(second.body), "url_citation")
}
