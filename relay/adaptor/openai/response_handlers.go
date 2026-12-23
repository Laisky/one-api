package openai

import (
	"encoding/json"
	"net/http"

	glog "github.com/Laisky/go-utils/v7/log"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// deriveWebSearchInvocationCount returns the number of paid web searches of an answer.
// Parameters: current is the count of its search items and usage its receipt, which can state
// the searches when the items do not.
func deriveWebSearchInvocationCount(current int, usage *ResponseAPIUsage) int {
	if current > 0 || usage == nil || usage.InputTokensDetails == nil {
		return current
	}
	return usage.InputTokensDetails.WebSearchInvocationCount()
}

// finishedResponseUsage returns the usage of a finished answer. Reported counts are
// kept; a missing one is counted from everything the answer contains (text, reasoning
// and tool calls), which labels the usage as an estimate. Parameters: lg is the
// request logger, response the answer, modelName selects the tokenizer, and
// promptTokens is the admitted prompt. Returns: the usage, never nil.
func finishedResponseUsage(lg glog.Logger, response *ResponseAPIResponse, modelName string, promptTokens int) *model.Usage {
	reported := response.Usage.ToModelUsage()
	if reported == nil {
		reported = &model.Usage{}
	}
	if reported.PromptTokens > 0 && reported.CompletionTokens > 0 {
		return reported
	}
	var visible openai_compatible.VisibleOutput
	if reported.CompletionTokens == 0 {
		visible.Tokens = CountTokenText(responseStreamSnapshotText(response.Output), modelName)
		visible.Reasoning = showsRawReasoning(response.Output)
	}
	if reported.PromptTokens > 0 && visible.Tokens == 0 && reported.TotalTokens == reported.PromptTokens {
		return reported
	}
	usage := openai_compatible.CompleteUsage(lg, *reported, promptTokens, visible, modelName)
	return &usage
}

// showsRawReasoning reports whether an answer contains reasoning text itself. A
// reasoning summary does not count, because it is much shorter than the reasoning.
// Parameters: outputs are the output items. Returns: true for raw reasoning.
func showsRawReasoning(outputs []OutputItem) bool {
	for _, item := range outputs {
		if item.Type != "reasoning" {
			continue
		}
		for _, content := range item.Content {
			if content.Text != "" {
				return true
			}
		}
	}
	return false
}

// readResponsesAnswer reads a buffered Responses answer and records its paid web searches.
// Parameters: c is the request context, resp the provider's answer, promptTokens the admitted
// prompt and modelName the model whose tokenizer applies. Returns: the body, the parsed answer
// and its usage, or the failure of an answer that is an error or cannot be read.
func readResponsesAnswer(c *gin.Context, resp *http.Response, promptTokens int, modelName string) ([]byte, *ResponseAPIResponse, *model.Usage, *model.ErrorWithStatusCode) {
	body, failure := readAnswer(c, resp, "response")
	if failure != nil {
		return nil, nil, nil, failure
	}
	answer := &ResponseAPIResponse{}
	if err := json.Unmarshal(body, answer); err != nil {
		return nil, nil, nil, ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError)
	}
	if answer.Error != nil {
		return nil, nil, nil, &model.ErrorWithStatusCode{Error: *answer.Error, StatusCode: resp.StatusCode}
	}
	recordAnswerWebSearches(c, answer)
	if IsResponseStatusNonTerminal(answer.Status) {
		// An unfinished (queued or in_progress) reply has no authoritative receipt. Usage of
		// the prompt alone would release the reservation before the work completes.
		return body, answer, nonTerminalResponseUsage(c, answer), nil
	}
	return body, answer, finishedResponseUsage(gmw.GetLogger(c), answer, modelName, promptTokens), nil
}

// recordAnswerWebSearches records the paid web searches of a buffered answer for the tool
// charges. Parameters: c is the request context, which can be nil, and answer the answer.
func recordAnswerWebSearches(c *gin.Context, answer *ResponseAPIResponse) {
	recordWebSearchInvocationCount(c, deriveWebSearchInvocationCount(countWebSearchSearchActions(answer.Output), answer.Usage))
}

// ResponseAPIHandler relays a buffered Responses answer to a client of Chat Completions, or of
// the format that the controller renders from it. Parameters: c is the request context, resp the
// answer, promptTokens the admitted prompt and modelName the model whose tokenizer applies.
// Returns: the failure if any, and the usage, which also a failed delivery has.
func ResponseAPIHandler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	_, answer, usage, failure := readResponsesAnswer(c, resp, promptTokens, modelName)
	if failure != nil {
		return failure, nil
	}
	// Surface the upstream Responses id so the controller can record a
	// stateless-client continuation checkpoint against it (ST-022). Internal only;
	// never written to the client body.
	if answer.Id != "" {
		c.Set(ctxkey.ResponseAPIUpstreamID, answer.Id)
	}
	answer.Output = withoutProviderCalls(c, answer.Output)
	chat := ConvertResponseAPIToChatCompletion(answer)
	chat.Model, chat.Usage = modelName, *usage
	for i := range chat.Choices {
		message := &chat.Choices[i].Message
		if i == 0 {
			// Surface the rendered assistant turn so a stateless-client checkpoint can key on
			// the full transcript the client will resend next time (ST-022).
			c.Set(ctxkey.ResponseAPIAssistantMessage, *message)
			if message.Reasoning != nil && *message.Reasoning != "" {
				message.SetReasoningContent(c.Query("reasoning_format"), *message.Reasoning)
			}
		}
		// The client receives the tool names that it submitted.
		toolnamesafe.RestoreToolCallNames(c, message.ToolCalls)
	}

	body, err := json.Marshal(chat)
	if err != nil {
		return ErrorWrapper(err, "marshal_response_body_failed", http.StatusInternalServerError), usage
	}
	rewrite, ok := c.Value(ctxkey.ResponseRewriteHandler).(func(*gin.Context, int, *openai_compatible.SlimTextResponse) error)
	if !ok {
		return writeAnswer(c, resp, "application/json", body), usage
	}
	// The client asked in another format, which the controller renders.
	var slim openai_compatible.SlimTextResponse
	if err = json.Unmarshal(body, &slim); err == nil {
		slim.Usage = *usage // with the counters that never reach a client
		err = rewrite(c, resp.StatusCode, &slim)
	}
	if err != nil {
		// The provider's work is paid even when the answer cannot be delivered.
		return ErrorWrapper(err, "response_rewrite_failed", http.StatusInternalServerError), usage
	}
	return nil, usage
}

// ResponseAPIDirectHandler relays a buffered Responses answer to a client of the same format.
// Parameters and returns are those of ResponseAPIHandler.
func ResponseAPIDirectHandler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	body, answer, usage, failure := readResponsesAnswer(c, resp, promptTokens, modelName)
	if failure != nil {
		return failure, nil
	}
	if failure := writeAnswer(c, resp, "application/json", answer.Usage.restatedBody(body)); failure != nil {
		return failure, usage
	}
	c.Set(ctxkey.ConvertedResponse, *answer)
	return nil, usage
}
