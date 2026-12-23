package gemini

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// claudeGeminiAnswer collects a Gemini answer as Claude content.
type claudeGeminiAnswer struct {
	google googleAnswer
	// blocks has one block for every text, image, function call and step of a code run, in
	// order; images are the positions of the images.
	blocks []model.ClaudeContent
	images []int
	// signed tells that a part carries provider metadata, which belongs to exactly that part.
	signed bool
	// text and arguments are what the answer shows, for a local token count.
	text, arguments strings.Builder
}

// add appends a whole candidate or the next piece of a streamed one. Parameters: c is the
// request context, candidate the candidate and images selects the generated images, which
// other than image models do not have.
func (a *claudeGeminiAnswer) add(c *gin.Context, candidate *ChatCandidate, images bool) {
	a.google.observe(candidate)
	for _, part := range candidate.Content.Parts {
		if part.ExecutableCode != nil || part.CodeExecutionResult != nil {
			a.blocks = a.google.appendClaudeCode(a.blocks, part)
			continue
		}
		extra := geminiPartExtraContent(part, 0, false)
		a.signed = a.signed || extra != nil
		a.text.WriteString(part.Text)
		call := part.FunctionCall
		if part.Text != "" || (extra != nil && call == nil && part.InlineData == nil && part.FileData == nil) {
			a.blocks = append(a.blocks, model.ClaudeContent{Type: "text", Text: part.Text, ExtraContent: extra})
		}
		if call != nil {
			a.addCall(c, call, extra)
		} else if urls := geminiPartImages(part); images && len(urls) > 0 {
			a.images = append(a.images, len(a.blocks))
			a.blocks = append(a.blocks, model.ClaudeContent{Type: "text", Text: urls[0]})
		}
	}
}

// addCall appends a function call, whose input is always an object. Parameters: c is the
// request context, call the call and extra the metadata of its part.
func (a *claudeGeminiAnswer) addCall(c *gin.Context, call *FunctionCall, extra *model.ToolExtraContent) {
	if call.Arguments != nil {
		if arguments, err := json.Marshal(call.Arguments); err == nil {
			a.arguments.Write(arguments)
		}
	}
	// The Developer API needs its own ID back; Vertex and older answers have none.
	id := call.ID
	if id == "" || geminiVertexPartPositions(c) {
		id = "toolu_" + random.GetRandomString(29)
	}
	a.blocks = append(a.blocks, model.ClaudeContent{
		Type: "tool_use", ID: id, Name: call.FunctionName, ExtraContent: extra,
		Input: openai_compatible.ClaudeToolInput(c, call.FunctionName, call.Arguments),
	})
}

// grouped returns the blocks of a stream without metadata: the pieces of text joined up to
// the next image, followed by the function calls. It takes no parameters. Returns: the
// blocks and the positions of the images among them.
func (a *claudeGeminiAnswer) grouped() (blocks []model.ClaudeContent, images []int) {
	var calls []model.ClaudeContent
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			blocks = append(blocks, model.ClaudeContent{Type: "text", Text: text.String()})
			text.Reset()
		}
	}
	for i, block := range a.blocks {
		switch {
		case block.Type == "tool_use":
			calls = append(calls, block)
		case slices.Contains(a.images, i):
			flush()
			images = append(images, len(blocks))
			blocks = append(blocks, block)
		case block.Type == "text":
			text.WriteString(block.Text)
		}
	}
	flush()
	return append(blocks, calls...), images
}

// usage settles what the answer consumed and returns it for the client. Parameters: c keeps
// the settled receipt, meta names the model and the prompt's local count, receipt is the
// provider's receipt, which may be nil, and useTotal takes the output from its total, which
// also covers tokens that no other field states. What the receipt lacks is counted locally.
func (a *claudeGeminiAnswer) usage(c *gin.Context, meta *meta.Meta, receipt *UsageMetadata, useTotal bool) model.ClaudeUsage {
	var usage model.Usage
	if receipt != nil {
		usage.PromptTokens = receipt.promptTokens()
		usage.CompletionTokens = receipt.CandidatesTokenCount + receipt.ThoughtsTokenCount
		if receipt.PromptTokenCount > 0 { // else the prompt was not measured
			if useTotal && receipt.TotalTokenCount > 0 {
				usage.CompletionTokens = receipt.TotalTokenCount - usage.PromptTokens
			}
			if receipt.CachedContentTokenCount > 0 {
				usage.PromptTokensDetails = &model.UsagePromptTokensDetails{CachedTokens: receipt.CachedContentTokenCount}
			}
		}
	}
	if usage.PromptTokens == 0 {
		usage.PromptTokens = max(meta.PromptTokens, 0)
	}
	if usage.CompletionTokens == 0 {
		usage.CompletionTokens = openai.CountTokenText(a.text.String(), meta.ActualModelName)
		if a.arguments.Len() > 0 {
			usage.CompletionTokens += openai.CountTokenText(a.arguments.String(), meta.ActualModelName)
		}
		usage.BillingEstimateReason = "gemini_response_missing_usage_receipt"
		usage.OutputEstimate = model.OutputWithoutReasoning
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return openai_compatible.PresentConvertedClaudeUsage(c, &usage, meta.ActualModelName)
}
