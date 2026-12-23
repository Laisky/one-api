package anthropic

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/model"
)

// TestClaude56PublicCatalog checks the published Claude 5.6 tariffs, limits and
// request metadata through the adaptor's public pricing methods. It takes a
// test handle and returns nothing; it does not invoke a provider.
func TestClaude56PublicCatalog(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model                           string
		input, output, read, five, hour float64
	}{
		{"claude-opus-5-6", 4, 20, 0.2, 5, 8},
		{"claude-sonnet-5-6", 2, 10, 0.1, 2.5, 4},
	} {
		t.Run(tc.model, func(t *testing.T) {
			t.Parallel()
			a := &Adaptor{}
			require.Contains(t, a.GetModelList(), tc.model)
			config, ok := a.GetDefaultModelPricing()[tc.model]
			require.True(t, ok)
			require.InDelta(t, tc.input*ratio.MilliTokensUsd, a.GetModelRatio(tc.model), 1e-12)
			require.InDelta(t, tc.output*ratio.MilliTokensUsd, config.Ratio*a.GetCompletionRatio(tc.model), 1e-12)
			require.InDelta(t, tc.read*ratio.MilliTokensUsd, config.CachedInputRatio, 1e-12)
			require.InDelta(t, tc.five*ratio.MilliTokensUsd, config.CacheWrite5mRatio, 1e-12)
			require.InDelta(t, tc.hour*ratio.MilliTokensUsd, config.CacheWrite1hRatio, 1e-12)
			require.Empty(t, config.Tiers, "the full 1M context bills at the standard rate")
			require.Empty(t, config.TimeWindows)
			require.EqualValues(t, 1000000, config.ContextLength)
			require.EqualValues(t, 128000, config.MaxOutputTokens)
			require.Zero(t, config.MaxReasoningTokens, "manual thinking budgets are rejected")
			require.ElementsMatch(t, []string{"stop", "max_tokens"}, config.SupportedSamplingParameters)
			require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, config.SupportedReasoningEfforts)
			require.Equal(t, "medium", config.DefaultReasoningEffort)
			require.True(t, IsClaude56(tc.model))
			require.True(t, IsClaude56(" "+strings.ToUpper(tc.model)+" "))
			require.True(t, IsClaudeAdaptiveThinkingModel(tc.model))
		})
	}
	require.False(t, IsClaude56("claude-opus-5-5"))
	require.False(t, IsClaude56("anthropic.claude-opus-5-6"), "cloud namespaces keep their own policy")
}

// TestClaudeOpus45DeprecationNotice keeps the published retirement date visible
// in both Opus 4.5 descriptions. It takes a test handle and returns nothing.
func TestClaudeOpus45DeprecationNotice(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"claude-opus-4-5", "claude-opus-4-5-20251101"} {
		require.Contains(t, ModelRatios[name].Description, "retires 2027-01-22")
	}
}

