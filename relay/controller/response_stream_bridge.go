package controller

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/state"
	"github.com/Laisky/one-api/relay/streaming"
)

// chatToResponseStreamBridge rewrites a Chat Completions stream into Responses events.
type chatToResponseStreamBridge struct {
	meta     *metalib.Meta
	original *openai.ResponseAPIRequest

	responseID string
	createdAt  int64
	model      string
	usage      *openai.ResponseAPIUsage

	// toolsEcho is the request's tools in the Response object's spec shape,
	// encoded once for response.created and the terminal response.
	toolsEcho json.RawMessage
	// toolCatalog restores namespaced, custom and tool_search identities that
	// fallback flattened into Chat function tools. Nil renders plain calls.
	toolCatalog *openai.ResponseFallbackToolCatalog
	// includeEncrypted reports whether the client asked for
	// reasoning.encrypted_content; gateway Claude envelopes are always persisted
	// with committed state but reach the client only when it opted in.
	includeEncrypted bool
	// pendingCommit is set when the terminal event stores the response under responseID.
	pendingCommit *pendingStateCommit

	// choices, tools and webSearches are in order of arrival; the first choice is the
	// primary one, whose items stream one after another.
	choices     []*responseChoiceState
	tools       []*streamToolCallState
	webSearches []*streamWebSearchState
	// completed are the items that got their output_item.done event.
	completed []indexedOutputItem

	// sequenceNumber and outputIndexCounter number the next event and the next item.
	sequenceNumber     int
	outputIndexCounter int
	writeErr           error
	deliveredImages    int

	streamStarted             bool
	streamDone                bool
	requiredActionInitialized bool
	// interrupted records that the provider stream broke off before its own end.
	interrupted bool
}

// indexedOutputItem is an output item and its output_index.
type indexedOutputItem struct {
	index int
	item  openai.OutputItem
}

// newChatToResponseStreamBridge builds the handler that rewrites an upstream
// Chat Completions stream into Responses API SSE events for a fallback request.
// Parameters: c is the request context, meta the mapped request metadata and
// request the hydrated Responses request (its tools drive call rendering).
// Returns: the stream rewrite handler; when gateway state is active it carries
// a pre-minted gateway response ID and the pending state commit.
func newChatToResponseStreamBridge(c *gin.Context, meta *metalib.Meta, request *openai.ResponseAPIRequest) openai_compatible.StreamRewriteHandler {
	handler := &chatToResponseStreamBridge{
		meta:             meta,
		original:         request,
		responseID:       generateResponseAPIID(c),
		createdAt:        time.Now().Unix(),
		model:            cmp.Or(meta.ActualModelName, request.Model),
		toolCatalog:      responseFallbackCatalogForRender(c, request),
		toolsEcho:        responseToolsEcho(gmw.GetLogger(c), request.Tools),
		includeEncrypted: responseIncludesReasoningEncryptedContent(request),
	}
	// The ID of a stored response is minted now, so that every event carries it.
	if commit := pendingCommitFromContext(c); commit != nil && commit.storeMode && state.Enabled() && state.Store() != nil {
		if gwID, err := state.NewResponseID(); err == nil {
			handler.responseID = gwID
			handler.pendingCommit = commit
		}
	}
	return handler
}

