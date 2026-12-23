package validator

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGetKnownParameters verifies that the declared request parameters are known.
func TestGetKnownParameters(t *testing.T) {
	t.Parallel()
	knownParams := GetKnownParameters()

	// Test that some key parameters are present
	expectedParams := []string{
		"messages", "model", "temperature", "max_tokens", "tools", "tool_choice",
		"functions", "function_call", "logprobs", "top_logprobs", "frequency_penalty",
		"presence_penalty", "response_format", "reasoning_effort", "modalities",
		"audio", "web_search_options", "thinking", "service_tier", "prediction",
		"max_completion_tokens", "stream", "stream_options", "stop", "top_p",
		"n", "logit_bias", "user", "seed", "verbosity",
	}

	for _, param := range expectedParams {
		require.True(t, knownParams[param], "Expected parameter '%s' to be in known parameters", param)
	}

	// Verify we have a reasonable number of parameters (should be 30+ from GeneralOpenAIRequest)
	require.GreaterOrEqual(t, len(knownParams), 30, "Expected at least 30 known parameters")
}

// TestFindUnknownParameters verifies that only undeclared top-level names are
// reported, and that a body the request decoder will refuse reports none.
func TestFindUnknownParameters(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, json string
		want       []string
	}{
		{name: "known parameters", json: `{"model":"gpt-3.5-turbo","messages":[{"role":"user","content":"Hello"}],"temperature":0.7,"max_tokens":100}`},
		{name: "verbosity low", json: `{"model":"gpt-5","messages":[{"role":"user","content":"Hello"}],"verbosity":"low","reasoning_effort":"minimal"}`},
		{name: "verbosity medium", json: `{"model":"gpt-5","messages":[{"role":"user","content":"Hello"}],"verbosity":"medium"}`},
		{name: "verbosity high with stream options", json: `{"model":"gpt-5-mini","messages":[{"role":"user","content":"Hello"}],"verbosity":"high","stream":true,"stream_options":{"include_usage":true}}`},
		{name: "single unknown", json: `{"model":"gpt-3.5-turbo","messages":[],"temperature":0.7,"unknown_param":"value"}`, want: []string{"unknown_param"}},
		{name: "multiple unknown", json: `{"model":"gpt-3.5-turbo","messages":[],"unknown_param1":"value1","unknown_param2":"value2","unknown_param3":"value3"}`, want: []string{"unknown_param1", "unknown_param2", "unknown_param3"}},
		{name: "known and unknown", json: `{"model":"gpt-3.5-turbo","messages":[],"max_tokens":100,"unknown_param":"value","another_unknown":"value2"}`, want: []string{"another_unknown", "unknown_param"}},
		{name: "nested unknown is ignored", json: `{"model":"gpt-3.5-turbo","messages":[{"role":"user","content":"Hello","unknown_nested_param":"x"}],"tools":[{"type":"function","function":{"name":"test","unknown_function_param":"x"}}],"unknown_top_level":"x"}`, want: []string{"unknown_top_level"}},
		{name: "typo max_token", json: `{"model":"gpt-3.5-turbo","messages":[],"max_token":100}`, want: []string{"max_token"}},
		{name: "typo temprature", json: `{"model":"gpt-3.5-turbo","messages":[],"temprature":0.7}`, want: []string{"temprature"}},
		{name: "typo stream_option", json: `{"model":"gpt-3.5-turbo","messages":[],"stream_option":{"include_usage":true}}`, want: []string{"stream_option"}},
		{name: "future parameters", json: `{"model":"gpt-6","messages":[],"future_param":"some_value","another_future_param":{"nested":"value"}}`, want: []string{"another_future_param", "future_param"}},
		{name: "rerank", json: `{"model":"rerank-v3.5","query":"What is X?","documents":["a","b"],"top_n":2}`},
		{name: "rerank with unknown", json: `{"model":"rerank-v3.5","query":"x","documents":["a"],"unexpected_field":123}`, want: []string{"unexpected_field"}},
		{name: "invalid JSON", json: `{invalid json`},
		{name: "empty object", json: `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.ElementsMatch(t, tc.want, findUnknownParameters([]byte(tc.json)))
		})
	}
}
