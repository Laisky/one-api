package openai

import (
	"strconv"
	"strings"

	"github.com/Laisky/one-api/relay/model"
)

// responseStreamItems names the output items of a Responses stream, whose events
// refer to them by position, by ID, or not at all.
type responseStreamItems struct {
	names map[string]string // by item ID
}

// name returns the item of an event. An ID keeps the name it got first; a new ID at
// a known position means the same item, because some proxies change IDs between
// events. Parameters: id may be empty and position is nil when the event has none.
// Returns: the name, empty when the event does not say.
func (s *responseStreamItems) name(id string, position *int) string {
	if name, ok := s.names[id]; ok {
		return name
	}
	name := id
	if position != nil {
		name = "#" + strconv.Itoa(*position)
	}
	if id != "" {
		if s.names == nil {
			s.names = map[string]string{}
		}
		s.names[id] = name
	}
	return name
}

// ofEvent returns the name of the item a typed event belongs to, empty when the
// event does not say. Parameters: event is the event.
func (s *responseStreamItems) ofEvent(event *ResponseAPIStreamEvent) string {
	id := event.ItemId
	if id == "" && event.Item != nil {
		id = event.Item.Id
	}
	if event.hasOutputIndex {
		return s.name(id, &event.OutputIndex)
	}
	return s.name(id, nil)
}

// responseSentText is the text of one Chat field that the client has received. A
// Chat client appends whatever it receives, while a Responses stream repeats
// finished text in several events.
type responseSentText struct {
	all    strings.Builder
	byItem map[string]*strings.Builder
	// unnamed reports that some text came without naming its item.
	unnamed bool
}

// add records text as sent. Parameters: item names its output item or is empty, and
// text is the text. Returns: text.
func (s *responseSentText) add(item, text string) string {
	if text == "" {
		return ""
	}
	s.all.WriteString(text)
	if item == "" {
		s.unnamed = true
		return text
	}
	if s.byItem == nil {
		s.byItem = map[string]*strings.Builder{}
	}
	if s.byItem[item] == nil {
		s.byItem[item] = &strings.Builder{}
	}
	s.byItem[item].WriteString(text)
	return text
}

// rest records and returns the end of an item's text that the client lacks. Text
// that contradicts what was sent cannot be taken back, so nothing is missing then.
// Parameters: item names the item or is empty, and full is its text so far.
func (s *responseSentText) rest(item, full string) string {
	sent := s.all.String()
	if item != "" && !s.unnamed {
		if own := s.byItem[item]; own != nil {
			sent = own.String()
		} else if strings.Contains(sent, full) {
			return "" // sent under the name of another item
		} else {
			sent = ""
		}
	}
	missing, ok := strings.CutPrefix(full, sent)
	if !ok {
		return ""
	}
	return s.add(item, missing)
}

// answerRest records and returns the text of a whole answer that the client lacks.
// Text that did not arrive in the order of the answer is compared item by item.
// Parameters: items names the output items and texts holds their text.
func (s *responseSentText) answerRest(items, texts []string) string {
	if missing, ok := strings.CutPrefix(strings.Join(texts, ""), s.all.String()); ok {
		s.all.WriteString(missing)
		return missing
	}
	var missing strings.Builder
	for position, item := range items {
		missing.WriteString(s.rest(item, texts[position]))
	}
	return missing.String()
}

// responseStreamText picks from each event of a Responses stream the text that a
// Chat client does not have yet.
type responseStreamText struct {
	content, reasoning, refusal responseSentText
}

// event returns the new text of one typed event. An added item is sent when it is
// finished. A finished part repeats its deltas; what only it carries is sent with its
// finished item, except for structured output, which the item may lack. Parameters:
// item names the output item of the event or is empty, eventType is its type and
// output holds the text it carries.
func (s *responseStreamText) event(item, eventType string, output []OutputItem) responseAnswerText {
	text := responseOutputText(output)
	next := (*responseSentText).rest
	switch {
	case strings.Contains(eventType, "delta"):
		next = (*responseSentText).add
	case eventType == "response.output_item.added",
		strings.HasSuffix(eventType, ".done") && eventType != "response.output_item.done" && eventType != "response.output_json.done":
		return responseAnswerText{}
	}
	return responseAnswerText{content: next(&s.content, item, text.content), reasoning: next(&s.reasoning, item, text.reasoning),
		refusal: next(&s.refusal, item, text.refusal)}
}

