package openai

import (
	"cmp"
	"strings"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

const (
	// responseTextEstimateReason labels usage counted from the answer because the
	// provider reported none.
	responseTextEstimateReason = "usage_counted_from_response_text"
	// streamMissingCountersReason labels a stream whose receipt lacks a counter.
	streamMissingCountersReason = "stream_usage_missing_counters"
	// streamReasoningSeenKey records that a stream showed reasoning text.
	streamReasoningSeenKey = "one_api.stream_reasoning_seen"
	// rawReasoningDeltaEvent carries the reasoning itself. Summary events do not
	// count: a summary is much shorter than the reasoning it stands for.
	rawReasoningDeltaEvent = "response.reasoning_text.delta"
)

// ResponseText2Usage estimates the usage of an answer whose provider reported none.
// The result is labeled as an estimate, so settlement never charges less than the
// reservation. Parameters: responseText is everything the answer shows, including
// reasoning and tool calls; modelName selects the tokenizer; promptTokens is the
// admitted prompt with its images and files. Returns: the labeled estimate.
func ResponseText2Usage(responseText string, modelName string, promptTokens int) *model.Usage {
	usage := &model.Usage{
		PromptTokens:          promptTokens,
		CompletionTokens:      CountTokenText(responseText, modelName),
		BillingEstimateReason: responseTextEstimateReason,
		OutputEstimate:        model.OutputWithoutReasoning,
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage
}

// CompleteStreamUsage finishes the usage of a streamed answer for settlement. A
// receipt that states every count, zero included, is returned as it is. Otherwise
// reported counts are kept, only the missing ones are counted from the answer, and
// the usage is labeled as an estimate. Parameters: c carries the stream's receipt
// state, usage is what the stream handler returned (nil when nothing was reported),
// responseText everything the answer showed, and meta the request meta. Returns:
// the usage, never nil.
func CompleteStreamUsage(c *gin.Context, usage *model.Usage, responseText string, meta *meta.Meta) *model.Usage {
	reported := model.Usage{}
	if usage != nil {
		reported = *usage
	}
	if usage != nil && meta.Mode == relaymode.ChatCompletions && c.GetBool(nativeChatReceiptCompleteKey) {
		return usage
	}
	reason := reported.BillingEstimateReason
	reported.BillingEstimateReason = ""
	completed := CompleteTextUsage(c, reported, responseText, c.GetBool(streamReasoningSeenKey), meta)
	if completed.BillingEstimateReason != "" {
		completed.BillingEstimateReason = streamMissingCountersReason
	}
	completed.BillingEstimateReason = cmp.Or(reason, completed.BillingEstimateReason)
	return completed
}

// CompleteTextUsage finishes a provider's report from the text of the answer:
// openai_compatible.CompleteUsage keeps every reported count and counts only a
// missing one locally, which labels the usage as an estimate. Parameters: c carries
// the request logger, reported is the provider's report (zero when there was none),
// responseText everything the answer showed, reasoningSeen whether that includes
// reasoning, and meta the request meta. Returns: the finished usage, never nil.
func CompleteTextUsage(c *gin.Context, reported model.Usage, responseText string, reasoningSeen bool, meta *meta.Meta) *model.Usage {
	empty := reported.PromptTokens > 0 && reported.CompletionTokens == 0 && reported.TotalTokens == reported.PromptTokens && responseText == ""
	if empty {
		return &reported
	}
	visible := openai_compatible.VisibleOutput{Reasoning: reasoningSeen}
	if reported.CompletionTokens == 0 {
		visible.Tokens = CountTokenText(responseText, meta.ActualModelName)
	}
	usage := openai_compatible.CompleteUsage(gmw.GetLogger(c), reported, meta.PromptTokens, visible, meta.ActualModelName)
	return &usage
}

// CompleteAnswerUsage finishes the usage of a buffered answer that an adaptor converted
// from its provider's own format, before the client and the ledger see it: a count that
// the provider left out is made from the whole answer and labels the usage as an
// estimate. Parameters: c carries the request metadata, without which nothing changes,
// and response is the converted answer, whose usage is completed in place.
func CompleteAnswerUsage(c *gin.Context, response *TextResponse) {
	if c == nil || response == nil {
		return
	}
	value, _ := c.Get(ctxkey.Meta)
	request, ok := value.(*meta.Meta)
	if !ok || request == nil {
		return
	}
	answer := SlimTextResponse{Choices: response.Choices, Usage: response.Usage}
	calculateTokenUsage(gmw.GetLogger(c), &answer, request.PromptTokens, request.ActualModelName)
	response.Usage = answer.Usage
}

// GetFullRequestURL constructs the full request URL for OpenAI and compatible APIs,
// handling version suffix deduplication to avoid paths like /v4/v1/chat/completions.
func GetFullRequestURL(baseURL string, requestURL string, channelType int) string {
	trimmedBase := adaptor.NormalizeBaseURL(baseURL)
	path := adaptor.NormalizeRequestPath(requestURL)

	if channelType == channeltype.OpenAICompatible {
		if adaptor.HasVersionSuffix(trimmedBase) {
			// Preserve legacy custom-channel behaviour: if the stored base already contains a version
			// suffix (e.g. /v1, /v4, /v1beta), strip /v1 from the request path to avoid duplication.
			path = adaptor.StripOpenAIV1Prefix(path, "/")
		}
		return adaptor.JoinBaseURLAndPath(trimmedBase, path)
	}
	fullRequestURL := adaptor.JoinBaseURLAndPath(trimmedBase, path)

	if strings.HasPrefix(trimmedBase, "https://gateway.ai.cloudflare.com") {
		switch channelType {
		case channeltype.OpenAI:
			fullRequestURL = adaptor.JoinBaseURLAndPath(trimmedBase, adaptor.StripOpenAIV1Prefix(path, ""))
		case channeltype.Azure:
			fullRequestURL = adaptor.JoinBaseURLAndPath(trimmedBase, strings.TrimPrefix(path, "/openai/deployments"))
		}
	}
	return fullRequestURL
}
