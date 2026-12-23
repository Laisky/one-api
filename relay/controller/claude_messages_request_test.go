package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestMergeMidArraySystemMessages locks the issue #350 cache-friendly fix: each
// mid-array role:"system" message is folded IN PLACE into an adjacent turn (the
// turn it precedes, else the preceding turn) and removed from the array, while the
// top-level System field is left untouched (so the prompt-cache prefix survives).
func TestMergeMidArraySystemMessages(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		system        any
		messages      []relaymodel.ClaudeMessage
		wantRoles     []string
		wantContains  [][]string // index-aligned with wantRoles: ordered substrings per message
		headUnchanged bool
	}{
		{
			name:   "system folds into the following turn it precedes; head untouched",
			system: "HEAD",
			messages: []relaymodel.ClaudeMessage{
				{Role: "user", Content: "u1"},
				{Role: "system", Content: "MID"},
				{Role: "assistant", Content: "a1"},
			},
			wantRoles:     []string{"user", "assistant"},
			wantContains:  [][]string{{"u1"}, {"MID", "a1"}},
			headUnchanged: true,
		},
		{
			name: "trailing system folds into the preceding turn",
			messages: []relaymodel.ClaudeMessage{
				{Role: "user", Content: "u1"},
				{Role: "system", Content: "MIDT"},
			},
			wantRoles:    []string{"user"},
			wantContains: [][]string{{"u1", "MIDT"}},
		},
		{
			name: "consecutive systems concatenate onto the following turn in order",
			messages: []relaymodel.ClaudeMessage{
				{Role: "user", Content: "u1"},
				{Role: "system", Content: "S1"},
				{Role: "system", Content: []any{map[string]any{"type": "text", "text": "S2"}}},
				{Role: "assistant", Content: "a1"},
			},
			wantRoles:    []string{"user", "assistant"},
			wantContains: [][]string{{"u1"}, {"S1", "S2", "a1"}},
		},
		{
			name: "array of only system messages becomes a single user turn",
			messages: []relaymodel.ClaudeMessage{
				{Role: "system", Content: "S1"},
				{Role: "system", Content: "S2"},
			},
			wantRoles:    []string{"user"},
			wantContains: [][]string{{"S1", "S2"}},
		},
		{
			name:   "no system message leaves the request untouched",
			system: []any{map[string]any{"type": "text", "text": "HEAD"}},
			messages: []relaymodel.ClaudeMessage{
				{Role: "user", Content: "u1"},
				{Role: "assistant", Content: "a1"},
			},
			wantRoles:     []string{"user", "assistant"},
			wantContains:  [][]string{{"u1"}, {"a1"}},
			headUnchanged: true,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := &ClaudeMessagesRequest{System: tt.system, Messages: tt.messages}
			origSystem := tt.system
			mergeMidArraySystemMessages(req)

			if tt.headUnchanged {
				require.Equal(t, origSystem, req.System, "top-level System must be untouched (cache prefix)")
			}

			var roles []string
			for _, m := range req.Messages {
				require.NotEqual(t, "system", m.Role, "no system role may remain in messages")
				roles = append(roles, m.Role)
			}
			require.Equal(t, tt.wantRoles, roles)

			require.Len(t, req.Messages, len(tt.wantContains))
			for i, subs := range tt.wantContains {
				text := relayadaptor.ExtractClaudeContentText(req.Messages[i].Content)
				prev := -1
				for _, s := range subs {
					idx := strings.Index(text, s)
					require.GreaterOrEqualf(t, idx, 0, "message[%d] content %q must contain %q", i, text, s)
					require.Greaterf(t, idx, prev, "message[%d]: %q must appear in order", i, s)
					prev = idx
				}
			}
		})
	}
}

