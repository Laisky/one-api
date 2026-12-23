package zhipu

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/helper"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor/common/nativeanswer"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/constant"
	"github.com/Laisky/one-api/relay/model"
)

// https://open.bigmodel.cn/doc/api#chatglm_std
// chatglm_std, chatglm_lite
// https://open.bigmodel.cn/api/paas/v3/model-api/chatglm_std/invoke
// https://open.bigmodel.cn/api/paas/v3/model-api/chatglm_std/sse-invoke

var zhipuTokens sync.Map
var expSeconds int64 = 24 * 3600

func GetToken(apikey string) string {
	data, ok := zhipuTokens.Load(apikey)
	if ok {
		tokenData := data.(tokenData)
		if time.Now().Before(tokenData.ExpiryTime) {
			return tokenData.Token
		}
	}

	split := strings.Split(apikey, ".")
	if len(split) != 2 {
		// invalid zhipu key
		return ""
	}

	id := split[0]
	secret := split[1]

	expMillis := time.Now().Add(time.Duration(expSeconds)*time.Second).UnixNano() / 1e6
	expiryTime := time.Now().Add(time.Duration(expSeconds) * time.Second)

	timestamp := time.Now().UnixNano() / 1e6

	payload := jwt.MapClaims{
		"api_key":   id,
		"exp":       expMillis,
		"timestamp": timestamp,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodHS256, payload)

	token.Header["alg"] = "HS256"
	token.Header["sign_type"] = "SIGN"

	tokenString, err := token.SignedString([]byte(secret))
	if err != nil {
		return ""
	}

	zhipuTokens.Store(apikey, tokenData{
		Token:      tokenString,
		ExpiryTime: expiryTime,
	})

	return tokenString
}

func ConvertRequest(request model.GeneralOpenAIRequest) *Request {
	messages := make([]Message, 0, len(request.Messages))
	for _, message := range request.Messages {
		messages = append(messages, Message{
			Role:    message.Role,
			Content: message.StringContent(),
		})
	}
	return &Request{
		Prompt:      messages,
		Temperature: request.Temperature,
		TopP:        request.TopP,
		Incremental: false,
	}
}

func responseZhipu2OpenAI(response *Response) *openai.TextResponse {
	fullTextResponse := openai.TextResponse{
		Id:      response.Data.TaskId,
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: make([]openai.TextResponseChoice, 0, len(response.Data.Choices)),
		Usage:   response.Data.Usage,
	}
	for i, choice := range response.Data.Choices {
		openaiChoice := openai.TextResponseChoice{
			Index: i,
			Message: model.Message{
				Role:    choice.Role,
				Content: strings.Trim(choice.Content, "\""),
			},
			FinishReason: "",
		}
		if i == len(response.Data.Choices)-1 {
			openaiChoice.FinishReason = "stop"
		}
		fullTextResponse.Choices = append(fullTextResponse.Choices, openaiChoice)
	}
	return &fullTextResponse
}

func streamResponseZhipu2OpenAI(zhipuResponse string) *openai.ChatCompletionsStreamResponse {
	var choice openai.ChatCompletionsStreamResponseChoice
	choice.Delta.Content = zhipuResponse
	response := openai.ChatCompletionsStreamResponse{
		Object:  "chat.completion.chunk",
		Created: helper.GetTimestamp(),
		Model:   "chatglm",
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
	}
	return &response
}

func streamMetaResponseZhipu2OpenAI(zhipuResponse *StreamMetaResponse) (*openai.ChatCompletionsStreamResponse, *model.Usage) {
	var choice openai.ChatCompletionsStreamResponseChoice
	choice.Delta.Content = ""
	choice.FinishReason = &constant.StopFinishReason
	response := openai.ChatCompletionsStreamResponse{
		Id:      zhipuResponse.RequestId,
		Object:  "chat.completion.chunk",
		Created: helper.GetTimestamp(),
		Model:   "chatglm",
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
	}
	return &response, &zhipuResponse.Usage
}

// StreamHandler converts a stream of the legacy v3 API to Chat Completions chunks. The text
// comes in "data:" lines, which are not JSON, and the usage in the final "meta:" line.
// Parameters: c is the request context and resp the provider stream. Returns: a relay error
// or nil, and the usage to charge, nil when the stream stopped before its end.
func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	var usage *model.Usage
	lineReader := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)
	common.SetEventStreamHeaders(c)

	var readErr error
	ended := false
	for {
		line, err := lineReader.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
		text := line.Text()
		if line.Oversized {
			payload, err := io.ReadAll(line.Large)
			if err != nil {
				readErr = err
				break
			}
			text = "data:" + string(payload)
		}

		var chunk *openai.ChatCompletionsStreamResponse
		if answer, isData := strings.CutPrefix(text, "data:"); isData {
			chunk = streamResponseZhipu2OpenAI(answer)
		} else if last, isMeta := strings.CutPrefix(text, "meta:"); isMeta {
			var event StreamMetaResponse
			if err := json.Unmarshal([]byte(last), &event); err != nil {
				lg.Error("error unmarshalling stream response", zap.Error(err))
				continue
			}
			ended = true
			chunk, usage = streamMetaResponseZhipu2OpenAI(&event)
		} else {
			continue
		}
		chunk.Model = openai_compatible.ResponseModelName(c, chunk.Model)
		nativeanswer.RenderChunk(c, chunk)
	}
	if failed := nativeanswer.EndStream(c, resp, readErr, ended, usage); failed != nil {
		return failed, nil
	}
	return nil, usage
}

