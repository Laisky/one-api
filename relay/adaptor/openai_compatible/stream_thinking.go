package openai_compatible

import "strings"

// thinkTags are the accepted spellings of the tags around reasoning; the second is escaped
// as in JSON.
var thinkTags = [...]struct{ opening, closing string }{
	{"<think>", "</think>"},
	{`\u003cthink\u003e`, `\u003c/think\u003e`},
}

// firstTag returns the position and the length of the tag that comes first in text.
// Parameters: plain and escaped are its spellings. The position is -1 without a tag.
func firstTag(text, plain, escaped string) (position, length int) {
	position, length = strings.Index(text, plain), len(plain)
	if other := strings.Index(text, escaped); other >= 0 && (position < 0 || other < position) {
		return other, len(escaped)
	}
	return position, length
}

// ExtractThinkingContent splits a whole text at its first <think></think> block; later blocks
// are ordinary text. Parameter content is the text. Returns: the content of the block, empty
// when there is no complete one, and the text around it, both trimmed.
func ExtractThinkingContent(content string) (thinkingContent, regularContent string) {
	for i, tag := range thinkTags {
		before, rest, _ := strings.Cut(content, tag.opening)
		thinking, after, closed := strings.Cut(rest, tag.closing)
		if closed && (i > 0 || !strings.Contains(before, thinkTags[1].opening)) {
			return strings.TrimSpace(thinking), strings.TrimSpace(before + after)
		}
	}
	return "", strings.TrimSpace(content)
}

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
		start, length := firstTag(deltaContent, thinkTags[0].opening, thinkTags[1].opening)
		if start < 0 {
			return deltaContent, nil, false
		}
		before, thinking = deltaContent[:start], deltaContent[start+length:]
		tp.isInThinkingBlock = true
	}
	if end, length := firstTag(thinking, thinkTags[0].closing, thinkTags[1].closing); end >= 0 {
		before += thinking[end+length:]
		thinking = thinking[:end]
		tp.isInThinkingBlock, tp.hasProcessedThinkTag = false, true
	}
	if thinking == "" {
		return before, nil, true
	}
	return before, &thinking, true
}
