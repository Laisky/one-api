package replicate

import (
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/common/tracing"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

const (
	eventPrefix = "event: "
	dataPrefix  = "data: "
)

// ChatHandler answers a Chat request: it awaits the prediction and writes its output as
// one answer or as a stream. Parameters: c is the request context and resp the answer to
// the creation request. Returns: the failure, or nil after a delivered answer, and the
// usage, which a succeeded prediction has even when its output was lost.
func ChatHandler(c *gin.Context, resp *http.Response) (
	*model.ErrorWithStatusCode, *model.Usage) {
	ctxMeta := meta.GetByContext(c)
	gmw.GetLogger(c).Debug("replicate.ChatHandler",
		zap.Int("status_code", resp.StatusCode),
		zap.Bool("is_stream", ctxMeta.IsStream),
	)

	created, failed := createdPrediction[ChatInput, ChatMetrics](resp)
	if failed != nil {
		return failed, nil
	}
	task, err := created.await(c, func(metrics ChatMetrics) bool {
		return metrics.InputTokenCount > 0 || metrics.OutputTokenCount > 0
	})
	if err != nil {
		return replicateTaskError(err, "chat_task_failed"), nil
	}

	if ctxMeta.IsStream {
		if task.URLs.Stream == "" {
			return replicateTaskError(errors.New("stream url is empty"), "chat_task_failed"), nil
		}
		responseText, err := chatStreamHandler(c, task.URLs.Stream, task.Metrics)
		usage := chatUsage(c, task.Metrics, responseText, ctxMeta)
		if err != nil {
			return replicateTaskError(errors.Wrap(err, "chat stream handler"), "chat_task_failed"), usage
		}
		return nil, usage
	}

	output, err := task.output()
	if err != nil {
		return replicateTaskError(errors.Wrap(err, "get output"), "chat_task_failed"), nil
	}
	responseText := strings.Join(output, "")
	usage := chatUsage(c, task.Metrics, responseText, ctxMeta)
	c.JSON(http.StatusOK, openai.TextResponse{
		Id:      task.ID,
		Object:  "chat.completion",
		Created: task.CreatedAt.Unix(),
		Model:   ctxMeta.ActualModelName,
		Choices: []openai.TextResponseChoice{{
			Message:      model.Message{Role: "assistant", Content: responseText},
			FinishReason: "stop",
		}},
		Usage: *usage,
	})
	return nil, usage
}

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
	ctxMeta := meta.GetByContext(c)
	streamReq, err := http.NewRequestWithContext(gmw.Ctx(c), http.MethodGet, streamUrl, nil)
	if err != nil {
		return "", errors.Wrap(err, "new request to stream")
	}
	streamReq.Header.Set("Authorization", "Bearer "+ctxMeta.APIKey)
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

	common.SetEventStreamHeaders(c)
	chunkID := tracing.GenerateChatCompletionID(c)
	lines := commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize)
	event := ""
	for {
		line, err := lines.Next()
		if errors.Is(err, io.EOF) {
			// The stream stopped before its done event; a Claude client must not see it as
			// complete.
			openai_compatible.MarkStreamInterrupted(c)
			break
		}
		if err != nil {
			return responseText, errors.Wrap(err, "read stream line")
		}

		var data string
		if line.Oversized {
			payload, err := io.ReadAll(line.Large)
			if err != nil {
				return responseText, errors.Wrap(err, "read oversized stream payload")
			}
			data = string(payload)
		} else {
			text := strings.TrimSpace(line.Text())
			name, isEvent := strings.CutPrefix(text, eventPrefix)
			if isEvent || text == "" {
				event = strings.TrimSpace(name)
				continue
			}
			var isData bool
			if data, isData = strings.CutPrefix(text, dataPrefix); !isData {
				continue
			}
		}

		if event == "done" {
			break
		}
		if event == "output" && data != "" {
			// A token that could not be delivered is still paid, so the stream goes on.
			_ = openai_compatible.RenderStreamChunkWithBridge(c, &openai_compatible.ChatCompletionsStreamResponse{
				Id:      chunkID,
				Object:  "chat.completion.chunk",
				Created: time.Now().Unix(),
				Model:   ctxMeta.ActualModelName,
				Choices: []openai_compatible.ChatCompletionsStreamResponseChoice{{
					Delta: model.Message{Role: "assistant", Content: data},
				}},
			})
			responseText += data
		}
	}
	openai_compatible.FinalizeStreamWithBridge(c, chatUsage(c, metrics, responseText, ctxMeta))
	return responseText, nil
}
