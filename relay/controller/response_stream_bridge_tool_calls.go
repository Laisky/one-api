package controller

import (
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// streamToolCallState accumulates one streamed tool call.
type streamToolCallState struct {
	extraContent *model.ToolExtraContent
	id           string
	name         string
	toolset      string // the client toolset whose member name is, see model.Tool.ToolsetName
	index        int
	arguments    strings.Builder
}

// handleToolCalls applies the tool-call deltas of one chunk of choice: it opens each
// call's output item on first sight and forwards function argument deltas, while
// custom-tool input and tool_search arguments are buffered until completion.
func (h *chatToResponseStreamBridge) handleToolCalls(c *gin.Context, choice *responseChoiceState, tools []model.Tool) {
	for _, tool := range tools {
		call := h.toolCall(c, choice, &tool)
		if tool.Function == nil {
			continue
		}
		args := toolArgumentsText(tool.Function.Arguments)
		if args == "" {
			continue
		}
		// Custom input and tool_search arguments are JSON envelopes upstream; their
		// decoded value is released when the call completes.
		if h.toolKind(call) == openai.ResponseFallbackToolFunction &&
			!h.emitEvent(c, "response.function_call_arguments.delta", openai.ResponseAPIStreamEvent{
				ItemId: call.id, OutputIndex: call.index, Delta: rawMessageFromString(args),
			}) {
			return
		}
		call.arguments.WriteString(args)
		h.emitRequiredAction(c, false)
	}
}

// toolCall returns the call that one tool-call delta of choice belongs to, by its ID, its
// stream index or its position, and announces a call seen for the first time.
func (h *chatToResponseStreamBridge) toolCall(c *gin.Context, choice *responseChoiceState, tool *model.Tool) *streamToolCallState {
	id := ensureResponseAPICallID(tool.Id)
	call := choice.toolsByID[id]
	if index := tool.Index; call == nil && index != nil {
		call = choice.toolsByIndex[*index]
		if call == nil && *index >= 0 && *index < len(choice.tools) {
			call = choice.tools[*index]
		}
	}
	created := call == nil
	if created {
		call = &streamToolCallState{id: id}
		if id == "" || slices.ContainsFunc(h.tools, func(other *streamToolCallState) bool { return other.id == id }) {
			call.id = "call_" + random.GetRandomString(16)
		}
		h.closeItems(c, choice)
		call.index = h.nextOutputIndex()
		h.tools = append(h.tools, call)
		choice.tools = append(choice.tools, call)
		if choice.toolsByID == nil {
			choice.toolsByID = make(map[string]*streamToolCallState)
			choice.toolsByIndex = make(map[int]*streamToolCallState)
		}
	}

	// An upstream may reveal the ID only after the call was announced. Clients never
	// revisit the announced ID, so the call keeps it and the upstream's is an alias.
	if id != "" {
		choice.toolsByID[id] = call
	}
	if tool.Index != nil {
		choice.toolsByIndex[*tool.Index] = call
	}
	if tool.Function != nil && tool.Function.Name != "" {
		call.name = tool.Function.Name
	}
	if tool.ToolsetName != "" {
		call.toolset = tool.ToolsetName
	}
	if tool.ExtraContent != nil {
		call.extraContent = tool.ExtraContent
	}

	if created {
		h.emitItem(c, "response.output_item.added", call.index, h.toolItem(call, "in_progress", false))
	}
	h.emitRequiredAction(c, false)
	return call
}

// emitRequiredAction streams the tool calls so far in the Assistants-style
// submit_tool_outputs shape, a gateway extension for clients that track tool progress that
// way; spec clients ignore it. A done event follows when done is set. It returns the
// payload, nil without tool calls.
func (h *chatToResponseStreamBridge) emitRequiredAction(c *gin.Context, done bool) *openai.ResponseAPIRequiredAction {
	calls := make([]openai.ResponseAPIToolCall, 0, len(h.tools))
	for _, call := range h.tools {
		calls = append(calls, requiredToolCall(call.id, call.name, call.arguments.String(), call.extraContent))
	}
	required := submitToolOutputs(calls)
	if required == nil {
		return nil
	}
	eventType := "response.required_action.delta"
	if !h.requiredActionInitialized {
		eventType = "response.required_action.added"
		h.requiredActionInitialized = true
	}
	h.emitEvent(c, eventType, openai.ResponseAPIStreamEvent{RequiredAction: required})
	if done {
		h.emitEvent(c, "response.required_action.done", openai.ResponseAPIStreamEvent{RequiredAction: required})
	}
	return required
}
