package gemini

import (
	"encoding/json"
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// claudeSource is one web source in Claude's formats: a search result, or the place of a
// citation. Google returns neither the text of a page nor an identifier to cite it later.
type claudeSource struct {
	Type      string  `json:"type"`
	URL       string  `json:"url"`
	Title     string  `json:"title"`
	Encrypted *string `json:"encrypted_content,omitempty"`
	Index     *string `json:"encrypted_index,omitempty"`
	CitedText *string `json:"cited_text,omitempty"`
}

// claudeJSON encodes a value of this file, whose types always have an encoding. Parameters:
// value is the value. Returns: its JSON.
func claudeJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}

// appendClaudeCode adds the blocks of one part of a code run. Parameters: blocks is the
// answer so far and part holds the code or its result. The answer must have observed the
// part. Returns: the extended blocks.
func (a *googleAnswer) appendClaudeCode(blocks []model.ClaudeContent, part Part) []model.ClaudeContent {
	var uses, results int
	for _, block := range blocks {
		switch block.Type {
		case "server_tool_use":
			uses++
		case "code_execution_tool_result":
			results++
		}
	}
	if part.ExecutableCode != nil && uses < len(a.code) {
		return append(blocks, model.ClaudeContent{Type: "server_tool_use", ID: claudeServerToolID(a.code[uses].ID), Name: "code_execution",
			Input: claudeJSON(map[string]string{"code": a.code[uses].Code})})
	}
	if part.CodeExecutionResult != nil && results < uses {
		return append(blocks, claudeCodeResult(a.code[results]))
	}
	return blocks
}

// claudeServerToolID returns the identifier of a server tool call for a Claude client.
// Parameters: id is the identifier of the run.
func claudeServerToolID(id string) string { return "srvtoolu_" + id }

// claudeCodeResult returns the result block of a finished run. Parameters: call is the run.
func claudeCodeResult(call model.CodeExecutionCall) model.ClaudeContent {
	result := map[string]any{"type": "code_execution_result", "stdout": call.Output, "stderr": "", "return_code": 0, "content": []any{}}
	if call.Status != model.WebSearchCallCompleted {
		result["stdout"], result["stderr"], result["return_code"] = "", call.Output, 1
	}
	return model.ClaudeContent{Type: "code_execution_tool_result", ToolUseID: claudeServerToolID(call.ID), Content: claudeJSON(result)}
}

// claudeContent completes the blocks of a whole answer: the searches with their results
// before the text, and the sources of the text as citations. Parameters: blocks are the
// blocks of the answer's parts in order and streamed reports that the parts are the pieces
// of a stream. Returns: the blocks, unchanged when Google ran no tool.
func (a *googleAnswer) claudeContent(blocks []model.ClaudeContent, streamed bool) []model.ClaudeContent {
	if len(a.grounding) == 0 && len(a.code) == 0 {
		return blocks
	}
	content := a.claudeSearches()
	citations := a.citations()
	offset := 0
	for _, block := range joinClaudeText(blocks, streamed) {
		if block.Type != "text" {
			content = append(content, block)
			continue
		}
		content = append(content, citeClaudeText(block, offset, citations)...)
		offset += len(block.Text)
	}
	// A run without a result was interrupted, and every call needs a result block.
	for _, call := range a.code[a.runs:] {
		content = append(content, claudeCodeResult(call))
	}
	return content
}

// claudeSearches returns the call and the result of every query. Google does not tell which
// query found a page, so the last result lists them all. It takes no parameters.
func (a *googleAnswer) claudeSearches() []model.ClaudeContent {
	pages := []claudeSource{}
	for _, grounding := range a.grounding {
		for _, chunk := range grounding.Chunks {
			known := chunk.Web == nil || slices.ContainsFunc(pages, func(page claudeSource) bool { return page.URL == chunk.Web.URI })
			if !known && chunk.Web.URI != "" {
				pages = append(pages, claudeSource{Type: "web_search_result", URL: chunk.Web.URI, Title: chunk.Web.Title, Encrypted: new(string)})
			}
		}
	}
	var blocks []model.ClaudeContent
	calls := a.searches(0)
	for i, call := range calls {
		found := []claudeSource{}
		if i == len(calls)-1 {
			found = pages
		}
		blocks = append(blocks,
			model.ClaudeContent{Type: "server_tool_use", ID: claudeServerToolID(call.ID), Name: "web_search", Input: claudeJSON(map[string]string{"query": call.Query})},
			model.ClaudeContent{Type: "web_search_tool_result", ToolUseID: claudeServerToolID(call.ID), Content: claudeJSON(found)})
	}
	return blocks
}