// HandleChunk converts chat stream content and tool deltas into Responses events.
func (h *chatToResponseStreamBridge) HandleChunk(c *gin.Context, chunk *openai_compatible.ChatCompletionsStreamResponse) (bool, bool) {
	h.deliveredImages = 0
	if h.streamDone {
		return true, true
	}
	if tracker := streaming.FromContext(c); tracker != nil && !streaming.HasProtocolObservation(c) {
		if err := openai_compatible.ObserveStreamChunk(c, chunk); err != nil {
			h.FinalizeUsage(tracker.UsageSnapshot())
			streaming.StopUpstream(c)
			return h.HandleError(c, openai.ErrorWrapper(err, "streaming_billing_failed", http.StatusForbidden))
		}
	}
	h.model = cmp.Or(chunk.Model, h.model)
	h.createdAt = cmp.Or(chunk.Created, h.createdAt)
	h.start(c)

	for _, choice := range chunk.Choices {
		state := h.choice(c, choice.Index)
		// A delta may carry a whole message. Its items are announced in the order of
		// buildResponseOutput: the reasoning before the text, searches, the text, calls.
		thinking := h.handleLeadingItems(c, state, choice.Delta)
		h.appendContent(c, state, choice.Delta)
		h.appendAnnotations(c, state, choice.Delta.Annotations)
		h.appendRefusal(c, state, string(choice.Delta.Refusal))
		h.handleThinkingAndCalls(c, state, thinking, choice.Delta.ToolCalls)
		if choice.FinishReason != nil {
			state.finishReason = *choice.FinishReason
		}
		if h.writeErr != nil {
			return true, true
		}
	}
	h.FinalizeUsage(chunk.Usage)
	return true, false
}

// HandleUpstreamDone accepts the upstream's [DONE] marker; HandleDone emits the
// terminal events later. It returns handled=true and stop=false.
func (h *chatToResponseStreamBridge) HandleUpstreamDone(_ *gin.Context) (bool, bool) {
	return true, false
}

// MarkInterrupted records that the provider stream broke off before its own end, so
// HandleDone ends the response as failed and never as completed. Handlers that render
// their own chunks report it through openai_compatible.MarkStreamInterrupted.
func (h *chatToResponseStreamBridge) MarkInterrupted() {
	h.interrupted = true
}

// FinalizeUsage stores the settled upstream usage for the terminal response
// event. A nil usage leaves the previous value unchanged.
func (h *chatToResponseStreamBridge) FinalizeUsage(usage *model.Usage) {
	if usage != nil {
		h.usage = (&openai.ResponseAPIUsage{}).FromModelUsage(usage)
	}
}

// HandleDone completes the stream, or fails it after MarkInterrupted: it completes
// every open item, commits gateway state when pending, and emits the terminal response
// event. Parameters: c is the request context.
// Returns: whether the done marker was handled and whether streaming must stop.
func (h *chatToResponseStreamBridge) HandleDone(c *gin.Context) (bool, bool) {
	if h.streamDone {
		return true, true
	}
	if h.interrupted {
		return h.HandleError(c, openai.ErrorWrapper(errors.New("upstream stream ended without a completion signal"),
			"upstream_stream_incomplete", http.StatusBadGateway))
	}
	h.streamDone = true
	h.start(c)
	if h.outputIndexCounter == 0 {
		// A response without any output still carries one empty assistant message.
		if len(h.choices) == 0 {
			h.choice(c, 0)
		}
		h.openMessage(c, h.choices[0], outputTextType)
	}

	// The calls complete before the message does: some agent clients dispatch the calls
	// on the first output_item.done, so the arguments.done events must precede it.
	h.finishPart(c, h.choices[0])
	for _, search := range h.webSearches {
		h.finishWebSearch(c, search, model.WebSearchCallFailed)
		h.completed = append(h.completed, indexedOutputItem{search.index, search.item()})
	}
	for _, call := range h.tools {
		item := h.toolItem(call, "completed", true)
		h.emitToolArgumentsDone(c, call, item)
		h.completeItem(c, call.index, item)
	}
	for _, choice := range h.choices {
		h.closeMessage(c, choice)
		h.closeReasoning(c, choice)
	}
	requiredAction := h.emitRequiredAction(c, true)
	if h.writeErr != nil {
		return true, true
	}

	status, incomplete := h.finalStatus()
	response := h.response(status, h.sortedOutput())
	response.RequiredAction = requiredAction
	response.IncompleteDetails = incomplete
	// Clients such as Codex and the OpenAI SDKs act on the type of the terminal event,
	// not only on response.status.
	terminalEvent := "response.completed"
	if status == "incomplete" {
		terminalEvent = "response.incomplete"
	}
	h.emitTerminal(c, terminalEvent, response)
	h.emitDone(c)
	return true, true
}