// TestNormalizeClaude56Controls covers each documented control rewrite and
// local refusal. It takes a test handle and returns nothing.
func TestNormalizeClaude56Controls(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, wantErr string
		wantThinking        string
	}{
		{name: "enabled_becomes_adaptive", body: `{"thinking":{"type":"enabled","budget_tokens":4096}}`, wantThinking: `{"type":"adaptive"}`},
		{name: "disabled_becomes_adaptive", body: `{"thinking":{"type":"disabled"}}`, wantThinking: `{"type":"adaptive"}`},
		{name: "between_tools_becomes_adaptive", body: `{"thinking":{"type":"between_tools"}}`, wantThinking: `{"type":"adaptive"}`},
		{name: "adaptive_display_preserved", body: `{"thinking":{"type":"adaptive","display":"summarized","budget_tokens":1}}`, wantThinking: `{"display":"summarized","type":"adaptive"}`},
		{name: "null_thinking_kept", body: `{"thinking":null}`, wantThinking: `null`},
		{name: "unknown_thinking", body: `{"thinking":{"type":"turbo"}}`, wantErr: "unsupported Claude 5.6 thinking.type"},
		{name: "thinking_not_object", body: `{"thinking":"adaptive"}`, wantErr: "thinking must be an object"},
		{name: "every_effort", body: `{"output_config":{"effort":"max"}}`},
		{name: "unknown_effort", body: `{"output_config":{"effort":"ultra"}}`, wantErr: "unsupported Claude 5.6 effort"},
		{name: "null_output_config", body: `{"output_config":null}`},
		{name: "null_effort", body: `{"output_config":{"effort":null}}`, wantErr: "output_config.effort must be a string"},
		{name: "tool_choice_auto", body: `{"tool_choice":{"type":"auto"}}`},
		{name: "tool_choice_none_string", body: `{"tool_choice":"none"}`},
		{name: "tool_choice_any", body: `{"tool_choice":{"type":"any"}}`, wantErr: "forced tool_choice"},
		{name: "tool_choice_tool", body: `{"tool_choice":{"type":"tool","name":"lookup"}}`, wantErr: "forced tool_choice"},
		{name: "tool_choice_required", body: `{"tool_choice":"required"}`, wantErr: "forced tool_choice"},
		{name: "prefill", body: `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"{"}]}`, wantErr: "assistant prefill"},
		{name: "user_turn_last", body: `{"messages":[{"role":"assistant","content":"hi"},{"role":"user","content":"go"}]}`},
	} {
		for _, modelName := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
			t.Run(modelName+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				var obj map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(`{"temperature":0.2,"top_p":0.9,"top_k":5,"metadata":{"user_id":"u"}}`), &obj))
				var extra map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(tc.body), &extra))
				for key, value := range extra {
					obj[key] = value
				}
				err := NormalizeClaude56Controls(modelName, obj)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					return
				}
				require.NoError(t, err)
				for _, key := range []string{"temperature", "top_p", "top_k"} {
					require.NotContains(t, obj, key)
				}
				require.JSONEq(t, `{"user_id":"u"}`, string(obj["metadata"]), "unrelated fields are preserved")
				if tc.wantThinking != "" {
					require.JSONEq(t, tc.wantThinking, string(obj["thinking"]))
				}
			})
		}
	}

	// Other models are untouched, including their sampling controls.
	obj := map[string]json.RawMessage{"temperature": json.RawMessage(`0.2`), "tool_choice": json.RawMessage(`{"type":"any"}`)}
	require.NoError(t, NormalizeClaude56Controls("claude-opus-5-5", obj))
	require.Contains(t, obj, "temperature")
}

// TestSpeedSpellingsOnStandardOnlyPlatform covers accepted values and every
// spelling that could hide a fast request from a typed or byte-substring check,
// on a platform that serves standard speed only. It takes a test handle and
// returns nothing.
func TestSpeedSpellingsOnStandardOnlyPlatform(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		reject     bool
	}{
		{"absent", `{"model":"claude-opus-5-5"}`, false},
		{"null", `{"speed":null}`, false},
		{"standard", `{"speed":"standard"}`, false},
		{"fast", `{"speed":"fast"}`, true},
		{"uppercase_value", `{"speed":"FAST"}`, true},
		{"non_string", `{"speed":1}`, true},
		{"escaped_key", `{"sp\u0065ed":"fast"}`, true},
		{"case_folded_key", `{"Speed":"fast"}`, true},
		{"long_s_key", `{"ſpeed":"standard"}`, true},
		{"duplicate_last_standard", `{"speed":"fast","speed":"standard"}`, true},
		{"duplicate_both_standard", `{"speed":"standard","speed":"standard"}`, true},
		{"nested_speed_ignored", `{"metadata":{"speed":"fast"},"messages":[{"role":"user","content":"speed: fast"}]}`, false},
		{"not_an_object", `["speed","fast"]`, false},
		{"malformed", `{"speed":"fast"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := BedrockProcessing.Prepare("claude-opus-5-5", []byte(tc.body))
			if tc.reject {
				require.ErrorContains(t, err, "fast mode")
				require.True(t, adaptor.IsUnbillableRequestControl(err), "refusals must map to HTTP 400")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.body, string(got))
		})
	}
}

// TestPrepareRequestBodySpeedAndClaude56 drives the shared final HTTP boundary
// used by the Anthropic, Azure Foundry, Vertex AI and count-tokens paths. It
// takes a test handle and returns nothing.
func TestPrepareRequestBodySpeedAndClaude56(t *testing.T) {
	t.Parallel()
	prepare := func(t *testing.T, name, body string) (string, error) {
		t.Helper()
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		reader, err := PrepareRequestBody(c, name, strings.NewReader(body))
		if err != nil {
			return "", err
		}
		raw, readErr := io.ReadAll(reader)
		require.NoError(t, readErr)
		return string(raw), nil
	}

	// Models without a control policy are checked for fast mode and otherwise
	// forwarded byte-for-byte (signatures and key order are preserved).
	original := `{"model":"claude-opus-5-5","max_tokens":8,"messages":[{"role":"user","content":"<a&b>"}],"speed":"standard"}`
	got, err := prepare(t, "claude-opus-5-5", original)
	require.NoError(t, err)
	require.Equal(t, original, got)
	// The Claude API serves fast mode on Opus 5 and 5.5 but not on these models.
	for _, name := range []string{"claude-opus-4-8", "claude-opus-4-6", "claude-opus-5-6", "claude-sonnet-5-6", "claude-sonnet-5-5", "claude-haiku-5-5"} {
		_, err = prepare(t, name, `{"model":"x","max_tokens":8,"messages":[{"role":"user","content":"hi"}],"speed":"fast"}`)
		require.ErrorContains(t, err, "fast mode", name)
	}
	reader, err := PrepareRequestBody(nil, "claude-opus-5-5", nil)
	require.NoError(t, err)
	require.Nil(t, reader)

	// Claude 5.6 controls are normalized at the boundary.
	got, err = prepare(t, "claude-sonnet-5-6", `{"model":"claude-sonnet-5-6","max_tokens":8,"temperature":1,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(got), &fields))
	require.JSONEq(t, `{"type":"adaptive"}`, string(fields["thinking"]))
	require.NotContains(t, fields, "temperature")
	_, err = prepare(t, "claude-opus-5-6", `{"model":"claude-opus-5-6","max_tokens":8,"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`)
	require.ErrorContains(t, err, "forced tool_choice")
}

