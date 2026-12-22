package reasoningreplay

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
)

// TestFieldFor checks that the provider host decides before the channel type and that
// a look-alike host decides nothing.
func TestFieldFor(t *testing.T) {
	for _, test := range []struct {
		name    string
		channel int
		base    string
		want    Field
	}{
		{"groq channel", channeltype.Groq, "https://api.groq.com/openai", FieldReasoning},
		{"groq channel behind a private relay", channeltype.Groq, "http://relay.example.org:8080", FieldReasoning},
		{"generic channel to groq", channeltype.OpenAICompatible, "https://api.groq.com/openai/v1", FieldReasoning},
		{"host without a scheme and with a port", channeltype.OpenAICompatible, "API.X.AI:443/v1", FieldReasoningContent},
		{"host beats the channel type", channeltype.Groq, "https://api.deepseek.com", FieldReasoningContent},
		{"openai has no member", channeltype.OpenAI, "https://api.openai.com", FieldNone},
		{"look-alike suffix", channeltype.OpenAICompatible, "https://notgroq.com", FieldUnknown},
		{"provider name as a subdomain of another host", channeltype.OpenAICompatible, "https://groq.com.example.org", FieldUnknown},
		{"no address", channeltype.OpenAICompatible, "", FieldUnknown},
		{"invalid address", channeltype.OpenAICompatible, "://%zz", FieldUnknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, FieldFor(test.channel, test.base))
		})
	}
}

// TestScopeMessagesAndBody checks that the typed and the raw form follow the same rule.
func TestScopeMessagesAndBody(t *testing.T) {
	for _, test := range []struct {
		name, message string
		field         Field
		want          string
	}{
		{"moves to reasoning", `{"role":"assistant","reasoning_content":"r"}`, FieldReasoning, `{"role":"assistant","reasoning":"r"}`},
		{"moves to reasoning_content", `{"role":"assistant","thinking":"r"}`, FieldReasoningContent, `{"role":"assistant","reasoning_content":"r"}`},
		{"one of two members remains", `{"role":"assistant","reasoning":"r","reasoning_content":"r"}`, FieldReasoningContent, `{"role":"assistant","reasoning_content":"r"}`},
		{"an empty member does not hide text", `{"role":"assistant","reasoning_content":"","reasoning":"r"}`, FieldReasoningContent, `{"role":"assistant","reasoning_content":"r"}`},
		{"no member", `{"role":"assistant","reasoning":"r"}`, FieldNone, `{"role":"assistant"}`},
		{"unknown provider keeps a known member", `{"role":"assistant","reasoning":"r"}`, FieldUnknown, ``},
		{"unknown provider loses thinking", `{"role":"assistant","thinking":"r"}`, FieldUnknown, `{"role":"assistant","reasoning_content":"r"}`},
		{"right member stays", `{"role":"assistant","reasoning":"r"}`, FieldReasoning, ``},
		{"no reasoning", `{"role":"assistant","content":"reasoning"}`, FieldReasoning, ``},
	} {
		t.Run(test.name, func(t *testing.T) {
			want, changes := test.want, test.want != ""
			if !changes {
				want = test.message
			}
			var message model.Message
			require.NoError(t, json.Unmarshal([]byte(test.message), &message))
			history := []model.Message{{Role: "user", Content: "q"}, message}
			scoped, changed := ScopeMessages(history, test.field)
			require.Equal(t, changes, changed)
			require.Equal(t, message, history[1], "the caller's history must not change")
			encoded, err := json.Marshal(scoped[1])
			require.NoError(t, err)
			require.JSONEq(t, want, string(encoded))

			prefix := `{"messages":[{"role":"user","content":"q"},`
			body, changed, err := ScopeBody([]byte(prefix+test.message+`],"future":{"a":1}}`), test.field)
			require.NoError(t, err)
			require.Equal(t, changes, changed)
			require.JSONEq(t, prefix+want+`],"future":{"a":1}}`, string(body))
		})
	}
}

// TestScopeBodyKeepsOtherBodies checks bodies that are no Chat requests and an escaped
// member name, which a plain text search would miss.
func TestScopeBodyKeepsOtherBodies(t *testing.T) {
	for _, body := range []string{`{"reasoning":`, `{"input":"reasoning"}`, `{"messages":"reasoning"}`, `{"messages":["reasoning",null]}`} {
		scoped, changed, err := ScopeBody([]byte(body), FieldReasoning)
		require.NoError(t, err)
		require.False(t, changed, body)
		require.Equal(t, body, string(scoped))
	}
	scoped, changed, err := ScopeBody([]byte(`{"messages":[{"role":"assistant","\u0074hinking":"r"}]}`), FieldReasoning)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, `{"messages":[{"role":"assistant","reasoning":"r"}]}`, string(scoped))
}
