package openai

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// responseStreamToolCall is one function or custom tool call of a streamed
// Responses answer.
type responseStreamToolCall struct {
	itemID, callID, name string
	custom               bool
	// initial is the text the item had when it was added, until another event shows
	// whether the deltas continue or repeat it.
	initial string
	// received is the text known so far, sent how much of it the client has.
	received strings.Builder
	sent     int
	// started reports that the client has the call's first chunk, at position index.
	started bool
	index   int
	// finished and cut report a complete and a cut-off call.
	finished, cut bool
	extra         *model.ToolExtraContent
}

// append adds a delta. Parameters: delta is the new text.
func (s *responseStreamToolCall) append(delta string) {
	if s.finished {
		return // a provider retry repeats a call the client already has
	}
	if s.initial != "" {
		// Complete JSON cannot be continued: it is a placeholder such as {} or a
		// copy of the text that now follows.
		if s.custom || !json.Valid([]byte(s.initial)) {
			s.received.WriteString(s.initial)
		}
		s.initial = ""
	}
	s.received.WriteString(delta)
}

// complete records the full text of the call. Text that contradicts what the client
// already has cannot be taken back and is ignored. Parameters: full is the text.
func (s *responseStreamToolCall) complete(full string) {
	if full == "" {
		full = s.initial
	}
	s.initial = ""
	if known := s.received.String(); strings.HasPrefix(full, known) {
		s.received.WriteString(full[len(known):])
	}
	s.finished = true
}

// responseStreamToolCalls turns the call events of a Responses stream into Chat
// deltas. A Chat client appends deltas by index and concatenates every field, so
// each call gets the next free index, its ID and name exactly once, and each piece
// of text exactly once, whichever event carried it.
type responseStreamToolCalls struct {
	// restore returns the caller's spelling of a tool name.
	restore func(string) string
	// ranByProvider reports the custom calls that the client must not answer; see
	// providerRunCalls. Nil means none.
	ranByProvider func(name string) bool
	calls         []*responseStreamToolCall
	byItem        map[string]*responseStreamToolCall
	byCall        map[string]*responseStreamToolCall
	byPosition    map[int]*responseStreamToolCall
	emitted       int
}

// newResponseStreamToolCalls returns an empty tracker. Parameters: restore returns
// the caller's spelling of a tool name.
func newResponseStreamToolCalls(restore func(string) string) *responseStreamToolCalls {
	return &responseStreamToolCalls{restore: restore, byItem: map[string]*responseStreamToolCall{},
		byCall: map[string]*responseStreamToolCall{}, byPosition: map[int]*responseStreamToolCall{}}
}

// find returns the call an event belongs to and creates it when it is new. The
// position decides only when no ID does, because some proxies change item IDs
// between events. Parameters: itemID and callID may be empty, position is nil when
// the event has none, and custom is the kind of call. Returns: the call.
func (s *responseStreamToolCalls) find(itemID, callID string, position *int, custom bool) *responseStreamToolCall {
	call := s.byCall[callID]
	if call == nil {
		call = s.byItem[itemID]
	}
	if call == nil && position != nil {
		if found := s.byPosition[*position]; found != nil && found.custom == custom &&
			(callID == "" || found.callID == "" || found.callID == callID) {
			call = found
		}
	}
	if call == nil {
		call = &responseStreamToolCall{custom: custom}
		s.calls = append(s.calls, call)
	}
	if itemID != "" {
		s.byItem[itemID] = call
		if call.itemID == "" {
			call.itemID = itemID
		}
	}
	if callID != "" {
		s.byCall[callID] = call
		if call.callID == "" {
			call.callID = callID
		}
	}
	if position != nil && s.byPosition[*position] == nil {
		s.byPosition[*position] = call
	}
	return call
}

// observeItem records a call item. Parameters: item may have any type, position is
// its place in the output or nil, and finished reports that its text is complete.
// Returns: the call, or nil for other items.
func (s *responseStreamToolCalls) observeItem(item *OutputItem, position *int, finished bool) *responseStreamToolCall {
	custom := item.Type == customToolCallType
	if !custom && item.Type != "function_call" {
		return nil
	}
	call := s.find(item.Id, item.CallId, position, custom)
	if call.name == "" {
		call.name = s.restore(item.Name)
	}
	if item.ExtraContent != nil {
		call.extra = item.ExtraContent
	}
	text := item.Arguments
	if custom {
		text = item.Input
	}
	if finished {
		call.complete(text)
		call.cut = isCutOffCall(item)
	} else if call.received.Len() == 0 {
		call.initial = text
	}
	return call
}

