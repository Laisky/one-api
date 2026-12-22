package tencent

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Laisky/zap"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/common/tracing"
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

func EmbeddingHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, *model.Usage) {
	var tencentResponseP EmbeddingResponseP
	err := json.NewDecoder(resp.Body).Decode(&tencentResponseP)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}

	err = resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), nil
	}

	tencentResponse := tencentResponseP.Response
	if tencentResponse.Error.Code != "" {
		return &model.ErrorWithStatusCode{
			Error: model.Error{
				Message:  tencentResponse.Error.Message,
				Code:     tencentResponse.Error.Code,
				RawError: errors.New(tencentResponse.Error.Message),
			},
			StatusCode: resp.StatusCode,
		}, nil
	}
	requestModel := c.GetString(ctxkey.RequestModel)
	fullTextResponse := embeddingResponseTencent2OpenAI(&tencentResponse)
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
	lineReader := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)

	common.SetEventStreamHeaders(c)

	lg := gmw.GetLogger(c)
	var streamErr error
	providerEnded := false
	for {
		line, err := lineReader.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				streamErr = err
			}
			break
		}

		var tencentResponse ChatResponse
		if line.Oversized {
			err = json.NewDecoder(line.Large).Decode(&tencentResponse)
		} else {
			data, isData := strings.CutPrefix(line.Text(), "data:")
			if !isData {
				continue
			}
			err = json.Unmarshal([]byte(data), &tencentResponse)
		}
		if err != nil {
			lg.Error("error unmarshalling stream response", zap.Error(err))
			continue
		}

		providerEnded = providerEnded || (len(tencentResponse.Choices) > 0 && tencentResponse.Choices[0].FinishReason != "")
		reported = tencentResponse.Usage.latest(reported)
		response := streamResponseTencent2OpenAI(c, &tencentResponse, &calls)
		if len(response.Choices) != 0 {
			delta := &response.Choices[0].Delta
			toolnamesafe.RestoreToolCallNames(c, delta.ToolCalls)
			generated.WriteString(generatedText(delta))
			openai_compatible.ApplyReasoningFormat(c, delta)
		}
		if err := openai_compatible.RenderStreamChunkWithBridge(c, response); err != nil {
			lg.Error("error rendering stream response", zap.Error(err))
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

	receipt := model.Usage{PromptTokens: reported.PromptTokens, CompletionTokens: reported.CompletionTokens, TotalTokens: reported.TotalTokens}
	usage := openai.CompleteTextUsage(c, receipt, generated.String(), false, &meta.Meta{ActualModelName: modelName, PromptTokens: promptTokens})
	openai_compatible.FinalizeStreamWithBridge(c, usage)

	err := resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), usage
	}

	return nil, usage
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
	var TencentResponse ChatResponse
	var responseP ChatResponseP
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "read_response_body_failed", http.StatusInternalServerError), nil
	}
	err = resp.Body.Close()
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError), nil
	}
	err = json.Unmarshal(responseBody, &responseP)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}
	TencentResponse = responseP.Response
	if TencentResponse.Error.Code != "" {
		return &model.ErrorWithStatusCode{
			Error: model.Error{
				Message:  TencentResponse.Error.Message,
				Code:     TencentResponse.Error.Code,
				RawError: errors.New(TencentResponse.Error.Message),
			},
			StatusCode: resp.StatusCode,
		}, nil
	}
	fullTextResponse := responseTencent2OpenAI(&TencentResponse)
	fullTextResponse.Model = openai_compatible.ResponseModelName(c, "hunyuan")
	if len(fullTextResponse.Choices) > 0 {
		message := &fullTextResponse.Choices[0].Message
		toolnamesafe.RestoreToolCallNames(c, message.ToolCalls)
		fullTextResponse.Usage = *openai.CompleteTextUsage(c, fullTextResponse.Usage, generatedText(message), false, &meta.Meta{ActualModelName: modelName, PromptTokens: promptTokens})
		openai_compatible.ApplyReasoningFormat(c, message)
	}
	jsonResponse, err := json.Marshal(fullTextResponse)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "marshal_response_body_failed", http.StatusInternalServerError), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(resp.StatusCode)
	_, err = c.Writer.Write(jsonResponse)
	if err != nil {
		// Return usage even on write failure so billing can proceed for forwarded requests
		return openai.ErrorWrapper(errors.WithStack(err), "write_response_body_failed", http.StatusInternalServerError), &fullTextResponse.Usage
	}
	return nil, &fullTextResponse.Usage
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
	requestTimestamp := strconv.FormatInt(adaptor.Timestamp, 10)
	timestamp, _ := strconv.ParseInt(requestTimestamp, 10, 64)
	t := time.Unix(timestamp, 0).UTC()
	// must be the format 2006-01-02, ref to package time for more info
	date := t.Format("2006-01-02")
	credentialScope := fmt.Sprintf("%s/%s/tc3_request", date, "hunyuan")
	hashedCanonicalRequest := sha256hex(canonicalRequest)
	string2sign := fmt.Sprintf("%s\n%s\n%s\n%s",
		algorithm,
		requestTimestamp,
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
