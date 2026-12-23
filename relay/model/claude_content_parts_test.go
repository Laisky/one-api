package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// claudeTestText returns a canonical text part.
func claudeTestText(text string) MessageContent {
	return MessageContent{Type: ContentTypeText, Text: &text}
}

// TestClaudeContentPartsKeepsEveryPart proves that each documented or commonly
// replayed part type survives decoding in order.
func TestClaudeContentPartsKeepsEveryPart(t *testing.T) {
	t.Parallel()
	cached := claudeTestText("cached")
	cached.CacheControl = json.RawMessage(`{"ttl":"1h","type":"ephemeral"}`)
	for name, tc := range map[string]struct {
		role, content string
		want          ClaudeMessageParts
	}{
		"nil":        {"user", `null`, ClaudeMessageParts{}},
		"string":     {"user", `"hi"`, ClaudeMessageParts{Content: []MessageContent{claudeTestText("hi")}}},
		"empty_text": {"user", `[{"type":"text"},{"type":"text","text":null},{"type":"text","text":""}]`, ClaudeMessageParts{Content: []MessageContent{claudeTestText("")}}},
		"texts": {"user", `[{"type":"text","text":"a"},{"type":"input_text","text":"b"},{"type":"output_text","text":"c"},{"type":"refusal","refusal":"d"}]`,
			ClaudeMessageParts{Content: []MessageContent{claudeTestText("a"), claudeTestText("b"), claudeTestText("c"), claudeTestText("d")}}},
		"cache_control":      {"user", `[{"type":"text","text":"cached","cache_control":{"type":"ephemeral","ttl":"1h"}}]`, ClaudeMessageParts{Content: []MessageContent{cached}}},
		"null_cache_control": {"user", `[{"type":"text","text":"a","cache_control":null}]`, ClaudeMessageParts{Content: []MessageContent{claudeTestText("a")}}},
		"images": {"user", `[{"type":"image_url","image_url":{"url":"https://a.invalid/1.png","detail":"low"}},{"type":"image_url","image_url":"https://a.invalid/2.png"},{"type":"input_image","image_url":"https://a.invalid/3.png","detail":"high"},{"type":"input_image","file_id":"f"}]`,
			ClaudeMessageParts{Content: []MessageContent{
				{Type: ContentTypeImageURL, ImageURL: &ImageURL{Url: "https://a.invalid/1.png", Detail: "low"}},
				{Type: ContentTypeImageURL, ImageURL: &ImageURL{Url: "https://a.invalid/2.png"}},
				{Type: ContentTypeImageURL, ImageURL: &ImageURL{Url: "https://a.invalid/3.png", Detail: "high"}},
				{Type: ContentTypeFile, FileID: "f"}}}},
		"files": {"user", `[{"type":"file","file":{"file_data":"QQ==","filename":"a.txt"}},{"type":"input_file","file_url":"https://a.invalid/a.pdf"}]`,
			ClaudeMessageParts{Content: []MessageContent{
				{Type: ContentTypeFile, FileData: "QQ==", Filename: "a.txt"}, {Type: ContentTypeFile, FileURL: "https://a.invalid/a.pdf"}}}},
		"json_fragments": {"assistant", `[{"type":"output_json_delta","partial_json":"{\"a\":"},{"type":"output_json_delta","partial_json":"1}"}]`,
			ClaudeMessageParts{Content: []MessageContent{claudeTestText(`{"a":1}`)}}},
		"thinking": {"assistant", `[{"type":"thinking","thinking":"plan","signature":"sig"},{"type":"reasoning","text":"loose"},{"type":"text","text":"a"},{"type":"redacted_thinking","data":"opaque"},{"type":"thinking","thinking":"unsigned"}]`,
			ClaudeMessageParts{Content: []MessageContent{claudeTestText("a")}, Reasoning: "loose\nunsigned", ThinkingBlocks: []ClaudeThinkingBlock{
				{Type: ClaudeThinkingBlockTypeThinking, Thinking: "plan", Signature: "sig"},
				{Type: ClaudeThinkingBlockTypeRedacted, Data: "opaque", AfterText: true}}}},
	} {
		var content any
		require.NoError(t, json.Unmarshal([]byte(tc.content), &content), name)
		got, err := (Message{Role: tc.role, Content: content}).ClaudeContentParts()
		require.NoError(t, err, name)
		require.Equal(t, tc.want, got, name)
	}

	typed := []MessageContent{claudeTestText("a")}
	got, err := (Message{Role: "user", Content: typed}).ClaudeContentParts()
	require.NoError(t, err)
	require.Equal(t, typed, got.Content)
	got, err = (Message{Role: "user", Content: []map[string]any{{"type": "text", "text": "a"}}}).ClaudeContentParts()
	require.NoError(t, err)
	require.Equal(t, typed, got.Content)
}

