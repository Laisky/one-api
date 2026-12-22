package ali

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
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// https://help.aliyun.com/document_detail/613695.html?spm=a2c4g.2399480.0.0.1adb778fAdzP9w#341800c0f8w0r

const EnableSearchModelSuffix = "-internet"

func ConvertRequest(request model.GeneralOpenAIRequest) *ChatRequest {
	messages := make([]Message, 0, len(request.Messages))
	for i := 0; i < len(request.Messages); i++ {
		message := request.Messages[i]
		messages = append(messages, Message{
			Content: message.StringContent(),
			Role:    strings.ToLower(message.Role),
		})
	}
	enableSearch := false
	aliModel := request.Model
	if strings.HasSuffix(aliModel, EnableSearchModelSuffix) {
		enableSearch = true
		aliModel = strings.TrimSuffix(aliModel, EnableSearchModelSuffix)
	}
	request.TopP = helper.Float64PtrMax(request.TopP, 0.9999)
	chatRequest := &ChatRequest{
		Model: aliModel,
		Input: Input{
			Messages: messages,
		},
		Parameters: Parameters{
			EnableSearch:      enableSearch,
			IncrementalOutput: request.Stream,
			Seed:              uint64(request.Seed),
			MaxTokens:         request.MaxTokens,
			Temperature:       request.Temperature,
			TopP:              request.TopP,
			TopK:              request.TopK,
			ResultFormat:      "message",
			Tools:             request.Tools,
		},
	}
	if chatRequest.Parameters.MaxTokens == 0 {
		chatRequest.Parameters.MaxTokens = request.FallbackMaxTokens()
	}
	return chatRequest
}

// ConvertEmbeddingRequest converts an OpenAI embeddings request to the
// DashScope text-embedding body. The endpoint accepts only text, so any
// non-string input (media objects, token IDs) is refused instead of being
// silently dropped, which would embed and bill a different input than the
// client sent. Parameters: request is the mapped request. It returns the
// DashScope request or a validation error.
func ConvertEmbeddingRequest(request model.GeneralOpenAIRequest) (*EmbeddingRequest, error) {
	var texts []string
	switch input := request.Input.(type) {
	case string:
		texts = []string{input}
	case []string:
		texts = input
	case []any:
		texts = make([]string, 0, len(input))
		for _, item := range input {
			text, ok := item.(string)
			if !ok {
				return nil, errors.New("ali embedding input validation failed: the DashScope text-embedding endpoint accepts only strings")
			}
			texts = append(texts, text)
		}
	default:
		return nil, errors.New("ali embedding input validation failed: input must be a string or an array of strings")
	}
	return &EmbeddingRequest{
		Model: request.Model,
		Input: struct {
			Texts []string `json:"texts"`
		}{
			Texts: texts,
		},
	}, nil
}

func ConvertImageRequest(request model.ImageRequest) *ImageRequest {
	var imageRequest ImageRequest
	imageRequest.Input.Prompt = request.Prompt
	imageRequest.Model = request.Model
	imageRequest.Parameters.Size = strings.Replace(request.Size, "x", "*", -1)
	imageRequest.Parameters.N = request.N
	if request.ResponseFormat != nil {
		imageRequest.ResponseFormat = *request.ResponseFormat
	}

	return &imageRequest
}

func EmbeddingHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var aliResponse EmbeddingResponse
	err := json.NewDecoder(resp.Body).Decode(&aliResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}

	err = resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), nil
	}

	if aliResponse.Code != "" {
		// The provider reported the failure, so keep its fields and mark the
		// error FromUpstream (a provider "one_api_error" code is not ours).
		return model.NewUpstreamError(resp.StatusCode, aliResponse.Message, model.ErrorType(aliResponse.Code), aliResponse.Code,
			model.WithUpstreamErrorParam(aliResponse.RequestId)), nil
	}
	requestModel := c.GetString(ctxkey.RequestModel)
	fullTextResponse := embeddingResponseAli2OpenAI(&aliResponse)
	fullTextResponse.Model = requestModel
	jsonResponse, err := json.Marshal(fullTextResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "marshal_response_body_failed", http.StatusInternalServerError), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, err = c.Writer.Write(jsonResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "write_response_body_failed", http.StatusInternalServerError), &fullTextResponse.Usage
	}
	return nil, &fullTextResponse.Usage
}

