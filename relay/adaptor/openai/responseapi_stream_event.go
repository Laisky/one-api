package openai

import (
	"bytes"
	"cmp"
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// ResponseAPIStreamEvent represents a flexible structure for Response API streaming events
// This handles different event types that have varying schemas
type ResponseAPIStreamEvent struct {
	// Common fields for all events
	Type           string `json:"type,omitempty"`            // Event type (e.g., "response.output_text.done")
	SequenceNumber int    `json:"sequence_number,omitempty"` // Sequence number for ordering

	// Response-level events (type starts with "response.")
	Response *ResponseAPIResponse `json:"response,omitempty"` // Full response object for response-level events
	// Required action events (response.required_action.*)
	RequiredAction *ResponseAPIRequiredAction `json:"required_action,omitempty"`

	// Output item events (type contains "output_item")
	OutputIndex int `json:"output_index,omitempty"` // Index of the output item
	// hasOutputIndex tells an absent output_index from the first position.
	hasOutputIndex bool
	Item           *OutputItem `json:"item,omitempty"` // Output item for item-level events

	// Content events (type contains "content" or "output_text")
	ItemId       string          `json:"item_id,omitempty"`       // ID of the item containing the content
	ContentIndex int             `json:"content_index,omitempty"` // Index of the content within the item
	SummaryIndex int             `json:"summary_index,omitempty"` // Index of the summary part within a reasoning item
	Part         *OutputContent  `json:"part,omitempty"`          // Content part for part-level events
	Delta        json.RawMessage `json:"delta,omitempty"`         // Delta payload (string or object)
	Text         string          `json:"text,omitempty"`          // Full text content (for done events)
	Refusal      string          `json:"refusal,omitempty"`       // Full refusal text (for response.refusal.done)

	// Annotation events (response.output_text.annotation.added)
	AnnotationIndex int `json:"annotation_index,omitempty"` // Index of the annotation within the part
	Annotation      any `json:"annotation,omitempty"`       // The annotation itself

	// Function call events (type contains "function_call")
	Arguments string          `json:"arguments,omitempty"` // Complete function arguments (for done events)
	Input     string          `json:"input,omitempty"`     // Complete custom-tool input (response.custom_tool_call_input.done)
	Output    json.RawMessage `json:"output,omitempty"`    // Output payload for structured data events
	JSON      json.RawMessage `json:"json,omitempty"`      // Direct JSON payload field when provided

	// General fields that might be in any event
	Id     string       `json:"id,omitempty"`     // Event ID
	Status string       `json:"status,omitempty"` // Event status
	Usage  *model.Usage `json:"usage,omitempty"`  // Usage information
}

type responseAPIStreamEnvelope struct {
	Id                 string                         `json:"id,omitempty"`
	Object             string                         `json:"object,omitempty"`
	CreatedAt          int64                          `json:"created_at,omitempty"`
	Status             string                         `json:"status,omitempty"`
	Model              string                         `json:"model,omitempty"`
	Instructions       *string                        `json:"instructions,omitempty"`
	MaxOutputTokens    *int                           `json:"max_output_tokens,omitempty"`
	Metadata           any                            `json:"metadata,omitempty"`
	ParallelToolCalls  bool                           `json:"parallel_tool_calls,omitempty"`
	PreviousResponseId *string                        `json:"previous_response_id,omitempty"`
	Reasoning          *model.OpenAIResponseReasoning `json:"reasoning,omitempty"`
	ServiceTier        *string                        `json:"service_tier,omitempty"`
	Temperature        *float64                       `json:"temperature,omitempty"`
	ToolChoice         any                            `json:"tool_choice,omitempty"`
	Tools              []model.Tool                   `json:"tools,omitempty"`
	RequiredAction     *ResponseAPIRequiredAction     `json:"required_action,omitempty"`
	TopP               *float64                       `json:"top_p,omitempty"`
	Truncation         *string                        `json:"truncation,omitempty"`
	User               *string                        `json:"user,omitempty"`
	Error              *model.Error                   `json:"error,omitempty"`
	IncompleteDetails  *IncompleteDetails             `json:"incomplete_details,omitempty"`
	UsageRaw           json.RawMessage                `json:"usage,omitempty"`
	OutputRaw          json.RawMessage                `json:"output,omitempty"`
	TextRaw            json.RawMessage                `json:"text,omitempty"`

	Type           string               `json:"type,omitempty"`
	SequenceNumber int                  `json:"sequence_number,omitempty"`
	Response       *ResponseAPIResponse `json:"response,omitempty"`
	OutputIndex    *int                 `json:"output_index,omitempty"`
	Item           *OutputItem          `json:"item,omitempty"`
	ItemId         string               `json:"item_id,omitempty"`
	ContentIndex   int                  `json:"content_index,omitempty"`
	Part           *OutputContent       `json:"part,omitempty"`
	Delta          json.RawMessage      `json:"delta,omitempty"`
	Refusal        model.RefusalText    `json:"refusal,omitempty"`
	Arguments      string               `json:"arguments,omitempty"`
	Input          json.RawMessage      `json:"input,omitempty"`
	JSONRaw        json.RawMessage      `json:"json,omitempty"`
}

// ParseResponseAPIStreamEvent decodes one payload of a Responses stream. Parameter data is
// the payload. Returns: either a bare response object, which has an ID and no type, or a
// typed event, or an error.
func ParseResponseAPIStreamEvent(data []byte) (*ResponseAPIResponse, *ResponseAPIStreamEvent, error) {
	var envelope responseAPIStreamEnvelope
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&envelope); err != nil {
		return nil, nil, errors.Wrap(err, "decode Responses stream payload")
	}
	var usage *ResponseAPIUsage
	if len(envelope.UsageRaw) > 0 {
		usage = &ResponseAPIUsage{}
		if err := json.Unmarshal(envelope.UsageRaw, usage); err != nil {
			return nil, nil, errors.Wrap(err, "decode usage of Responses stream payload")
		}
	}
	if envelope.Id == "" || envelope.Type != "" {
		return nil, envelope.event(usage), nil
	}
	response := envelope.response(usage)
	if len(envelope.OutputRaw) > 0 {
		if err := json.Unmarshal(envelope.OutputRaw, &response.Output); err != nil {
			return nil, nil, errors.Wrap(err, "decode output of Responses stream payload")
		}
	}
	return response, nil, nil
}

