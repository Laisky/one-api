package ollama

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/common/nativeanswer"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/constant"
	"github.com/Laisky/one-api/relay/model"
)

// finishReason maps the end of an answer to Chat's reason. Parameters: response is the
// last event and called tells whether the answer has tool calls. Returns: the reason.
func finishReason(response *ChatResponse, called bool) string {
	switch {
	case response.DoneReason == "length":
		return "length"
	case called:
		return "tool_calls"
	default:
		return constant.StopFinishReason
	}
}

// responseOllama2OpenAI converts a buffered answer. Parameters: c is the request context
// and response the provider answer. Returns: the chat completion with the reported counts.
func responseOllama2OpenAI(c *gin.Context, response *ChatResponse) *openai.TextResponse {
	choice := openai.TextResponseChoice{Message: response.Message.toChat(0)}
	calls := choice.Message.ToolCalls
	openai_compatible.CompleteNativeCalls(calls)
	toolnamesafe.RestoreToolCallNames(c, calls)
	openai_compatible.ApplyReasoningFormat(c, &choice.Message)
	if response.Done {
		choice.FinishReason = finishReason(response, len(calls) > 0)
	}
	fullTextResponse := openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Model:   response.Model,
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: []openai.TextResponseChoice{choice},
		Usage: model.Usage{
			PromptTokens:     response.PromptEvalCount,
			CompletionTokens: response.EvalCount,
			TotalTokens:      response.PromptEvalCount + response.EvalCount,
		},
	}
	return &fullTextResponse
}

// streamResponseOllama2OpenAI converts one stream event to a Chat chunk. Parameters: c is
// the request context, ollamaResponse the event and called the number of tool calls in the
// stream so far, which grows by those of the event. Returns: the chunk.
func streamResponseOllama2OpenAI(c *gin.Context, ollamaResponse *ChatResponse, called *int) *openai.ChatCompletionsStreamResponse {
	choice := openai.ChatCompletionsStreamResponseChoice{Delta: ollamaResponse.Message.toChat(*called)}
	calls := choice.Delta.ToolCalls
	for i := range calls {
		if calls[i].Id == "" { // the client answers the call by its id
			calls[i].Id = "call_" + random.GetUUID()
		}
	}
	toolnamesafe.RestoreToolCallNames(c, calls)
	openai_compatible.ApplyReasoningFormat(c, &choice.Delta)
	*called += len(calls)
	if ollamaResponse.Done {
		choice.FinishReason = new(finishReason(ollamaResponse, *called > 0))
	}
	response := openai.ChatCompletionsStreamResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion.chunk",
		Created: helper.GetTimestamp(),
		Model:   ollamaResponse.Model,
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
	}
	return &response
}

// StreamHandler converts an Ollama stream, one JSON object per line, to Chat Completions
// chunks. Parameters: c is the request context and resp the provider stream. Returns: a
// relay error or nil, and the usage to charge.
func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	var usage model.Usage
	reader := bufio.NewReaderSize(resp.Body, 64*1024)
	common.SetEventStreamHeaders(c)

	var readErr error
	called, ended := 0, false
	for {
		data, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			readErr = err
			break
		}
		if data == "" {
			break
		}
		data = strings.TrimSuffix(strings.TrimSuffix(data, "\n"), "\r")
		if after, ok := strings.CutPrefix(data, "}"); ok {
			data = after + "}"
		}

		var event ChatResponse
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			lg.Error("error unmarshalling stream response", zap.Error(err))
			continue
		}
		ended = ended || event.Done
		if event.PromptEvalCount != 0 || event.EvalCount != 0 {
			usage.PromptTokens = event.PromptEvalCount
			usage.CompletionTokens = event.EvalCount
			usage.TotalTokens = event.PromptEvalCount + event.EvalCount
		}
		nativeanswer.RenderChunk(c, streamResponseOllama2OpenAI(c, &event, &called))
	}
	if failed := nativeanswer.EndStream(c, resp, readErr, ended, &usage); failed != nil {
		return failed, nil
	}
	return nil, &usage
}

func ConvertEmbeddingRequest(request model.GeneralOpenAIRequest) *EmbeddingRequest {
	return &EmbeddingRequest{
		Model: request.Model,
		Input: request.ParseInput(),
		Options: &Options{
			Seed:             int(request.Seed),
			Temperature:      request.Temperature,
			TopP:             request.TopP,
			FrequencyPenalty: request.FrequencyPenalty,
			PresencePenalty:  request.PresencePenalty,
		},
	}
}

// refusal reports a failure that Ollama describes in its answer. Parameters: status is the
// HTTP status of the answer and message Ollama's text. Returns: the error.
func refusal(status int, message string) *model.ErrorWithStatusCode {
	return &model.ErrorWithStatusCode{
		Error:      model.Error{Message: message, Type: model.ErrorTypeOllama, Code: "ollama_error", RawError: errors.New(message)},
		StatusCode: status,
	}
}

// EmbeddingHandler converts an Ollama embedding answer. Parameters: c is the request
// context and resp the provider answer. Returns: any error up to the client's answer,
// whose delivery is not checked, and the usage to charge.
func EmbeddingHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var ollamaResponse EmbeddingResponse
	if failed := nativeanswer.DecodeJSON(resp, &ollamaResponse); failed != nil {
		return failed, nil
	}
	if ollamaResponse.Error != "" {
		return refusal(resp.StatusCode, ollamaResponse.Error), nil
	}
	fullTextResponse := embeddingResponseOllama2OpenAI(&ollamaResponse)
	_ = nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse)
	return nil, &fullTextResponse.Usage
}

func embeddingResponseOllama2OpenAI(response *EmbeddingResponse) *openai.EmbeddingResponse {
	openAIEmbeddingResponse := openai.EmbeddingResponse{
		Object: "list",
		Data:   make([]openai.EmbeddingResponseItem, 0, 1),
		Model:  response.Model,
		Usage:  model.Usage{PromptTokens: response.PromptEvalCount, TotalTokens: response.PromptEvalCount},
	}

	for i, embedding := range response.Embeddings {
		openAIEmbeddingResponse.Data = append(openAIEmbeddingResponse.Data, openai.EmbeddingResponseItem{
			Object:    `embedding`,
			Index:     i,
			Embedding: embedding,
		})
	}
	return &openAIEmbeddingResponse
}

// Handler converts a buffered Ollama answer to a chat completion. Parameters: c is the
// request context and resp the provider answer. Returns: any error up to the client's
// answer, whose delivery is not checked, and the usage to charge.
func Handler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	responseBody, failed := nativeanswer.ReadBody(resp)
	if failed != nil {
		return failed, nil
	}
	gmw.GetLogger(c).Debug("ollama response", zap.ByteString("body", responseBody))
	var ollamaResponse ChatResponse
	if failed = nativeanswer.Decode(responseBody, &ollamaResponse); failed != nil {
		return failed, nil
	}
	if ollamaResponse.Error != "" {
		return refusal(resp.StatusCode, ollamaResponse.Error), nil
	}
	fullTextResponse := responseOllama2OpenAI(c, &ollamaResponse)
	openai.CompleteAnswerUsage(c, fullTextResponse)
	_ = nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse)
	return nil, &fullTextResponse.Usage
}