// answer returns the text of a response object that the client lacks. Parameters:
// items names the output items and output is the whole output so far.
func (s *responseStreamText) answer(items []string, output []OutputItem) responseAnswerText {
	content, reasoning, refusal := make([]string, len(output)), make([]string, len(output)), make([]string, len(output))
	for position := range output {
		text := responseItemText(&output[position])
		content[position], reasoning[position], refusal[position] = text.content, text.reasoning, text.refusal
	}
	return responseAnswerText{content: s.content.answerRest(items, content), reasoning: s.reasoning.answerRest(items, reasoning),
		refusal: s.refusal.answerRest(items, refusal)}
}

// responseGeneratedText collects the generated text of a stream, which prices an
// answer without a receipt. An item counts once, in the longest of its forms: the
// deltas, the finished parts or the finished item.
type responseGeneratedText struct {
	// withoutCalls leaves out tool calls for a caller that counts them itself.
	withoutCalls bool
	items        map[string]*responseGeneratedItem
	order        []*responseGeneratedItem
	final        string
}

// responseGeneratedItem holds the forms of one item's text.
type responseGeneratedItem struct {
	deltas, parts strings.Builder
	whole         string
}

// longer returns the longer of two texts.
func longer(first, second string) string {
	if len(second) > len(first) {
		return second
	}
	return first
}

// event records one typed event. Parameters: name is the output item or empty,
// event the event and output the items it carries.
func (s *responseGeneratedText) event(name string, event *ResponseAPIStreamEvent, output []OutputItem) {
	var delta, part, whole string
	switch {
	case s.withoutCalls && isToolCallTextEvent(event.Type):
		return
	case strings.Contains(event.Type, "delta"):
		delta = model.ResponseEventText(event.Delta, "partial_json", "json", "text", "delta")
	case event.Item != nil:
		if s.withoutCalls && (event.Item.Type == "function_call" || event.Item.Type == customToolCallType) {
			return
		}
		whole = responseStreamSnapshotText(output)
	case strings.HasSuffix(event.Type, ".done") && event.Part == nil:
		part = responseStreamSnapshotText(output)
	}
	if delta == "" && part == "" && whole == "" {
		return
	}
	item := s.items[name]
	if item == nil {
		item = &responseGeneratedItem{}
		if s.items == nil {
			s.items = map[string]*responseGeneratedItem{}
		}
		s.items[name] = item
		s.order = append(s.order, item)
	}
	item.deltas.WriteString(delta)
	item.parts.WriteString(part)
	item.whole = longer(item.whole, whole)
}

// answer records a response object. Parameters: output is its whole output so far.
func (s *responseGeneratedText) answer(output []OutputItem) {
	s.final = longer(s.final, responseStreamSnapshotText(output))
}

// text returns the generated text. Parameters: calls is the text of the tool calls
// that the caller counted itself, or empty.
func (s *responseGeneratedText) text(calls string) string {
	var text strings.Builder
	for _, item := range s.order {
		text.WriteString(longer(longer(item.deltas.String(), item.parts.String()), item.whole))
	}
	text.WriteString(calls)
	return longer(text.String(), s.final)
}

// isToolCallTextEvent reports whether an event carries the text of a function or
// custom tool call. Parameters: eventType is the event's type.
func isToolCallTextEvent(eventType string) bool {
	return strings.HasPrefix(eventType, "response.function_call_arguments.") ||
		strings.HasPrefix(eventType, "response.custom_tool_call_input.")
}

// responseStreamEventType names an event for the conversion. Parameters: full is a
// bare response object without an event type, or nil, and event the typed event.
// Returns: the type; a bare object gets the one its status stands for.
func responseStreamEventType(full *ResponseAPIResponse, event *ResponseAPIStreamEvent) string {
	switch {
	case event != nil:
		return event.Type
	case full.Status != "":
		return "response." + full.Status
	default:
		return "response.completed"
	}
}
