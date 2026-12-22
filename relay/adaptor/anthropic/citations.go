package anthropic

import (
	"encoding/json"
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// Claude attaches the sources of a statement to the text block that makes it. OpenAI
// clients expect them as annotations of the message, each with the characters it covers.
// Anthropic requires that the sources of a web search are shown to the end user.

// claudeWebCitation is the source of a statement that came from a web search.
const claudeWebCitation = "web_search_result_location"

// streamTextBlock is the part of the converted message that one streamed text block
// covers, in characters, and the web sources it cites.
type streamTextBlock struct {
	placed     bool
	start, end int
	citations  []model.UrlCitation
}

// claudeURLCitation reads one Claude citation. Citations of documents have no URL, and
// OpenAI has no annotation for them. Parameters: raw is the citation. Returns: its
// source without a span, and whether it has one.
func claudeURLCitation(raw json.RawMessage) (model.UrlCitation, bool) {
	var citation struct {
		Type  string `json:"type"`
		URL   string `json:"url"`
		Title string `json:"title"`
	}
	if json.Unmarshal(raw, &citation) != nil || citation.Type != claudeWebCitation || citation.URL == "" {
		return model.UrlCitation{}, false
	}
	return model.UrlCitation{Url: citation.URL, Title: citation.Title}, true
}

// claudeCitationList reads the citations of a complete text block. Parameters: raw is
// the block's citations member, which may be absent or null. Returns: the web sources.
func claudeCitationList(raw json.RawMessage) []model.UrlCitation {
	var elements []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &elements) != nil {
		return nil
	}
	var citations []model.UrlCitation
	for _, element := range elements {
		if citation, ok := claudeURLCitation(element); ok {
			citations = append(citations, citation)
		}
	}
	return citations
}

// citedSpan returns the annotations of the characters [start, end) of a message. Claude
// cites every passage of a page on its own, so a repeated source is listed once.
// Parameters: start and end are the span and citations its sources. Returns: the
// annotations in order.
func citedSpan(start, end int, citations []model.UrlCitation) model.Annotations {
	var annotations model.Annotations
	for _, citation := range citations {
		annotation := model.NewURLCitation(start, end, citation.Url, citation.Title)
		if !slices.Contains(annotations, annotation) {
			annotations = append(annotations, annotation)
		}
	}
	return annotations
}

// writeCitations emits the web sources of a finished text block in one chunk, after the
// text they cover. Parameters: c is the request context and block the finished block.
// Returns: a delivery error from the Chat-to-Responses bridge.
func (s *httpStreamState) writeCitations(c *gin.Context, block *httpContentBlock) error {
	if len(block.text.citations) == 0 {
		return nil
	}
	if !block.text.placed {
		block.text.start, block.text.end = s.textLength, s.textLength
	}
	chunk := &openai.ChatCompletionsStreamResponse{Choices: []openai.ChatCompletionsStreamResponseChoice{{}}}
	chunk.Choices[0].Delta.Annotations = citedSpan(block.text.start, block.text.end, block.text.citations)
	return s.writeChat(c, chunk)
}
