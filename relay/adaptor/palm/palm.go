package palm

import (
	"io"
	"net/http"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/common/nativeanswer"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/constant"
	"github.com/Laisky/one-api/relay/model"
)

// https://developers.generativeai.google/api/rest/generativelanguage/models/generateMessage#request-body
// https://developers.generativeai.google/api/rest/generativelanguage/models/generateMessage#response-body

func ConvertRequest(textRequest model.GeneralOpenAIRequest) *ChatRequest {
	palmRequest := ChatRequest{
		Prompt: Prompt{
			Messages: make([]ChatMessage, 0, len(textRequest.Messages)),
		},
		Temperature: textRequest.Temperature,
		TopP:        textRequest.TopP,
	}
	if textRequest.TopK != nil {
		palmRequest.TopK = *textRequest.TopK
	}

	if textRequest.N != nil {
		palmRequest.CandidateCount = *textRequest.N
	} else {
		palmRequest.CandidateCount = 1
	}

	for _, message := range textRequest.Messages {
		palmMessage := ChatMessage{
			Content: message.StringContent(),
		}
		if message.Role == "user" {
			palmMessage.Author = "0"
		} else {
			palmMessage.Author = "1"
		}
		palmRequest.Prompt.Messages = append(palmRequest.Prompt.Messages, palmMessage)
	}
	return &palmRequest
}

func responsePaLM2OpenAI(response *ChatResponse) *openai.TextResponse {
	fullTextResponse := openai.TextResponse{
		Choices: make([]openai.TextResponseChoice, 0, len(response.Candidates)),
	}
	for i, candidate := range response.Candidates {
		choice := openai.TextResponseChoice{
			Index: i,
			Message: model.Message{
				Role:    "assistant",
				Content: candidate.Content,
			},
			FinishReason: "stop",
		}
		fullTextResponse.Choices = append(fullTextResponse.Choices, choice)
	}
	return &fullTextResponse
}

func streamResponsePaLM2OpenAI(palmResponse *ChatResponse) *openai.ChatCompletionsStreamResponse {
	var choice openai.ChatCompletionsStreamResponseChoice
	if len(palmResponse.Candidates) > 0 {
		choice.Delta.Content = palmResponse.Candidates[0].Content
	}
	choice.FinishReason = &constant.StopFinishReason
	var response openai.ChatCompletionsStreamResponse
	response.Object = "chat.completion.chunk"
	response.Model = "palm2"
	response.Choices = []openai.ChatCompletionsStreamResponseChoice{choice}
	return &response
}

func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, string) {
	lg := gmw.GetLogger(c)
	responseText := ""
	responseId := tracing.GenerateChatCompletionID(c)
	createdTime := helper.GetTimestamp()

	common.SetEventStreamHeaders(c)

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		if closeErr := resp.Body.Close(); closeErr != nil {
			lg.Error("error reading stream response", zap.Error(err))
			return openai.ErrorWrapper(errors.WithStack(closeErr), "close_response_body_failed", http.StatusInternalServerError), ""
		}
		return openai.ErrorWrapper(errors.WithStack(err), "read_response_body_failed", http.StatusInternalServerError), ""
	}

	err = resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), ""
	}

	var palmResponse ChatResponse
	if failed := nativeanswer.Decode(responseBody, &palmResponse); failed != nil {
		return failed, ""
	}

	fullTextResponse := streamResponsePaLM2OpenAI(&palmResponse)
	fullTextResponse.Id = responseId
	fullTextResponse.Created = createdTime
	if len(palmResponse.Candidates) > 0 {
		responseText = palmResponse.Candidates[0].Content
	} else {
		// A body without candidates (e.g. a JSON error) is not an answer;
		// report it so a Claude client never sees the stream as complete.
		openai_compatible.MarkStreamInterrupted(c)
	}

	nativeanswer.RenderChunk(c, fullTextResponse)
	openai_compatible.FinalizeStreamWithBridge(c, nil)

	return nil, responseText
}

// Handler converts a buffered PaLM answer to a chat completion. PaLM reports no usage, so
// the text is counted and labeled as an estimate. Parameters: c is the request context,
// resp the provider answer, promptTokens the admitted prompt and modelName the tokenizer's
// model. Returns: any error and the estimated usage.
func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	var palmResponse ChatResponse
	if failed := nativeanswer.ReadJSON(resp, &palmResponse); failed != nil {
		return failed, nil
	}
	if palmResponse.Error.Code != 0 || len(palmResponse.Candidates) == 0 {
		// The error envelope (or the missing candidates) is PaLM's answer, so
		// the error is provider-marked.
		return model.NewUpstreamError(resp.StatusCode, palmResponse.Error.Message,
			model.ErrorType(palmResponse.Error.Status), palmResponse.Error.Code), nil
	}
	fullTextResponse := responsePaLM2OpenAI(&palmResponse)
	fullTextResponse.Model = modelName
	fullTextResponse.Usage = *openai.ResponseText2Usage(palmResponse.Candidates[0].Content, modelName, promptTokens)
	return nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse), &fullTextResponse.Usage
}
