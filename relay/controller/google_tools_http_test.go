package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/vertexai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// The answer of the tests has characters of one to four bytes, so that byte offsets and
// character offsets differ.
const (
	googleFirstCited  = "Il pleut à Paris."
	googleSecondCited = "東京は晴れ。"
	googleAnswerText  = "Météo 🌦: " + googleFirstCited + " " + googleSecondCited
	googleParisURL    = "https://example.com/paris"
	googleTokyoURL    = "https://example.com/tokyo?a=1&b=2"
	// googleUsage is 20 + 30 input tokens and 10 + 5 output tokens.
	googleUsage  = `"usageMetadata":{"promptTokenCount":20,"toolUsePromptTokenCount":30,"candidatesTokenCount":10,"thoughtsTokenCount":5,"totalTokenCount":65}`
	googleTokens = 65
	// googleQuery is the quota of a query since Gemini 3 ($0.014) and googlePrompt that of a
	// grounded prompt of Gemini 2 ($0.035).
	googleQuery, googlePrompt = 7000, 17500
)

// googleGrounding returns groundingMetadata for googleAnswerText: two different queries, the
// first one repeated, and one source for each cited sentence.
func googleGrounding() string {
	first, second := strings.Index(googleAnswerText, googleFirstCited), strings.Index(googleAnswerText, googleSecondCited)
	metadata := fmt.Sprintf(`"groundingMetadata":{"webSearchQueries":["météo paris","tokyo weather","météo paris"],
		"searchEntryPoint":{"renderedContent":"<div></div>"},
		"groundingChunks":[{"web":{"uri":%q,"title":"Paris ☔"}},{"web":{"uri":%q,"title":"Tokyo"}}],
		"groundingSupports":[
			{"segment":{"startIndex":%d,"endIndex":%d,"text":%q},"groundingChunkIndices":[0]},
			{"segment":{"startIndex":%d,"endIndex":%d,"text":%q},"groundingChunkIndices":[1,9]}]}`,
		googleParisURL, googleTokyoURL, first, first+len(googleFirstCited), googleFirstCited, second, second+len(googleSecondCited), googleSecondCited)
	return strings.NewReplacer("\n", "", "\t", "").Replace(metadata) // one line of a stream
}

// googleGroundedEvents returns the answer as Google streams it: the text in pieces that
// cut a cited sentence, and the metadata and the signature at the end.
func googleGroundedEvents() []string {
	cut := strings.Index(googleAnswerText, "晴れ")
	piece := func(text string) string {
		return fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":%q}]},"index":0}],"modelVersion":"g"}`, text)
	}
	return []string{piece(googleAnswerText[:20]), piece(googleAnswerText[20:cut]),
		fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":%q,"thoughtSignature":"c2ln"}]},"finishReason":"STOP","index":0,%s}],%s}`, googleAnswerText[cut:], googleGrounding(), googleUsage)}
}

// googleAnswerBody returns a buffered answer. Parameters: parts are the content parts,
// metadata further members of the candidate, usage the receipt, or none.
func googleAnswerBody(parts, metadata, usage string) string {
	return fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP","index":0%s}]%s}`, parts, metadata, usage)
}

// googleToolCase is one request with Google tools.
type googleToolCase struct {
	path   string
	fields string // members of the request beside model, input and stream
	model  string // gemini-3.8-flash when empty
	vertex bool
	stream bool
	answer string
	events []string
	policy *model.ChannelToolingConfig
	// body replaces the request of googleRequestBodies, and balance the user's quota.
	body    string
	balance int64
	// rounds are the answers of a request with several calls of Google.
	rounds []string
	// prepare runs before the request, when set.
	prepare func()
	// context receives the request context after the run, when set.
	context func(c *gin.Context)
}

// googleRequestBodies are the requests of the three formats without tools.
var googleRequestBodies = map[string]string{
	"/v1/chat/completions": `{"model":%q,"messages":[{"role":"user","content":"weather?"}],"stream":%t%s}`,
	"/v1/responses":        `{"model":%q,"input":"weather?","store":false,"stream":%t%s}`,
	"/v1/messages":         `{"model":%q,"max_tokens":512,"messages":[{"role":"user","content":"weather?"}],"stream":%t%s}`,
}

// runGoogleTool sends the case through the real handler to a loopback Google API, where a
// token costs one quota.
func runGoogleTool(t *testing.T, tc googleToolCase) hostedHTTPRun {
	t.Helper()
	if tc.model == "" {
		tc.model = "gemini-3.8-flash"
	}
	options := hostedHTTPOptions{Path: tc.path, Channel: channeltype.Gemini, Model: tc.model, Unmapped: true, Stream: tc.stream,
		Body: fmt.Sprintf(googleRequestBodies[tc.path], tc.model, tc.stream, tc.fields), Tooling: tc.policy,
		Price: &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1}, Response: tc.answer, Events: tc.events}
	options.Balance, options.Rounds = tc.balance, tc.rounds
	if tc.body != "" {
		options.Body = tc.body
	}
	var request *gin.Context
	options.Prepare = func(c *gin.Context) { request = c }
	if tc.vertex {
		options.Channel = channeltype.VertextAI
		options.Prepare = func(c *gin.Context) {
			request = c
			c.Set(ctxkey.Config, model.ChannelConfig{VertexAIProjectID: "project", Region: "global"})
			key := fmt.Sprintf("vertexai-token-%d", meta.GetByContext(c).ChannelId)
			vertexai.Cache.SetDefault(key, "fixture-token")
			t.Cleanup(func() { vertexai.Cache.Delete(key) })
		}
	}
	prepare := options.Prepare
	options.Prepare = func(c *gin.Context) {
		prepare(c)
		if tc.prepare != nil {
			tc.prepare()
		}
	}
	run := runHostedHTTP(t, options)
	if tc.context != nil {
		tc.context(request)
	}
	return run
}

