package cohere

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// WebSearchConnector is the default web search connector configuration for Cohere models.
// It enables web search capabilities when the "-internet" suffix is used with model names.
var WebSearchConnector = Connector{ID: "web-search"}

func stopReasonCohere2OpenAI(reason *string) string {
	if reason == nil {
		return ""
	}
	switch *reason {
	case "COMPLETE":
		return "stop"
	default:
		return *reason
	}
}

// legacyNorthModelIDs maps historical gateway spellings of Cohere North models,
// which administrators may still reference in channel model mappings, to the
// model IDs Cohere publishes. Both spellings share one catalog configuration,
// so billing (keyed by the mapped name) is unchanged by the rewrite.
var legacyNorthModelIDs = map[string]string{
	"north-mini-code-1-0":       "north-mini-code-1.0",
	"north-small-translate-1-0": "north-small-translate-1.0",
}

// upstreamModelID returns the model ID Cohere expects on the wire for modelID.
// Parameter modelID is the mapped gateway model name. It returns the published
// dotted ID for a retained legacy North spelling and modelID unchanged otherwise.
func upstreamModelID(modelID string) string {
	if canonical, ok := legacyNorthModelIDs[modelID]; ok {
		return canonical
	}
	return modelID
}

// ConvertRequest converts a Chat request into Cohere's native v1 chat payload.
// Parameter textRequest is the mapped request (its Model is the gateway name).
// It returns the payload whose model is the provider's published model ID.
func ConvertRequest(textRequest model.GeneralOpenAIRequest) *Request {
	cohereRequest := Request{
		Model:            textRequest.Model,
		Message:          "",
		MaxTokens:        textRequest.MaxTokens,
		Temperature:      textRequest.Temperature,
		P:                textRequest.TopP,
		K:                textRequest.TopK,
		Stream:           textRequest.Stream,
		FrequencyPenalty: textRequest.FrequencyPenalty,
		PresencePenalty:  textRequest.PresencePenalty,
		Seed:             int(textRequest.Seed),
	}
	if cohereRequest.MaxTokens == 0 {
		cohereRequest.MaxTokens = textRequest.FallbackMaxTokens()
	}
	if cohereRequest.Model == "" {
		cohereRequest.Model = "command-r"
	}
	if strings.HasSuffix(cohereRequest.Model, "-internet") {
		cohereRequest.Model = strings.TrimSuffix(cohereRequest.Model, "-internet")
		cohereRequest.Connectors = append(cohereRequest.Connectors, WebSearchConnector)
	}
	cohereRequest.Model = upstreamModelID(cohereRequest.Model)
	for _, message := range textRequest.Messages {
		if message.Role == "user" {
			cohereRequest.Message = message.StringContent()
		} else {
			var role string
			switch message.Role {
			case "assistant":
				role = "CHATBOT"
			case "system":
				role = "SYSTEM"
			default:
				role = "USER"
			}
			cohereRequest.ChatHistory = append(cohereRequest.ChatHistory, ChatMessage{
				Role:    role,
				Message: message.StringContent(),
			})
		}
	}
	return &cohereRequest
}

func StreamResponseCohere2OpenAI(cohereResponse *StreamResponse) (*openai.ChatCompletionsStreamResponse, *Response) {
	var response *Response
	var responseText string
	var finishReason string

	switch cohereResponse.EventType {
	case "stream-start":
		return nil, nil
	case "text-generation":
		responseText += cohereResponse.Text
	case "stream-end":
		usage := cohereResponse.Response.Meta.Tokens
		response = &Response{
			Meta: Meta{
				Tokens: Usage{
					InputTokens:  usage.InputTokens,
					OutputTokens: usage.OutputTokens,
				},
			},
		}
		if reason := cohereResponse.Response.FinishReason; reason != nil {
			finishReason = *reason
		}
	default:
		return nil, nil
	}

	var choice openai.ChatCompletionsStreamResponseChoice
	choice.Delta.Content = responseText
	choice.Delta.Role = "assistant"
	if finishReason != "" {
		choice.FinishReason = &finishReason
	}
	var openaiResponse openai.ChatCompletionsStreamResponse
	openaiResponse.Object = "chat.completion.chunk"
	openaiResponse.Choices = []openai.ChatCompletionsStreamResponseChoice{choice}
	return &openaiResponse, response
}

