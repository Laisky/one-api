package replicate

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

func ChatHandler(c *gin.Context, resp *http.Response) (
	srvErr *model.ErrorWithStatusCode, usage *model.Usage) {
	ctxMeta := meta.GetByContext(c)
	gmw.GetLogger(c).Debug("replicate.ChatHandler",
		zap.Int("status_code", resp.StatusCode),
		zap.Bool("is_stream", ctxMeta.IsStream),
	)

	if resp.StatusCode != http.StatusCreated {
		return replicateStatusError(resp), nil
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return openai.ErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError), nil
	}

	respData := new(ChatResponse)
	if err = json.Unmarshal(respBody, respData); err != nil {
		return openai.ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError), nil
	}

	for {
		err = func() error {
			// get task
			taskReq, err := http.NewRequestWithContext(gmw.Ctx(c),
				http.MethodGet, respData.URLs.Get, nil)
			if err != nil {
				return errors.Wrap(err, "new request")
			}

			taskReq.Header.Set("Authorization", "Bearer "+ctxMeta.APIKey)
			taskResp, err := http.DefaultClient.Do(taskReq)
			if err != nil {
				return errors.Wrap(err, "get task")
			}
			defer taskResp.Body.Close()

			if taskResp.StatusCode != http.StatusOK {
				return replicateStatusFailure(taskResp, "get task")
			}

			taskBody, err := io.ReadAll(taskResp.Body)
			if err != nil {
				return errors.Wrap(err, "read task response")
			}

			taskData := new(ChatResponse)
			if err = json.Unmarshal(taskBody, taskData); err != nil {
				return errors.Wrap(err, "decode task response")
			}

			gmw.GetLogger(c).Debug("replicate task status",
				zap.String("id", taskData.ID),
				zap.String("status", taskData.Status),
			)

			switch taskData.Status {
			case "succeeded":
			case "failed", "canceled":
				recordUnpaidPrediction(c, taskData.Status, taskData.Metrics.InputTokenCount > 0 || taskData.Metrics.OutputTokenCount > 0)
				return errors.Errorf("task failed, [%s]%s", taskData.Status, taskData.Error)
			default:
				time.Sleep(time.Second * 3)
				return errors.WithStack(errNextLoop)
			}

			if ctxMeta.IsStream {
				if taskData.URLs.Stream == "" {
					return errors.New("stream url is empty")
				}

				// request stream url
				responseText, err := chatStreamHandler(c, taskData.URLs.Stream, taskData.Metrics)
				// The prediction already succeeded, so it is paid even when its
				// output could not be read or delivered.
				usage = chatUsage(c, taskData.Metrics, responseText, ctxMeta)
				if err != nil {
					return errors.Wrap(err, "chat stream handler")
				}
				return nil
			}

			// Non-stream mode
			output, err := taskData.GetOutput()
			if err != nil {
				return errors.Wrap(err, "get output")
			}
			responseText := strings.Join(output, "")

			// Construct OpenAI response
			openaiResp := openai.TextResponse{
				Id:      taskData.ID,
				Object:  "chat.completion",
				Created: taskData.CreatedAt.Unix(),
				Model:   ctxMeta.ActualModelName,
				Choices: []openai.TextResponseChoice{
					{
						Index: 0,
						Message: model.Message{
							Role:    "assistant",
							Content: responseText,
						},
						FinishReason: "stop",
					},
				},
			}

			// Calculate usage
			usage = chatUsage(c, taskData.Metrics, responseText, ctxMeta)
			openaiResp.Usage = *usage

			c.JSON(http.StatusOK, openaiResp)
			return nil
		}()
		if err != nil {
			if errors.Is(err, errNextLoop) {
				continue
			}

			return replicateTaskError(err, "chat_task_failed"), usage
		}

		break
	}

	return nil, usage
}

const (
	eventPrefix = "event: "
	dataPrefix  = "data: "
	done        = "[DONE]"
)

// chatUsage returns the usage of a finished prediction. Parameters: c carries the
// request logger, metrics is Replicate's receipt, responseText the whole output and
// ctxMeta the request meta. Returns: the receipt, or a labeled estimate from the
// output for the counts it lacks.
func chatUsage(c *gin.Context, metrics ChatMetrics, responseText string, ctxMeta *meta.Meta) *model.Usage {
	reported := model.Usage{PromptTokens: metrics.InputTokenCount, CompletionTokens: metrics.OutputTokenCount}
	return openai.CompleteTextUsage(c, reported, responseText, false, ctxMeta)
}