// sentGoogleTools returns the tools of the request that Google got.
func sentGoogleTools(t *testing.T, run hostedHTTPRun) []any {
	t.Helper()
	var sent map[string]any
	require.NoError(t, json.Unmarshal([]byte(run.Sent), &sent), run.Sent)
	tools, _ := sent["tools"].([]any)
	if len(tools) > 0 {
		require.NotContains(t, sent, "tool_config", "it only governs functions")
	}
	return tools
}

// googleSource is one citation a client got: the text it covers and its source.
type googleSource struct{ text, url, title string }

// googleSources are the sources of googleGrounding.
var googleSources = []googleSource{{googleFirstCited, googleParisURL, "Paris ☔"}, {googleSecondCited, googleTokyoURL, "Tokyo"}}

// googleReplies holds what a client reads from an answer of each format: its text, its
// sources and its searches.
var googleReplies = map[string]func(t *testing.T, body string, stream bool) (string, []googleSource, []string){
	"/v1/chat/completions": readGoogleChat, "/v1/responses": readGoogleResponse, "/v1/messages": readGoogleClaude,
}

// readGoogleChat reads a Chat answer.
func readGoogleChat(t *testing.T, body string, stream bool) (string, []googleSource, []string) {
	t.Helper()
	type message struct {
		Content     string `json:"content"`
		Annotations []struct {
			Type string `json:"type"`
			URL  struct {
				Start int    `json:"start_index"`
				End   int    `json:"end_index"`
				URL   string `json:"url"`
				Title string `json:"title"`
			} `json:"url_citation"`
		} `json:"annotations"`
		Searches []struct {
			Query string `json:"query"`
		} `json:"web_search_calls"`
	}
	type completion struct {
		Choices []struct {
			Message message `json:"message"`
			Delta   message `json:"delta"`
			Finish  *string `json:"finish_reason"`
		} `json:"choices"`
	}
	var messages []message
	finished := ""
	read := func(raw string) {
		var got completion
		require.NoError(t, json.Unmarshal([]byte(raw), &got), raw)
		for _, choice := range got.Choices {
			require.Empty(t, finished, "nothing follows the finish reason")
			messages = append(messages, choice.Message, choice.Delta)
			if choice.Finish != nil {
				finished = *choice.Finish
			}
		}
	}
	if stream {
		for _, frame := range parseSSEEvents(body) {
			if frame.data != "[DONE]" {
				read(frame.data)
			}
		}
	} else {
		read(body)
	}
	require.Equal(t, "stop", finished, body)
	text, sources, searches := "", []googleSource(nil), []string(nil)
	for _, part := range messages {
		text += part.Content
		for _, annotation := range part.Annotations {
			require.Equal(t, "url_citation", annotation.Type)
			sources = append(sources, googleSource{citedText(t, text, annotation.URL.Start, annotation.URL.End), annotation.URL.URL, annotation.URL.Title})
		}
		for _, search := range part.Searches {
			searches = append(searches, search.Query)
		}
	}
	return text, sources, searches
}

