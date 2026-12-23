package openai_compatible

// ThinkingProcessor moves the first <think></think> block of a streamed text, whose tags may
// be Unicode-escaped, into the reasoning content. The block can span chunks, but a tag that
// is itself split between two chunks is not recognized. It is not safe for concurrent use.
type ThinkingProcessor struct {
	isInThinkingBlock    bool // the block was opened and not closed yet
	hasProcessedThinkTag bool // the first block is complete; later ones are ordinary text
}

// ProcessThinkingContent splits one chunk. Parameters: deltaContent is the text of the chunk.
// Returns: the text outside of the block, the part of the block in this chunk or nil, and
// whether the chunk differs from deltaContent.
func (tp *ThinkingProcessor) ProcessThinkingContent(deltaContent string) (content string, reasoningContent *string, modified bool) {
	if deltaContent == "" || tp.hasProcessedThinkTag {
		return deltaContent, nil, false
	}
	before, thinking := "", deltaContent
	if !tp.isInThinkingBlock {
		start, length := findOpeningThinkTag(deltaContent)
		if start < 0 {
			return deltaContent, nil, false
		}
		before, thinking = deltaContent[:start], deltaContent[start+length:]
		tp.isInThinkingBlock = true
	}
	if end, length := findClosingThinkTag(thinking); end >= 0 {
		before += thinking[end+length:]
		thinking = thinking[:end]
		tp.isInThinkingBlock, tp.hasProcessedThinkTag = false, true
	}
	if thinking == "" {
		return before, nil, true
	}
	return before, &thinking, true
}