// TestClaude56ChatControls checks that converted Chat Completions requests get
// the same refusals before a Claude body is built. It takes a test handle and
// returns nothing.
func TestClaude56ChatControls(t *testing.T) {
	t.Parallel()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	required := "required"
	_, err := prepareClaudeChatControls(c, model.GeneralOpenAIRequest{Model: "claude-opus-5-6", ToolChoice: required})
	require.ErrorContains(t, err, "forced tool_choice")

	effort := "xhigh"
	request, err := prepareClaudeChatControls(c, model.GeneralOpenAIRequest{
		Model: "claude-sonnet-5-6", ReasoningEffort: &effort,
		Thinking: &model.Thinking{Type: "disabled"},
	})
	require.NoError(t, err)
	require.NotNil(t, request.Thinking)
	require.Equal(t, "adaptive", request.Thinking.Type)
	require.JSONEq(t, `{"effort":"xhigh"}`, string(request.OutputConfig))
}

// TestClaude56CompatibilityNormalization checks the typed conversion path that
// strips sampling and rewrites thinking for always-thinking models. It takes a
// test handle and returns nothing.
func TestClaude56CompatibilityNormalization(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"claude-opus-5-6", "claude-sonnet-5-6"} {
		temperature, topP := 0.5, 0.9
		topK := 10
		budget := 2048
		tp, pp, kp := &temperature, &topP, &topK
		thinking := &model.Thinking{Type: "disabled", BudgetTokens: &budget}
		NormalizeModelCompatibility(name, &tp, &pp, &kp, &thinking)
		require.Nil(t, tp)
		require.Nil(t, pp)
		require.Nil(t, kp)
		require.Equal(t, "adaptive", thinking.Type, name)
		require.Nil(t, thinking.BudgetTokens)
	}
}

// TestStopReasonSchemaEnforcementFailed maps the Claude 5.6 schema failure to
// the incomplete Chat finish reason Anthropic's own compatibility layer uses.
// It takes a test handle and returns nothing.
func TestStopReasonSchemaEnforcementFailed(t *testing.T) {
	t.Parallel()
	reason := "schema_enforcement_failed"
	require.Equal(t, "length", stopReasonClaude2OpenAI(&reason))
	unknown := "pause_turn"
	require.Equal(t, "pause_turn", stopReasonClaude2OpenAI(&unknown), "unknown reasons are preserved")
}