// readGoogleResponse reads a Responses answer; a stream must follow the event contract.
func readGoogleResponse(t *testing.T, body string, stream bool) (string, []googleSource, []string) {
	t.Helper()
	if stream {
		terminal := requireResponsesStreamConformance(t, body)
		encoded, err := json.Marshal(terminal)
		require.NoError(t, err)
		body = string(encoded)
	}
	var got struct {
		Status string `json:"status"`
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Text        string `json:"text"`
				Annotations []struct {
					Start int    `json:"start_index"`
					End   int    `json:"end_index"`
					URL   string `json:"url"`
					Title string `json:"title"`
				} `json:"annotations"`
			} `json:"content"`
			Action struct {
				Query string `json:"query"`
			} `json:"action"`
		} `json:"output"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &got), body)
	require.Equal(t, "completed", got.Status, body)
	text, sources, searches := "", []googleSource(nil), []string(nil)
	for _, item := range got.Output {
		if item.Type == "web_search_call" {
			searches = append(searches, item.Action.Query)
		}
		for _, part := range item.Content {
			text += part.Text
			for _, source := range part.Annotations {
				sources = append(sources, googleSource{citedText(t, part.Text, source.Start, source.End), source.URL, source.Title})
			}
		}
	}
	return text, sources, searches
}

// googleClaudeBlock is one content block of a Claude answer.
type googleClaudeBlock struct {
	Type      string            `json:"type"`
	Text      string            `json:"text"`
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	Input     map[string]string `json:"input"`
	ToolUseID string            `json:"tool_use_id"`
	Content   json.RawMessage   `json:"content"`
	Citations []struct {
		Type      string  `json:"type"`
		URL       string  `json:"url"`
		Title     string  `json:"title"`
		Index     *string `json:"encrypted_index"`
		CitedText *string `json:"cited_text"`
	} `json:"citations"`
}

// readGoogleClaudeBlocks reads the content of a Claude answer or puts it together from its
// events.
func readGoogleClaudeBlocks(t *testing.T, body string, stream bool) []googleClaudeBlock {
	t.Helper()
	if !stream {
		var got struct {
			Content []googleClaudeBlock `json:"content"`
			Stop    string              `json:"stop_reason"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &got), body)
		require.Equal(t, "end_turn", got.Stop)
		return got.Content
	}
	var blocks []googleClaudeBlock
	open := -1
	for _, frame := range parseSSEEvents(body) {
		var event struct {
			Type  string            `json:"type"`
			Index int               `json:"index"`
			Block googleClaudeBlock `json:"content_block"`
			Delta struct {
				Type     string          `json:"type"`
				Text     string          `json:"text"`
				Input    string          `json:"partial_json"`
				Citation json.RawMessage `json:"citation"`
			} `json:"delta"`
		}
		require.NoError(t, json.Unmarshal([]byte(frame.data), &event), frame.data)
		switch event.Type {
		case "content_block_start":
			require.Equal(t, -1, open, "one block after the other")
			require.Equal(t, len(blocks), event.Index)
			blocks, open = append(blocks, event.Block), event.Index
		case "content_block_delta":
			require.Equal(t, open, event.Index)
			block := &blocks[open]
			switch event.Delta.Type {
			case "text_delta":
				block.Text += event.Delta.Text
			case "input_json_delta":
				require.NoError(t, json.Unmarshal([]byte(event.Delta.Input), &block.Input))
			case "citations_delta":
				var one googleClaudeBlock
				require.NoError(t, json.Unmarshal([]byte(`{"citations":[`+string(event.Delta.Citation)+`]}`), &one))
				block.Citations = append(block.Citations, one.Citations...)
			default:
				t.Fatalf("unexpected delta %q", event.Delta.Type)
			}
		case "content_block_stop":
			open = -1
		}
	}
	return blocks
}