// TestClaudeContentPartsNamesWhatClaudeCannotTake proves that a part Claude has
// no block for is an error that identifies it and never quotes its payload.
func TestClaudeContentPartsNamesWhatClaudeCannotTake(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ role, content, want string }{
		"audio":            {"user", `[{"type":"text","text":"a"},{"type":"input_audio","input_audio":{"data":"SECRET","format":"wav"}}]`, "content part 1: input_audio is not supported"},
		"video":            {"user", `[{"type":"video_url","video_url":{"url":"https://a.invalid/SECRET"}}]`, "video is not supported"},
		"unknown":          {"user", `[{"type":"hologram","hologram":"SECRET"}]`, `type "hologram" is not supported`},
		"untyped":          {"user", `[{"text":"SECRET"}]`, `type "" is not supported`},
		"scalar":           {"user", `["SECRET"]`, "content part must be an object"},
		"object":           {"user", `{"text":"SECRET"}`, "content must be text or a list"},
		"text_number":      {"user", `[{"type":"text","text":7}]`, "text must be a string"},
		"refusal_number":   {"assistant", `[{"type":"refusal","refusal":7}]`, "refusal must be a string"},
		"empty_image":      {"user", `[{"type":"image_url","image_url":{}}]`, "image_url requires a non-empty url"},
		"file_sources":     {"user", `[{"type":"file","file":{"file_id":"a","file_data":"SECRET"}}]`, "exactly one of"},
		"user_thinking":    {"user", `[{"type":"thinking","thinking":"SECRET","signature":"s"}]`, "thinking belongs to assistant messages"},
		"control_scalar":   {"user", `[{"type":"text","text":"a","cache_control":"ephemeral"}]`, "cache_control must be an object"},
		"long_type_quoted": {"user", `[{"type":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxTAIL"}]`, "is not supported"},
	} {
		var content any
		require.NoError(t, json.Unmarshal([]byte(tc.content), &content), name)
		_, err := (Message{Role: tc.role, Content: content}).ClaudeContentParts()
		require.ErrorContains(t, err, tc.want, name)
		require.NotContains(t, err.Error(), "SECRET", name)
		require.NotContains(t, err.Error(), "TAIL", name)
	}
	_, err := (Message{Role: "user", Content: []MessageContent{{Type: ContentTypeInputAudio, InputAudio: &InputAudio{Data: "a", Format: "wav"}}}}).ClaudeContentParts()
	require.ErrorContains(t, err, "input_audio is not supported")
}

// TestToolCacheControlIsReadButNotForwarded proves a tool's cache breakpoint is
// decoded for the Claude converter and stays off every other provider's wire.
func TestToolCacheControlIsReadButNotForwarded(t *testing.T) {
	t.Parallel()
	var tool Tool
	require.NoError(t, json.Unmarshal([]byte(`{"type":"function","function":{"name":"f"},"cache_control":{"type":"ephemeral"}}`), &tool))
	require.JSONEq(t, `{"type":"ephemeral"}`, string(tool.CacheControl))
	encoded, err := json.Marshal(tool)
	require.NoError(t, err)
	require.JSONEq(t, `{"type":"function","function":{"name":"f"}}`, string(encoded))
}
