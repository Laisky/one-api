package controller

import (
	"slices"
	"strings"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/relay/adaptor/aws"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/apitype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// responseIncludeReasoningEncryptedContent is the Responses include value that
// asks for replayable reasoning state on every reasoning item.
const responseIncludeReasoningEncryptedContent = "reasoning.encrypted_content"

// responseFallbackLowersToClaude is the single decision of whether a Responses
// fallback request is lowered by the Claude Messages converter, i.e. whether
// the resolved upstream speaks Claude Messages. State hydration (the Claude
// column of the portability table) and Claude thinking replay both follow it,
// so they never disagree about one request. The meta parameter carries the
// resolved channel and mapped model; the return value is true for Anthropic
// channels, Bedrock models the AWS registry routes to its Claude adaptor
// (model ids and ARNs), Vertex AI Claude models and Azure Foundry Claude.
func responseFallbackLowersToClaude(meta *metalib.Meta) bool {
	if meta == nil {
		return false
	}
	switch meta.APIType {
	case apitype.Anthropic:
		return true
	case apitype.AwsClaude:
		// Bedrock hosts several families; only models its registry routes to
		// the Claude adaptor use the Claude converter.
		return aws.IsClaudeModel(strings.TrimSpace(meta.ActualModelName))
	case apitype.VertexAI:
		return metalib.IsClaudeModelName(meta.ActualModelName)
	case apitype.Azure:
		return meta.AzureTargetsAnthropic()
	default:
		return false
	}
}

// applyClaudeThinkingReplayPolicy strips gateway Claude thinking blocks from a
// lowered fallback request unless the upstream replays them, so non-Claude
// upstreams never receive Claude provider state. Only the Claude Messages converter
// consumes the blocks. Parameters: c is the request
// context, meta the resolved upstream, input the Responses input it was lowered
// from (for diagnostics) and request the lowered Chat request, mutated in place.
func applyClaudeThinkingReplayPolicy(c *gin.Context, meta *metalib.Meta, input []any, request *relaymodel.GeneralOpenAIRequest) {
	lg := gmw.GetLogger(c)
	if config.DebugEnabled {
		if stats := openai.InspectResponseClaudeThinkingEnvelopes(input); stats.Valid+stats.Ignored > 0 {
			lg.Debug("inspected Claude thinking envelopes in Responses input",
				zap.Int("valid_envelopes", stats.Valid),
				zap.Int("ignored_envelopes", stats.Ignored),
			)
		}
	}
	if responseFallbackLowersToClaude(meta) {
		return
	}
	var stripped int
	request.Messages, stripped = stripClaudeThinkingBlocks(request.Messages)
	if stripped > 0 {
		lg.Debug("stripped Claude thinking blocks for non-Claude fallback upstream",
			zap.Int("stripped_blocks", stripped),
			zap.Int("api_type", meta.APIType),
		)
	}
}

// stripClaudeThinkingBlocks returns messages without gateway Claude thinking
// blocks, copying the slice only when a message carries blocks so caller-owned
// data is never mutated. It returns the messages and the removed block count.
func stripClaudeThinkingBlocks(messages []relaymodel.Message) ([]relaymodel.Message, int) {
	removed := 0
	var out []relaymodel.Message
	for i := range messages {
		if len(messages[i].ClaudeThinkingBlocks) == 0 {
			continue
		}
		if out == nil {
			out = slices.Clone(messages)
		}
		removed += len(out[i].ClaudeThinkingBlocks)
		out[i].ClaudeThinkingBlocks = nil
	}
	if out == nil {
		return messages, 0
	}
	return out, removed
}

// responseIncludesReasoningEncryptedContent reports whether the client asked for
// encrypted reasoning state via include.
func responseIncludesReasoningEncryptedContent(request *openai.ResponseAPIRequest) bool {
	return slices.Contains(request.Include, responseIncludeReasoningEncryptedContent)
}

// newClaudeThinkingReasoningItem renders one Claude thinking block as a
// completed Responses reasoning item. Parameters: lg reports envelope failures,
// id is the item ID, block the replayable block and summary its display text
// (empty for omitted display or redacted thinking, giving an empty summary).
// The returned item always carries the gateway envelope when encoding succeeds;
// clientVisibleResponseOutput removes it when the client did not ask for it.
func newClaudeThinkingReasoningItem(lg glog.Logger, id string, block relaymodel.ClaudeThinkingBlock, summary string) openai.OutputItem {
	item := openai.OutputItem{Id: id, Type: "reasoning", Status: "completed", Summary: make([]openai.OutputContent, 0, 1)}
	if summary != "" {
		item.Summary = append(item.Summary, openai.OutputContent{Type: "summary_text", Text: summary})
	}
	envelope, err := relaymodel.EncodeClaudeThinkingEnvelope(block)
	if err != nil {
		// The reasoning item still renders; without an envelope the turn replays
		// through the established summary-text fallback.
		lg.Warn("encode Claude thinking envelope failed", zap.String("block_type", block.Type), zap.Error(err))
		return item
	}
	item.EncryptedContent = envelope
	return item
}

// newReasoningTextItem renders plain reasoning text as a reasoning item with a summary and
// a content part.
func newReasoningTextItem(id, status, text string) openai.OutputItem {
	return openai.OutputItem{
		Id:      id,
		Type:    "reasoning",
		Status:  status,
		Content: []openai.OutputContent{{Type: "reasoning_text", Text: text}},
		Summary: []openai.OutputContent{{Type: "summary_text", Text: text}},
	}
}

// newReasoningID mints a Responses reasoning item ID.
func newReasoningID() string {
	return "rs_" + random.GetRandomString(16)
}

// clientVisibleResponseOutput returns the items as the client may see them, see
// clientVisibleOutputItem. The items themselves, which state persistence keeps, do not
// change.
func clientVisibleResponseOutput(outputs []openai.OutputItem, include bool) []openai.OutputItem {
	visible := slices.Clone(outputs)
	for i := range visible {
		visible[i] = clientVisibleOutputItem(visible[i], include)
	}
	return visible
}

// clientVisibleOutputItem returns item without the gateway's Claude envelope, unless the
// client opted in to encrypted reasoning through include.
func clientVisibleOutputItem(item openai.OutputItem, include bool) openai.OutputItem {
	if !include && item.Type == "reasoning" && relaymodel.IsClaudeThinkingEnvelope(item.EncryptedContent) {
		item.EncryptedContent = ""
	}
	return item
}
