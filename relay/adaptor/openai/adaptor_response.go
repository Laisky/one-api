package openai

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/doubao"
	"github.com/Laisky/one-api/relay/adaptor/minimax"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/adaptor/openrouter"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// DoRequest sends the converted request upstream over the standard HTTP
// transport and returns the raw upstream response or the transport error.
func (a *Adaptor) DoRequest(c *gin.Context,
	meta *meta.Meta,
	requestBody io.Reader) (*http.Response, error) {
	// WebSocket proxying for /v1/responses is handled at the controller layer
	// (maybeHandleResponseAPIWebSocket) only when the downstream client itself
	// initiates a WebSocket upgrade. For regular HTTP POST requests we always
	// use the standard HTTP transport — it is more stable and avoids the extra
	// complexity of a WS→SSE bridge.
	resp, err := adaptor.DoRequestHelper(a, c, meta, requestBody)
	if err == nil && meta.ChannelType == channeltype.Minimax {
		minimax.RestateFailure(resp)
	}
	return resp, err
}

// DoResponse renders the upstream response for the client mode (including
// Claude Messages conversion) and returns the usage for billing or an error.
func (a *Adaptor) DoResponse(c *gin.Context,
	resp *http.Response,
	meta *meta.Meta) (usage *model.Usage,
	err *model.ErrorWithStatusCode) {
	defer func() { openai_compatible.DeclarePromptCache(c, usage) }()
	if meta != nil && meta.ChannelType == channeltype.OpenRouter {
		// OpenRouter reports the real charge of the provider it routed to in
		// usage.cost; settlement floors at it (BillsAtLeastReportedCost).
		if observer := openrouter.ObserveReportedCost(resp); observer != nil {
			defer func() {
				if costUSD, found := observer.Finish(); found {
					openrouter.AttachReportedCost(c, usage, costUSD)
				}
			}()
		}
	}
	if receipt := observeRawUsageReceipt(resp, meta); receipt != nil {
		defer func() {
			// Non-stream Claude conversion deliberately returns nil usage so the
			// controller still writes ConvertedResponse before settling its receipt.
			convertedBody := err == nil && !meta.IsStream && c.GetBool(ctxkey.ClaudeMessagesConversion)
			usage = receipt.finish(c, usage, convertedBody)
		}()
	}
	toClaude := c.GetBool(ctxkey.ClaudeMessagesConversion)
	_, fromResponses := c.Value(ctxkey.ConvertedRequest).(*ResponseAPIRequest)
	switch {
	case meta.IsStream && toClaude && meta.Mode == relaymode.ClaudeMessages:
		// The Claude SSE rendering drops web_search_call items; count them
		// on the wire so the shared tooling billing sees the paid searches.
		counter := newWebSearchStreamCounter(resp.Body)
		resp.Body = counter
		usage, err = openai_compatible.ConvertOpenAIStreamToClaudeSSE(c, resp, meta.PromptTokens, meta.ActualModelName)
		counter.record(c)
	case meta.IsStream:
		handler := StreamHandler
		if meta.Mode == relaymode.ResponseAPI {
			handler = ResponseAPIDirectStreamHandler
		} else if fromResponses {
			handler = ResponseAPIStreamHandler
		}
		var responseText string
		err, responseText, usage = handler(c, resp, meta.Mode)
		usage = CompleteStreamUsage(c, usage, responseText, meta)
		AnnotateResponseStreamUsage(c, usage)
	case meta.Mode == relaymode.ClaudeMessages, meta.Mode == relaymode.ChatCompletions && toClaude:
	case meta.Mode == relaymode.ImagesGenerations, meta.Mode == relaymode.ImagesEdits:
		if meta.ChannelType == channeltype.SiliconFlow {
			err, usage = SiliconFlowImageHandler(c, resp)
		} else {
			err, usage = ImageHandler(c, resp)
		}
	case meta.Mode == relaymode.Videos:
		err, usage = VideoHandler(c, resp)
	case meta.Mode == relaymode.Embeddings && RequiresNativeEmbeddingBody(meta):
		err, usage = doubao.MultimodalEmbeddingHandler(c, resp, meta)
	default:
		handler := Handler
		switch {
		case meta.Mode == relaymode.ResponseAPI:
			handler = ResponseAPIDirectHandler
		case meta.Mode == relaymode.ChatCompletions && fromResponses:
			handler = ResponseAPIHandler
		case meta.Mode == relaymode.Embeddings:
			handler = EmbeddingHandler
		}
		err, usage = handler(c, resp, meta.PromptTokens, meta.ActualModelName)
	}

	recordWebSearchPreviewInvocation(c, meta)

	if !meta.IsStream && resp != nil && toClaude {
		converted, failure := a.convertToClaudeResponse(c, resp)
		if failure != nil {
			return nil, failure
		}
		c.Set(ctxkey.ConvertedResponse, converted)
		return nil, nil
	}
	return usage, err
}

// convertToClaudeResponse converts a buffered answer to Claude Messages. Parameters: c is the
// request context and resp the provider's answer. Returns: the Claude answer or the failure.
func (a *Adaptor) convertToClaudeResponse(c *gin.Context, resp *http.Response) (*http.Response, *model.ErrorWithStatusCode) {
	body, failure := readAnswer(c, resp, "response")
	if failure != nil {
		return nil, failure
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		// The buffered SSE rendering carries no receipt; the controller parses it.
		openai_compatible.SetConvertedClaudeUsage(c, nil)
		return convertStreamingToClaudeResponse(resp, body)
	}
	return a.convertNonStreamingToClaudeResponse(c, resp, body)
}