// HandleError preserves partial output as failed, never authorizing complete tool
// calls or publishing response.completed after quota or transport exhaustion.
func (h *chatToResponseStreamBridge) HandleError(c *gin.Context, failure *model.ErrorWithStatusCode) (bool, bool) {
	if h.streamDone {
		return true, true
	}
	h.streamDone = true
	h.start(c)
	for _, choice := range h.choices {
		contents := choice.message.contents()
		if len(contents) > 0 && (contents[0].Text != "" || contents[0].Refusal != "") {
			h.completed = append(h.completed, indexedOutputItem{choice.message.index, choice.message.item("incomplete")})
		}
		if choice.reasoning.Len() > 0 {
			h.completed = append(h.completed, indexedOutputItem{choice.reasoningIndex, choice.reasoningItem("incomplete")})
		}
	}
	for _, call := range h.tools {
		h.completed = append(h.completed, indexedOutputItem{call.index, h.toolItem(call, "incomplete", true)})
	}
	response := h.response("failed", h.sortedOutput())
	response.Error = &failure.Error
	h.emitTerminal(c, "response.failed", response)
	return true, true
}

// start emits response.created before the first event of the stream.
func (h *chatToResponseStreamBridge) start(c *gin.Context) {
	if h.streamStarted {
		return
	}
	h.streamStarted = true
	h.emitEvent(c, "response.created", openai.ResponseAPIStreamEvent{
		Response: h.response("in_progress", []openai.OutputItem{}),
	})
}

// response builds the Response object of the stream with status and output, without its usage.
func (h *chatToResponseStreamBridge) response(status string, output []openai.OutputItem) *openai.ResponseAPIResponse {
	response := responseForRequest(h.original, h.toolsEcho)
	response.Id = h.responseID
	response.CreatedAt = h.createdAt
	response.Status = status
	response.Model = cmp.Or(userVisibleModelName(h.meta, ""), h.model)
	response.Output = output
	return response
}

// sortedOutput returns the completed items in the order of their output_index.
func (h *chatToResponseStreamBridge) sortedOutput() []openai.OutputItem {
	slices.SortFunc(h.completed, func(a, b indexedOutputItem) int { return cmp.Compare(a.index, b.index) })
	output := make([]openai.OutputItem, 0, len(h.completed))
	for _, completed := range h.completed {
		output = append(output, completed.item)
	}
	return output
}

// emitTerminal stores the finished response if a commit is pending and emits its
// terminal event. The stored items keep the reasoning envelopes, which the client gets
// only on request.
func (h *chatToResponseStreamBridge) emitTerminal(c *gin.Context, eventType string, response *openai.ResponseAPIResponse) {
	response.Usage = h.usage
	if h.pendingCommit != nil && h.pendingCommit.storeStreamed(c, response) {
		response.Store = new(true)
		response.Conversation = h.pendingCommit.conversation()
	}
	response.Output = clientVisibleResponseOutput(response.Output, h.includeEncrypted)
	h.emitEvent(c, eventType, openai.ResponseAPIStreamEvent{Response: response})
}

// finalStatus derives the terminal status from the choices' finish reasons:
// cancelled, incomplete for a length or content_filter finish, or completed.
// It returns the status and the incomplete details when applicable.
func (h *chatToResponseStreamBridge) finalStatus() (string, *openai.IncompleteDetails) {
	var incomplete *openai.IncompleteDetails
	for _, choice := range h.choices {
		reason := strings.ToLower(strings.TrimSpace(choice.finishReason))
		if reason == "cancelled" {
			return "cancelled", nil
		}
		if detail := incompleteReasons[reason]; detail != "" && incomplete == nil {
			incomplete = &openai.IncompleteDetails{Reason: detail}
		}
	}
	if incomplete != nil {
		return "incomplete", incomplete
	}
	return "completed", nil
}