// readGoogleClaude reads a Claude answer. Every server tool call must have its result.
func readGoogleClaude(t *testing.T, body string, stream bool) (string, []googleSource, []string) {
	t.Helper()
	text, sources, searches := "", []googleSource(nil), []string(nil)
	results := map[string]bool{}
	var found []struct{ Type, URL, Title string }
	for _, block := range readGoogleClaudeBlocks(t, body, stream) {
		switch block.Type {
		case "text":
			text += block.Text
			for _, citation := range block.Citations {
				require.Equal(t, "web_search_result_location", citation.Type)
				require.NotNil(t, citation.Index)
				require.NotNil(t, citation.CitedText)
				sources = append(sources, googleSource{block.Text, citation.URL, citation.Title})
			}
		case "server_tool_use":
			require.Equal(t, "web_search", block.Name)
			results[block.ID] = false
			searches = append(searches, block.Input["query"])
		case "web_search_tool_result":
			done, known := results[block.ToolUseID]
			require.True(t, known && !done, "one result for each call")
			results[block.ToolUseID] = true
			var list []struct{ Type, URL, Title string }
			require.NoError(t, json.Unmarshal(block.Content, &list), string(block.Content))
			found = append(found, list...)
		default:
			t.Fatalf("unexpected block %q", block.Type)
		}
	}
	for id, done := range results {
		require.True(t, done, id)
	}
	if len(searches) > 0 {
		require.Len(t, found, 2, "the pages that the searches found")
		require.Equal(t, "web_search_result", found[0].Type)
	}
	return text, sources, searches
}

// googleSearchFields are the ways of each format to ask for a web search.
var googleSearchFields = map[string][]string{
	"/v1/chat/completions": {`,"web_search_options":{}`, `,"tools":[{"type":"web_search"}]`, `,"tools":[{"type":"google_search"}],"tool_choice":"required"`},
	"/v1/responses":        {`,"tools":[{"type":"web_search"}]`, `,"tools":[{"type":"web_search_preview"}],"tool_choice":{"type":"web_search_preview"}`},
	"/v1/messages":         {`,"tools":[{"type":"web_search_20250305","name":"web_search"}]`},
}

// TestGoogleSearchInEveryFormat proves that a web search of each API format runs as Google
// Search on both Google APIs, that the client gets the text, the searches and the sources at
// the cited characters in its own format, and that the tokens, those of the tool included,
// and the queries are charged.
func TestGoogleSearchInEveryFormat(t *testing.T) {
	second := strings.Index(googleAnswerText, googleSecondCited)
	buffered := googleAnswerBody(fmt.Sprintf(`{"text":%q}`, googleAnswerText), ","+googleGrounding(), ","+googleUsage)
	signed := googleAnswerBody(fmt.Sprintf(`{"text":%q},{"text":%q,"thoughtSignature":"c2ln"}`, googleAnswerText[:second], googleAnswerText[second:]), ","+googleGrounding(), ","+googleUsage)
	for path, requests := range googleSearchFields {
		for i, fields := range requests {
			for _, vertex := range []bool{false, true} {
				for name, tc := range map[string]googleToolCase{
					"buffered": {answer: buffered},
					"signed":   {answer: signed},
					"streamed": {stream: true, events: googleGroundedEvents()},
				} {
					t.Run(fmt.Sprintf("%s/%d/vertex=%t/%s", path, i, vertex, name), func(t *testing.T) {
						tc.path, tc.fields, tc.vertex = path, fields, vertex
						var summary *model.ToolUsageSummary
						tc.context = func(c *gin.Context) {
							raw, _ := c.Get(ctxkey.ToolInvocationSummary)
							summary, _ = raw.(*model.ToolUsageSummary)
						}
						run := runGoogleTool(t, tc)
						require.Nil(t, run.Err, "%+v", run.Err)
						require.Equal(t, []any{map[string]any{"googleSearch": map[string]any{}}}, sentGoogleTools(t, run))
						text, sources, searches := googleReplies[path](t, run.Reply, tc.stream)
						require.Equal(t, googleAnswerText, text)
						require.Equal(t, googleSources, sources, run.Reply)
						require.Equal(t, []string{"météo paris", "tokyo weather"}, searches)
						// The two reported queries and the one that Google may leave out.
						require.EqualValues(t, googleTokens+3*googleQuery, run.Charge)
						require.Equal(t, 50, run.Log.PromptTokens)
						require.Equal(t, 15, run.Log.CompletionTokens)
						require.Empty(t, chatToolEstimates(t, run))
						require.NotNil(t, summary)
						require.Equal(t, map[string]int{"web_search": 3}, summary.Counts)
						require.Equal(t, map[string]int64{"web_search": 3 * googleQuery}, summary.CostByTool)
					})
				}
			}
		}
	}
}