// TestMergeMidArraySystemMessages_EdgeSystemContent covers system entries that
// have no extractable text, have only non-text blocks, or carry cache_control
// metadata on their text blocks.
func TestMergeMidArraySystemMessages_EdgeSystemContent(t *testing.T) {
	t.Parallel()

	t.Run("whitespace only system does not leave an empty message array", func(t *testing.T) {
		t.Parallel()
		req := &ClaudeMessagesRequest{
			Messages: []relaymodel.ClaudeMessage{
				{Role: "system", Content: "   \n\t  "},
			},
		}

		mergeMidArraySystemMessages(req)

		require.Len(t, req.Messages, 1)
		require.Equal(t, "user", req.Messages[0].Role)
		require.Equal(t, " ", req.Messages[0].Content)
	})

	t.Run("non text system block is removed without changing nearby user text", func(t *testing.T) {
		t.Parallel()
		req := &ClaudeMessagesRequest{
			Messages: []relaymodel.ClaudeMessage{
				{Role: "system", Content: []any{
					map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "abc"}},
				}},
				{Role: "user", Content: "u1"},
			},
		}

		mergeMidArraySystemMessages(req)

		require.Len(t, req.Messages, 1)
		require.Equal(t, "user", req.Messages[0].Role)
		require.Equal(t, "u1", req.Messages[0].Content)
	})

	t.Run("cache control text block still contributes text", func(t *testing.T) {
		t.Parallel()
		req := &ClaudeMessagesRequest{
			System: "HEAD",
			Messages: []relaymodel.ClaudeMessage{
				{Role: "user", Content: "u1"},
				{Role: "system", Content: []any{
					map[string]any{
						"type":          "text",
						"text":          "cacheable system text",
						"cache_control": map[string]any{"type": "ephemeral"},
					},
				}},
				{Role: "assistant", Content: "a1"},
			},
		}

		mergeMidArraySystemMessages(req)

		require.Equal(t, "HEAD", req.System)
		require.Len(t, req.Messages, 2)
		require.Equal(t, []string{"user", "assistant"}, []string{req.Messages[0].Role, req.Messages[1].Role})
		require.Contains(t, relayadaptor.ExtractClaudeContentText(req.Messages[1].Content), "cacheable system text")
		require.NotContains(t, relayadaptor.ExtractClaudeContentText(req.Messages[0].Content), "cacheable system text")
	})
}

// TestMergeMidArraySystemMessages_CachePrefixStableAcrossTurns proves the transform
// is deterministic and position-anchored: the shared historical prefix renders
// byte-identically as the conversation grows, so prompt-cache continuity holds.
func TestMergeMidArraySystemMessages_CachePrefixStableAcrossTurns(t *testing.T) {
	t.Parallel()

	turnN := &ClaudeMessagesRequest{
		System: "HEAD",
		Messages: []relaymodel.ClaudeMessage{
			{Role: "user", Content: "u1"},
			{Role: "system", Content: "MID"},
			{Role: "assistant", Content: "a1"},
			{Role: "user", Content: "u2"},
		},
	}
	turnN1 := &ClaudeMessagesRequest{
		System: "HEAD",
		Messages: []relaymodel.ClaudeMessage{
			{Role: "user", Content: "u1"},
			{Role: "system", Content: "MID"},
			{Role: "assistant", Content: "a1"},
			{Role: "user", Content: "u2"},
			{Role: "assistant", Content: "a2"},
			{Role: "user", Content: "u3"},
		},
	}

	mergeMidArraySystemMessages(turnN)
	mergeMidArraySystemMessages(turnN1)

	// Head system is never edited on either turn.
	require.Equal(t, "HEAD", turnN.System)
	require.Equal(t, "HEAD", turnN1.System)

	// Every message of turn N must render byte-identically in turn N+1, otherwise
	// the prompt-cache prefix would be invalidated each turn.
	require.GreaterOrEqual(t, len(turnN1.Messages), len(turnN.Messages))
	for i := range turnN.Messages {
		a, err := json.Marshal(turnN.Messages[i])
		require.NoError(t, err)
		b, err := json.Marshal(turnN1.Messages[i])
		require.NoError(t, err)
		require.Equalf(t, string(a), string(b), "message[%d] must be byte-identical across turns", i)
	}
}

