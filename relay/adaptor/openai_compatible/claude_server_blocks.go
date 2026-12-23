package openai_compatible

import (
	"encoding/json"

	relaymodel "github.com/Laisky/one-api/relay/model"
)

// WriteServerBlock emits a finished block of a server tool, or a text block with citations,
// in the events that Anthropic uses for it: the input of a call and the citations follow as
// deltas, a result is part of content_block_start. Parameters: block is the block. Returns:
// none; Err reports a failure.
func (e *ClaudeStreamEmitter) WriteServerBlock(block relaymodel.ClaudeContent) {
	index := len(e.blocks)
	e.blocks = append(e.blocks, &claudeEmitterBlock{blockType: block.Type, open: true})
	start, deltas := map[string]any{"type": block.Type}, []map[string]any{}
	switch block.Type {
	case claudeBlockText:
		start = claudeStartPlaceholder(block)
		start["citations"] = []any{}
		var citations []json.RawMessage
		if err := json.Unmarshal(block.Citations, &citations); err == nil {
			for _, citation := range citations {
				deltas = append(deltas, map[string]any{"type": "citations_delta", "citation": citation})
			}
		}
		deltas = append(deltas, map[string]any{"type": "text_delta", "text": block.Text})
	case "server_tool_use":
		start["id"], start["name"], start["input"] = block.ID, block.Name, map[string]any{}
		deltas = append(deltas, map[string]any{"type": "input_json_delta", "partial_json": string(block.Input)})
	default:
		start["tool_use_id"], start["content"] = block.ToolUseID, block.Content
	}
	e.writeEvent("content_block_start", map[string]any{"type": "content_block_start", "index": index, "content_block": start})
	for _, delta := range deltas {
		e.writeEvent("content_block_delta", map[string]any{"type": "content_block_delta", "index": index, "delta": delta})
	}
	e.StopBlock(index)
}