func embeddingResponseAli2OpenAI(response *EmbeddingResponse) *openai.EmbeddingResponse {
	openAIEmbeddingResponse := openai.EmbeddingResponse{
		Object: "list",
		Data:   make([]openai.EmbeddingResponseItem, 0, len(response.Output.Embeddings)),
		Model:  "text-embedding-v1",
		// DashScope text-embedding reports only total_tokens, which counts the
		// input; without prompt_tokens settlement saw no billable usage.
		Usage: model.Usage{PromptTokens: response.Usage.TotalTokens, TotalTokens: response.Usage.TotalTokens},
	}

	for _, item := range response.Output.Embeddings {
		openAIEmbeddingResponse.Data = append(openAIEmbeddingResponse.Data, openai.EmbeddingResponseItem{
			Object:    `embedding`,
			Index:     item.TextIndex,
			Embedding: item.Embedding,
		})
	}
	return &openAIEmbeddingResponse
}

// applyAliStreamUsage updates the running billing usage snapshot from a streamed
// DashScope chunk, preserving PromptTokens as the full input count and forwarding
// any context-cache hit count into PromptTokensDetails.CachedTokens.
func applyAliStreamUsage(usage *model.Usage, aliUsage Usage) {
	usage.PromptTokens = aliUsage.InputTokens
	usage.CompletionTokens = aliUsage.OutputTokens
	usage.TotalTokens = aliUsage.InputTokens + aliUsage.OutputTokens
	if cached := aliCachedTokens(aliUsage); cached > 0 {
		if usage.PromptTokensDetails == nil {
			usage.PromptTokensDetails = &model.UsagePromptTokensDetails{}
		}
		usage.PromptTokensDetails.CachedTokens = cached
	}
}

// aliCachedTokens returns the number of input tokens served from DashScope's
// context cache. DashScope text models report this under
// usage.prompt_tokens_details.cached_tokens, while the multimodal (qwen-vl)
// shape reports it as a top-level usage.cached_tokens. The cached count is part
// of InputTokens (not a separate bucket), so PromptTokens stays the full input.
func aliCachedTokens(usage Usage) int {
	if usage.PromptTokensDetails != nil && usage.PromptTokensDetails.CachedTokens > 0 {
		return usage.PromptTokensDetails.CachedTokens
	}
	return usage.CachedTokens
}

func responseAli2OpenAI(response *ChatResponse) *openai.TextResponse {
	usage := model.Usage{
		PromptTokens:     response.Usage.InputTokens,
		CompletionTokens: response.Usage.OutputTokens,
		TotalTokens:      response.Usage.InputTokens + response.Usage.OutputTokens,
	}
	if cached := aliCachedTokens(response.Usage); cached > 0 {
		usage.PromptTokensDetails = &model.UsagePromptTokensDetails{
			CachedTokens: cached,
		}
	}
	fullTextResponse := openai.TextResponse{
		Id:      response.RequestId,
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: response.Output.Choices,
		Usage:   usage,
	}
	return &fullTextResponse
}

// aliStreamEnded reports whether a DashScope stream event is the final one:
// its choice carries a finish_reason other than DashScope's "null"
// placeholder. Parameters: aliResponse is the parsed event. Returns: true for
// the final event.
func aliStreamEnded(aliResponse *ChatResponse) bool {
	if len(aliResponse.Output.Choices) == 0 {
		return false
	}
	reason := aliResponse.Output.Choices[0].FinishReason
	return reason != "" && reason != "null"
}

