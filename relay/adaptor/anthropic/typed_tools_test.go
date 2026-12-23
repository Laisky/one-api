package anthropic

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestTypedToolDefinition proves only tools whose schema Anthropic defines are taken as
// they are. Functions, also under a type of their own, and hosted searches are converted.
func TestTypedToolDefinition(t *testing.T) {
	for raw, typed := range map[string]bool{
		`{"type":"bash_20250124","name":"bash"}`:                                       true,
		`{"type":"computer_toolset_20260801","unknown_setting":{"a":1}}`:               true,
		`{"type":"function","function":{"name":"lookup"}}`:                             false,
		`{"type":"bash_20250124","function":{"name":"lookup","parameters":{}}}`:        false,
		`{"type":"web_search"}`:                                                        false,
		`{"type":"web_search_20250305","name":"web_search","allowed_domains":["a.b"]}`: false,
	} {
		var tool model.Tool
		require.NoError(t, json.Unmarshal([]byte(raw), &tool))
		if typed {
			require.JSONEq(t, raw, string(TypedToolDefinition(tool)))
		} else {
			require.Empty(t, TypedToolDefinition(tool), raw)
		}
	}
	require.Empty(t, TypedToolDefinition(model.Tool{Type: "bash_20250124"}), "a tool built by a converter has no definition")
}