// TestRewriteAndSanitizeClaudeRequestBody_PreservesMidArraySystemAndSignature proves the
// direct HTTP passthrough path is invisible to the #350 fix: the raw body is
// forwarded with the mid-array system message AND extended-thinking signatures intact
// (the struct-level hoist never runs on the raw body).
func TestRewriteAndSanitizeClaudeRequestBody_PreservesMidArraySystemAndSignature(t *testing.T) {
	t.Parallel()

	signature := "ErQCsig+/abcDEF0123=="
	rawBody := `{"model":"claude-opus-4-8","max_tokens":1024,"system":"Head system","messages":[` +
		`{"role":"user","content":"Hello"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"reasoning","signature":"` + signature + `"},{"type":"text","text":"Hi"}]},` +
		`{"role":"system","content":"Mid-conversation operator instruction"},` +
		`{"role":"user","content":"More"}]}`

	request := &ClaudeMessagesRequest{Model: "claude-opus-4-8"}
	result, stats, err := rewriteAndSanitizeClaudeRequestBody([]byte(rawBody), request)
	require.NoError(t, err)
	require.True(t, json.Valid(result))

	// Signature preserved byte-for-byte (no thinking stripped: it is signed).
	require.Equal(t, 0, stats.RemovedThinkingBlocks)
	require.Contains(t, string(result), `"signature":"`+signature+`"`)
	// Mid-array system message forwarded verbatim (passthrough does NOT hoist it).
	require.Contains(t, string(result), `"role":"system"`)
	require.Contains(t, string(result), "Mid-conversation operator instruction")
}