// TestGoogleToolCharges proves the fee of each kind of tool: by query since Gemini 3, by
// grounded prompt for Gemini 2, none for code and pages, one use of each tool when the answer
// has no receipt, and nothing for a tool that did not run.
func TestGoogleToolCharges(t *testing.T) {
	text := `{"text":"done"}`
	unhinted := `"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":10,"thoughtsTokenCount":5,"totalTokenCount":35}`
	search, maps := `,"groundingMetadata":{"webSearchQueries":["a","b"]}`, `,"groundingMetadata":{"groundingChunks":[{"maps":{"uri":"https://maps.google.com/?cid=1","title":"Cafe"}}]}`
	for name, tc := range map[string]struct {
		googleToolCase
		tools    []string
		charge   int64
		estimate bool
	}{
		"not_used":      {googleToolCase: googleToolCase{fields: `,"web_search_options":{}`, answer: googleAnswerBody(text, "", ","+unhinted)}, tools: []string{"googleSearch"}, charge: 35},
		"gemini_2":      {googleToolCase: googleToolCase{fields: `,"web_search_options":{}`, model: "gemini-2.5-flash", answer: googleAnswerBody(text, search, ","+googleUsage)}, tools: []string{"googleSearch"}, charge: googleTokens + googlePrompt},
		"maps":          {googleToolCase: googleToolCase{fields: `,"tools":[{"type":"google_maps"}]`, answer: googleAnswerBody(text, maps, ","+googleUsage)}, tools: []string{"googleMaps"}, charge: googleTokens + 4*googleQuery},
		"gemini_2_maps": {googleToolCase: googleToolCase{fields: `,"tools":[{"type":"google_maps"}]`, model: "gemini-2.5-flash", vertex: true, answer: googleAnswerBody(text, maps, ","+googleUsage)}, tools: []string{"googleMaps"}, charge: googleTokens + 12500},
		"enterprise":    {googleToolCase: googleToolCase{fields: `,"tools":[{"type":"enterprise_web_search"}]`, vertex: true, answer: googleAnswerBody(text, search, ","+googleUsage)}, tools: []string{"enterpriseWebSearch"}, charge: googleTokens + 3*googleQuery},
		"url_context":   {googleToolCase: googleToolCase{fields: `,"tools":[{"type":"url_context"}]`, answer: googleAnswerBody(text, `,"urlContextMetadata":{"urlMetadata":[{"retrievedUrl":"https://example.com"}]}`, ","+googleUsage)}, tools: []string{"urlContext"}, charge: googleTokens},
		"several":       {googleToolCase: googleToolCase{fields: `,"tools":[{"type":"web_search"},{"type":"url_context"},{"type":"code_execution"}]`, answer: googleAnswerBody(text, search, ","+googleUsage)}, tools: []string{"googleSearch", "urlContext", "codeExecution"}, charge: googleTokens + 3*googleQuery},
		"hinted":        {googleToolCase: googleToolCase{fields: `,"web_search_options":{}`, answer: googleAnswerBody(text, "", ","+googleUsage)}, tools: []string{"googleSearch"}, charge: googleTokens + googleQuery, estimate: true},
		"own_price":     {googleToolCase: googleToolCase{fields: `,"web_search_options":{}`, answer: googleAnswerBody(text, search, ","+googleUsage), policy: &model.ChannelToolingConfig{Pricing: map[string]model.ToolPricingLocal{"web_search": {QuotaPerCall: 11}}}}, tools: []string{"googleSearch"}, charge: googleTokens + 33},
		"switched_off":  {googleToolCase: googleToolCase{fields: `,"tools":[{"type":"web_search"}],"tool_choice":"none"`, answer: googleAnswerBody(text, "", ","+googleUsage)}, charge: googleTokens},
	} {
		t.Run(name, func(t *testing.T) {
			tc.path = "/v1/chat/completions"
			run := runGoogleTool(t, tc.googleToolCase)
			require.Nil(t, run.Err, "%+v", run.Err)
			var names []string
			for _, tool := range sentGoogleTools(t, run) {
				for kind := range tool.(map[string]any) {
					names = append(names, kind)
				}
			}
			require.Equal(t, tc.tools, names)
			require.Equal(t, tc.charge, run.Charge)
			require.Equal(t, tc.estimate, len(chatToolEstimates(t, run)) > 0)
		})
	}
}