// response returns the envelope as a response object without its output. Parameter usage is
// the decoded usage or nil.
func (envelope *responseAPIStreamEnvelope) response(usage *ResponseAPIUsage) *ResponseAPIResponse {
	response := &ResponseAPIResponse{
		Id:                 envelope.Id,
		Object:             envelope.Object,
		CreatedAt:          envelope.CreatedAt,
		Status:             envelope.Status,
		Model:              envelope.Model,
		Usage:              usage,
		Instructions:       envelope.Instructions,
		MaxOutputTokens:    envelope.MaxOutputTokens,
		Metadata:           envelope.Metadata,
		ParallelToolCalls:  envelope.ParallelToolCalls,
		PreviousResponseId: envelope.PreviousResponseId,
		Reasoning:          envelope.Reasoning,
		ServiceTier:        envelope.ServiceTier,
		Temperature:        envelope.Temperature,
		ToolChoice:         envelope.ToolChoice,
		Tools:              envelope.Tools,
		RequiredAction:     envelope.RequiredAction,
		TopP:               envelope.TopP,
		Truncation:         envelope.Truncation,
		User:               envelope.User,
		Error:              envelope.Error,
		IncompleteDetails:  envelope.IncompleteDetails,
	}
	var text ResponseTextConfig
	if len(envelope.TextRaw) > 0 && json.Unmarshal(envelope.TextRaw, &text) == nil {
		response.Text = &text
	}
	return response
}

// event returns the envelope as a typed event. Parameter usage is the decoded usage or nil.
func (envelope *responseAPIStreamEnvelope) event(usage *ResponseAPIUsage) *ResponseAPIStreamEvent {
	event := &ResponseAPIStreamEvent{
		Type:           envelope.Type,
		SequenceNumber: envelope.SequenceNumber,
		Response:       envelope.Response,
		RequiredAction: envelope.RequiredAction,
		Item:           envelope.Item,
		ItemId:         envelope.ItemId,
		ContentIndex:   envelope.ContentIndex,
		Part:           envelope.Part,
		Delta:          envelope.Delta,
		Text:           jsonText(envelope.TextRaw),
		Refusal:        string(envelope.Refusal),
		Arguments:      envelope.Arguments,
		Input:          jsonText(envelope.Input), // only the events of custom tools have a string here
		Output:         envelope.OutputRaw,
		JSON:           envelope.JSONRaw,
		Id:             envelope.Id,
		Status:         envelope.Status,
		Usage:          usage.ToModelUsage(),
	}
	if envelope.OutputIndex != nil {
		event.OutputIndex, event.hasOutputIndex = *envelope.OutputIndex, true
	}
	return event
}

