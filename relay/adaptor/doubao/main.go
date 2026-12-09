package doubao

import (
	"fmt"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// GetRequestURL returns the Ark endpoint for the relay mode. Chat and Claude
// Messages use chat completions (bots for bot- models); embeddings use the
// multimodal endpoint for vision embedding models and the text endpoint
// otherwise. Parameters: meta is the request meta. It returns the URL or an
// error for an unsupported relay mode.
func GetRequestURL(meta *meta.Meta) (string, error) {
	switch meta.Mode {
	case relaymode.ChatCompletions:
		if strings.HasPrefix(meta.ActualModelName, "bot") {
			return fmt.Sprintf("%s/api/v3/bots/chat/completions", meta.BaseURL), nil
		}
		return fmt.Sprintf("%s/api/v3/chat/completions", meta.BaseURL), nil
	case relaymode.Embeddings:
		if IsMultimodalEmbeddingModel(meta.ActualModelName) {
			// Vision embedding models exist only on the multimodal endpoint.
			return fmt.Sprintf("%s/api/v3/embeddings/multimodal", meta.BaseURL), nil
		}
		return fmt.Sprintf("%s/api/v3/embeddings", meta.BaseURL), nil
	case relaymode.ClaudeMessages:
		// Claude Messages API requests are converted to OpenAI Chat Completions format
		// by ConvertClaudeRequest, so route to the chat completions endpoint
		if strings.HasPrefix(meta.ActualModelName, "bot") {
			return fmt.Sprintf("%s/api/v3/bots/chat/completions", meta.BaseURL), nil
		}
		return fmt.Sprintf("%s/api/v3/chat/completions", meta.BaseURL), nil
	default:
	}
	return "", errors.Errorf("unsupported relay mode %d for doubao", meta.Mode)
}