// observe records one event. Parameters: event is a typed event other than the
// terminal one. Returns: the deltas the client needs now.
func (s *responseStreamToolCalls) observe(event *ResponseAPIStreamEvent) []model.Tool {
	var position *int
	if event.hasOutputIndex {
		position = &event.OutputIndex
	}
	var call *responseStreamToolCall
	switch {
	case strings.HasPrefix(event.Type, "response.function_call_arguments.delta"):
		call = s.find(event.ItemId, "", position, false)
		call.append(model.ResponseEventText(event.Delta, "partial_json", "text", "arguments", "delta"))
	case strings.HasPrefix(event.Type, "response.function_call_arguments.done"):
		call = s.find(event.ItemId, "", position, false)
		call.complete(event.Arguments)
	case strings.HasPrefix(event.Type, "response.custom_tool_call_input.delta"):
		call = s.find(event.ItemId, "", position, true)
		call.append(model.ResponseEventText(event.Delta, "text", "input", "delta"))
	case strings.HasPrefix(event.Type, "response.custom_tool_call_input.done"):
		call = s.find(event.ItemId, "", position, true)
		call.complete(event.Input)
	case event.Item != nil:
		call = s.observeItem(event.Item, position, strings.HasSuffix(event.Type, ".done"))
	}
	deltas := s.observeRequiredAction(event.RequiredAction)
	if call == nil {
		return deltas
	}
	return append(deltas, s.take(call)...)
}

// observeRequiredAction records the calls of a legacy required_action. Parameters:
// action may be nil. Returns: the deltas the client needs now.
func (s *responseStreamToolCalls) observeRequiredAction(action *ResponseAPIRequiredAction) []model.Tool {
	if action == nil || action.SubmitToolOutputs == nil {
		return nil
	}
	var deltas []model.Tool
	for _, required := range action.SubmitToolOutputs.ToolCalls {
		if required.Function == nil {
			continue
		}
		id := required.Id
		if id == "" {
			id = required.Function.Name
		}
		call := s.find("", id, nil, false)
		if call.name == "" {
			call.name = s.restore(required.Function.Name)
		}
		if required.ExtraContent != nil {
			call.extra = required.ExtraContent
		}
		call.complete(required.Function.Arguments)
		deltas = append(deltas, s.take(call)...)
	}
	return deltas
}

// observeResponse records a response object, whose output repeats the calls so far.
// Parameters: response is the object and terminal reports that no event follows.
// Returns: the deltas the client still needs.
func (s *responseStreamToolCalls) observeResponse(response *ResponseAPIResponse, terminal bool) []model.Tool {
	for position := range response.Output {
		s.observeItem(&response.Output[position], &position, true)
	}
	deltas := s.observeRequiredAction(response.RequiredAction)
	for _, call := range s.calls {
		if terminal {
			if !call.finished {
				call.complete("")
				call.cut = true
			}
			if call.callID == "" {
				call.callID = call.itemID
			}
		}
		deltas = append(deltas, s.take(call)...)
	}
	return deltas
}

// take returns the part of a call the client does not have. It waits for the ID and
// the name, which a Chat client accepts only in the first chunk of a call.
// Parameters: call is the call. Returns: no or one delta.
func (s *responseStreamToolCalls) take(call *responseStreamToolCall) []model.Tool {
	if !call.started && (call.callID == "" || call.name == "" || s.hides(call)) {
		return nil
	}
	text := call.received.String()[call.sent:]
	if call.started && text == "" && call.extra == nil {
		return nil
	}
	delta := model.Tool{ExtraContent: call.extra}
	name := ""
	if !call.started {
		call.started, call.index = true, s.emitted
		s.emitted++
		delta.Id, name = call.callID, call.name
	}
	index := call.index
	delta.Index = &index
	if call.custom {
		delta.Type, delta.Custom = "custom", &model.CustomTool{Name: name, Input: &text}
	} else {
		delta.Type, delta.Function = "function", &model.Function{Name: name, Arguments: text}
	}
	call.sent += len(text)
	call.extra = nil
	return []model.Tool{delta}
}

// hides reports whether the provider ran the call itself. Parameters: call has its name.
func (s *responseStreamToolCalls) hides(call *responseStreamToolCall) bool {
	return call.custom && s.ranByProvider != nil && s.ranByProvider(call.name)
}

// cutOff reports whether the limit that ended the response interrupted a call.
func (s *responseStreamToolCalls) cutOff() bool {
	for _, call := range s.calls {
		if call.cut && !s.hides(call) {
			return true
		}
	}
	return false
}

// text returns the names and texts of all calls, sent or not, for estimating the
// output tokens of an answer without a receipt.
func (s *responseStreamToolCalls) text() string {
	var text strings.Builder
	for _, call := range s.calls {
		text.WriteString(call.name)
		if call.initial != "" && call.received.Len() == 0 {
			text.WriteString(call.initial)
		}
		text.WriteString(call.received.String())
	}
	return text.String()
}
