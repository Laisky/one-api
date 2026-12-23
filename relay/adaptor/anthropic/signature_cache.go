package anthropic

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"

	"github.com/patrickmn/go-cache"

	"github.com/Laisky/one-api/relay/model"
)

// signatureCache keeps the signatures of thinking blocks for clients whose protocol has no
// field for them.
var signatureCache = cache.New(24*time.Hour, time.Hour)

// signatureKey returns the cache key of a thinking block. Parameters: tokenID is the API
// key of the caller, conversationID the result of generateConversationID, and message and
// block the position in the conversation.
func signatureKey(tokenID int, conversationID string, message, block int) string {
	return fmt.Sprintf("thinking_sig:token_%d:%s:%d:%d", tokenID, conversationID, message, block)
}

// generateConversationID derives an ID from the user turns and the number of tool calls in
// each answer, which a client replays unchanged. Parameters: messages are the history.
// Returns: the same ID for the same history.
func generateConversationID(messages []model.Message) string {
	var identity strings.Builder
	for i, msg := range messages {
		if msg.Role == "user" {
			content := msg.StringContent()
			fmt.Fprintf(&identity, "u%d:%s;", i, content[:min(len(content), 100)])
		} else if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
			fmt.Fprintf(&identity, "a%d:tools:%d;", i, len(msg.ToolCalls))
		}
	}
	if identity.Len() == 0 {
		identity.WriteString("empty_conversation")
	}
	hash := sha256.Sum256([]byte(identity.String()))
	return fmt.Sprintf("conv_%x", hash[:8])
}
