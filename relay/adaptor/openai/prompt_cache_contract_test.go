package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
)

// decodeCacheRequest decodes a request body into the root that the admission inspects.
func decodeCacheRequest(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var root map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body), &root))
	return root
}

// TestInspectPromptCacheWriteIntent pins how request controls map to
// OpenAI's GPT-5.6+ cache-write contract, including caller data that must
// never be interpreted as a provider cache control.
func TestInspectPromptCacheWriteIntent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		body          string
		writes        bool
		extended      bool
		breakpoints   int
		optionsPresnt bool
	}{
		{name: "no_controls_is_implicit", body: `{"input":"hi"}`, writes: true},
		{name: "null_options_is_implicit", body: `{"prompt_cache_options":null,"input":"hi"}`, writes: true},
		{name: "explicit_mode_disables_caching", body: `{"prompt_cache_options":{"mode":"explicit"},"input":"hi"}`, optionsPresnt: true},
		{name: "explicit_mode_casefold", body: `{"prompt_cache_options":{"mode":" EXPLICIT "},"input":"hi"}`, optionsPresnt: true},
		{name: "explicit_mode_with_breakpoint", body: `{"prompt_cache_options":{"mode":"explicit"},"input":[{"role":"user","content":[{"type":"input_text","text":"a","prompt_cache_breakpoint":{}}]}]}`,
			writes: true, breakpoints: 1, optionsPresnt: true},
		{name: "requested_implicit_mode", body: `{"prompt_cache_options":{"mode":"implicit"},"input":"hi"}`, writes: true, optionsPresnt: true},
		{name: "prewarm", body: `{"prompt_cache_options":{"mode":"explicit","prewarm":true},"input":"hi"}`, optionsPresnt: true},
		{name: "ttl_only_keeps_implicit_default", body: `{"prompt_cache_options":{"ttl":"30m"},"input":"hi"}`, writes: true, optionsPresnt: true},
		{name: "function_call_output_parts", body: `{"input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"r","prompt_cache_breakpoint":{"ttl":"30m"}}]}]}`,
			writes: true, breakpoints: 1},
		{name: "extended_root_lifetime", body: `{"prompt_cache_options":{"ttl":" 12H "},"input":"hi"}`, writes: true, extended: true, optionsPresnt: true},
		{name: "extended_breakpoint_lifetime", body: `{"input":[{"role":"user","content":[{"type":"input_text","text":"a","prompt_cache_breakpoint":{"ttl":"12h"}}]}]}`,
			writes: true, extended: true, breakpoints: 1},
		{name: "extended_without_any_breakpoint_writes_nothing", body: `{"prompt_cache_options":{"mode":"explicit","ttl":"12h"},"input":"hi"}`, extended: true, optionsPresnt: true},
		{name: "string_output_is_data", body: `{"input":[{"type":"function_call_output","call_id":"c","output":"{\"prompt_cache_breakpoint\":{\"ttl\":\"12h\"}}"}]}`, writes: true},
		{name: "tool_schema_is_data", body: `{"input":"hi","tools":[{"type":"function","name":"f","parameters":{"type":"object","properties":{"x":{"prompt_cache_breakpoint":{"ttl":"12h"}}}}}]}`, writes: true},
		{name: "prompt_variables_are_data", body: `{"prompt":{"id":"pmpt_1","variables":{"x":{"prompt_cache_breakpoint":{"ttl":"12h"}}}}}`, writes: true},
		{name: "literal_text_is_data", body: `{"input":"prompt_cache_breakpoint ttl 12h"}`, writes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			intent, err := InspectPromptCacheWriteIntentRoot(decodeCacheRequest(t, tc.body))
			require.NoError(t, err)
			require.Equal(t, tc.writes, intent.Writes())
			require.Equal(t, tc.extended, intent.Extended)
			require.Equal(t, tc.breakpoints, intent.Breakpoints)
			require.Equal(t, tc.optionsPresnt, intent.OptionsPresent)
		})
	}
}

// TestInspectPromptCacheWriteIntentRejectsUnmeteredControls proves malformed
// and unmetered controls are refused as client control errors.
func TestInspectPromptCacheWriteIntentRejectsUnmeteredControls(t *testing.T) {
	for name, body := range map[string]string{
		"options_ttl_24h":       `{"prompt_cache_options":{"ttl":"24h"}}`,
		"options_ttl_null":      `{"prompt_cache_options":{"ttl":null}}`,
		"options_ttl_number":    `{"prompt_cache_options":{"ttl":1800}}`,
		"options_not_object":    `{"prompt_cache_options":"explicit"}`,
		"options_unknown_mode":  `{"prompt_cache_options":{"mode":"always"}}`,
		"options_mode_null":     `{"prompt_cache_options":{"mode":null}}`,
		"options_prewarm_text":  `{"prompt_cache_options":{"prewarm":"yes"}}`,
		"breakpoint_ttl_24h":    `{"input":[{"role":"user","content":[{"type":"input_text","text":"a","prompt_cache_breakpoint":{"ttl":"24h"}}]}]}`,
		"breakpoint_not_object": `{"input":[{"role":"user","content":[{"type":"input_text","text":"a","prompt_cache_breakpoint":true}]}]}`,
		"breakpoint_ttl_null":   `{"input":[{"role":"user","content":[{"type":"input_text","text":"a","prompt_cache_breakpoint":{"ttl":null}}]}]}`,
		"deep_nesting":          `{"input":` + strings.Repeat("[", 80) + strings.Repeat("]", 80) + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := InspectPromptCacheWriteIntentRoot(decodeCacheRequest(t, body))
			require.Error(t, err)
			require.True(t, adaptor.IsUnbillableRequestControl(err), "client controls must be answered as HTTP 400: %v", err)
		})
	}
}

// TestSanitizePromptCacheOptions proves only metered controls are forwarded.
func TestSanitizePromptCacheOptions(t *testing.T) {
	for _, tc := range []struct {
		name, raw, want string
		keep            bool
	}{
		{name: "normalizes_and_drops_diagnostics", raw: `{"mode":" Explicit ","ttl":"30M","prewarm":false,"comparison_response_id":"resp_x","future":1}`,
			want: `{"mode":"explicit","prewarm":false,"ttl":"30m"}`, keep: true},
		{name: "diagnostics_only", raw: `{"comparison_response_id":"resp_x"}`},
		{name: "empty_object", raw: `{}`},
		{name: "null", raw: `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, keep, err := SanitizePromptCacheOptions(json.RawMessage(tc.raw), false)
			require.NoError(t, err)
			require.Equal(t, tc.keep, keep)
			if tc.keep {
				require.JSONEq(t, tc.want, string(got))
			}
		})
	}
	_, _, err := SanitizePromptCacheOptions(json.RawMessage(`{"ttl":"12h"}`), false)
	require.True(t, adaptor.IsUnbillableRequestControl(err), "a destination that does not sell 12h writes refuses them")
	got, keep, err := SanitizePromptCacheOptions(json.RawMessage(`{"ttl":"12H"}`), true)
	require.NoError(t, err)
	require.True(t, keep)
	require.JSONEq(t, `{"ttl":"12h"}`, string(got))
}
