package xunfei

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/common/toolnamesafe"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/constant"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// https://console.xfyun.cn/services/cbm
// https://www.xfyun.cn/doc/spark/Web.html

// searchesByDefault reports whether a Spark model searches the web unless the request
// switches it off, as those before X1 do. A caller cannot ask for the search on this API,
// so it stays off. Source read on 2026-12-22: https://www.xfyun.cn/doc/spark/Web.html
// Parameters: domain is the provider's name of the model.
func searchesByDefault(domain string) bool {
	switch domain {
	case "lite", "generalv2", "generalv3", "pro-128k", "generalv3.5", "max-32k", "4.0Ultra":
		return true
	default:
		return false
	}
}

// chatAPI names the native API in refusals.
const chatAPI = "iFlytek Spark websocket"

// callsFunctions reports whether a Spark version takes function declarations. Parameters:
// domain is the provider's name of the version. Returns: true for Pro, Max and 4.0 Ultra.
func callsFunctions(domain string) bool {
	return strings.HasPrefix(domain, "generalv3") || domain == "4.0Ultra"
}

// checkChatRequest refuses what Spark's websocket API cannot take. It lets the model
// decide about calls and documents no message for the result of one. Parameters: request
// is the Chat request and domain the provider's name of the version. Returns: nil or a
// refusal (HTTP 400).
func checkChatRequest(request *model.GeneralOpenAIRequest, domain string) error {
	if err := adaptor.RefuseMedia(request, chatAPI); err != nil {
		return errors.Wrap(err, "check messages")
	}
	if !callsFunctions(domain) {
		return errors.Wrap(adaptor.RefuseFunctionTools(request, chatAPI), "check tools")
	}
	if adaptor.UsesToolHistory(request) {
		return adaptor.UnbillableRequestControl(errors.Errorf(
			"tool calls and tool results in the history are not supported by the %s API of this channel", chatAPI))
	}
	tools, err := adaptor.ReadFunctionTools(request, chatAPI)
	if err != nil {
		return errors.Wrap(err, "check tools")
	}
	return errors.Wrap(adaptor.RefuseForcedToolChoice(tools, chatAPI), "check tool choice")
}

// requestOpenAI2Xunfei converts a Chat request to iFlytek's WebSocket format. Parameters:
// request is the canonical request, xunfeiAppId the account's application and domain the
// provider's name of the model. Returns: the provider request.
func requestOpenAI2Xunfei(request model.GeneralOpenAIRequest, xunfeiAppId string, domain string) *ChatRequest {
	messages := make([]Message, 0, len(request.Messages))
	for _, message := range request.Messages {
		messages = append(messages, Message{
			Role:    message.Role,
			Content: message.StringContent(),
		})
	}
	xunfeiRequest := ChatRequest{}
	xunfeiRequest.Header.AppId = xunfeiAppId
	xunfeiRequest.Parameter.Chat.Domain = domain
	xunfeiRequest.Parameter.Chat.Temperature = request.Temperature
	xunfeiRequest.Parameter.Chat.MaxTokens = request.ExplicitMaxOutputTokens()
	if xunfeiRequest.Parameter.Chat.MaxTokens == 0 {
		xunfeiRequest.Parameter.Chat.MaxTokens = request.FallbackMaxTokens()
	}
	xunfeiRequest.Payload.Message.Text = messages
	if searchesByDefault(domain) {
		xunfeiRequest.Parameter.Chat.Tools = []ChatTool{{Type: "web_search"}}
	}

	if request.N != nil {
		xunfeiRequest.Parameter.Chat.TopK = *request.N
	} else {
		xunfeiRequest.Parameter.Chat.TopK = 1
	}

	forbidden, _ := request.ToolChoice.(string)
	if callsFunctions(domain) && !strings.EqualFold(strings.TrimSpace(forbidden), adaptor.ToolChoiceNone) {
		functions := make([]model.Function, 0, len(request.Tools))
		for _, tool := range request.Tools {
			if tool.Function != nil {
				functions = append(functions, model.Function{Name: tool.Function.Name, Description: tool.Function.Description, Parameters: tool.Function.Parameters})
			}
		}
		if len(functions) > 0 {
			xunfeiRequest.Payload.Functions = &Functions{Text: functions}
		}
	}

	return &xunfeiRequest
}