// TestRewriteClaudeRequestBody checks that the forwarded body gets the mapped model, loses
// the fields that the provider refuses, and keeps the text of everything else: a signature
// covers the exact bytes of its thinking block.
func TestRewriteClaudeRequestBody(t *testing.T) {
	t.Parallel()

	const (
		// signature has the characters +, / and = of real base64 text.
		signature = "ErQCCkYICxgCKkAshzhbP3C4GmNpfhqL2nqYBrLXBBmw4DX5yCj0aeS7pjDzRhCJ3+3ASIb1/4dOZWmMuq80AsY0ZLOV6aeX8XXVEgy5FMRVt5Y7LfUQ4QcaDE510gAKyXhc8a9mYSIw2SC/L0FwLDGScqo+ayNoqVTf/mKcpgNqpihUwh2MhY8e9MAqlw3Nu2OjFLcYw4SeKpsBTttKv4tYJDfMPZ7d5ROy2p38YGsRMvHGhXlcPFWH6datYQf/xCY5jabL+PuV3h9AbOFwAtzua96l+UyPX0EnmQrimsbWZOhFp8TlXJVseY5jneDYb616yeayGDnfVrUdkflcZ7+Q6thc00QCxGvalNttxbAibjBLf1EZTJTzPtXHA7hpjRhNKgi4iBJzN+ZkH1FdJYZtQdAJBzwYAQ=="
		// messages has characters that encoding/json escapes by default.
		messages = `[{"role":"user","content":"hello <world> & stuff"},{"role":"assistant","content":[{"type":"thinking","thinking":"I see <code> & 'quotes'","signature":"sigABC+/123=="},{"type":"text","text":"reply with <tags>"}]}]`
	)
	adaptive := &relaymodel.Thinking{Type: "adaptive"}
	for _, tc := range []struct {
		name, body      string
		request         ClaudeMessagesRequest
		want, unwanted  []string // parts of the forwarded text
		kept, removed   []string // root fields
		adaptedThinking bool
	}{
		{name: "thinking signature", request: ClaudeMessagesRequest{Model: "claude-opus-4-6"},
			body: `{"model":"claude-opus-4-6","max_tokens":8192,"messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":[{"type":"thinking","thinking":"Let me think about this...","signature":"ErQCCkYICxgCKkAshzhbP3C4GmNpfhqL2nqYBrLXBBmw4DX5yCj0aeS7pjDz=="},{"type":"text","text":"Hi there!"}]},{"role":"user","content":"Follow up question"}]}`,
			want: []string{`"signature":"ErQCCkYICxgCKkAshzhbP3C4GmNpfhqL2nqYBrLXBBmw4DX5yCj0aeS7pjDz=="`, `"thinking":"Let me think about this..."`}},
		{name: "HTML characters in thinking", request: ClaudeMessagesRequest{Model: "new-model"},
			body: `{"model":"old-model","max_tokens":1024,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"The user wants <html> tags & \"quotes\" in code","signature":"abc123base64sig=="},{"type":"text","text":"response"}]}]}`,
			want: []string{`<html>`, `& \"quotes\"`}, unwanted: []string{`\u003c`, `\u003e`, `\u0026`}},
		{name: "exact signature", request: ClaudeMessagesRequest{Model: "claude-opus-4-6"},
			body: `{"model":"claude-opus-4-6","max_tokens":8192,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"some thought","signature":"` + signature + `"}]}]}`, want: []string{signature}},
		{name: "mapped model", request: ClaudeMessagesRequest{Model: "mapped-model"},
			body: `{"model":"original-model","max_tokens":1024,"messages":[{"role":"user","content":"hello"}]}`},
		{name: "extra_body", request: ClaudeMessagesRequest{Model: "claude-3"},
			body:     `{"model":"claude-3","max_tokens":1024,"extra_body":{"custom":"value"},"messages":[{"role":"user","content":"hi"}]}`,
			unwanted: []string{`"extra_body"`, `"custom"`}},
		{name: "top_p removed", request: ClaudeMessagesRequest{Model: "claude-3"},
			body: `{"model":"claude-3","max_tokens":1024,"top_p":0.9,"messages":[{"role":"user","content":"hi"}]}`, unwanted: []string{`"top_p"`}},
		{name: "top_p kept", request: ClaudeMessagesRequest{Model: "claude-3", TopP: new(0.9)},
			body: `{"model":"claude-3","max_tokens":1024,"top_p":0.9,"messages":[{"role":"user","content":"hi"}]}`, kept: []string{"top_p"}},
		{name: "several signatures", request: ClaudeMessagesRequest{Model: "claude-opus-4-6"},
			body: `{"model":"claude-opus-4-6","max_tokens":8192,"messages":[` +
				`{"role":"user","content":"first question"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"thought 1","signature":"sig1AAAA=="},{"type":"text","text":"answer 1"}]},` +
				`{"role":"user","content":"second question"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"thought 2","signature":"sig2BBBB=="},{"type":"text","text":"answer 2"}]},` +
				`{"role":"user","content":"third question"},` +
				`{"role":"assistant","content":[{"type":"thinking","thinking":"thought 3 with <html> & special chars","signature":"sig3CCCC+/=="},{"type":"text","text":"answer 3"}]},` +
				`{"role":"user","content":"follow up"}` +
				`]}`,
			want: []string{`"signature":"sig1AAAA=="`, `"signature":"sig2BBBB=="`, `"signature":"sig3CCCC+/=="`, `<html>`, `& special chars`}},
		{name: "Unicode in thinking", request: ClaudeMessagesRequest{Model: "claude-opus-4-6"},
			body: `{"model":"claude-opus-4-6","max_tokens":1024,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"用户在问关于中文的问题","signature":"sigUnicode=="},{"type":"text","text":"回答"}]}]}`,
			want: []string{`用户在问关于中文的问题`, `"signature":"sigUnicode=="`}},
		{name: "tool use", request: ClaudeMessagesRequest{Model: "claude-opus-4-6"},
			body: `{"model":"claude-opus-4-6","max_tokens":8192,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"I need to use a tool","signature":"sigTool=="},{"type":"text","text":"Let me check"},{"type":"tool_use","id":"toolu_123","name":"skill_resource","input":{"action":"read","path":"some/path"}}]}]}`,
			want: []string{`"signature":"sigTool=="`, `"id":"toolu_123"`, `"name":"skill_resource"`}},
		{name: "redacted thinking", request: ClaudeMessagesRequest{Model: "claude-opus-4-6"},
			body: `{"model":"claude-opus-4-6","max_tokens":1024,"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"encrypted_data_here","signature":"sigRedacted=="},{"type":"text","text":"response"}]}]}`,
			want: []string{`"type":"redacted_thinking"`, `"signature":"sigRedacted=="`, `"data":"encrypted_data_here"`}},
		{name: "several changes", request: ClaudeMessagesRequest{Model: "new-model"},
			body:    `{"model":"old","max_tokens":1024,"extra_body":{"x":1},"top_p":0.5,"messages":[{"role":"user","content":"test"},{"role":"assistant","content":[{"type":"thinking","thinking":"<b>bold</b> & stuff","signature":"sig=="},{"type":"text","text":"ok"}]}]}`,
			removed: []string{"extra_body", "top_p"}},
		{name: "exact messages", request: ClaudeMessagesRequest{Model: "new"},
			body: `{"model":"old","max_tokens":1024,"messages":` + messages + `}`, want: []string{messages}},
		{name: "other fields", request: ClaudeMessagesRequest{Model: "output-model", Temperature: new(0.5)},
			body: `{"model":"input-model","max_tokens":2048,"temperature":0.5,"top_p":0.8,"extra_body":{"key":"val"},"messages":[{"role":"user","content":"test"}],"system":"You are helpful","tools":[{"name":"test_tool","input_schema":{"type":"object"}}]}`,
			kept: []string{"temperature", "messages", "system", "tools"}, removed: []string{"extra_body", "top_p"}},
		{name: "Opus 4.7 controls", request: ClaudeMessagesRequest{Model: "claude-opus-4-7", Thinking: adaptive},
			body:    `{"model":"claude-opus-4-7","max_tokens":2048,"temperature":0.5,"top_p":0.8,"top_k":32,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"test"}]}`,
			removed: []string{"temperature", "top_p", "top_k"}, adaptedThinking: true},
		{name: "Sonnet 5 controls", request: ClaudeMessagesRequest{Model: "claude-sonnet-5", Thinking: adaptive},
			body:    `{"model":"claude-sonnet-5","max_tokens":2048,"temperature":0.5,"top_p":0.8,"top_k":32,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"test"}]}`,
			removed: []string{"temperature", "top_p", "top_k"}, adaptedThinking: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, _, err := rewriteAndSanitizeClaudeRequestBody([]byte(tc.body), &tc.request)
			require.NoError(t, err)
			for _, part := range tc.want {
				require.Contains(t, string(result), part)
			}
			for _, part := range tc.unwanted {
				require.NotContains(t, string(result), part)
			}
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(result, &fields))
			require.JSONEq(t, `"`+tc.request.Model+`"`, string(fields["model"]))
			for _, field := range tc.kept {
				require.Contains(t, fields, field)
			}
			for _, field := range tc.removed {
				require.NotContains(t, fields, field)
			}
			if tc.adaptedThinking {
				var thinking map[string]any
				require.NoError(t, json.Unmarshal(fields["thinking"], &thinking))
				require.Equal(t, "adaptive", thinking["type"])
				require.NotContains(t, thinking, "budget_tokens")
			}
		})
	}
}
func TestRewriteClaudeRequestBody_NilAndEmptyInputs(t *testing.T) {
	t.Parallel()

	t.Run("nil request", func(t *testing.T) {
		result, _, err := rewriteAndSanitizeClaudeRequestBody([]byte(`{}`), nil)
		require.NoError(t, err)
		assert.Equal(t, `{}`, string(result))
	})

	t.Run("empty raw body", func(t *testing.T) {
		result, _, err := rewriteAndSanitizeClaudeRequestBody(nil, &ClaudeMessagesRequest{})
		require.NoError(t, err)
		assert.Nil(t, result)
	})
}
func TestSanitizeClaudeMessagesRequest(t *testing.T) {
	t.Parallel()

	t.Run("removes top_p when temperature is set", func(t *testing.T) {
		temp := 0.7
		topP := 0.9
		req := &ClaudeMessagesRequest{
			Temperature: &temp,
			TopP:        &topP,
		}
		sanitizeClaudeMessagesRequest(req)
		assert.Nil(t, req.TopP)
		assert.NotNil(t, req.Temperature)
	})

	t.Run("preserves top_p when temperature is nil", func(t *testing.T) {
		topP := 0.9
		req := &ClaudeMessagesRequest{
			TopP: &topP,
		}
		sanitizeClaudeMessagesRequest(req)
		assert.NotNil(t, req.TopP)
	})

	t.Run("nil request does not panic", func(t *testing.T) {
		assert.NotPanics(t, func() {
			sanitizeClaudeMessagesRequest(nil)
		})
	})

	t.Run("Claude Opus 4.7 strips sampling and rewrites legacy thinking", func(t *testing.T) {
		temp := 0.7
		topP := 0.9
		topK := 32
		budgetTokens := 4096
		req := &ClaudeMessagesRequest{
			Model:       "claude-opus-4-7",
			Temperature: &temp,
			TopP:        &topP,
			TopK:        &topK,
			Thinking: &relaymodel.Thinking{
				Type:         "enabled",
				BudgetTokens: &budgetTokens,
			},
		}
		sanitizeClaudeMessagesRequest(req)
		assert.Nil(t, req.Temperature)
		assert.Nil(t, req.TopP)
		assert.Nil(t, req.TopK)
		require.NotNil(t, req.Thinking)
		assert.Equal(t, "adaptive", req.Thinking.Type)
		assert.Nil(t, req.Thinking.BudgetTokens)
	})
}
func TestStripClaudeThinkingFromAssistantHistory(t *testing.T) {
	t.Parallel()

	rawBody := `{"model":"claude-opus-4-6","thinking":{"type":"adaptive"},"metadata":{"trace":"abc"},"messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":[{"type":"thinking","thinking":"plan","signature":"sig1=="},{"type":"text","text":"Answer"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}}]},{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque","signature":"sig2=="}]},{"role":"user","content":"Follow up"}]}`

	sanitized, stats, err := stripClaudeThinkingFromAssistantHistory([]byte(rawBody))
	require.NoError(t, err)
	require.True(t, json.Valid(sanitized))
	assert.Equal(t, 2, stats.RemovedThinkingBlocks)
	assert.Equal(t, 1, stats.RemovedAssistantMessages)
	assert.NotContains(t, string(sanitized), `"type":"thinking"`)
	assert.NotContains(t, string(sanitized), `"type":"redacted_thinking"`)
	assert.Contains(t, string(sanitized), `"type":"text","text":"Answer"`)
	assert.Contains(t, string(sanitized), `"type":"tool_use","id":"toolu_1"`)
	assert.Contains(t, string(sanitized), `"metadata":{"trace":"abc"}`)
	assert.Contains(t, string(sanitized), `"thinking":{"type":"adaptive"}`)

	var parsed map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(sanitized, &parsed))
	var messages []map[string]any
	require.NoError(t, json.Unmarshal(parsed["messages"], &messages))
	require.Len(t, messages, 3)
	assert.Equal(t, "assistant", messages[1]["role"])
	content := messages[1]["content"].([]any)
	require.Len(t, content, 2)
	firstBlock := content[0].(map[string]any)
	assert.Equal(t, "text", firstBlock["type"])
}