func streamResponseAli2OpenAI(aliResponse *ChatResponse) *openai.ChatCompletionsStreamResponse {
	if len(aliResponse.Output.Choices) == 0 {
		return nil
	}
	aliChoice := aliResponse.Output.Choices[0]
	var choice openai.ChatCompletionsStreamResponseChoice
	choice.Delta = aliChoice.Message
	if aliChoice.FinishReason != "null" {
		finishReason := aliChoice.FinishReason
		choice.FinishReason = &finishReason
	}
	response := openai.ChatCompletionsStreamResponse{
		Id:      aliResponse.RequestId,
		Object:  "chat.completion.chunk",
		Created: helper.GetTimestamp(),
		Model:   "qwen",
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
	}
	return &response
}

func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var usage model.Usage
	lg := gmw.GetLogger(c)
	lineReader := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)

	common.SetEventStreamHeaders(c)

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
			var aliResponse ChatResponse
			if err := json.NewDecoder(line.Large).Decode(&aliResponse); err != nil {
				lg.Error("error unmarshalling oversized stream response", zap.Error(err))
				continue
			}
			providerEnded = providerEnded || aliStreamEnded(&aliResponse)
			if aliResponse.Usage.InputTokens != 0 || aliResponse.Usage.OutputTokens != 0 {
				applyAliStreamUsage(&usage, aliResponse.Usage)
			}
			response := streamResponseAli2OpenAI(&aliResponse)
			if response == nil {
				continue
			}
			response.Model = openai_compatible.ResponseModelName(c, response.Model)
			if err := openai_compatible.RenderStreamChunkWithBridge(c, response); err != nil {
				lg.Error("error rendering response: ", zap.Error(err))
			}
			continue
		}

		data := line.Text()
		if len(data) < 5 || data[:5] != "data:" {
			continue
		}
		data = data[5:]

		var aliResponse ChatResponse
		err = json.Unmarshal([]byte(data), &aliResponse)
		if err != nil {
			lg.Error("error unmarshalling stream response: ", zap.Error(err))
			continue
		}
		providerEnded = providerEnded || aliStreamEnded(&aliResponse)
		if aliResponse.Usage.InputTokens != 0 || aliResponse.Usage.OutputTokens != 0 {
			applyAliStreamUsage(&usage, aliResponse.Usage)
		}
		response := streamResponseAli2OpenAI(&aliResponse)
		if response == nil {
			continue
		}
		response.Model = openai_compatible.ResponseModelName(c, response.Model)
		err = openai_compatible.RenderStreamChunkWithBridge(c, response)
		if err != nil {
			lg.Error("error rendering response: ", zap.Error(err))
		}
	}

	if streamErr != nil {
		lg.Error("error reading stream: ", zap.Error(streamErr))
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

func Handler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	var aliResponse ChatResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "read_response_body_failed", http.StatusInternalServerError), nil
	}
	err = resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), nil
	}
	lg.Debug("received Ali upstream response",
		zap.Int("status_code", resp.StatusCode),
		zap.Int("response_bytes", len(responseBody)),
	)
	err = json.Unmarshal(responseBody, &aliResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}
	if aliResponse.Code != "" {
		// The provider reported the failure, so keep its fields and mark the
		// error FromUpstream (a provider "one_api_error" code is not ours).
		return model.NewUpstreamError(resp.StatusCode, aliResponse.Message, model.ErrorType(aliResponse.Code), aliResponse.Code,
			model.WithUpstreamErrorParam(aliResponse.RequestId)), nil
	}
	fullTextResponse := responseAli2OpenAI(&aliResponse)
	fullTextResponse.Model = openai_compatible.ResponseModelName(c, "qwen")
	openai.CompleteAnswerUsage(c, fullTextResponse)
	jsonResponse, err := json.Marshal(fullTextResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "marshal_response_body_failed", http.StatusInternalServerError), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, err = c.Writer.Write(jsonResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "write_response_body_failed", http.StatusInternalServerError), &fullTextResponse.Usage
	}
	return nil, &fullTextResponse.Usage
}