// convertNonStreamingToClaudeResponse converts a non-streaming OpenAI response
// (Responses object or Chat Completion) to a Claude Messages response. A body without
// an answer (neither shape, no choices, or a failed response without output) becomes the
// error that it states, or is passed through unchanged for the controller to report.
func (a *Adaptor) convertNonStreamingToClaudeResponse(c *gin.Context, resp *http.Response, body []byte) (*http.Response, *model.ErrorWithStatusCode) {
	var answer ResponseAPIResponse
	if err := json.Unmarshal(body, &answer); err == nil && answer.Object == "response" &&
		(len(answer.Output) > 0 || answer.Status != "failed") {
		return a.ConvertResponseAPIToClaudeResponse(c, resp, &answer)
	}
	return openai_compatible.ConvertChatBodyToClaudeResponse(c, resp, body)
}

// ConvertResponseAPIToClaudeResponse converts a Response API response to Claude
// Messages format. The stop_reason follows the response status (an incomplete
// max_output_tokens response maps to max_tokens) and becomes tool_use when the
// turn requests tools; tool ids, names, and inputs are normalized for Claude
// clients. It also records the upstream id, paid web searches, and the rendered
// assistant turn for the stateless-client checkpoint.
func (a *Adaptor) ConvertResponseAPIToClaudeResponse(c *gin.Context, resp *http.Response, response *ResponseAPIResponse) (*http.Response, *model.ErrorWithStatusCode) {
	// Surface the upstream Responses id for a stateless-client checkpoint (ST-022).
	if c != nil && response.Id != "" {
		c.Set(ctxkey.ResponseAPIUpstreamID, response.Id)
	}
	// The Claude rendering drops web_search_call items, so record the paid
	// searches for the shared tooling billing exactly as ResponseAPIHandler does.
	recordAnswerWebSearches(c, response)

	answer := openai_compatible.NewClaudeAnswer(response.Id, response.Model)
	for _, item := range response.Output {
		switch {
		case item.Type == "reasoning":
			for _, summary := range item.Summary {
				if summary.Type == "summary_text" {
					answer.AddThinking(summary.Text)
				}
			}
			for _, content := range item.Content {
				if content.Type == "reasoning_text" {
					answer.AddThinking(content.Text)
				}
			}
		case item.Type == "message" && item.Role == "assistant":
			for _, content := range item.Content {
				answer.Refused = answer.Refused || content.Refusal != ""
				answer.AddText(claudeResponseOutputText(content))
			}
		case item.Type == "function_call":
			if name := strings.TrimSpace(item.Name); name != "" {
				answer.AddToolUse(c, cmp.Or(item.CallId, item.Id), name, item.Arguments, nil)
			}
		default:
			answer.AddText(item.mcpText())
		}
	}
	incompleteReason := ""
	if response.IncompleteDetails != nil {
		incompleteReason = response.IncompleteDetails.Reason
	}
	message := answer.Finish(openai_compatible.ClaudeStopReasonFromResponseStatus(response.Status, incompleteReason))
	// Settle on the cache-aware receipt the native Responses handler bills
	// (ToModelUsage), so cached input is discounted exactly as on the streamed
	// and native paths; the body presents it in Anthropic semantics.
	message.Usage = openai_compatible.PresentConvertedClaudeUsage(c, response.Usage.ToModelUsage(), response.Model)

	// Surface the rendered assistant turn for a stateless-client checkpoint (ST-022),
	// as the client will echo the content blocks back on its next request.
	if c != nil {
		c.Set(ctxkey.ResponseAPIAssistantMessage, model.Message{Role: "assistant", Content: message.Content})
	}
	return openai_compatible.MarshalClaudeHTTPResponse(resp, message)
}

// claudeResponseOutputText returns the Claude text of a Responses message part:
// output_text and refusals verbatim, or trimmed output_json (raw JSON or its text form).
func claudeResponseOutputText(content OutputContent) string {
	switch content.Type {
	case "output_text":
		return content.Text
	case "refusal":
		return content.Refusal
	case "output_json":
		if len(content.JSON) > 0 {
			return strings.TrimSpace(string(content.JSON))
		}
		return strings.TrimSpace(content.Text)
	default:
		return ""
	}
}

// convertStreamingToClaudeResponse renders the text of a Chat stream that a provider sent for a
// request without streaming. Parameters: resp is the provider's response, whose status and
// headers the result keeps, and body its body. Returns: the response with Claude events.
func convertStreamingToClaudeResponse(resp *http.Response, body []byte) (*http.Response, *model.ErrorWithStatusCode) {
	var events bytes.Buffer
	for line := range bytes.Lines(body) {
		data, isData := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte("data: "))
		if !isData {
			continue
		}
		if string(data) == "[DONE]" {
			events.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			break
		}
		var chunk ChatCompletionsStreamResponse
		if json.Unmarshal(data, &chunk) != nil || len(chunk.Choices) == 0 || chunk.Choices[0].Delta.Content == nil {
			continue
		}
		event, err := json.Marshal(map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": chunk.Choices[0].Delta.Content},
		})
		if err != nil {
			return nil, ErrorWrapper(err, "marshal_claude_response_failed", http.StatusInternalServerError)
		}
		fmt.Fprintf(&events, "event: content_block_delta\ndata: %s\n\n", event)
	}
	return &http.Response{StatusCode: resp.StatusCode, Header: resp.Header.Clone(), Body: io.NopCloser(&events)}, nil
}

// BillsAtLeastReportedCost implements adaptor.ReportedCostBillingPolicy for the
// channel this adaptor serves. OpenRouter channels report the real charge of
// the provider each request was routed to (usage.cost), which can exceed the
// listed top-provider tariff, so settlement floors at it. It takes no
// parameters and returns true only for OpenRouter channels.
func (a *Adaptor) BillsAtLeastReportedCost() bool {
	return a.ChannelType == channeltype.OpenRouter
}
