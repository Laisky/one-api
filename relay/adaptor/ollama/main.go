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

func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	var usage model.Usage
	reader := bufio.NewReaderSize(resp.Body, 64*1024)

	common.SetEventStreamHeaders(c)

	var streamErr error
	called, providerEnded := 0, false
	for {
		data, readErr := reader.ReadString('\n')
		if readErr != nil {
			if readErr == io.EOF {
				if data == "" {
					break
				}
			} else {
				streamErr = readErr
				break
			}
		}

		data = strings.TrimSuffix(data, "\n")
		data = strings.TrimSuffix(data, "\r")
		if after, ok := strings.CutPrefix(data, "}"); ok {
			data = after + "}"
		}

		var ollamaResponse ChatResponse
		err := json.Unmarshal([]byte(data), &ollamaResponse)
		if err != nil {
			lg.Error("error unmarshalling stream response", zap.Error(err))
			continue
		}

		providerEnded = providerEnded || ollamaResponse.Done
		if ollamaResponse.PromptEvalCount != 0 || ollamaResponse.EvalCount != 0 {
			usage.PromptTokens = ollamaResponse.PromptEvalCount
			usage.CompletionTokens = ollamaResponse.EvalCount
			usage.TotalTokens = ollamaResponse.PromptEvalCount + ollamaResponse.EvalCount
		}

		response := streamResponseOllama2OpenAI(c, &ollamaResponse, &called)
		err = openai_compatible.RenderStreamChunkWithBridge(c, response)
		if err != nil {
			lg.Error("error rendering response", zap.Error(err))
		}

		if readErr == io.EOF {
			break
		}
	}

	if streamErr != nil {
		lg.Error("error reading stream", zap.Error(streamErr))
	}
	// A read error or EOF before the provider's end event is an interruption;
	// report it so a Claude client never sees the stream as complete.
	if streamErr != nil || !providerEnded {
		openai_compatible.MarkStreamInterrupted(c)
	}

	openai_compatible.FinalizeStreamWithBridge(c, &usage)

	err := resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(err, "close_response_body_failed", http.StatusInternalServerError), nil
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

func EmbeddingHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var ollamaResponse EmbeddingResponse
	err := json.NewDecoder(resp.Body).Decode(&ollamaResponse)
	if err != nil {
		return openai.ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}

	err = resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(err, "close_response_body_failed", http.StatusInternalServerError), nil
	}

	if ollamaResponse.Error != "" {
		return &model.ErrorWithStatusCode{
			Error: model.Error{
				Message:  ollamaResponse.Error,
				Type:     model.ErrorTypeOllama,
				Param:    "",
				Code:     "ollama_error",
				RawError: errors.New(ollamaResponse.Error),
			},
			StatusCode: resp.StatusCode,
		}, nil
	}

	fullTextResponse := embeddingResponseOllama2OpenAI(&ollamaResponse)
	jsonResponse, err := json.Marshal(fullTextResponse)
	if err != nil {
		return openai.ErrorWrapper(err, "marshal_response_body_failed", http.StatusInternalServerError), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, err = c.Writer.Write(jsonResponse)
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

func Handler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var ollamaResponse ChatResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return openai.ErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError), nil
	}
	gmw.GetLogger(c).Debug("ollama response", zap.ByteString("body", responseBody))
	err = resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(err, "close_response_body_failed", http.StatusInternalServerError), nil
	}
	err = json.Unmarshal(responseBody, &ollamaResponse)
	if err != nil {
		return openai.ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}
	if ollamaResponse.Error != "" {
		return &model.ErrorWithStatusCode{
			Error: model.Error{
				Message:  ollamaResponse.Error,
				Type:     model.ErrorTypeOllama,
				Param:    "",
				Code:     "ollama_error",
				RawError: errors.New(ollamaResponse.Error),
			},
			StatusCode: resp.StatusCode,
		}, nil
	}
	fullTextResponse := responseOllama2OpenAI(c, &ollamaResponse)
	openai.CompleteAnswerUsage(c, fullTextResponse)
	jsonResponse, err := json.Marshal(fullTextResponse)
	if err != nil {
		return openai.ErrorWrapper(err, "marshal_response_body_failed", http.StatusInternalServerError), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, err = c.Writer.Write(jsonResponse)
	return nil, &fullTextResponse.Usage
}
