package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/channeltype"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
)

const (
	// azureSpeechAdminTariff is a positive character tariff for the standard
	// Speech target, encoded like the channel editor's model_configs.
	azureSpeechAdminTariff = `{"azure-speech-openai":{"audio":{"input_unit":"characters","input_price_quantity":1000000,"input_price_usd":10}}}`
	// azureSpeechAdminConfig opts an Azure channel in to Azure Speech.
	azureSpeechAdminConfig = `{"azure_speech_endpoint":"https://example.cognitiveservices.azure.com"}`
)

// readinessRequirements posts a draft and returns "model>upstream:requirement"
// for every gap. Parameters: t owns assertions and draft is the request body.
func readinessRequirements(t *testing.T, draft map[string]any) (int, []string) {
	t.Helper()
	raw, err := json.Marshal(draft)
	require.NoError(t, err)
	w, response := postChannelPricingReadiness(t, string(raw))
	got := make([]string, 0, len(response.Data.Gaps))
	for _, gap := range response.Data.Gaps {
		got = append(got, gap.Model+">"+gap.UpstreamModel+":"+gap.Requirement)
	}
	return w.Code, got
}

// TestAzureSpeechReadiness verifies that the editor's readiness check resolves
// the protocol per model, as the relay does. Without azure_speech_endpoint a
// draft is judged exactly as on main, even with a deployment named like a
// Speech target; with it, only Speech-targeted models need the Speech
// endpoint and character tariff, and chat models keep their own readiness.
func TestAzureSpeechReadiness(t *testing.T) {
	mapping := `{"tts-1":"azure-speech-openai"}`
	legacyGaps := relaycontroller.EvaluateChannelPricingReadiness(relaycontroller.ResolveChannelPricingAdaptor(channeltype.Azure),
		[]string{"tts-1"}, map[string]string{"tts-1": azure.SpeechOpenAIVoices}, nil, time.Now().UTC())
	legacyWant := make([]string, 0, len(legacyGaps))
	for _, gap := range legacyGaps {
		legacyWant = append(legacyWant, gap.Model+">"+gap.UpstreamModel+":"+gap.Requirement)
	}
	for _, tc := range []struct {
		name  string
		draft map[string]any
		code  int
		want  []string
	}{
		{name: "existing row with a deployment named like a Speech target", code: http.StatusOK,
			draft: map[string]any{"type": channeltype.Azure, "models": "tts-1", "model_mapping": mapping},
			want:  legacyWant},
		{name: "Speech route without a tariff", code: http.StatusOK,
			draft: map[string]any{"type": channeltype.Azure, "config": azureSpeechAdminConfig, "models": "gpt-4o,tts-1", "model_mapping": mapping},
			want:  []string{"tts-1>azure-speech-openai:" + relaycontroller.PricingRequirementAzureSpeechTariff}},
		{name: "priced unified channel is ready", code: http.StatusOK,
			draft: map[string]any{"type": channeltype.Azure, "config": azureSpeechAdminConfig, "models": "gpt-4o,tts-1", "model_mapping": mapping, "model_configs": azureSpeechAdminTariff},
			want:  []string{}},
		{name: "invalid Speech endpoint fails the Speech route only", code: http.StatusOK,
			draft: map[string]any{"type": channeltype.Azure, "config": `{"azure_speech_endpoint":"http://example.cognitiveservices.azure.com"}`, "models": "gpt-4o,tts-1", "model_mapping": mapping, "model_configs": azureSpeechAdminTariff},
			want:  []string{"tts-1>azure-speech-openai:" + relaycontroller.PricingRequirementAzureSpeechEndpoint}},
		{name: "malformed config is rejected", code: http.StatusBadRequest,
			draft: map[string]any{"type": channeltype.Azure, "config": `{"azure_speech_endpoint":`, "models": "tts-1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got := readinessRequirements(t, tc.draft)
			require.Equal(t, tc.code, code)
			if tc.code == http.StatusOK {
				require.Equal(t, tc.want, got)
			}
		})
	}
}

