package aiproxy

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/common/nativeanswer"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/constant"
	"github.com/Laisky/one-api/relay/model"
)

// https://docs.aiproxy.io/dev/library#使用已经定制好的知识库进行对话问答

func ConvertRequest(request model.GeneralOpenAIRequest) *LibraryRequest {
	query := ""
	if len(request.Messages) != 0 {
		query = request.Messages[len(request.Messages)-1].StringContent()
	}
	return &LibraryRequest{
		Model:  request.Model,
		Stream: request.Stream,
		Query:  query,
	}
}

func aiProxyDocuments2Markdown(documents []LibraryDocument) string {
	if len(documents) == 0 {
		return ""
	}
	content := "\n\nReference Documents:\n"
	for i, document := range documents {
		content += fmt.Sprintf("%d. [%s](%s)\n", i+1, document.Title, document.URL)
	}
	return content
}

func responseAIProxyLibrary2OpenAI(c *gin.Context, response *LibraryResponse) *openai.TextResponse {
	content := response.Answer + aiProxyDocuments2Markdown(response.Documents)
	choice := openai.TextResponseChoice{
		Index: 0,
		Message: model.Message{
			Role:    "assistant",
			Content: content,
		},
		FinishReason: "stop",
	}
	fullTextResponse := openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: []openai.TextResponseChoice{choice},
	}
	return &fullTextResponse
}

func documentsAIProxyLibrary(c *gin.Context, documents []LibraryDocument) *openai.ChatCompletionsStreamResponse {
	var choice openai.ChatCompletionsStreamResponseChoice
	choice.Delta.Content = aiProxyDocuments2Markdown(documents)
	choice.FinishReason = &constant.StopFinishReason
	return &openai.ChatCompletionsStreamResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion.chunk",
		Created: helper.GetTimestamp(),
		Model:   "",
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
	}
}

func streamResponseAIProxyLibrary2OpenAI(c *gin.Context, response *LibraryStreamResponse) *openai.ChatCompletionsStreamResponse {
	var choice openai.ChatCompletionsStreamResponseChoice
	choice.Delta.Content = response.Content
	return &openai.ChatCompletionsStreamResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion.chunk",
		Created: helper.GetTimestamp(),
		Model:   response.Model,
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
	}
}

// StreamHandler relays a library stream as chat chunks. The library reports no usage,
// so the answer's text is counted and labeled as an estimate. Parameters: c is the
// request context, resp the library's stream, promptTokens the admitted prompt and
// modelName the tokenizer's model. Returns: any error and the estimated usage.
func StreamHandler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	var answer strings.Builder
	var documents []LibraryDocument
	finished := false
	readErr := nativeanswer.RelayEvents(c, resp.Body, func(event *LibraryStreamResponse) *openai.ChatCompletionsStreamResponse {
		if len(event.Documents) != 0 {
			documents = event.Documents
		}
		finished = finished || event.Finish
		answer.WriteString(event.Content)
		return streamResponseAIProxyLibrary2OpenAI(c, event)
	})

	usage := openai.ResponseText2Usage(answer.String(), modelName, promptTokens)
	if readErr != nil {
		if err := resp.Body.Close(); err != nil {
			gmw.GetLogger(c).Warn("error reading stream response", zap.String("error", logger.Redact(readErr)))
			return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), nil
		}
		return openai.ErrorWrapper(readErr, "read_stream_failed", http.StatusInternalServerError), usage
	}
	nativeanswer.RenderChunk(c, documentsAIProxyLibrary(c, documents))
	if failed := nativeanswer.EndStream(c, resp, nil, finished, usage); failed != nil {
		return failed, nil
	}
	return nil, usage
}

// Handler relays a complete library answer as a chat completion. The library reports
// no usage, so the answer's text is counted and labeled as an estimate. Parameters: c
// is the request context, resp the library's answer, promptTokens the admitted prompt
// and modelName the tokenizer's model. Returns: any error and the estimated usage.
func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	var answer LibraryResponse
	if failed := nativeanswer.ReadJSON(resp, &answer); failed != nil {
		return failed, nil
	}
	if answer.ErrCode != 0 {
		// The errCode envelope is AIProxy's answer, so the error is provider-marked.
		return model.NewUpstreamError(resp.StatusCode, answer.Message, model.ErrorType(strconv.Itoa(answer.ErrCode)), answer.ErrCode), nil
	}
	fullTextResponse := responseAIProxyLibrary2OpenAI(c, &answer)
	fullTextResponse.Usage = *openai.ResponseText2Usage(answer.Answer, modelName, promptTokens)
	return nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse), &fullTextResponse.Usage
}
