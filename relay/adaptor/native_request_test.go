package adaptor

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// nativeRequest decodes a Chat request. Parameters: t owns assertions and body is the
// JSON. Returns: the request.
func nativeRequest(t *testing.T, body string) *model.GeneralOpenAIRequest {
	t.Helper()
	var request model.GeneralOpenAIRequest
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	return &request
}

// TestReadFunctionTools verifies the one form of every tool choice and that a tool or a
// choice which would get lost is refused as an error of the request.
func TestReadFunctionTools(t *testing.T) {
	const (
		one = `"tools":[{"type":"function","function":{"name":"a"}}]`
		two = `"tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"b"}}]`
	)
	for body, want := range map[string]struct {
		choice, forced, refusal string
		functions               int
	}{
		`{}`:                                     {choice: ToolChoiceAuto},
		`{"tool_choice":"required"}`:             {choice: ToolChoiceAuto},
		`{` + one + `}`:                          {choice: ToolChoiceAuto, functions: 1},
		`{` + one + `,"tool_choice":"auto"}`:     {choice: ToolChoiceAuto, functions: 1},
		`{` + one + `,"tool_choice":"none"}`:     {choice: ToolChoiceNone, functions: 1},
		`{` + one + `,"tool_choice":"required"}`: {choice: ToolChoiceFunction, forced: "a", functions: 1},
		`{` + two + `,"tool_choice":"required"}`: {choice: ToolChoiceRequired, functions: 2},
		`{` + two + `,"tool_choice":{"type":"function","function":{"name":"b"}}}`: {choice: ToolChoiceFunction, forced: "b", functions: 2},
		`{` + two + `,"tool_choice":{"type":"function","name":"b"}}`:              {choice: ToolChoiceFunction, forced: "b", functions: 2},
		`{` + two + `,"tool_choice":{"type":"function","function":{"name":"c"}}}`: {refusal: "tool_choice"},
		`{` + two + `,"tool_choice":7}`:                                           {refusal: "tool_choice"},
		`{"functions":[{"name":"a"}]}`:                                            {refusal: "declare the functions in tools"},
		`{"tools":[{"type":"web_search"}]}`:                                       {refusal: "web_search"},
		`{"tools":[{"type":"custom","custom":{"name":"a"}}]}`:                     {refusal: "custom"},
	} {
		t.Run(body, func(t *testing.T) {
			tools, err := ReadFunctionTools(nativeRequest(t, body), "fixture")
			if want.refusal != "" {
				require.ErrorContains(t, err, want.refusal)
				require.True(t, IsUnbillableRequestControl(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, want.choice, tools.Choice)
			require.Len(t, tools.Functions, want.functions)
			if want.forced == "" {
				require.Nil(t, tools.Forced)
			} else {
				require.Equal(t, want.forced, tools.Forced.Name)
			}
			forced := RefuseForcedToolChoice(tools, "fixture")
			require.Equal(t, want.choice == ToolChoiceRequired || want.choice == ToolChoiceFunction, IsUnbillableRequestControl(forced))
		})
	}
}

// TestRefuseMedia verifies that a text-only API gets text only, and that the refusal
// names what the caller sent.
func TestRefuseMedia(t *testing.T) {
	require.NoError(t, RefuseMedia(nativeRequest(t, `{"messages":[{"role":"user","content":"hi"},{"role":"assistant"},{"role":"user","content":[{"type":"text","text":"hi"}]}]}`), "fixture"))
	err := RefuseMedia(nativeRequest(t, `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`), "fixture")
	require.ErrorContains(t, err, "image_url")
	require.True(t, IsUnbillableRequestControl(err))
}

// TestReadThinkingControls verifies the reasoning controls of all client formats, and
// that a listed model without reasoning gets none.
func TestReadThinkingControls(t *testing.T) {
	pricing := map[string]ModelConfig{"thinks": {SupportedFeatures: []string{"reasoning"}}, "plain": {}}
	for body, want := range map[string]ThinkingControls{
		`{"model":"thinks"}`:                                                          {},
		`{"model":"thinks","reasoning_effort":"default"}`:                             {},
		`{"model":"thinks","reasoning_effort":"none"}`:                                {On: new(false)},
		`{"model":"thinks","reasoning_effort":"low"}`:                                 {On: new(true)},
		`{"model":"new","reasoning":{"effort":"high"}}`:                               {On: new(true)},
		`{"model":"plain","reasoning_effort":"low"}`:                                  {},
		`{"model":"thinks","thinking":{"type":"adaptive"},"reasoning_effort":"low"}`:  {On: new(true)},
		`{"model":"thinks","thinking":{"type":"enabled","budget_tokens":2048}}`:       {On: new(true), Budget: 2048},
		`{"model":"thinks","thinking":{"type":"disabled"},"reasoning_effort":"high"}`: {On: new(false)},
	} {
		require.Equal(t, want, ReadThinkingControls(nativeRequest(t, body), pricing), body)
	}
}
