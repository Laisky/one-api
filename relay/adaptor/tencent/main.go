package tencent

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/common/nativeanswer"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

func ConvertEmbeddingRequest(request model.GeneralOpenAIRequest) *EmbeddingRequest {
	return &EmbeddingRequest{
		InputList: request.ParseInput(),
	}
}

// refusal reports a failure that Tencent describes in its answer. Parameters: status is
// the HTTP status of the answer, and code and message are Tencent's. Returns: the error.
func refusal(status int, code, message string) *model.ErrorWithStatusCode {
	return &model.ErrorWithStatusCode{
		Error:      model.Error{Message: message, Code: code, RawError: errors.New(message)},
		StatusCode: status,
	}
}

// EmbeddingHandler converts a Hunyuan embedding answer. Parameters: c is the request
// context and resp the provider answer. Returns: any error, and the usage to charge, nil
// when the provider refused the request or its answer was lost.
func EmbeddingHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var envelope EmbeddingResponseP
	if failed := nativeanswer.DecodeJSON(resp, &envelope); failed != nil {
		return failed, nil
	}
	tencentResponse := envelope.Response
	if tencentResponse.Error.Code != "" {
		return refusal(resp.StatusCode, tencentResponse.Error.Code, tencentResponse.Error.Message), nil
	}
	fullTextResponse := embeddingResponseTencent2OpenAI(&tencentResponse)
	fullTextResponse.Model = c.GetString(ctxkey.RequestModel)
	return nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse), &fullTextResponse.Usage
}

func embeddingResponseTencent2OpenAI(response *EmbeddingResponse) *openai.EmbeddingResponse {
	openAIEmbeddingResponse := openai.EmbeddingResponse{
		Object: "list",
		Data:   make([]openai.EmbeddingResponseItem, 0, len(response.Data)),
		Model:  "hunyuan-embedding",
		// Both counts are input; settlement charges prompt_tokens.
		Usage: model.Usage{
			PromptTokens: max(response.EmbeddingUsage.PromptTokens, response.EmbeddingUsage.TotalTokens),
			TotalTokens:  max(response.EmbeddingUsage.PromptTokens, response.EmbeddingUsage.TotalTokens),
		},
	}

	for _, item := range response.Data {
		openAIEmbeddingResponse.Data = append(openAIEmbeddingResponse.Data, openai.EmbeddingResponseItem{
			Object:    item.Object,
			Index:     item.Index,
			Embedding: item.Embedding,
		})
	}
	return &openAIEmbeddingResponse
}

// responseTencent2OpenAI converts a buffered Hunyuan answer. Parameters: response is the
// provider answer. Returns: the chat completion with the reported counts.
func responseTencent2OpenAI(response *ChatResponse) *openai.TextResponse {
	// Initialize Choices to a non-nil empty slice so JSON-encoded responses always
	// emit `"choices":[]` instead of `null` when upstream returns no choices.
	fullTextResponse := openai.TextResponse{
		Id:      response.ReqID,
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: make([]openai.TextResponseChoice, 0, len(response.Choices)),
		Usage: model.Usage{
			PromptTokens:     response.Usage.PromptTokens,
			CompletionTokens: response.Usage.CompletionTokens,
			TotalTokens:      response.Usage.TotalTokens,
		},
	}
	if len(response.Choices) > 0 {
		message := response.Choices[0].Message.toChat()
		message.Role = "assistant"
		openai_compatible.CompleteNativeCalls(message.ToolCalls)
		fullTextResponse.Choices = append(fullTextResponse.Choices, openai.TextResponseChoice{
			Message: message, FinishReason: chatFinishReason(response.Choices[0].FinishReason),
		})
	}
	return &fullTextResponse
}

// chatFinishReason maps Hunyuan's end reason to Chat's. Parameters: reason is stop,
// tool_calls, sensitive, or empty before the end. Returns: the Chat reason.
func chatFinishReason(reason string) string {
	if reason == "sensitive" {
		return "content_filter"
	}
	return reason
}