func TestStripClaudeThinkingFromAssistantHistory_NoThinkingBlocks(t *testing.T) {
	t.Parallel()

	rawBody := `{"model":"claude-opus-4-6","messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":[{"type":"text","text":"Answer"}]}]}`

	sanitized, stats, err := stripClaudeThinkingFromAssistantHistory([]byte(rawBody))
	require.NoError(t, err)
	assert.Equal(t, rawBody, string(sanitized))
	assert.Equal(t, 0, stats.RemovedThinkingBlocks)
	assert.Equal(t, 0, stats.RemovedAssistantMessages)
}

func TestStripClaudeUnsignedThinkingFromAssistantHistory(t *testing.T) {
	t.Parallel()

	// messages[3] is a redacted_thinking block: it carries opaque `data` instead of a
	// signature and must be replayed byte-for-byte, so only the unsigned `thinking`
	// blocks in messages[2] and messages[4] are dropped.
	rawBody := `{"model":"claude-opus-4-6","messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":[{"type":"thinking","thinking":"signed","signature":"sig1=="},{"type":"text","text":"Answer 1"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"missing signature"},{"type":"text","text":"Answer 2"},{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"x"}}]},{"role":"assistant","content":[{"type":"redacted_thinking","data":"opaque"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"unsigned only"}]},{"role":"user","content":"Follow up"}]}`

	sanitized, stats, err := rewriteAndSanitizeClaudeRequestBody([]byte(rawBody), &ClaudeMessagesRequest{Model: "claude-opus-4-6"})
	require.NoError(t, err)
	require.True(t, json.Valid(sanitized))
	assert.Equal(t, 2, stats.RemovedThinkingBlocks)
	assert.Equal(t, 1, stats.RemovedAssistantMessages)
	assert.Equal(t, []string{"messages[2].content[0]", "messages[4].content[0]"}, stats.Locations)
	assert.Contains(t, string(sanitized), `"signature":"sig1=="`)
	assert.Contains(t, string(sanitized), `"type":"tool_use","id":"toolu_1"`)
	assert.Contains(t, string(sanitized), `"type":"redacted_thinking","data":"opaque"`)
	assert.NotContains(t, string(sanitized), `"thinking":"missing signature"`)
	assert.NotContains(t, string(sanitized), `"thinking":"unsigned only"`)

	var parsed map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(sanitized, &parsed))
	var messages []map[string]any
	require.NoError(t, json.Unmarshal(parsed["messages"], &messages))
	// The assistant turn that held only an unsigned thinking block is dropped entirely.
	require.Len(t, messages, 5)
	assert.Equal(t, "redacted_thinking", messages[3]["content"].([]any)[0].(map[string]any)["type"])
}