// getToolCalls returns the function call of a frame, which is always complete.
// Parameters: c holds the caller's names of the tools and response is the frame. Returns:
// the call with a new id, because Spark gives it none, or nil.
func getToolCalls(c *gin.Context, response *ChatResponse) []model.Tool {
	var toolCalls []model.Tool
	if len(response.Payload.Choices.Text) == 0 {
		return toolCalls
	}
	item := response.Payload.Choices.Text[0]
	if item.FunctionCall == nil {
		return toolCalls
	}
	toolCall := model.Tool{
		Id:       fmt.Sprintf("call_%s", random.GetUUID()),
		Type:     "function",
		Function: item.FunctionCall,
	}
	toolCalls = append(toolCalls, toolCall)
	toolnamesafe.RestoreToolCallNames(c, toolCalls)
	return toolCalls
}

func responseXunfei2OpenAI(c *gin.Context, response *ChatResponse) *openai.TextResponse {
	if len(response.Payload.Choices.Text) == 0 {
		response.Payload.Choices.Text = []ChatResponseTextItem{
			{
				Content: "",
			},
		}
	}
	choice := openai.TextResponseChoice{
		Index: 0,
		Message: model.Message{
			Role:      "assistant",
			Content:   response.Payload.Choices.Text[0].Content,
			ToolCalls: getToolCalls(c, response),
		},
		FinishReason: constant.StopFinishReason,
	}
	if len(choice.Message.ToolCalls) > 0 {
		choice.FinishReason = "tool_calls"
	}
	fullTextResponse := openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: []openai.TextResponseChoice{choice},
		Usage:   response.Payload.Usage.Text,
	}
	return &fullTextResponse
}

// streamResponseXunfei2OpenAI converts one frame to a Chat chunk. Parameters: c is the
// request context, xunfeiResponse the frame and called the number of calls in the stream
// so far, which grows by that of the frame. Returns: the chunk.
func streamResponseXunfei2OpenAI(c *gin.Context, xunfeiResponse *ChatResponse, called *int) *openai.ChatCompletionsStreamResponse {
	if len(xunfeiResponse.Payload.Choices.Text) == 0 {
		xunfeiResponse.Payload.Choices.Text = []ChatResponseTextItem{{Content: ""}}
	}
	var choice openai.ChatCompletionsStreamResponseChoice
	choice.Delta.Content = xunfeiResponse.Payload.Choices.Text[0].Content
	choice.Delta.ToolCalls = getToolCalls(c, xunfeiResponse)
	for i := range choice.Delta.ToolCalls {
		choice.Delta.ToolCalls[i].Index = new(*called)
		*called++
	}
	if xunfeiResponse.Payload.Choices.Status == 2 {
		choice.FinishReason = &constant.StopFinishReason
		if *called > 0 {
			choice.FinishReason = new("tool_calls")
		}
	}
	response := openai.ChatCompletionsStreamResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion.chunk",
		Created: helper.GetTimestamp(),
		Model:   openai_compatible.ResponseModelName(c, "SparkDesk"),
		Choices: []openai.ChatCompletionsStreamResponseChoice{choice},
	}
	return &response
}