// chatStreamHandler reads the output stream of a finished prediction and forwards
// it as chat chunks. Parameters: c is the request context, streamUrl the stream of
// the prediction and metrics its receipt, which the terminal events carry. Returns:
// the text received so far, also beside an error.
func chatStreamHandler(c *gin.Context, streamUrl string, metrics ChatMetrics) (responseText string, err error) {
	// request stream endpoint
	streamReq, err := http.NewRequestWithContext(gmw.Ctx(c), http.MethodGet, streamUrl, nil)
	if err != nil {
		return "", errors.Wrap(err, "new request to stream")
	}

	streamReq.Header.Set("Authorization", "Bearer "+meta.GetByContext(c).APIKey)
	streamReq.Header.Set("Accept", "text/event-stream")
	streamReq.Header.Set("Cache-Control", "no-store")

	resp, err := http.DefaultClient.Do(streamReq)
	if err != nil {
		return "", errors.Wrap(err, "do request to stream")
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", replicateStatusFailure(resp, "request stream")
	}

	lineReader := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)

	common.SetEventStreamHeaders(c)

	ctxMeta := meta.GetByContext(c)

	chunkID := tracing.GenerateChatCompletionID(c)

	// emitToken forwards a single Replicate output token as a well-formed OpenAI
	// chat-completion chunk. RenderStreamChunkWithBridge routes it through the
	// Response API rewrite bridge when the /v1/responses chat fallback installed
	// one (so the client receives Responses API delta events), otherwise it emits
	// a plain chat-completion SSE chunk. Without this, Replicate's raw text tokens
	// reached the client as unparseable `data: <raw text>` lines and rendered
	// nothing (the gptchat UI showed "(no output)").
	emitToken := func(token string) {
		if token == "" {
			return
		}

		chunk := openai_compatible.ChatCompletionsStreamResponse{
			Id:      chunkID,
			Object:  "chat.completion.chunk",
			Created: time.Now().Unix(),
			Model:   ctxMeta.ActualModelName,
			Choices: []openai_compatible.ChatCompletionsStreamResponseChoice{{
				Index: 0,
				Delta: model.Message{Role: "assistant", Content: token},
			}},
		}

		_ = openai_compatible.RenderStreamChunkWithBridge(c, &chunk)
	}

	// finalizeStream emits the terminal SSE events: Response API completion
	// events (carrying usage) when the rewrite bridge is active, otherwise the
	// chat-completion `[DONE]` sentinel.
	finalizeStream := func() {
		openai_compatible.FinalizeStreamWithBridge(c, chatUsage(c, metrics, responseText, ctxMeta))
	}

	doneRendered := false
	pendingEvent := ""
	for {
		line, readErr := lineReader.Next()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}

			return responseText, errors.Wrap(readErr, "read stream line")
		}

		if line.Oversized {
			payloadBytes, readErr := io.ReadAll(line.Large)
			if readErr != nil {
				return responseText, errors.Wrap(readErr, "read oversized stream payload")
			}

			data := string(payloadBytes)
			switch pendingEvent {
			case "output":
				emitToken(data)
				responseText += data
			case "done":
				finalizeStream()
				doneRendered = true
				return responseText, nil
			}
			continue
		}

		lineText := strings.TrimSpace(line.Text())
		if lineText == "" {
			pendingEvent = ""
			continue
		}

		// Handle comments starting with ':'
		if strings.HasPrefix(lineText, ":") {
			continue
		}

		// Parse SSE fields
		if strings.HasPrefix(lineText, eventPrefix) {
			pendingEvent = strings.TrimSpace(lineText[len(eventPrefix):])
			continue
		}

		if strings.HasPrefix(lineText, dataPrefix) {
			data := lineText[len(dataPrefix):]
			switch pendingEvent {
			case "output":
				emitToken(data)
				responseText += data
			case "done":
				finalizeStream()
				doneRendered = true
				return responseText, nil
			}
		}
	}

	if !doneRendered {
		// EOF before Replicate's done event is an interruption; report it so a
		// Claude client never sees the stream as complete.
		openai_compatible.MarkStreamInterrupted(c)
		finalizeStream()
	}

	return responseText, nil
}