// joinClaudeText joins neighbouring text blocks without metadata: a stream sends the text in
// pieces, and the last piece may have the signature of the whole text. Parameters: blocks are
// the blocks in order and streamed reports such pieces. Returns: the joined blocks.
func joinClaudeText(blocks []model.ClaudeContent, streamed bool) []model.ClaudeContent {
	var joined []model.ClaudeContent
	for _, block := range blocks {
		_, thought := model.GoogleMetadata(block.ExtraContent)
		continues := block.Type == "text" && (block.ExtraContent == nil || streamed && !thought)
		if last := len(joined) - 1; last >= 0 && continues && joined[last].Type == "text" && joined[last].ExtraContent == nil {
			joined[last].Text += block.Text
			joined[last].ExtraContent = block.ExtraContent
			continue
		}
		joined = append(joined, block)
	}
	return joined
}

// citeClaudeText divides a text block where its sources change. Parameters: block is the
// block, offset the position of its text in the answer and citations the sources of the
// answer. Returns: at least one block; provider metadata stays with the last one.
func citeClaudeText(block model.ClaudeContent, offset int, citations []googleCitation) []model.ClaudeContent {
	borders := []int{0, len(block.Text)}
	for _, citation := range citations {
		for _, border := range []int{citation.start - offset, citation.end - offset} {
			if border > 0 && border < len(block.Text) && citation.end > citation.start {
				borders = append(borders, border)
			}
		}
	}
	slices.Sort(borders)
	borders = slices.Compact(borders)
	if len(borders) < 2 {
		return []model.ClaudeContent{block} // a signature without text
	}
	var blocks []model.ClaudeContent
	for i := range len(borders) - 1 {
		start, end := borders[i], borders[i+1]
		piece := model.ClaudeContent{Type: "text", Text: block.Text[start:end]}
		var sources []claudeSource
		for _, citation := range citations {
			if citation.start-offset <= start && end <= citation.end-offset {
				sources = append(sources, claudeSource{Type: "web_search_result_location", URL: citation.url, Title: citation.title, Index: new(string), CitedText: new(string)})
			}
		}
		if len(sources) > 0 {
			piece.Citations = claudeJSON(sources)
		}
		blocks = append(blocks, piece)
	}
	blocks[len(blocks)-1].ExtraContent = block.ExtraContent
	return blocks
}

// deferGoogleToolRefusal leaves the Google tools out of a converted Claude request that Google
// cannot serve with them. The conversion comes before the choice of the gateway's own tools,
// one of which may replace them; the admission after it refuses the caller's request when none
// does. Parameters: c identifies the model and chat is changed. Returns: none.
func deferGoogleToolRefusal(c *gin.Context, chat *model.GeneralOpenAIRequest) {
	raw, _ := c.Get(ctxkey.Meta)
	target, _ := raw.(*meta.Meta)
	vertex := target != nil && target.APIType == apitype.VertexAI
	if _, err := DeclaredGoogleTools(chat, EffectiveModel(c, chat.Model), vertex); err == nil {
		return
	}
	chat.Tools = slices.DeleteFunc(slices.Clone(chat.Tools), func(tool model.Tool) bool {
		return tool.Function == nil && GoogleToolName(tool.Type) != ""
	})
}

// claudeServerHistory are the block types of finished searches and code runs, and
// claudeServerCalls the names of the server tools whose calls history does not need.
var (
	claudeServerHistory = []string{"web_search_tool_result", "code_execution_tool_result", "bash_code_execution_tool_result", "text_editor_code_execution_tool_result"}
	claudeServerCalls   = []string{"web_search", "web_fetch", "code_execution", "bash_code_execution", "text_editor_code_execution"}
)

// withoutServerToolHistory removes finished searches and code runs from replayed answers.
// Google would get a call as one of a function, which the request does not have, and a result
// only makes sense to the provider that made it; the text of the answer says what was found.
// Parameters: request is the caller's request. Returns: request itself without such blocks,
// else a copy with its own history.
func withoutServerToolHistory(request *model.ClaudeRequest) *model.ClaudeRequest {
	finished := func(raw any) bool {
		block, _ := raw.(map[string]any)
		kind, _ := block["type"].(string)
		name, _ := block["name"].(string)
		return slices.Contains(claudeServerHistory, kind) || kind == "server_tool_use" && slices.Contains(claudeServerCalls, name)
	}
	changed := *request
	changed.Messages = nil
	for i, message := range request.Messages {
		blocks, _ := message.Content.([]any)
		if message.Role != "assistant" || !slices.ContainsFunc(blocks, finished) {
			if changed.Messages != nil {
				changed.Messages = append(changed.Messages, message)
			}
			continue
		}
		if changed.Messages == nil {
			changed.Messages = append(make([]model.ClaudeMessage, 0, len(request.Messages)), request.Messages[:i]...)
		}
		if blocks = slices.DeleteFunc(slices.Clone(blocks), finished); len(blocks) > 0 {
			changed.Messages = append(changed.Messages, model.ClaudeMessage{Role: message.Role, Content: blocks})
		}
	}
	if changed.Messages == nil {
		return request
	}
	return &changed
}