// buildXunfeiAuthUrl creates a signed Xunfei websocket URL. Parameters:
// hostUrl is the provider websocket endpoint, apiKey identifies the caller, and
// apiSecret signs the request. Returns: the signed URL or a wrapped parse error.
func buildXunfeiAuthUrl(hostUrl string, apiKey, apiSecret string) (string, error) {
	HmacWithShaToBase64 := func(algorithm, data, key string) string {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(data))
		encodeData := mac.Sum(nil)
		return base64.StdEncoding.EncodeToString(encodeData)
	}
	ul, err := url.Parse(hostUrl)
	if err != nil {
		return "", errors.Wrap(err, "parse Xunfei websocket URL")
	}
	if ul.Host == "" {
		return "", errors.Errorf("Xunfei websocket URL has no host: %s", hostUrl)
	}
	date := time.Now().UTC().Format(time.RFC1123)
	signString := []string{"host: " + ul.Host, "date: " + date, "GET " + ul.Path + " HTTP/1.1"}
	sign := strings.Join(signString, "\n")
	sha := HmacWithShaToBase64("hmac-sha256", sign, apiSecret)
	authUrl := fmt.Sprintf("hmac username=\"%s\", algorithm=\"%s\", headers=\"%s\", signature=\"%s\"", apiKey,
		"hmac-sha256", "host date request-line", sha)
	authorization := base64.StdEncoding.EncodeToString([]byte(authUrl))
	v := url.Values{}
	v.Add("host", ul.Host)
	v.Add("date", date)
	v.Add("authorization", authorization)
	callUrl := hostUrl + "?" + v.Encode()
	return callUrl, nil
}

func StreamHandler(c *gin.Context, meta *meta.Meta, textRequest model.GeneralOpenAIRequest, appId string, apiSecret string, apiKey string) (*model.ErrorWithStatusCode, *model.Usage) {
	domain, authUrl, err := getXunfeiAuthUrl(meta.Config.APIVersion, apiKey, apiSecret)
	if err != nil {
		return openai.ErrorWrapper(err, "xunfei_auth_url_failed", http.StatusInternalServerError), nil
	}
	dataChan, stopChan, err := xunfeiMakeRequest(textRequest, domain, authUrl, appId)
	if err != nil {
		return openai.ErrorWrapper(err, "xunfei_request_failed", http.StatusInternalServerError), nil
	}
	return streamAnswer(c, dataChan, stopChan)
}

// streamAnswer renders the frames of a Spark answer as a Chat stream. Parameters: c is
// the request context, dataChan delivers the frames and stopChan the end of the
// connection. Returns: no error, and the usage that Spark reports in its last frame.
func streamAnswer(c *gin.Context, dataChan <-chan ChatResponse, stopChan <-chan bool) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	common.SetEventStreamHeaders(c)
	var usage model.Usage
	called, providerEnded := 0, false
	c.Stream(func(w io.Writer) bool {
		select {
		case xunfeiResponse := <-dataChan:
			providerEnded = providerEnded || xunfeiResponse.Payload.Choices.Status == 2
			usage.PromptTokens += xunfeiResponse.Payload.Usage.Text.PromptTokens
			usage.CompletionTokens += xunfeiResponse.Payload.Usage.Text.CompletionTokens
			usage.TotalTokens += xunfeiResponse.Payload.Usage.Text.TotalTokens
			response := streamResponseXunfei2OpenAI(c, &xunfeiResponse, &called)
			if err := openai_compatible.RenderStreamChunkWithBridge(c, response); err != nil {
				lg.Error("error rendering stream response", zap.Error(err))
				return true
			}
			return true
		case <-stopChan:
			if !providerEnded {
				// The websocket stopped (read or decode error) before the final
				// status-2 frame; report it so a Claude client never sees the
				// stream as complete.
				openai_compatible.MarkStreamInterrupted(c)
			}
			openai_compatible.FinalizeStreamWithBridge(c, &usage)
			return false
		}
	})
	return nil, &usage
}

func Handler(c *gin.Context, meta *meta.Meta, textRequest model.GeneralOpenAIRequest, appId string, apiSecret string, apiKey string) (*model.ErrorWithStatusCode, *model.Usage) {
	domain, authUrl, err := getXunfeiAuthUrl(meta.Config.APIVersion, apiKey, apiSecret)
	if err != nil {
		return openai.ErrorWrapper(err, "xunfei_auth_url_failed", http.StatusInternalServerError), nil
	}
	dataChan, stopChan, err := xunfeiMakeRequest(textRequest, domain, authUrl, appId)
	if err != nil {
		return openai.ErrorWrapper(err, "xunfei_request_failed", http.StatusInternalServerError), nil
	}
	return bufferAnswer(c, dataChan, stopChan)
}

