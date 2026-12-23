package gemini

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// convertToClaudeResponse converts a Gemini response (JSON or SSE) to the Claude Messages
// format of the original request. Parameters: c is the request context, resp the provider's
// response, which it reads and closes, and meta names the upstream model. Returns: the
// response for the client or a failure.
func (a *Adaptor) convertToClaudeResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (*http.Response, *model.ErrorWithStatusCode) {
	streaming := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	body, err := io.ReadAll(resp.Body)
	if err != nil && streaming && bytes.Contains(body, []byte("data:")) {
		// The client gets what arrived, followed by an error unless the answer was complete.
		gmw.GetLogger(c).Warn("Gemini stream broke off", zap.Error(errors.Wrap(err, "read stream")))
	} else if err != nil {
		return nil, openai.ErrorWrapper(errors.WithStack(err), "read_response_body_failed", http.StatusInternalServerError)
	}
	if err = resp.Body.Close(); err != nil {
		return nil, openai.ErrorWrapper(errors.WithStack(err), "close_response_body_failed", http.StatusInternalServerError)
	}
	if streaming {
		return a.convertStreamingToClaudeResponse(c, resp, body, meta)
	}
	return a.convertNonStreamingToClaudeResponse(c, resp, body, meta)
}

// convertNonStreamingToClaudeResponse converts a whole answer to a Claude Message. Parameters:
// c is the request context, resp the provider's response, body its content and meta names the
// upstream model. Returns: the response for the client or a failure.
func (a *Adaptor) convertNonStreamingToClaudeResponse(c *gin.Context, resp *http.Response, body []byte, meta *meta.Meta) (*http.Response, *model.ErrorWithStatusCode) {
	var response ChatResponse
	if err := json.Unmarshal(body, &response); err != nil ||
		(len(response.Candidates) == 0 && response.UsageMetadata == nil && response.PromptFeedback.BlockReason == "") {
		// The body holds no answer: pass it through, the controller reports it.
		return &http.Response{StatusCode: resp.StatusCode, Header: resp.Header, Body: io.NopCloser(bytes.NewReader(body))}, nil
	}
	if failure := rejectClaudeGeminiFunctionFragments(c, &response); failure != nil {
		return nil, failure
	}

	imageModel := geminiOpenaiCompatible.IsGeminiImageGenerationModel(meta.ActualModelName)
	var answer claudeGeminiAnswer
	stopReason := ""
	if len(response.Candidates) > 0 {
		answer.add(c, &response.Candidates[0], imageModel)
		stopReason = mapGeminiFinishReason(response.Candidates[0].FinishReason)
	}
	content := answer.google.claudeContent(answer.blocks, false)

	if response.UsageMetadata != nil {
		c.Set(NativeUsageReceiptKey, geminiUsageMetadataToOpenAIUsage(response.UsageMetadata))
	}
	converted, failure := openai_compatible.MarshalClaudeHTTPResponse(resp, model.ClaudeResponse{
		ID:         openai_compatible.ClaudeMessageID(""),
		Type:       "message",
		Role:       "assistant",
		Model:      meta.ActualModelName,
		Content:    content,
		StopReason: openai_compatible.FinalizeClaudeStopReason(stopReason, openai_compatible.ClaudeContentHasToolUse(content)),
		Usage:      answer.usage(c, meta, response.UsageMetadata, true),
	})
	if failure != nil {
		return nil, failure
	}
	if imageModel {
		length, err := strconv.Atoi(converted.Header.Get("Content-Length"))
		if err != nil {
			return nil, openai.ErrorWrapper(errors.Wrap(err, "read converted length"), "marshal_claude_response_failed", http.StatusInternalServerError)
		}
		c.Set(ctxkey.ClaudeGeminiImageReceipt, &model.ClaudeImageReceipt{
			ImageEndOffsets:      slices.Repeat([]int{length}, len(answer.images)),
			CandidateImageTokens: geminiCandidateImageTokens(response.UsageMetadata),
			Incomplete:           len(response.Candidates) > 1 || geminiHasUnrepresentedMedia(&response),
		})
	}
	return converted, nil
}

