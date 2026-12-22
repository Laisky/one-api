package controller

import (
	"encoding/json"
	"strconv"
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
	streamIndex  *int
}

// handleToolCalls applies one chunk's tool-call deltas: it opens each call's
// output item on first sight and forwards function argument deltas, while
// custom-tool input and tool_search arguments are buffered until completion.
// Parameters: c is the request context, tools the chunk's tool-call deltas.
func (h *chatToResponseStreamBridge) handleToolCalls(c *gin.Context, tools []model.Tool) {
	for _, tool := range tools {
		state := h.ensureToolCallState(c, &tool)

		if tool.Function == nil || tool.Function.Arguments == nil {
			continue
		}

		args := h.stringifyArguments(tool.Function.Arguments)
		if args == "" {
			continue
		}

		if h.toolKind(state) != openai.ResponseFallbackToolFunction {
			// Custom input and tool_search arguments are JSON envelopes upstream;
			// buffer them and release the decoded value when the call completes.
			state.arguments.WriteString(args)
			h.emitRequiredActionDelta(c, false)
			continue
		}

		if !h.emitEvent(c, "response.function_call_arguments.delta", openai.ResponseAPIStreamEvent{
			Type:        "response.function_call_arguments.delta",
			ItemId:      state.id,
			OutputIndex: state.index,
			Delta:       rawMessageFromString(args),
		}) {
			return
		}
		state.arguments.WriteString(args)
		h.emitRequiredActionDelta(c, false)
	}
}

// ensureToolCallState returns the accumulated state for one upstream tool call,
// matching deltas by stream index or ID, and emits response.output_item.added
// with the kind-specific item when the call is first seen. Parameters: c is the
// request context, tool the tool-call delta. Returns: the call's stream state.
func (h *chatToResponseStreamBridge) ensureToolCallState(c *gin.Context, tool *model.Tool) *streamToolCallState {
	// Text-only streams never use tool state, so allocate these maps only when
	// the first tool delta arrives instead of on every bridged response.
	if h.toolCalls == nil {
		h.toolCalls = make(map[string]*streamToolCallState)
	}
	if tool.Index != nil && h.toolIndex == nil {
		h.toolIndex = make(map[string]*streamToolCallState)
	}
	if h.choiceToolOrder == nil {
		h.choiceToolOrder = make(map[int][]string)
	}
	choice := h.activeChoiceIndex
	key := func(id string) string { return strconv.Itoa(choice) + ":" + id }

	normalizedID := ""
	if trimmed := strings.TrimSpace(tool.Id); trimmed != "" {
		normalizedID = ensureResponseAPICallID(trimmed)
	}

	var state *streamToolCallState
	if normalizedID != "" {
		state = h.toolCalls[key(normalizedID)]
	}
	if state == nil && tool.Index != nil {
		idx := *tool.Index
		if existing, ok := h.toolIndex[key(strconv.Itoa(idx))]; ok {
			state = existing
		} else if idx >= 0 && idx < len(h.choiceToolOrder[choice]) {
			if id := h.choiceToolOrder[choice][idx]; id != "" {
				if candidate, ok := h.toolCalls[id]; ok {
					state = candidate
				}
			}
		}
	}

	created := false
	if state == nil {
		id := normalizedID
		if id == "" {
			id = "call_" + random.GetRandomString(16)
		}
		for _, existingKey := range h.toolOrder {
			if h.toolCalls[existingKey].id == id {
				id = "call_" + random.GetRandomString(16)
				break
			}
		}
		h.beforeItemAdded(c, h.choices[choice], itemKindOther)
		state = &streamToolCallState{
			id:    id,
			index: h.nextOutputIndex(),
		}
		if tool.Index != nil {
			idx := *tool.Index
			state.streamIndex = new(int)
			*state.streamIndex = idx
			h.toolIndex[key(strconv.Itoa(idx))] = state
		}
		storageKey := key(state.id)
		h.toolCalls[storageKey] = state
		h.toolOrder = append(h.toolOrder, storageKey)
		h.choiceToolOrder[choice] = append(h.choiceToolOrder[choice], storageKey)
		created = true
	}

	if normalizedID != "" && normalizedID != state.id {
		// Reaching here means the state already existed, so response.output_item.added
		// has already published state.id as this call's id and call_id. Clients that
		// build the tool call identity from the added event never revisit it, so an
		// upstream that reveals the real tool-call ID only in a later delta must not
		// rename the call underneath them — doing so made output_item.done contradict
		// output_item.added. Keep the published ID and register the upstream ID as an
		// alias so later deltas still resolve to this state. The ID only has to be
		// self-consistent within the conversation: it is converted back by
		// convertResponseAPIIDToToolCall on replay and never has to match what the
		// upstream originally issued.
		h.toolCalls[key(normalizedID)] = state
	}

	if tool.Index != nil {
		idx := *tool.Index
		if state.streamIndex == nil {
			state.streamIndex = new(int)
		}
		*state.streamIndex = idx
		h.toolIndex[key(strconv.Itoa(idx))] = state
	}

	if tool.Function != nil && tool.Function.Name != "" {
		state.name = tool.Function.Name
	}
	if tool.ToolsetName != "" {
		state.toolset = tool.ToolsetName
	}

	if tool.ExtraContent != nil {
		state.extraContent = tool.ExtraContent
	}

	if created {
		// Clients such as pi derive the tool call identity from call_id on the added
		// event and never revisit it, so the added item must already carry call_id.
		item := h.toolItem(state, "in_progress", false)

		h.emitEvent(c, "response.output_item.added", openai.ResponseAPIStreamEvent{
			Type:        "response.output_item.added",
			OutputIndex: state.index,
			Item:        &item,
		})
	}

	h.emitRequiredActionDelta(c, false)

	return state
}

// stringifyArguments returns upstream tool-call arguments as a JSON string:
// strings and byte slices verbatim, other values JSON-encoded, nil as "".
func (h *chatToResponseStreamBridge) stringifyArguments(args any) string {
	switch v := args.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case nil:
		return ""
	default:
		if data, err := json.Marshal(v); err == nil {
			return string(data)
		}
		return ""
	}
}
