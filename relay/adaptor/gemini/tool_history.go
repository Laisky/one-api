package gemini

import (
	"encoding/json"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// toolHistoryRoute selects the native protocol for replaying a completed turn.
// Vertex v1 correlates results by position. Developer also carries matching IDs.
type toolHistoryRoute string

const (
	developerHistory toolHistoryRoute = "Gemini"
	vertexHistory    toolHistoryRoute = "Vertex"
)

// ConfigureVertexToolHistory restores all Vertex v1 tool turns in converted from
// source for modelName. It returns a validation error for ambiguous histories.
func ConfigureVertexToolHistory(converted *ChatRequest, source *model.GeneralOpenAIRequest, modelName string) error {
	if err := vertexHistory.configureToolHistory(converted, source, modelName); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

// pendingToolCall is one caller-identified function call bound to its native functionCall Part.
// A batch stores these in restored native Part order, which is also the functionResponse order.
type pendingToolCall struct {
	id     string
	name   string
	wireID string
}

// toolResultBatch correlates the results of one assistant turn's calls by caller ID.
// Every identity lives in calls; results are keyed by the same ID, never by array position.
type toolResultBatch struct {
	calls   []pendingToolCall
	names   map[string]string
	results map[string]map[string]any
}

// newToolResultBatch returns a batch awaiting results for calls in native order.
// Parameters: calls were produced by bindNativeFunctionCalls. Returns the empty batch.
func newToolResultBatch(calls []pendingToolCall) *toolResultBatch {
	batch := &toolResultBatch{calls: calls, names: make(map[string]string, len(calls)), results: make(map[string]map[string]any, len(calls))}
	for _, call := range calls {
		batch.names[call.id] = call.name
	}
	return batch
}

// accept records one tool message as the result of its correlated call.
// Parameters: message is a role=tool message and route selects the native API. Returns a validation error for an unknown,
// duplicate, misnamed or unrepresentable result.
func (b *toolResultBatch) accept(message model.Message, route toolHistoryRoute) error {
	if message.ToolCallId == "" {
		return errors.Errorf("validation failed: %s tool result has no matching function call", route)
	}
	name, known := b.names[message.ToolCallId]
	if !known || b.results[message.ToolCallId] != nil {
		return errors.Errorf("validation failed: unknown or duplicate %s tool result", route)
	}
	if message.Name != nil && *message.Name != "" && *message.Name != name {
		return errors.Errorf("validation failed: %s tool result name does not match its function call", route)
	}
	result, err := route.nativeToolResult(message)
	if err != nil {
		return errors.Wrapf(err, "convert %s function result", route)
	}
	b.results[message.ToolCallId] = result
	return nil
}

// complete reports whether every call in the batch has a result.
func (b *toolResultBatch) complete() bool {
	return len(b.results) == len(b.calls)
}

// content returns one user turn of functionResponse Parts in restored native call order.
// It must only be called on a complete batch.
func (b *toolResultBatch) content() ChatContent {
	parts := make([]Part, 0, len(b.calls))
	for _, call := range b.calls {
		parts = append(parts, Part{FunctionResponse: &FunctionResponse{ID: call.wireID, Name: call.name, Response: b.results[call.id]}})
	}
	return ChatContent{Role: "user", Parts: parts}
}

// configureToolHistory replaces a completed tool turn with correlated native responses.
// Parameters: converted contains shared content lowering, source owns the caller history,
// and modelName is the effective upstream model. Returns a controlled validation error
// for ambiguous history; source messages and call IDs are never changed.
func (route toolHistoryRoute) configureToolHistory(converted *ChatRequest, source *model.GeneralOpenAIRequest, modelName string) error {
	hasHistory := false
	for _, message := range source.Messages {
		// Developer also accepts assistant-only history, for example when
		// rendering a captured turn without continuing it.
		if message.Role == "tool" || (route == vertexHistory && len(message.ToolCalls) > 0) {
			hasHistory = true
			break
		}
	}
	if !hasHistory {
		return nil
	}
	output := make([]ChatContent, 0, len(converted.Contents))
	var batch *toolResultBatch
	contentIndex := 0
	for _, message := range source.Messages {
		if message.Role == "system" && IsModelSupportSystemInstruction(modelName) {
			continue
		}
		if contentIndex >= len(converted.Contents) {
			return errors.Errorf("validation failed: invalid %s content alignment", route)
		}
		content := converted.Contents[contentIndex]
		contentIndex++
		if message.Role == "tool" {
			if batch == nil {
				return errors.Errorf("validation failed: %s tool result has no matching function call", route)
			}
			if err := batch.accept(message, route); err != nil {
				return errors.Wrapf(err, "correlate %s tool result", route)
			}
			if batch.complete() {
				output = append(output, batch.content())
				batch = nil
			}
			continue
		}
		if batch != nil {
			return errors.Errorf("validation failed: %s function calls require all results before the next turn", route)
		}
		if len(message.ToolCalls) > 0 {
			calls, err := route.bindNativeFunctionCalls(&content, message)
			if err != nil {
				return errors.Wrapf(err, "bind %s function calls", route)
			}
			batch = newToolResultBatch(calls)
		}
		output = append(output, content)
		if message.Role == "system" {
			if contentIndex >= len(converted.Contents) {
				return errors.Errorf("validation failed: invalid %s system content alignment", route)
			}
			output = append(output, converted.Contents[contentIndex])
			contentIndex++
		}
	}
	if batch != nil {
		return errors.Errorf("validation failed: %s function calls are missing tool results", route)
	}
	if contentIndex != len(converted.Contents) {
		return errors.Errorf("validation failed: invalid %s content alignment", route)
	}
	converted.Contents = output
	return nil
}

// bindNativeFunctionCalls binds each native functionCall Part to the caller call it was generated from.
// Parameters: content is the converted model turn (its Parts receive exact argument objects) and
// message is the caller's assistant message. Returns the calls in restored native Part order, so
// arguments, signatures and later results all follow the same identity rather than array position.
func (route toolHistoryRoute) bindNativeFunctionCalls(content *ChatContent, message model.Message) ([]pendingToolCall, error) {
	if message.Role != "assistant" {
		return nil, errors.Errorf("validation failed: %s function calls require an assistant message", route)
	}
	seenIDs := make(map[string]bool, len(message.ToolCalls))
	for _, call := range message.ToolCalls {
		if call.Id == "" || seenIDs[call.Id] || call.Function == nil || call.Function.Name == "" {
			return nil, errors.Errorf("validation failed: %s function calls require unique IDs and function names", route)
		}
		seenIDs[call.Id] = true
	}
	calls := make([]pendingToolCall, 0, len(message.ToolCalls))
	seenSources := make(map[int]bool, len(message.ToolCalls))
	for i := range content.Parts {
		part := &content.Parts[i]
		if part.FunctionCall == nil {
			continue
		}
		sourceIndex := part.SourceToolCallIndex
		if sourceIndex == nil || *sourceIndex < 0 || *sourceIndex >= len(message.ToolCalls) || seenSources[*sourceIndex] {
			return nil, errors.Errorf("validation failed: invalid %s function call alignment", route)
		}
		seenSources[*sourceIndex] = true
		call := message.ToolCalls[*sourceIndex]
		if part.FunctionCall.FunctionName != call.Function.Name {
			return nil, errors.Errorf("validation failed: %s function call source does not match its native part", route)
		}
		args, err := route.nativeFunctionArguments(call.Function)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		// Preserve complete argument objects and number literals without the shared float conversion.
		part.FunctionCall.Arguments = args
		if route == developerHistory {
			part.FunctionCall.ID = call.Id
		}
		calls = append(calls, pendingToolCall{id: call.Id, name: call.Function.Name, wireID: part.FunctionCall.ID})
	}
	if len(calls) != len(message.ToolCalls) {
		return nil, errors.Errorf("validation failed: invalid %s function call alignment", route)
	}
	return calls, nil
}

// nativeFunctionArguments decodes one call's arguments as a complete JSON object.
// Parameters: function is the caller's call. Returns the object with number literals kept as
// json.Number, or a validation error for incomplete, non-object or undecodable arguments.
func (route toolHistoryRoute) nativeFunctionArguments(function *model.Function) (map[string]any, error) {
	raw, err := function.ArgumentsJSON()
	if err != nil {
		return nil, errors.Wrapf(err, "validation failed: invalid %s function arguments", route)
	}
	if !json.Valid([]byte(raw)) {
		return nil, errors.Errorf("validation failed: %s function arguments must be complete JSON", route)
	}
	var args map[string]any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil || args == nil {
		return nil, errors.Errorf("validation failed: %s function arguments must be a JSON object", route)
	}
	return args, nil
}

// nativeToolResult maps a text result to a protobuf Struct without changing object keys.
// Parameters: message is the correlated tool result. Returns the original JSON object,
// or an output wrapper for text/scalar/array/null values, and an error for media that
// this text-result path cannot represent without discarding information.
func (route toolHistoryRoute) nativeToolResult(message model.Message) (map[string]any, error) {
	// ToolResultParts is the typed media carrier of Responses and native Claude lowering,
	// whose Content holds only text; any media there must fail closed, not be flattened.
	for _, part := range message.ToolResultParts {
		if part.Type != model.ContentTypeText {
			return nil, errors.Errorf("validation failed: %s multimodal tool results require native response parts", route)
		}
	}
	parts, err := message.ParseContentChecked()
	if err != nil {
		return nil, errors.Wrapf(err, "validation failed: invalid %s tool result content", route)
	}
	// Build the result from the validated parts themselves, so every content shape the
	// checked parser accepts (including typed []model.MessageContent) keeps its text.
	var builder strings.Builder
	for _, part := range parts {
		if part.Type != model.ContentTypeText || part.Text == nil {
			return nil, errors.Errorf("validation failed: %s multimodal tool results require native response parts", route)
		}
		builder.WriteString(*part.Text)
	}
	text := builder.String()
	var value any
	if json.Valid([]byte(text)) {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return nil, errors.Wrapf(err, "validation failed: invalid %s tool result JSON", route)
		}
		if message.ToolResultIsError {
			return map[string]any{"error": value}, nil
		}
		if object, ok := value.(map[string]any); ok {
			return object, nil
		}
	} else {
		value = text
	}
	if message.ToolResultIsError {
		return map[string]any{"error": value}, nil
	}
	return map[string]any{"output": value}, nil
}
