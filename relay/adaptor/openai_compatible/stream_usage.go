package openai_compatible

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/model"
)

// chatStreamHead is what the final usage chunk of a Chat stream shares with the chunks
// before it.
type chatStreamHead struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
}

// chatStreamProgress remembers what a Chat caller who asked for usage has received.
type chatStreamProgress struct {
	head     chatStreamHead
	reported bool
}

// ResponseModelName returns the model name that an answer shows to the caller.
// Parameters: c is the request context and fallback is used when the context has no
// requested model. Returns: the caller's own model name, before any mapping.
func ResponseModelName(c *gin.Context, fallback string) string {
	if c == nil {
		return fallback
	}
	if name := c.GetString(ctxkey.RequestModel); name != "" {
		return name
	}
	return fallback
}

// observeChatStream records a chunk that is about to be written, if the caller asked
// for usage. Parameters: c is the request context and payload the encoded chunk. An
// unreadable chunk changes nothing, because the caller receives it unchanged anyway.
func observeChatStream(c *gin.Context, payload []byte) {
	if !c.GetBool(ctxkey.ChatStreamUsageRequested) {
		return
	}
	var chunk struct {
		chatStreamHead
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(payload, &chunk) != nil {
		return
	}
	progress := chatStreamProgressOf(c)
	progress.head = chunk.chatStreamHead
	progress.reported = progress.reported || (len(chunk.Usage) > 0 && string(chunk.Usage) != "null")
	c.Set(ctxkey.ChatStreamProgress, progress)
}

// chatStreamProgressOf reads the progress of the current Chat stream. Parameters: c is
// the request context. Returns: the progress, empty before the first chunk.
func chatStreamProgressOf(c *gin.Context) chatStreamProgress {
	value, _ := c.Get(ctxkey.ChatStreamProgress)
	progress, _ := value.(chatStreamProgress)
	return progress
}

// writeChatStreamUsage sends the chunk that stream_options.include_usage promises: no
// choices and the usage of the whole request, right before [DONE]. It does nothing when
// the caller did not ask, a chunk already carried the usage, or the provider reported
// none. Parameters: c is the request context and usage the provider's usage or nil.
// Returns: a wrapped encoding or write error.
func writeChatStreamUsage(c *gin.Context, usage *model.Usage) error {
	if usage == nil || (usage.PromptTokens == 0 && usage.CompletionTokens == 0) || !c.GetBool(ctxkey.ChatStreamUsageRequested) {
		return nil
	}
	progress := chatStreamProgressOf(c)
	if progress.reported || progress.head.Object == "" {
		return nil
	}
	payload, err := json.Marshal(struct {
		chatStreamHead
		Choices []struct{}   `json:"choices"`
		Usage   *model.Usage `json:"usage"`
	}{progress.head, []struct{}{}, usage})
	if err != nil {
		return errors.Wrap(err, "encode the usage chunk of a Chat stream")
	}
	if err := (common.CustomEvent{Data: "data: " + string(payload)}).Render(c.Writer); err != nil {
		return errors.Wrap(err, "write the usage chunk of a Chat stream")
	}
	progress.reported = true
	c.Set(ctxkey.ChatStreamProgress, progress)
	return nil
}
