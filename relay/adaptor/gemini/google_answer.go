package gemini

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/relay/model"
)

// GroundingMetadata names the queries and the sources of a grounded answer.
type GroundingMetadata struct {
	Queries  []string           `json:"webSearchQueries,omitempty"`
	Chunks   []GroundingChunk   `json:"groundingChunks,omitempty"`
	Supports []GroundingSupport `json:"groundingSupports,omitempty"`
}

// GroundingChunk is one source: a web page or a place.
type GroundingChunk struct {
	Web  *GroundingSource `json:"web,omitempty"`
	Maps *GroundingSource `json:"maps,omitempty"`
}

// GroundingSource is the address and the title of a source.
type GroundingSource struct {
	URI   string `json:"uri"`
	Title string `json:"title"`
}

// GroundingSupport connects a segment of the answer with its sources.
type GroundingSupport struct {
	Segment GroundingSegment `json:"segment"`
	Chunks  []int            `json:"groundingChunkIndices"`
}

// GroundingSegment is a part of the answer. Start and End count bytes from the start of the
// content part, and End is exclusive.
type GroundingSegment struct {
	Part  int    `json:"partIndex"`
	Start int    `json:"startIndex"`
	End   int    `json:"endIndex"`
	Text  string `json:"text"`
}

// ExecutableCode is code that Google ran, and CodeExecutionResult what came out of it.
type ExecutableCode struct {
	ID       string `json:"id,omitempty"`
	Language string `json:"language"`
	Code     string `json:"code"`
}

// CodeExecutionResult is the outcome of the last ExecutableCode.
type CodeExecutionResult struct {
	ID      string `json:"id,omitempty"`
	Outcome string `json:"outcome"`
	Output  string `json:"output"`
}

// UnmarshalJSON reads the metadata and leaves out what it cannot read, because no source may
// make a paid answer unreadable. Parameters: data is the JSON value. Returns: nil always;
// the decoder of the answer has already checked the syntax.
func (g *GroundingMetadata) UnmarshalJSON(data []byte) error {
	type plain GroundingMetadata
	var read plain
	if json.Unmarshal(data, &read) != nil {
		read = plain{}
	}
	*g = GroundingMetadata(read)
	return nil
}

// googleCitation is one source of the bytes [start, end) of an answer's text.
type googleCitation struct {
	start, end int
	url, title string
}

// googleAnswer collects what Google's tools did for one candidate. Its text is the
// concatenation of all text parts, which is the text that every API format returns.
type googleAnswer struct {
	text strings.Builder
	// parts holds the offset in text at which each content part begins.
	parts     []int
	grounding []*GroundingMetadata
	queries   []string
	code      []model.CodeExecutionCall
	// runs counts the calls in code that have their result.
	runs int
}

// observe reads one candidate of a whole answer or of a stream event. Parameters: candidate
// is the candidate. Returns: none.
func (a *googleAnswer) observe(candidate *ChatCandidate) {
	for _, part := range candidate.Content.Parts {
		a.parts = append(a.parts, a.text.Len())
		a.text.WriteString(part.Text)
		if run := part.ExecutableCode; run != nil {
			a.code = append(a.code, model.CodeExecutionCall{ID: googleCallID(run.ID), Language: strings.ToLower(run.Language), Code: run.Code, Status: model.WebSearchCallFailed})
		}
		if result := part.CodeExecutionResult; result != nil && a.runs < len(a.code) {
			call := &a.code[a.runs]
			call.Output = result.Output
			if result.Outcome == "OUTCOME_OK" {
				call.Status = model.WebSearchCallCompleted
			}
			a.runs++
		}
	}
	grounding := candidate.GroundingMetadata
	if grounding == nil {
		return
	}
	a.grounding = append(a.grounding, grounding)
	for _, query := range grounding.Queries {
		if query = strings.TrimSpace(query); query != "" && !slices.Contains(a.queries, query) {
			a.queries = append(a.queries, query)
		}
	}
}

// googleCallID returns the identifier of a run. Parameters: id is Google's, which older
// models leave out. Returns: id, or a random one.
func googleCallID(id string) string {
	if id != "" {
		return id
	}
	return "google_" + random.GetRandomString(24)
}