// jsonText returns the value of raw when it is a JSON string, otherwise an empty text.
func jsonText(raw json.RawMessage) string {
	var text string
	if len(raw) == 0 || json.Unmarshal(raw, &text) != nil {
		return ""
	}
	return text
}

// responseDeltaKeys lists, per kind of event, the members that hold the text of a delta that
// is an object instead of a string.
var responseDeltaKeys = map[string][]string{
	"response.output_text":             {"text", "delta"},
	"response.output_json":             {"partial_json", "json", "text"},
	"response.refusal":                 {"refusal", "text", "delta"},
	"response.reasoning_text":          {"text", "delta"},
	"response.reasoning_summary_text":  {"text", "delta"},
	"response.function_call_arguments": {"partial_json", "text", "arguments", "delta"},
}

// ConvertStreamEventToResponse returns the response object that a typed event stands for, so
// that events share the conversion of buffered answers. Parameter event is the event.
// Returns: the response it carries, or one whose output holds what the event adds.
func ConvertStreamEventToResponse(event *ResponseAPIStreamEvent) ResponseAPIResponse {
	if event.Response != nil {
		return *event.Response
	}
	response := ResponseAPIResponse{Id: event.Id, Object: "response", Status: cmp.Or(event.Status, "in_progress")}
	if event.Usage != nil {
		response.Usage = (&ResponseAPIUsage{}).FromModelUsage(event.Usage)
	}
	kind, phase := event.Type, ""
	if dot := strings.LastIndexByte(kind, '.'); dot > 0 {
		kind, phase = kind[:dot], kind[dot+1:]
	}
	text := ""
	switch phase {
	case "delta":
		text = model.ResponseEventText(event.Delta, responseDeltaKeys[kind]...)
	case "done":
		text = event.Text
	}
	message := func(part OutputContent) {
		response.Output = []OutputItem{{Type: "message", Role: "assistant", Content: []OutputContent{part}}}
	}
	switch kind {
	case "response.output_item":
		if event.Item != nil {
			response.Output = []OutputItem{*event.Item}
		}
	case "response.content_part":
		if event.Part != nil {
			message(*event.Part)
		}
	case "response.reasoning_summary_part":
		if event.Part != nil {
			response.Output = []OutputItem{{Type: "reasoning", Summary: []OutputContent{*event.Part}}}
		}
	case "response.output_text":
		if text != "" {
			message(OutputContent{Type: "output_text", Text: text})
		}
	case "response.refusal":
		if phase == "done" {
			text = event.Refusal
		}
		if text != "" {
			message(OutputContent{Type: "refusal", Refusal: text})
		}
	case "response.output_json":
		if phase == "done" {
			fields := model.ResponseOutputJSONDoneFields{JSON: event.JSON, Output: event.Output, Text: event.Text, Delta: event.Delta}
			if event.Part != nil {
				fields.PartJSON, fields.PartText = event.Part.JSON, event.Part.Text
			}
			if payload := model.ExtractResponseOutputJSONDone(fields); len(payload) > 0 {
				message(OutputContent{Type: "output_json", JSON: payload})
				if response.Status == "in_progress" {
					response.Status = "completed"
				}
			}
		} else if text != "" {
			message(OutputContent{Type: "output_json", Text: text})
		}
	case "response.reasoning_text":
		if text != "" {
			response.Output = []OutputItem{{Type: "reasoning", Content: []OutputContent{{Type: "reasoning_text", Text: text}}}}
		}
	case "response.reasoning_summary_text":
		if text != "" {
			response.Output = []OutputItem{{Type: "reasoning", Summary: []OutputContent{{Type: "summary_text", Text: text}}}}
		}
	case "response.function_call_arguments":
		if phase == "done" {
			text = event.Arguments
		}
		if text != "" {
			response.Output = []OutputItem{{Type: "function_call", Arguments: text}}
		}
	}
	return response
}