// TestAzureSpeechOnlyResetRefuses verifies that a reset of a standalone Speech
// channel refuses instead of replacing its models with the Azure OpenAI
// defaults, and changes nothing.
func TestAzureSpeechOnlyResetRefuses(t *testing.T) {
	_, cleanup := setupUUIDContractTestEnvironment(t)
	t.Cleanup(cleanup)
	mapping, prices := `{"tts-1":"azure-speech-openai"}`, azureSpeechAdminTariff
	channel := &model.Channel{
		Type: channeltype.Azure, Name: "azure-speech-reset", Config: azureSpeechAdminConfig,
		Key: "synthetic-test-key", Status: model.ChannelStatusEnabled, Group: "default",
		Models: "tts-1", ModelMapping: &mapping, ModelConfigs: &prices,
	}
	require.NoError(t, channel.Insert())
	before, beforeAbilities := resetRetentionSnapshot(t, channel.Id)

	recorder := httptest.NewRecorder()
	channelResetTestRouter().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/channel/"+channel.UUID+"/reset_models", nil))
	require.Equal(t, http.StatusConflict, recorder.Code, recorder.Body.String())

	after, afterAbilities := resetRetentionSnapshot(t, channel.Id)
	require.Equal(t, before.Models, after.Models)
	require.Equal(t, before.ModelMapping, after.ModelMapping)
	require.Equal(t, before.ModelConfigs, after.ModelConfigs)
	require.Equal(t, beforeAbilities, afterAbilities)
}

// TestAzureUnifiedResetKeepsSpeechAlias verifies that a reset of a unified
// channel writes the Foundry defaults and keeps its priced Speech alias, with
// its mapping and tariff, instead of dropping it or pricing it from OpenAI.
func TestAzureUnifiedResetKeepsSpeechAlias(t *testing.T) {
	_, cleanup := setupUUIDContractTestEnvironment(t)
	t.Cleanup(cleanup)
	// tts-1 is in the Azure catalog; voice is an alias only this channel's
	// mapping defines. Both must survive a reset of a unified channel.
	for _, alias := range []string{"tts-1", "voice"} {
		mapping, prices := `{"`+alias+`":"azure-speech-openai"}`, azureSpeechAdminTariff
		channel := &model.Channel{
			Type: channeltype.Azure, Name: "azure-unified-reset-" + alias, Config: azureSpeechAdminConfig,
			Key: "synthetic-test-key", Status: model.ChannelStatusEnabled, Group: "default",
			Models: "gpt-4o," + alias, ModelMapping: &mapping, ModelConfigs: &prices,
		}
		require.NoError(t, channel.Insert())

		recorder := httptest.NewRecorder()
		channelResetTestRouter().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/channel/"+channel.UUID+"/reset_models", nil))
		require.Equal(t, http.StatusOK, recorder.Code, "alias=%s: %s", alias, recorder.Body.String())

		after, _ := resetRetentionSnapshot(t, channel.Id)
		require.Contains(t, after.GetSupportedModelNames(), alias)
		for _, name := range channelId2DefaultModels[channeltype.Azure] {
			require.Contains(t, after.GetSupportedModelNames(), name)
		}
		require.Equal(t, azure.SpeechOpenAIVoices, after.GetModelMapping()[alias])
		require.Contains(t, after.GetModelPriceConfigs(), azure.SpeechOpenAIVoices)
	}
}

