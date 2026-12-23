package gemini

import (
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/model"
)

// googleStreamKey stores the googleStream of the current answer on the request context.
const googleStreamKey = "gemini_google_stream"

// googleStream is the state of a streamed answer by candidate.
type googleStream map[int64]*googleStreamCandidate

// googleStreamCandidate is what a stream has shown of one candidate.
type googleStreamCandidate struct {
	answer googleAnswer
	// signatures are the signed ends of text. A Responses client gets the sources of a text
	// before its signature, which completes the text, so they wait for the end.
	signatures []Part
	// code and queries count the calls that the client has.
	code, queries int
	cited         map[model.AnnotationItem]bool
	finished      bool
}

// declaresGoogleTools reports whether the native request of c has a tool that Google runs.
// Such a request has no functions.
func declaresGoogleTools(c *gin.Context) bool {
	if c == nil {
		return false
	}
	raw, _ := c.Get(ctxkey.ConvertedRequest)
	request, _ := raw.(*ChatRequest)
	if request == nil {
		return false
	}
	for _, tool := range request.Tools {
		if tool.FunctionDeclarations == nil && tool != (ChatTools{}) {
			return true
		}
	}
	return false
}

// googleStreamSteps divides one event of an answer with Google tools into the events that
// the client gets one after the other: the text with its sources, the signatures, and the
// searches with the finish reason. Parameters: c is the request context and response the
// event. Returns: the events in order; other answers are not changed.
func googleStreamSteps(c *gin.Context, response *ChatResponse) []*ChatResponse {
	if !declaresGoogleTools(c) {
		return []*ChatResponse{response}
	}
	raw, _ := c.Get(googleStreamKey)
	stream, _ := raw.(googleStream)
	if stream == nil {
		stream = make(googleStream)
		c.Set(googleStreamKey, stream)
	}
	var steps []*ChatResponse
	for _, candidate := range response.Candidates {
		state := stream[candidate.Index]
		if state == nil {
			state = &googleStreamCandidate{cited: make(map[model.AnnotationItem]bool)}
			stream[candidate.Index] = state
		}
		for i, step := range state.steps(candidate) {
			if i == len(steps) {
				steps = append(steps, &ChatResponse{})
			}
			steps[i].Candidates = append(steps[i].Candidates, step)
		}
	}
	return steps
}

// steps divides the event of one candidate for googleStreamSteps. Parameters: event is the
// candidate. Returns: one to three candidates; the last one has the finish reason.
func (s *googleStreamCandidate) steps(event ChatCandidate) []ChatCandidate {
	s.answer.observe(&event)
	s.finished = s.finished || event.FinishReason != ""

	ready := max(s.code, s.answer.runs)
	text := ChatCandidate{Index: event.Index, code: s.answer.code[s.code:ready]}
	s.code = ready
	for _, part := range event.Content.Parts {
		if part.ExecutableCode != nil || part.CodeExecutionResult != nil {
			continue // the calls above
		}
		if part.ThoughtSignature != "" && !part.Thought && part.FunctionCall == nil {
			s.signatures = append(s.signatures, Part{ThoughtSignature: part.ThoughtSignature, TextPresent: true})
			part.ThoughtSignature = ""
			if part.Text == "" && part.InlineData == nil && part.FileData == nil {
				continue
			}
		}
		text.Content.Parts = append(text.Content.Parts, part)
	}
	steps := []ChatCandidate{text}
	if s.finished {
		for _, annotation := range s.answer.annotations() {
			if !s.cited[annotation] {
				s.cited[annotation] = true
				steps[0].annotations = append(steps[0].annotations, annotation)
			}
		}
		if len(s.signatures) > 0 {
			steps = append(steps, ChatCandidate{Index: event.Index, Content: ChatContent{Parts: s.signatures}})
			s.signatures = nil
		}
		calls := ChatCandidate{Index: event.Index, code: s.answer.code[s.code:], searches: s.answer.searches(s.queries)}
		s.code, s.queries = len(s.answer.code), len(s.answer.queries)
		if calls.usedGoogleTools() {
			steps = append(steps, calls)
		}
	}
	steps[len(steps)-1].FinishReason = event.FinishReason
	return steps
}

// usedGoogleTools reports whether the candidate carries something that Google's tools added.
// It takes no parameters.
func (c *ChatCandidate) usedGoogleTools() bool {
	return len(c.annotations) > 0 || len(c.searches) > 0 || len(c.code) > 0
}