// bufferAnswer collects the frames of a Spark answer and renders one chat completion.
// An answer that ends without a text frame is a failure, but the text and the function
// call that arrived before it are paid. Parameters: c is the request context, dataChan
// delivers the frames and stopChan the end of the connection. Returns: any error, and
// the usage, nil when nothing was generated.
func bufferAnswer(c *gin.Context, dataChan <-chan ChatResponse, stopChan <-chan bool) (*model.ErrorWithStatusCode, *model.Usage) {
	var usage model.Usage
	var content string
	var call *model.Function
	var xunfeiResponse ChatResponse
	stop := false
	for !stop {
		select {
		case xunfeiResponse = <-dataChan:
			usage.PromptTokens += xunfeiResponse.Payload.Usage.Text.PromptTokens
			usage.CompletionTokens += xunfeiResponse.Payload.Usage.Text.CompletionTokens
			usage.TotalTokens += xunfeiResponse.Payload.Usage.Text.TotalTokens
			if len(xunfeiResponse.Payload.Choices.Text) == 0 {
				continue
			}
			content += xunfeiResponse.Payload.Choices.Text[0].Content
			if requested := xunfeiResponse.Payload.Choices.Text[0].FunctionCall; requested != nil {
				call = requested
			}
		case stop = <-stopChan:
		}
	}
	empty := len(xunfeiResponse.Payload.Choices.Text) == 0
	if empty {
		if content == "" && call == nil {
			return openai.ErrorWrapper(errors.New("xunfei empty response detected"), "xunfei_empty_response_detected", http.StatusInternalServerError), nil
		}
		xunfeiResponse.Payload.Choices.Text = make([]ChatResponseTextItem, 1)
	}
	xunfeiResponse.Payload.Choices.Text[0].Content = content
	xunfeiResponse.Payload.Choices.Text[0].FunctionCall = call

	response := responseXunfei2OpenAI(c, &xunfeiResponse)
	response.Usage = usage
	openai.CompleteAnswerUsage(c, response)
	if empty {
		return openai.ErrorWrapper(errors.New("xunfei answer ended without its last frame"), "xunfei_empty_response_detected", http.StatusInternalServerError), &response.Usage
	}
	jsonResponse, err := json.Marshal(response)
	if err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "marshal_response_body_failed", http.StatusInternalServerError), &response.Usage
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	if _, err := c.Writer.Write(jsonResponse); err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "write_response_body_failed", http.StatusInternalServerError), &response.Usage
	}
	return nil, &response.Usage
}

func xunfeiMakeRequest(textRequest model.GeneralOpenAIRequest, domain, authUrl, appId string) (chan ChatResponse, chan bool, error) {
	d := websocket.Dialer{
		HandshakeTimeout: 5 * time.Second,
	}
	conn, resp, err := d.Dial(authUrl, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, nil, errors.Wrap(err, "dial xunfei websocket")
	}
	data := requestOpenAI2Xunfei(textRequest, appId, domain)
	err = conn.WriteJSON(data)
	if err != nil {
		return nil, nil, errors.Wrap(err, "write xunfei request")
	}
	_, msg, err := conn.ReadMessage()
	if err != nil {
		return nil, nil, errors.Wrap(err, "read xunfei initial response")
	}

	dataChan := make(chan ChatResponse)
	stopChan := make(chan bool)
	go func() {
		for {
			if msg == nil {
				_, msg, err = conn.ReadMessage()
				if err != nil {
					// cannot use request-scoped logger in this helper without context
					break
				}
			}
			var response ChatResponse
			err = json.Unmarshal(msg, &response)
			if err != nil {
				// cannot use request-scoped logger in this helper without context
				break
			}
			msg = nil
			dataChan <- response
			if response.Payload.Choices.Status == 2 {
				err := conn.Close()
				if err != nil {
					// cannot use request-scoped logger in this helper without context
				}
				break
			}
		}
		stopChan <- true
	}()

	return dataChan, stopChan, nil
}