// TestAzureSpeechModelDisplay verifies that the models page prices a Speech
// route by its own tariff on a unified channel, omits an unpriced Speech
// route, and leaves channels without azure_speech_endpoint unchanged.
func TestAzureSpeechModelDisplay(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	tariff := map[string]model.ModelConfigLocal{azure.SpeechOpenAIVoices: {Audio: &model.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: 10}}}
	mapping := `{"voice":"azure-speech-openai"}`
	unified := createDisplayChannel(t, "azure-unified-display", channeltype.Azure, "gpt-4o,voice", "public", tariff)
	require.NoError(t, model.DB.Model(unified).Updates(map[string]any{"config": azureSpeechAdminConfig, "model_mapping": mapping}).Error)
	unpriced := createDisplayChannel(t, "azure-unpriced-display", channeltype.Azure, "gpt-4o,voice", "public", nil)
	require.NoError(t, model.DB.Model(unpriced).Updates(map[string]any{"config": azureSpeechAdminConfig, "model_mapping": mapping}).Error)
	legacy := createDisplayChannel(t, "azure-legacy-display", channeltype.Azure, "gpt-4o,tts-1", "public", nil)

	catalog := fetchModelsDisplay(t, 0, "").Data
	key := func(ch *model.Channel) string { return channeltype.IdToName(ch.Type) + ":" + ch.Name }
	require.Contains(t, catalog[key(unified)].Models, "gpt-4o")
	require.Contains(t, catalog[key(unified)].Models, "voice")
	require.Contains(t, catalog[key(unpriced)].Models, "gpt-4o", "a missing Speech tariff never hides chat models")
	require.NotContains(t, catalog[key(unpriced)].Models, "voice")
	require.Contains(t, catalog[key(legacy)].Models, "gpt-4o")
	require.Contains(t, catalog[key(legacy)].Models, "tts-1")

	// A Speech route bills only characters: no token price, and text in,
	// audio out, so the modality filter finds it.
	voice := catalog[key(unified)].Models["voice"]
	require.Zero(t, voice.InputPrice)
	require.Zero(t, voice.OutputPrice)
	require.Zero(t, voice.CachedInputPrice)
	require.NotNil(t, voice.AudioPricing)
	require.Equal(t, []string{"text"}, voice.InputModalities)
	require.Equal(t, []string{"audio"}, voice.OutputModalities)
	audioOnly := fetchModelsDisplay(t, 0, "output_modality=audio").Data
	require.Contains(t, audioOnly[key(unified)].Models, "voice")
	require.NotContains(t, audioOnly[key(unified)].Models, "gpt-4o")
}

// TestAzureSpeechHealthProbe verifies that a standalone Speech channel is
// skipped as not applicable, even with a stored or explicit testing model,
// while a unified channel stays chat-probeable and never offers its Speech
// alias as a chat-probe target.
func TestAzureSpeechHealthProbe(t *testing.T) {
	speechMapping := `{"tts-1":"azure-speech-openai","voice":"azure-speech-openai-hd"}`
	stale := "voice"
	speechOnly := &model.Channel{Type: channeltype.Azure, Models: "tts-1,voice", ModelMapping: &speechMapping, Config: azureSpeechAdminConfig, TestingModel: &stale}
	for _, explicit := range []string{"", "voice"} {
		_, _, err := chooseChannelTestModel(speechOnly, explicit)
		require.True(t, isChannelTestNotApplicable(err), "explicit=%q: %v", explicit, err)
	}

	unifiedMapping := `{"voice":"azure-speech-openai"}`
	unified := &model.Channel{Type: channeltype.Azure, Models: "gpt-4o,voice", ModelMapping: &unifiedMapping, Config: azureSpeechAdminConfig}
	picked, _, err := chooseChannelTestModel(unified, "")
	require.NoError(t, err)
	require.Equal(t, "gpt-4o", picked)
	require.NotContains(t, channelTextTestModels(unified), "voice")
	_, _, err = chooseChannelTestModel(unified, "voice")
	require.Error(t, err)
	require.False(t, isChannelTestNotApplicable(err))

	// A mapping value with surrounding spaces is not a Speech target at
	// dispatch, so it is not classified as one for the health check either.
	padded := `{"voice":" azure-speech-openai "}`
	notSpeech := &model.Channel{Type: channeltype.Azure, Models: "voice", ModelMapping: &padded, Config: azureSpeechAdminConfig}
	_, _, err = chooseChannelTestModel(notSpeech, "")
	require.False(t, isChannelTestNotApplicable(err) && strings.Contains(err.Error(), "Azure Speech"), "%v", err)

	// Without azure_speech_endpoint the same mapping is an existing row: its
	// probe selection is unchanged and nothing is skipped as Speech.
	legacy := &model.Channel{Type: channeltype.Azure, Models: "gpt-4o,voice", ModelMapping: &unifiedMapping}
	picked, _, err = chooseChannelTestModel(legacy, "")
	require.NoError(t, err)
	require.Equal(t, "gpt-4o", picked)
}