// searches lists the queries that Google reported as finished searches. Parameters: from is
// the number of queries to leave out.
func (a *googleAnswer) searches(from int) []model.WebSearchCall {
	var calls []model.WebSearchCall
	for _, query := range a.queries[from:] {
		calls = append(calls, model.WebSearchCall{ID: googleCallID(""), Query: query, Status: model.WebSearchCallCompleted})
	}
	return calls
}

// citations returns the sources of the answer in the order of the metadata, each once per
// segment. A source that Google connected with no segment stands at the end of the text and
// covers none of it. It takes no parameters.
func (a *googleAnswer) citations() []googleCitation {
	var cited []googleCitation
	seen := make(map[googleCitation]bool)
	covered := make(map[string]bool)
	add := func(start, end int, source *GroundingSource) {
		citation := googleCitation{start: start, end: end, url: source.URI, title: source.Title}
		if !seen[citation] {
			seen[citation] = true
			covered[source.URI] = true
			cited = append(cited, citation)
		}
	}
	var chunks []GroundingChunk
	for _, grounding := range a.grounding {
		if len(grounding.Chunks) > 0 {
			chunks = grounding.Chunks // an event may repeat only the segments
		}
		for _, support := range grounding.Supports {
			start, end, found := a.locate(support.Segment)
			for _, index := range support.Chunks {
				if found && index >= 0 && index < len(chunks) && chunks[index].source() != nil {
					add(start, end, chunks[index].source())
				}
			}
		}
	}
	for _, grounding := range a.grounding {
		for _, chunk := range grounding.Chunks {
			if source := chunk.source(); source != nil && !covered[source.URI] {
				add(a.text.Len(), a.text.Len(), source)
			}
		}
	}
	return cited
}

// source returns the page or place of a chunk that has an address, else nil. It takes no
// parameters.
func (g GroundingChunk) source() *GroundingSource {
	for _, source := range []*GroundingSource{g.Web, g.Maps} {
		if source != nil && source.URI != "" {
			return source
		}
	}
	return nil
}

// locate finds a segment in the text. Google counts from the start of a content part, and in
// a stream from the start of the whole answer; the segment's own text decides. Parameters:
// segment is the segment. Returns: its byte offsets at character borders and whether it was
// found.
func (a *googleAnswer) locate(segment GroundingSegment) (start, end int, found bool) {
	text := a.text.String()
	origins := []int{0}
	if segment.Part >= 0 && segment.Part < len(a.parts) {
		origins = []int{a.parts[segment.Part], 0}
	}
	for _, origin := range origins {
		start, end = origin+segment.Start, origin+segment.End
		if segment.Start < 0 || segment.End <= segment.Start || segment.End > len(text) || end > len(text) {
			continue
		}
		if segment.Text != "" {
			if text[start:end] == segment.Text {
				return start, end, true
			}
			continue
		}
		for start > 0 && !utf8.RuneStart(text[start]) {
			start--
		}
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end++
		}
		return start, end, true
	}
	if start = strings.Index(text, segment.Text); segment.Text != "" && start >= 0 {
		return start, start + len(segment.Text), true
	}
	return 0, 0, false
}

// readGoogleAnswer puts what Google's tools did into a candidate of a whole answer.
// Parameters: candidate is changed: its code parts become calls. Returns: none.
func readGoogleAnswer(candidate *ChatCandidate) {
	var answer googleAnswer
	answer.observe(candidate)
	if len(answer.grounding) == 0 && len(answer.code) == 0 {
		return
	}
	candidate.annotations, candidate.searches, candidate.code = answer.annotations(), answer.searches(0), answer.code
}

// annotations returns the citations as Chat annotations, whose offsets count characters. It
// takes no parameters.
func (a *googleAnswer) annotations() model.Annotations {
	text := a.text.String()
	var annotations model.Annotations
	for _, citation := range a.citations() {
		start := utf8.RuneCountInString(text[:citation.start])
		annotations = append(annotations, model.NewURLCitation(start, start+utf8.RuneCountInString(text[citation.start:citation.end]), citation.url, citation.title))
	}
	return annotations
}
