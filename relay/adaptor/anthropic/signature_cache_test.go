package anthropic

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestSignatureKey pins the parts that keep the signatures of callers, conversations and
// blocks apart.
func TestSignatureKey(t *testing.T) {
	require.Equal(t, "thinking_sig:token_123:conv_abc:5:2", signatureKey(123, "conv_abc", 5, 2))
}

// TestGenerateConversationID checks that the ID follows the start of every user turn.
func TestGenerateConversationID(t *testing.T) {
	// Test with empty messages
	emptyMessages := []model.Message{}
	emptyResult := generateConversationID(emptyMessages)
	require.NotEmpty(t, emptyResult, "Conversation ID should not be empty for empty messages")

	// Test with user messages
	messages := []model.Message{
		{Role: "user", Content: "Hello, how are you?"},
		{Role: "assistant", Content: "I'm doing well, thank you!"},
		{Role: "user", Content: "What's the weather like?"},
	}

	result1 := generateConversationID(messages)
	require.NotEmpty(t, result1, "Conversation ID should not be empty")

	// Same messages should produce same ID
	result2 := generateConversationID(messages)
	require.Equal(t, result1, result2, "Same messages should produce same conversation ID")

	// Different messages should produce different ID
	differentMessages := []model.Message{
		{Role: "user", Content: "Different message"},
	}
	result3 := generateConversationID(differentMessages)
	require.NotEqual(t, result1, result3, "Different messages should produce different conversation IDs")

	// Only the first 100 bytes of a turn count.
	long := func(tail string) []model.Message {
		return []model.Message{{Role: "user", Content: strings.Repeat("a", 100) + tail}}
	}
	require.Equal(t, generateConversationID(long("")), generateConversationID(long("different")))
}