// TestGoogleToolRefusals proves that a request that Google cannot serve as asked gets a free
// HTTP 400 that names the tool.
func TestGoogleToolRefusals(t *testing.T) {
	function := `{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{}}}}`
	for name, tc := range map[string]struct {
		googleToolCase
		says string
	}{
		"model_without_search": {googleToolCase{fields: `,"tools":[{"type":"web_search"}]`, model: "gemini-helium"}, "web_search"},
		"image_model":          {googleToolCase{fields: `,"tools":[{"type":"web_search"}]`, model: "gemini-3-pro-image"}, "web_search"},
		"gemma":                {googleToolCase{fields: `,"tools":[{"type":"web_search"}]`, model: "gemma-3-27b-it"}, "web_search"},
		"with_function":        {googleToolCase{fields: `,"tools":[{"type":"web_search"},` + function + `]`}, "cannot be combined with functions"},
		"with_function_vertex": {googleToolCase{fields: `,"web_search_options":{},"tools":[` + function + `]`, vertex: true}, "web_search_options"},
		"code_and_search":      {googleToolCase{fields: `,"tools":[{"type":"web_search"},{"type":"code_execution"}]`, vertex: true}, "code_execution"},
		"enterprise":           {googleToolCase{fields: `,"tools":[{"type":"enterprise_web_search"}]`}, "enterprise_web_search"},
		"allowed_domains":      {googleToolCase{fields: `,"tools":[{"type":"web_search","filters":{"allowed_domains":["example.com"]}}]`}, "allowed_domains"},
		"blocked_domains":      {googleToolCase{fields: `,"tools":[{"type":"web_search","filters":{"blocked_domains":["example.com"]}}]`}, "blocked_domains"},
		"not_on_whitelist":     {googleToolCase{fields: `,"tools":[{"type":"web_search"}]`, policy: &model.ChannelToolingConfig{Whitelist: []string{"code_execution"}}}, "web_search"},
		"responses_functions":  {googleToolCase{path: "/v1/responses", fields: `,"tools":[{"type":"code_interpreter","container":{"type":"auto"}},{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}]`}, "code_interpreter"},
		"claude_functions":     {googleToolCase{path: "/v1/messages", fields: `,"tools":[{"type":"web_fetch_20250910","name":"web_fetch"},{"name":"f","input_schema":{"type":"object"}}]`}, "web_fetch"},
		"claude_domains":       {googleToolCase{path: "/v1/messages", fields: `,"tools":[{"type":"web_search_20250305","name":"web_search","allowed_domains":["example.com"]}]`}, "allowed_domains"},
		"claude_container":     {googleToolCase{path: "/v1/messages", fields: `,"container":"c1","tools":[{"type":"code_execution_20250825","name":"code_execution"}]`}, "container"},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", name, stream), func(t *testing.T) {
				if tc.path == "" {
					tc.path = "/v1/chat/completions"
				}
				tc.stream = stream
				run := runGoogleTool(t, tc.googleToolCase)
				require.NotNil(t, run.Err, run.Sent)
				require.Equal(t, http.StatusBadRequest, run.Err.StatusCode, run.Err.Message)
				require.Contains(t, run.Err.Message, tc.says)
				require.Zero(t, run.Calls)
				require.Zero(t, run.Charge)
			})
		}
	}
}