func TestRewriteAndSanitizeClaudeRequestBody(t *testing.T) {
	t.Parallel()

	// Body with model to rewrite, extra_body to remove, and unsigned thinking to strip
	rawBody := `{"model":"old-model","extra_body":{"foo":"bar"},"messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":[{"type":"thinking","thinking":"signed","signature":"sig1=="},{"type":"text","text":"Answer 1"}]},{"role":"assistant","content":[{"type":"thinking","thinking":"missing signature"},{"type":"text","text":"Answer 2"}]}]}`

	request := &ClaudeMessagesRequest{Model: "new-model"}
	result, stats, err := rewriteAndSanitizeClaudeRequestBody([]byte(rawBody), request)
	require.NoError(t, err)
	require.True(t, json.Valid(result))

	// Verify rewrite: model changed, extra_body removed
	assert.Contains(t, string(result), `"new-model"`)
	assert.NotContains(t, string(result), `"old-model"`)
	assert.NotContains(t, string(result), `"extra_body"`)

	// Verify sanitize: unsigned thinking removed, signed preserved
	assert.Equal(t, 1, stats.RemovedThinkingBlocks)
	assert.Contains(t, string(result), `"signature":"sig1=="`)
	assert.NotContains(t, string(result), `"thinking":"missing signature"`)
}

func TestRewriteAndSanitizeClaudeRequestBody_NoThinkingToStrip(t *testing.T) {
	t.Parallel()

	rawBody := `{"model":"old-model","messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":[{"type":"thinking","thinking":"signed","signature":"sig1=="},{"type":"text","text":"Answer"}]}]}`

	request := &ClaudeMessagesRequest{Model: "new-model"}
	result, stats, err := rewriteAndSanitizeClaudeRequestBody([]byte(rawBody), request)
	require.NoError(t, err)
	require.True(t, json.Valid(result))

	assert.JSONEq(t, strings.Replace(rawBody, "old-model", "new-model", 1), string(result))
	assert.Equal(t, 0, stats.RemovedThinkingBlocks)
	assert.Equal(t, 0, stats.RemovedAssistantMessages)
	assert.Empty(t, stats.Locations)
}
