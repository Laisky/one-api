package anthropic

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

func TestThinkingSignatureCache(t *testing.T) {
	// Test basic cache operations
	cache := NewThinkingSignatureCache(time.Hour)

	// Test Store and Get
	key := "test_key"
	signature := "test_signature_value"

	cache.Store(key, signature)

	result := cache.Get(key)
	require.NotNil(t, result, "Expected signature to be found, got nil")
	require.Equal(t, signature, *result)

	// Test non-existent key
	nonExistentResult := cache.Get("non_existent_key")
	require.Nil(t, nonExistentResult, "Expected nil for non-existent key")
}

func TestSignatureCacheTTL(t *testing.T) {
	// Test TTL functionality
	cache := NewThinkingSignatureCache(100 * time.Millisecond)

	key := "ttl_test_key"
	signature := "ttl_test_signature"

	cache.Store(key, signature)

	// Should be available immediately
	result := cache.Get(key)
	require.NotNil(t, result, "Signature should be available immediately after storage")
	require.Equal(t, signature, *result)

	// Wait for TTL to expire
	time.Sleep(150 * time.Millisecond)

	// Should be expired now
	expiredResult := cache.Get(key)
	require.Nil(t, expiredResult, "Signature should be expired after TTL")
}

func TestGenerateSignatureKey(t *testing.T) {
	tokenID := "token_123"
	conversationID := "conv_abc"
	messageIndex := 5
	thinkingIndex := 2

	expected := "thinking_sig:token_123:conv_abc:5:2"
	result := generateSignatureKey(tokenID, conversationID, messageIndex, thinkingIndex)

	require.Equal(t, expected, result)
}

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
}

func TestTruncateForHash(t *testing.T) {
	// Test normal case
	content := "This is a test message"
	result := truncateForHash(content, 10)
	expected := "This is a "
	require.Equal(t, expected, result)

	// Test case where content is shorter than maxLen
	shortContent := "Short"
	result2 := truncateForHash(shortContent, 10)
	require.Equal(t, shortContent, result2)

	// Test empty content
	emptyResult := truncateForHash("", 10)
	require.Empty(t, emptyResult, "Expected empty string for empty input")
}

func TestGetTokenIDFromRequest(t *testing.T) {
	tokenID := 12345
	expected := "token_12345"
	result := getTokenIDFromRequest(tokenID)

	require.Equal(t, expected, result)
}

func TestCacheCleanup(t *testing.T) {
	// Test that cleanup removes expired entries
	cache := NewThinkingSignatureCache(50 * time.Millisecond)

	// Add some entries
	cache.Store("key1", "sig1")
	cache.Store("key2", "sig2")

	// Verify they exist
	require.Len(t, cache.signatures, 2, "Expected 2 entries before expiration")

	// Wait for expiration
	time.Sleep(100 * time.Millisecond)

	// Manually trigger cleanup
	cache.cleanupExpired()

	// Should be empty now
	require.Empty(t, cache.signatures)
}