// streamResponseTencent2OpenAI converts one stream event to a Chat chunk. Parameters: c is
// the request context, TencentResponse the event and calls numbers the tool calls of the
// stream. Returns: the chunk, whose choices are empty for an event without a choice.
func streamResponseTencent2OpenAI(c *gin.Context, TencentResponse *ChatResponse, calls *openai_compatible.NativeStreamCalls) *openai.ChatCompletionsStreamResponse {
	// Pre-size Choices to capacity 1 since each Tencent stream chunk carries at most
	// one choice; ensures `"choices":[]` on the wire for empty frames.
	response := openai.ChatCompletionsStreamResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion.chunk",
		Created: helper.GetTimestamp(),
		Model:   openai_compatible.ResponseModelName(c, "tencent-hunyuan"),
		Choices: make([]openai.ChatCompletionsStreamResponseChoice, 0, 1),
	}
	if len(TencentResponse.Choices) > 0 {
		choice := openai.ChatCompletionsStreamResponseChoice{Delta: TencentResponse.Choices[0].Delta.toChat()}
		calls.Number(choice.Delta.ToolCalls)
		if reason := chatFinishReason(TencentResponse.Choices[0].FinishReason); reason != "" {
			choice.FinishReason = &reason
		}
		response.Choices = append(response.Choices, choice)
	}
	return &response
}

// StreamHandler converts a Tencent chat stream to Chat Completions chunks. Tencent repeats
// the running token counts in every event, so the last ones are the bill; only a count that
// the provider left out is estimated from the text. Parameters: c is the request context,
// resp the provider stream, and modelName and promptTokens describe the request for that
// estimate.
// Returns: a relay error or nil, and the usage to charge.
func StreamHandler(c *gin.Context, resp *http.Response, modelName string, promptTokens int) (*model.ErrorWithStatusCode, *model.Usage) {
	var generated strings.Builder
	var reported Usage
	var calls openai_compatible.NativeStreamCalls
	ended := false
	readErr := nativeanswer.RelayEvents(c, resp.Body, func(event *ChatResponse) *openai.ChatCompletionsStreamResponse {
		ended = ended || (len(event.Choices) > 0 && event.Choices[0].FinishReason != "")
		reported = event.Usage.latest(reported)
		chunk := streamResponseTencent2OpenAI(c, event, &calls)
		if len(chunk.Choices) != 0 {
			delta := &chunk.Choices[0].Delta
			toolnamesafe.RestoreToolCallNames(c, delta.ToolCalls)
			generated.WriteString(generatedText(delta))
			openai_compatible.ApplyReasoningFormat(c, delta)
		}
		return chunk
	})
	receipt := model.Usage{PromptTokens: reported.PromptTokens, CompletionTokens: reported.CompletionTokens, TotalTokens: reported.TotalTokens}
	usage := openai.CompleteTextUsage(c, receipt, generated.String(), false, &meta.Meta{ActualModelName: modelName, PromptTokens: promptTokens})
	return nativeanswer.EndStream(c, resp, readErr, ended, usage), usage
}

// generatedText returns everything that the model generated in a message or a delta, for
// the estimate of a missing count. Parameters: message is the Chat form. Returns: the
// reasoning, the text and the arguments of the calls.
func generatedText(message *model.Message) string {
	text := message.StringContent()
	if message.ReasoningContent != nil {
		text = *message.ReasoningContent + text
	}
	for i := range message.ToolCalls {
		text += message.ToolCalls[i].CallText()
	}
	return text
}

// latest merges the token counts of one stream event with the earlier ones. Parameters:
// earlier are the counts so far. Returns: the higher count of each kind, because the
// counts only grow and an event may leave them out.
func (u Usage) latest(earlier Usage) Usage {
	merged := Usage{PromptTokens: max(u.PromptTokens, earlier.PromptTokens), CompletionTokens: max(u.CompletionTokens, earlier.CompletionTokens)}
	merged.TotalTokens = max(u.TotalTokens, earlier.TotalTokens, merged.PromptTokens+merged.CompletionTokens)
	return merged
}