func ResponseCohere2OpenAI(c *gin.Context, cohereResponse *Response) *openai.TextResponse {
	choice := openai.TextResponseChoice{
		Index: 0,
		Message: model.Message{
			Role:    "assistant",
			Content: cohereResponse.Text,
			Name:    nil,
		},
		FinishReason: stopReasonCohere2OpenAI(cohereResponse.FinishReason),
	}
	fullTextResponse := openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Model:   "model",
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: []openai.TextResponseChoice{choice},
	}
	return &fullTextResponse
}

func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	createdTime := helper.GetTimestamp()
	lg := gmw.GetLogger(c)
	lineReader := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)

	common.SetEventStreamHeaders(c)
	var usage model.Usage

	var streamErr error
	providerEnded := false
	for {
		line, err := lineReader.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}

			streamErr = err
			break
		}

		if line.Oversized {
			var cohereResponse StreamResponse
			if err := json.NewDecoder(line.Large).Decode(&cohereResponse); err != nil {
				lg.Error("error unmarshalling oversized stream response", zap.Error(err))
				continue
			}

			providerEnded = providerEnded || cohereResponse.EventType == "stream-end"
			response, meta := StreamResponseCohere2OpenAI(&cohereResponse)
			if meta != nil {
				usage.PromptTokens += meta.Meta.Tokens.InputTokens
				usage.CompletionTokens += meta.Meta.Tokens.OutputTokens
				usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
				continue
			}
			if response == nil {
				continue
			}

			response.Id = tracing.GenerateChatCompletionID(c)
			response.Model = c.GetString(ctxkey.RequestModel)
			response.Created = createdTime

			if err := openai_compatible.RenderStreamChunkWithBridge(c, response); err != nil {
				lg.Error("error rendering response", zap.Error(err))
			}
			continue
		}

		data := line.Text()
		data = strings.TrimSuffix(data, "\r")

		var cohereResponse StreamResponse
		err = json.Unmarshal([]byte(data), &cohereResponse)
		if err != nil {
			lg.Error("error unmarshalling stream response", zap.Error(err))
			continue
		}

		providerEnded = providerEnded || cohereResponse.EventType == "stream-end"
		response, meta := StreamResponseCohere2OpenAI(&cohereResponse)
		if meta != nil {
			usage.PromptTokens += meta.Meta.Tokens.InputTokens
			usage.CompletionTokens += meta.Meta.Tokens.OutputTokens
			usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
			continue
		}
		if response == nil {
			continue
		}

		response.Id = tracing.GenerateChatCompletionID(c)
		response.Model = c.GetString(ctxkey.RequestModel)
		response.Created = createdTime

		err = openai_compatible.RenderStreamChunkWithBridge(c, response)
		if err != nil {
			lg.Error("error rendering response", zap.Error(err))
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
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), nil
	}

	return nil, &usage
}

func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "read_response_body_failed", http.StatusInternalServerError), nil
	}
	err = resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), nil
	}
	var cohereResponse Response
	err = json.Unmarshal(responseBody, &cohereResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}
	if cohereResponse.ResponseID == "" {
		// Cohere's answer carries no response: its message describes the
		// provider's failure, so the error is provider-marked.
		return model.NewUpstreamError(resp.StatusCode, cohereResponse.Message,
			model.ErrorType(cohereResponse.Message), resp.StatusCode), nil
	}
	fullTextResponse := ResponseCohere2OpenAI(c, &cohereResponse)
	fullTextResponse.Model = modelName
	fullTextResponse.Usage = model.Usage{
		PromptTokens:     cohereResponse.Meta.Tokens.InputTokens,
		CompletionTokens: cohereResponse.Meta.Tokens.OutputTokens,
		TotalTokens:      cohereResponse.Meta.Tokens.InputTokens + cohereResponse.Meta.Tokens.OutputTokens,
	}
	openai.CompleteAnswerUsage(c, fullTextResponse)
	usage := fullTextResponse.Usage
	jsonResponse, err := json.Marshal(fullTextResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "marshal_response_body_failed", http.StatusInternalServerError), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	if _, err = c.Writer.Write(jsonResponse); err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "write_response_body_failed", http.StatusInternalServerError), &usage
	}
	return nil, &usage
}
