package coze

import (
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/conv"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/common/nativeanswer"
	"github.com/Laisky/one-api/relay/adaptor/coze/constant/messagetype"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/model"
)

// https://www.coze.com/open

func ConvertRequest(textRequest model.GeneralOpenAIRequest) *Request {
	cozeRequest := Request{
		Stream: textRequest.Stream,
		User:   textRequest.User,
		BotId:  strings.TrimPrefix(textRequest.Model, "bot-"),
	}
	for i, message := range textRequest.Messages {
		if i == len(textRequest.Messages)-1 {
			cozeRequest.Query = message.StringContent()
			continue
		}
		cozeMessage := Message{
			Role:    message.Role,
			Content: message.StringContent(),
		}
		cozeRequest.ChatHistory = append(cozeRequest.ChatHistory, cozeMessage)
	}
	return &cozeRequest
}

// StreamResponseCoze2OpenAI converts one stream event to a Chat chunk. Coze reports no stop
// reason, so the chunk carries an empty one. Parameters: cozeResponse is the event. Returns:
// the chunk, or nil for a message that is not part of the answer.
func StreamResponseCoze2OpenAI(cozeResponse *StreamResponse) *openai.ChatCompletionsStreamResponse {
	choice := openai.ChatCompletionsStreamResponseChoice{FinishReason: new("")}
	choice.Delta.Role = "assistant"
	if cozeResponse.Message != nil {
		if cozeResponse.Message.Type != messagetype.Answer {
			return nil
		}
		choice.Delta.Content = cozeResponse.Message.Content
	}
	return &openai.ChatCompletionsStreamResponse{
		Id:      cozeResponse.ConversationId,
		Object:  "chat.completion.chunk",
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
	}
}

// ResponseCoze2OpenAI converts a buffered answer to a chat completion. Parameters: c is the
// request context and cozeResponse the provider answer. Returns: the completion with the
// first answer message.
func ResponseCoze2OpenAI(c *gin.Context, cozeResponse *Response) *openai.TextResponse {
	var responseText string
	for _, message := range cozeResponse.Messages {
		if message.Type == messagetype.Answer {
			responseText = message.Content
			break
		}
	}
	return &openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Model:   "coze-bot",
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: []openai.TextResponseChoice{{
			Message:      model.Message{Role: "assistant", Content: responseText},
			FinishReason: "stop",
		}},
	}
}

// StreamHandler converts a Coze stream to Chat Completions chunks. Parameters: c is the
// request context and resp the provider stream. Returns: a relay error or nil, and the
// text of the answer, nil when the stream could not be closed.
func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *string) {
	var responseText string
	createdTime := helper.GetTimestamp()
	ended := false
	readErr := nativeanswer.RelayEvents(c, resp.Body, func(event *StreamResponse) *openai.ChatCompletionsStreamResponse {
		ended = ended || event.Event == "done"
		chunk := StreamResponseCoze2OpenAI(event)
		if chunk == nil {
			return nil
		}
		responseText += conv.AsString(chunk.Choices[0].Delta.Content)
		chunk.Created = createdTime
		return chunk
	})
	if failed := nativeanswer.EndStream(c, resp, readErr, ended, nil); failed != nil {
		return failed, nil
	}
	return nil, &responseText
}

// Handler converts a buffered Coze answer to a chat completion. Parameters: c is the
// request context, resp the provider answer, and promptTokens and modelName describe the
// request for the estimated usage. Returns: any error, and the text of the answer, nil
// when Coze refused the request or its answer was lost.
func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *string) {
	var cozeResponse Response
	if failed := nativeanswer.ReadJSON(resp, &cozeResponse); failed != nil {
		return failed, nil
	}
	if cozeResponse.Code != 0 {
		return &model.ErrorWithStatusCode{
			Error: model.Error{
				Message:  cozeResponse.Msg,
				Code:     cozeResponse.Code,
				RawError: errors.New(cozeResponse.Msg),
			},
			StatusCode: resp.StatusCode,
		}, nil
	}
	fullTextResponse := ResponseCoze2OpenAI(c, &cozeResponse)
	fullTextResponse.Model = modelName
	responseText := fullTextResponse.Choices[0].Message.StringContent()
	fullTextResponse.Usage = *openai.ResponseText2Usage(responseText, modelName, promptTokens)
	return nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse), &responseText
}