// claudeGeminiStream is what a buffered Gemini stream contains.
type claudeGeminiStream struct {
	answer claudeGeminiAnswer
	images model.ClaudeImageReceipt
	// receipt is the latest one. Its counts are running totals.
	receipt    *UsageMetadata
	stopReason string
	ended      bool
}

// read collects the events of a stream. Parameters: c is the request context, body the whole
// stream and imageModel tells that the model generates images. Returns: a failure when this
// bridge cannot show the answer.
func (s *claudeGeminiStream) read(c *gin.Context, body []byte, imageModel bool) *model.ErrorWithStatusCode {
	lg := gmw.GetLogger(c)
	reader := commonsse.NewLineReader(bytes.NewReader(body), commonsse.DefaultLineBufferSize)
	for {
		var text []byte
		line, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err == nil {
			text, err = geminiEventLine(line)
		}
		if err != nil {
			s.images.Incomplete = true
			lg.Warn("error reading Gemini stream for Claude conversion", zap.Error(errors.Wrap(err, "read stream")))
			return nil
		}
		payload, found := bytes.CutPrefix(text, []byte("data:"))
		if payload = bytes.TrimSpace(payload); !found || len(payload) == 0 {
			continue
		}
		if string(payload) == "[DONE]" {
			s.ended = true
			return nil
		}
		var event ChatResponse
		if err := json.Unmarshal(payload, &event); err != nil {
			// The payload may be a quoted JSON string.
			unquoted, quoteErr := strconv.Unquote(string(payload))
			if quoteErr != nil || json.Unmarshal([]byte(unquoted), &event) != nil {
				s.images.Incomplete = true
				lg.Debug("discarding unparseable Gemini stream chunk", zap.String("chunk", string(payload)), zap.Error(err))
				continue
			}
		}
		if failure := rejectClaudeGeminiFunctionFragments(c, &event); failure != nil {
			return failure
		}
		s.add(c, &event, imageModel)
	}
}

// add collects one event. Parameters: c is the request context, event the event and
// imageModel tells that the model generates images.
func (s *claudeGeminiStream) add(c *gin.Context, event *ChatResponse, imageModel bool) {
	s.ended = s.ended || geminiAnswerEnded(event)
	if event.UsageMetadata != nil {
		c.Set(NativeUsageReceiptKey, geminiUsageMetadataToOpenAIUsage(event.UsageMetadata))
		s.receipt = event.UsageMetadata
	}
	if len(event.Candidates) == 0 {
		return
	}
	if len(event.Candidates) > 1 || geminiHasUnrepresentedMedia(event) {
		s.images.Incomplete = true
	}
	shown := 0
	if imageModel {
		if shown = slices.IndexFunc(event.Candidates, func(candidate ChatCandidate) bool { return candidate.Index == 0 }); shown < 0 {
			s.images.Incomplete = true
			return
		}
	}
	candidate := &event.Candidates[shown]
	if candidate.FinishReason != "" {
		s.stopReason = mapGeminiFinishReason(candidate.FinishReason)
	}
	s.answer.add(c, candidate, imageModel)
}