// Handler renders a buffered Hunyuan answer as a chat completion. Parameters: c is
// the request context, resp the provider response, and modelName and promptTokens
// describe the request for the estimate of a missing count. Returns: any error and the
// usage.
func Handler(c *gin.Context, resp *http.Response, modelName string, promptTokens int) (*model.ErrorWithStatusCode, *model.Usage) {
	var envelope ChatResponseP
	if failed := nativeanswer.ReadJSON(resp, &envelope); failed != nil {
		return failed, nil
	}
	tencentResponse := envelope.Response
	if tencentResponse.Error.Code != "" {
		return refusal(resp.StatusCode, tencentResponse.Error.Code, tencentResponse.Error.Message), nil
	}
	fullTextResponse := responseTencent2OpenAI(&tencentResponse)
	fullTextResponse.Model = openai_compatible.ResponseModelName(c, "hunyuan")
	if len(fullTextResponse.Choices) > 0 {
		message := &fullTextResponse.Choices[0].Message
		toolnamesafe.RestoreToolCallNames(c, message.ToolCalls)
		fullTextResponse.Usage = *openai.CompleteTextUsage(c, fullTextResponse.Usage, generatedText(message), false, &meta.Meta{ActualModelName: modelName, PromptTokens: promptTokens})
		openai_compatible.ApplyReasoningFormat(c, message)
	}
	return nativeanswer.WriteJSON(c, resp.StatusCode, fullTextResponse), &fullTextResponse.Usage
}

func ParseConfig(config string) (appId int64, secretId string, secretKey string, err error) {
	parts := strings.Split(config, "|")
	if len(parts) != 3 {
		err = errors.New("invalid tencent config")
		return
	}
	appId, err = strconv.ParseInt(parts[0], 10, 64)
	secretId = parts[1]
	secretKey = parts[2]
	return appId, secretId, secretKey, errors.WithStack(err)
}

func sha256hex(s string) string {
	b := sha256.Sum256([]byte(s))
	return hex.EncodeToString(b[:])
}

func hmacSha256(s, key string) string {
	hashed := hmac.New(sha256.New, []byte(key))
	hashed.Write([]byte(s))
	return string(hashed.Sum(nil))
}

func GetSign(req any, adaptor *Adaptor, secId, secKey string) string {
	// build canonical request string
	host := "hunyuan.tencentcloudapi.com"
	httpRequestMethod := "POST"
	canonicalURI := "/"
	canonicalQueryString := ""
	canonicalHeaders := fmt.Sprintf("content-type:%s\nhost:%s\nx-tc-action:%s\n",
		"application/json", host, strings.ToLower(adaptor.Action))
	signedHeaders := "content-type;host;x-tc-action"
	payload, _ := json.Marshal(req)
	hashedRequestPayload := sha256hex(string(payload))
	canonicalRequest := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s",
		httpRequestMethod,
		canonicalURI,
		canonicalQueryString,
		canonicalHeaders,
		signedHeaders,
		hashedRequestPayload)
	// build string to sign
	algorithm := "TC3-HMAC-SHA256"
	date := time.Unix(adaptor.Timestamp, 0).UTC().Format(time.DateOnly)
	credentialScope := fmt.Sprintf("%s/%s/tc3_request", date, "hunyuan")
	hashedCanonicalRequest := sha256hex(canonicalRequest)
	string2sign := fmt.Sprintf("%s\n%d\n%s\n%s",
		algorithm,
		adaptor.Timestamp,
		credentialScope,
		hashedCanonicalRequest)

	// sign string
	secretDate := hmacSha256(date, "TC3"+secKey)
	secretService := hmacSha256("hunyuan", secretDate)
	secretKey := hmacSha256("tc3_request", secretService)
	signature := hex.EncodeToString([]byte(hmacSha256(string2sign, secretKey)))

	// build authorization
	authorization := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		algorithm,
		secId,
		credentialScope,
		signedHeaders,
		signature)
	return authorization
}