// TestGoogleSearchBesideFunctionsOfCodex proves that a Responses request with functions keeps
// working when it also declares a web search, which Google cannot run beside them, and that
// one that demands the search is refused.
func TestGoogleSearchBesideFunctionsOfCodex(t *testing.T) {
	const tools = `,"tools":[{"type":"web_search"},{"type":"function","name":"f","parameters":{"type":"object","properties":{}}}]`
	answer := googleAnswerBody(`{"text":"done"}`, "", ","+googleUsage)
	for _, vertex := range []bool{false, true} {
		run := runGoogleTool(t, googleToolCase{path: "/v1/responses", fields: tools, vertex: vertex, answer: answer})
		require.Nil(t, run.Err, "%+v", run.Err)
		require.Contains(t, run.Sent, "function_declarations")
		require.NotContains(t, run.Sent, "googleSearch")
		require.EqualValues(t, googleTokens, run.Charge)

		run = runGoogleTool(t, googleToolCase{path: "/v1/responses", fields: tools + `,"tool_choice":{"type":"web_search"}`, vertex: vertex, answer: answer})
		require.NotNil(t, run.Err, run.Sent)
		require.Equal(t, http.StatusBadRequest, run.Err.StatusCode, run.Err.Message)
		require.Contains(t, run.Err.Message, "cannot be combined with functions")
		require.Zero(t, run.Charge)
	}
}

// TestGoogleCodeExecution proves that Google runs code for each format and that it costs its
// tokens only. Chat and Claude clients get the code with its output, Responses clients the
// text of the answer.
func TestGoogleCodeExecution(t *testing.T) {
	const code, output = "print(6*7)", "42\n"
	parts := fmt.Sprintf(`{"text":"I compute. "},{"executableCode":{"language":"PYTHON","code":%q},"thoughtSignature":"c2ln"},{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":%q}},{"text":"It is 42."}`, code, output)
	event := func(part, end string) string {
		return fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[%s]},"index":0%s`, part, end)
	}
	events := []string{event(`{"text":"I compute. "}`, `}]}`),
		event(fmt.Sprintf(`{"executableCode":{"language":"PYTHON","code":%q}}`, code), `}]}`),
		event(fmt.Sprintf(`{"codeExecutionResult":{"outcome":"OUTCOME_OK","output":%q}}`, output), `}]}`),
		event(`{"text":"It is 42."}`, `,"finishReason":"STOP"}],`+googleUsage+`}`)}
	for path, fields := range map[string]string{
		"/v1/chat/completions": `,"tools":[{"type":"code_interpreter"}]`,
		"/v1/responses":        `,"tools":[{"type":"code_interpreter","container":{"type":"auto"}}]`,
		"/v1/messages":         `,"tools":[{"type":"code_execution_20250825","name":"code_execution"}]`,
	} {
		for _, vertex := range []bool{false, true} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/vertex=%t/stream=%t", path, vertex, stream), func(t *testing.T) {
					run := runGoogleTool(t, googleToolCase{path: path, fields: fields, vertex: vertex, stream: stream,
						answer: googleAnswerBody(parts, "", ","+googleUsage), events: events})
					require.Nil(t, run.Err, "%+v", run.Err)
					require.Equal(t, []any{map[string]any{"codeExecution": map[string]any{}}}, sentGoogleTools(t, run))
					require.EqualValues(t, googleTokens, run.Charge)
					switch path {
					case "/v1/chat/completions":
						text, _, _ := readGoogleChat(t, run.Reply, stream)
						require.Equal(t, "I compute. It is 42.", text)
						require.Contains(t, run.Reply, `"code_execution_calls":[{`)
						require.Contains(t, run.Reply, `"code":"print(6*7)","output":"42\n","status":"completed"`)
					case "/v1/responses":
						text, _, _ := readGoogleResponse(t, run.Reply, stream)
						require.Equal(t, "I compute. It is 42.", text)
						// The gateway refuses a code_interpreter_call that comes back as history.
						require.NotContains(t, run.Reply, "code_interpreter_call")
					default:
						var kinds []string
						blocks := readGoogleClaudeBlocks(t, run.Reply, stream)
						for _, block := range blocks {
							kinds = append(kinds, block.Type)
						}
						require.Equal(t, []string{"text", "server_tool_use", "code_execution_tool_result", "text"}, kinds)
						require.Equal(t, code, blocks[1].Input["code"])
						require.Equal(t, blocks[1].ID, blocks[2].ToolUseID)
						require.JSONEq(t, `{"type":"code_execution_result","stdout":"42\n","stderr":"","return_code":0,"content":[]}`, string(blocks[2].Content))
					}
				})
			}
		}
	}
}
