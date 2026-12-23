package controller

import (
	"strings"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

// handleLeadingItems announces what a delta carries before its text: the reasoning, then
// the provider-executed web searches. Verbatim Claude thinking blocks supersede the
// delta's joined reasoning text and become one completed reasoning item each. Parameters:
// c is the request context, choice the upstream choice and delta its delta, which is a
// whole message when a finished answer is rendered as a stream. Returns: the thinking
// blocks that follow the text, for handleThinkingAndCalls.
func (h *chatToResponseStreamBridge) handleLeadingItems(c *gin.Context, choice *responseChoiceState, delta model.Message) []model.ClaudeThinkingBlock {
	blocks := delta.ClaudeThinkingBlocks
	if len(blocks) == 0 {
		for _, text := range []*string{delta.Reasoning, delta.ReasoningContent, delta.Thinking} {
			if text != nil {
				h.appendReasoning(c, choice, *text)
			}
		}
	} else {
		blocks = h.sealClaudeThinkingBlocks(c, choice, blocks, func(block model.ClaudeThinkingBlock) bool {
			return block.ToolCallsBefore == 0 && !block.AfterText
		})
	}
	if len(delta.WebSearchCalls) > 0 && h.writeErr == nil {
		h.handleWebSearchCalls(c, choice, delta.WebSearchCalls)
	}
	return blocks
}

// handleThinkingAndCalls announces what a delta carries after its text: the tool calls,
// each after the Claude thinking that preceded it. Parameters: c is the request context,
// choice the upstream choice, blocks the thinking blocks handleLeadingItems left, in
// their original order, and tools the delta's tool calls. Streaming Claude sends each
// block in its own chunk once its signature arrived, which emits
// response.output_item.done immediately and lets clients that record items in
// done order (Codex) keep the thinking ahead of the turn's calls and text.
func (h *chatToResponseStreamBridge) handleThinkingAndCalls(c *gin.Context, choice *responseChoiceState, blocks []model.ClaudeThinkingBlock, tools []model.Tool) {
	if len(blocks) == 0 {
		if len(tools) > 0 && h.writeErr == nil {
			h.handleToolCalls(c, choice, tools)
		}
		return
	}
	for i := range tools {
		blocks = h.sealClaudeThinkingBlocks(c, choice, blocks, func(block model.ClaudeThinkingBlock) bool { return block.ToolCallsBefore <= i })
		if h.writeErr != nil {
			return
		}
		h.handleToolCalls(c, choice, tools[i:i+1])
	}
	h.sealClaudeThinkingBlocks(c, choice, blocks, func(model.ClaudeThinkingBlock) bool { return true })
}

// sealClaudeThinkingBlocks completes one reasoning item for each leading block that is
// ready. Parameters: c is the request context, choice the upstream choice, blocks the
// replayable blocks in original order and ready reports whether a block's place in the
// answer is reached. Returns: the blocks from the first one that is not ready.
func (h *chatToResponseStreamBridge) sealClaudeThinkingBlocks(c *gin.Context, choice *responseChoiceState, blocks []model.ClaudeThinkingBlock, ready func(model.ClaudeThinkingBlock) bool) []model.ClaudeThinkingBlock {
	lg := gmw.GetLogger(c)
	next := 0
	for next < len(blocks) && ready(blocks[next]) && h.writeErr == nil {
		h.sealClaudeThinkingBlock(c, lg, choice, blocks[next])
		next++
	}
	if next > 0 {
		lg.Debug("bridged Claude thinking blocks to reasoning items",
			zap.Int("thinking_blocks", next),
			zap.Bool("include_encrypted_content", h.includeEncrypted),
		)
	}
	return blocks[next:]
}

// sealClaudeThinkingBlock completes the choice's open reasoning item with block,
// or opens and completes a new one when nothing was streamed for it (omitted
// display or redacted thinking). Parameters: c is the request context, lg the
// request logger, choice the upstream choice and block one replayable block.
// The sealed item keeps its envelope for state; the emitted copy honors include.
func (h *chatToResponseStreamBridge) sealClaudeThinkingBlock(c *gin.Context, lg glog.Logger, choice *responseChoiceState, block model.ClaudeThinkingBlock) {
	if !block.Replayable() {
		return
	}
	// The block's exact text is authoritative for the completed item; streamed
	// deltas only served live display.
	summary := strings.TrimSpace(block.Thinking)
	if choice.reasoning.Len() == 0 {
		h.openReasoning(c, choice)
		if summary != "" {
			h.emitReasoningDelta(c, choice, summary, true)
		}
	} else if summary == "" {
		summary = strings.TrimSpace(choice.reasoning.String())
	}
	h.completeReasoning(c, choice, newClaudeThinkingReasoningItem(lg, choice.reasoningID, block, summary))
}