// Handler converts a buffered answer of the legacy v3 API to a chat completion. Parameters:
// c is the request context and resp the provider answer. Returns: any error, and the usage
// to charge, nil when the provider refused the request or its answer was lost.
func Handler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var zhipuResponse Response
	if failed := nativeanswer.ReadJSON(resp, &zhipuResponse); failed != nil {
		return failed, nil
	}
	if !zhipuResponse.Success {
		return &model.ErrorWithStatusCode{
			Error: model.Error{
				Message:  zhipuResponse.Msg,
				Type:     model.ErrorTypeZhipu,
				Code:     zhipuResponse.Code,
				RawError: errors.New(zhipuResponse.Msg),
			},
			StatusCode: resp.StatusCode,
		}, nil
	}
	fullTextResponse := responseZhipu2OpenAI(&zhipuResponse)
	fullTextResponse.Model = openai_compatible.ResponseModelName(c, "chatglm")
	openai.CompleteAnswerUsage(c, fullTextResponse)
	return nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse), &fullTextResponse.Usage
}

// EmbeddingsHandler converts an embedding answer. Parameters: c is the request context and
// resp the provider answer. Returns: any error, and the usage to charge, nil when the
// answer was lost.
func EmbeddingsHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var zhipuResponse EmbeddingResponse
	if failed := nativeanswer.ReadJSON(resp, &zhipuResponse); failed != nil {
		return failed, nil
	}
	fullTextResponse := embeddingResponseZhipu2OpenAI(&zhipuResponse)
	return nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse), &fullTextResponse.Usage
}

func isOCRModel(modelName string) bool {
	return modelName == "glm-ocr"
}

// ConvertOCRRequest extracts the file URL from OpenAI-style messages
// and converts it to a Zhipu OCR request.
// Optional parameters (request_id, user_id, return_crop_images, need_layout_visualization,
// start_page_id, end_page_id) are forwarded from ExtraBody if present.
func ConvertOCRRequest(request model.GeneralOpenAIRequest) (*OCRRequest, error) {
	// Look for an image URL in the messages
	var fileURL string
	for _, msg := range request.Messages {
		if msg.Role != "user" {
			continue
		}
		for _, content := range msg.ParseContent() {
			if content.ImageURL != nil && content.ImageURL.Url != "" {
				fileURL = content.ImageURL.Url
				break
			}
		}
		if fileURL != "" {
			break
		}
	}
	if fileURL == "" {
		return nil, errors.New("glm-ocr requires an image_url in the message content")
	}

	ocrReq := &OCRRequest{
		Model: request.Model,
		File:  fileURL,
	}

	// Forward optional parameters from ExtraBody
	if request.User != "" {
		ocrReq.UserID = request.User
	}
	if eb := request.ExtraBody; eb != nil {
		if v, ok := eb["request_id"].(string); ok {
			ocrReq.RequestID = v
		}
		if v, ok := eb["return_crop_images"].(bool); ok {
			ocrReq.ReturnCropImages = &v
		}
		if v, ok := eb["need_layout_visualization"].(bool); ok {
			ocrReq.NeedLayoutVisualization = &v
		}
		if v, ok := eb["start_page_id"].(float64); ok {
			intV := int(v)
			ocrReq.StartPageID = &intV
		}
		if v, ok := eb["end_page_id"].(float64); ok {
			intV := int(v)
			ocrReq.EndPageID = &intV
		}
	}

	return ocrReq, nil
}

func embeddingResponseZhipu2OpenAI(response *EmbeddingResponse) *openai.EmbeddingResponse {
	openAIEmbeddingResponse := openai.EmbeddingResponse{
		Object: "list",
		Data:   make([]openai.EmbeddingResponseItem, 0, len(response.Embeddings)),
		Model:  response.Model,
		Usage: model.Usage{
			PromptTokens:     response.PromptTokens,
			CompletionTokens: response.CompletionTokens,
			TotalTokens:      response.Usage.TotalTokens,
		},
	}

	for _, item := range response.Embeddings {
		openAIEmbeddingResponse.Data = append(openAIEmbeddingResponse.Data, openai.EmbeddingResponseItem{
			Object:    `embedding`,
			Index:     item.Index,
			Embedding: item.Embedding,
		})
	}
	return &openAIEmbeddingResponse
}
