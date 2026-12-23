package controller

import (
	"cmp"
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// streamWebSearchState tracks one provider-executed web search rendered as a
// Responses web_search_call item.
type streamWebSearchState struct {
	upstreamID string
	id         string
	index      int
	query      string
	status     string
}

// item renders the search as a web_search_call item.
func (s *streamWebSearchState) item() openai.OutputItem {
	return responseWebSearchCallItem(s.id, s.status, s.query)
}

// handleWebSearchCalls renders the web searches carried by one Chat delta of choice: the
// first sighting emits output_item.added plus the in_progress and searching events, and a
// terminal status emits completed (on success) and output_item.done.
func (h *chatToResponseStreamBridge) handleWebSearchCalls(c *gin.Context, choice *responseChoiceState, calls []model.WebSearchCall) {
	for _, call := range calls {
		if h.writeErr != nil {
			return
		}
		search := h.webSearch(c, choice, call)
		search.query = cmp.Or(call.Query, search.query)
		if call.Status == model.WebSearchCallCompleted || call.Status == model.WebSearchCallFailed {
			h.finishWebSearch(c, search, call.Status)
		}
	}
}

// webSearch returns the state of call and announces a search seen for the first time.
func (h *chatToResponseStreamBridge) webSearch(c *gin.Context, choice *responseChoiceState, call model.WebSearchCall) *streamWebSearchState {
	if i := slices.IndexFunc(h.webSearches, func(search *streamWebSearchState) bool {
		return call.ID != "" && search.upstreamID == call.ID
	}); i >= 0 {
		return h.webSearches[i]
	}
	h.closeItems(c, choice)
	search := &streamWebSearchState{
		upstreamID: call.ID,
		id:         responseWebSearchCallID(call.ID),
		index:      h.nextOutputIndex(),
		query:      call.Query,
		status:     model.WebSearchCallInProgress,
	}
	h.webSearches = append(h.webSearches, search)
	h.emitItem(c, "response.output_item.added", search.index, search.item())
	event := openai.ResponseAPIStreamEvent{ItemId: search.id, OutputIndex: search.index}
	h.emitEvent(c, "response.web_search_call.in_progress", event)
	h.emitEvent(c, "response.web_search_call.searching", event)
	return search
}

// finishWebSearch emits a search's terminal events once. A status other than completed is
// reported as failed.
func (h *chatToResponseStreamBridge) finishWebSearch(c *gin.Context, search *streamWebSearchState, status string) {
	if search.status != model.WebSearchCallInProgress {
		return
	}
	search.status = finalWebSearchCallStatus(status)
	if search.status == model.WebSearchCallCompleted {
		h.emitEvent(c, "response.web_search_call.completed", openai.ResponseAPIStreamEvent{ItemId: search.id, OutputIndex: search.index})
	}
	h.emitItem(c, "response.output_item.done", search.index, search.item())
}