// convertStreamingToClaudeResponse converts a whole Gemini stream to a Claude Messages stream.
// An answer with provider metadata or Google tools keeps its parts as they are; any other has
// its text before its function calls. Parameters: c is the request context, resp the
// provider's response, body the stream and meta names the upstream model. Returns: the
// response for the client, which ends with an error event when Google did not end the answer,
// or a failure.
func (a *Adaptor) convertStreamingToClaudeResponse(c *gin.Context, resp *http.Response, body []byte, meta *meta.Meta) (*http.Response, *model.ErrorWithStatusCode) {
	imageModel := geminiOpenaiCompatible.IsGeminiImageGenerationModel(meta.ActualModelName)
	var stream claudeGeminiStream
	if failure := stream.read(c, body, imageModel); failure != nil {
		return nil, failure
	}
	if raw, _ := c.Get(NativeUsageReceiptKey); !stream.ended {
		if receipt, ok := raw.(*model.Usage); ok && receipt != nil {
			receipt.BillingEstimateReason = cmp.Or(receipt.BillingEstimateReason, openai_compatible.StreamInterruptedReason)
		}
	}
	var blocks []model.ClaudeContent
	var images []int
	if !imageModel && (stream.answer.signed || declaresGoogleTools(c)) {
		blocks = stream.answer.google.claudeContent(stream.answer.blocks, true)
	} else {
		blocks, images = stream.answer.grouped()
	}

	// The final receipt is known already, so message_start and message_delta both state it.
	usage := stream.answer.usage(c, meta, stream.receipt, false)
	startUsage := usage
	startUsage.OutputTokens = 0
	output := &bytes.Buffer{}
	em := openai_compatible.NewClaudeStreamEmitter(output, nil)
	em.Start("", meta.ActualModelName, startUsage)
	for i, block := range blocks {
		if block.Citations != nil || (block.Type != "text" && block.Type != "tool_use") {
			em.WriteServerBlock(block)
			continue
		}
		index := em.StartBlock(block)
		if block.Type == "tool_use" {
			em.InputJSONDelta(index, string(block.Input))
		} else {
			em.TextDelta(index, block.Text)
		}
		if slices.Contains(images, i) {
			stream.images.ImageEndOffsets = append(stream.images.ImageEndOffsets, output.Len())
		}
		em.StopBlock(index)
	}
	if stream.ended {
		em.Finish(openai_compatible.FinalizeClaudeStopReason(stream.stopReason, openai_compatible.ClaudeContentHasToolUse(blocks)), usage)
	} else {
		em.Fail("api_error", openai_compatible.UnfinishedAnswer(nil).Message)
	}
	if err := em.Err(); err != nil {
		return nil, openai.ErrorWrapper(errors.Wrap(err, "render Claude stream"), "marshal_claude_stream_failed", http.StatusInternalServerError)
	}
	if imageModel {
		stream.images.CandidateImageTokens = geminiCandidateImageTokens(stream.receipt)
		c.Set(ctxkey.ClaudeGeminiImageReceipt, &stream.images)
	}

	header := http.Header{}
	maps.Copy(header, resp.Header.Clone())
	header.Set("Content-Type", "text/event-stream")
	header.Set("Content-Length", strconv.Itoa(output.Len()))
	return &http.Response{StatusCode: resp.StatusCode, Header: header, ContentLength: int64(output.Len()), Body: io.NopCloser(output)}, nil
}

// rejectClaudeGeminiFunctionFragments rejects an answer with incremental function arguments,
// which this bridge cannot show. Parameters: c keeps the receipt of the answer and response is
// the answer or event. Returns: a gateway error, or nil for an answer with complete calls.
func rejectClaudeGeminiFunctionFragments(c *gin.Context, response *ChatResponse) *model.ErrorWithStatusCode {
	if !unsupportedGeminiFunctionFragments(response) {
		return nil
	}
	if response.UsageMetadata != nil {
		c.Set(NativeUsageReceiptKey, geminiUsageMetadataToOpenAIUsage(response.UsageMetadata))
	}
	return openai.ErrorWrapper(errors.New("incremental Gemini function arguments are unsupported on this relay"), "unsupported_gemini_function_arguments", http.StatusBadGateway)
}

// mapGeminiFinishReason maps a Gemini finishReason to a Claude stop_reason. Parameters: reason
// is the finishReason. Returns: the stop_reason, which FinalizeClaudeStopReason changes for a
// turn that calls functions.
func mapGeminiFinishReason(reason string) string {
	switch reason {
	case "MAX_TOKENS", "CONTINUATION":
		return "max_tokens"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY":
		return "refusal"
	default:
		return "end_turn"
	}
}
