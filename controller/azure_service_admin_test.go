package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/azure"
	"github.com/Laisky/one-api/relay/channeltype"
	relaycontroller "github.com/Laisky/one-api/relay/controller"
)

// azureSpeechAdminTariff is a positive character tariff for the standard
// Speech target, encoded like the channel editor's model_configs.
const azureSpeechAdminTariff = `{"azure-speech-openai":{"audio":{"input_unit":"characters","input_price_quantity":1000000,"input_price_usd":10}}}`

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

// TestAzureServiceReadiness verifies that the editor's readiness check judges
// the instance it will save: a Speech instance needs a Speech target and the
// operator character tariff, and a legacy instance may not map to one.
func TestAzureServiceReadiness(t *testing.T) {
	speech := `{"azure_service":"speech"}`
	for _, tc := range []struct {
		name  string
		draft map[string]any
		code  int
		want  []string
	}{
		{name: "Speech instance without a tariff", code: http.StatusOK,
			draft: map[string]any{"type": channeltype.Azure, "config": speech, "models": "tts-1", "model_mapping": `{"tts-1":"azure-speech-openai"}`},
			want:  []string{"tts-1>azure-speech-openai:" + relaycontroller.PricingRequirementAzureSpeechTariff}},
		{name: "Speech instance mapped to an Azure OpenAI model", code: http.StatusOK,
			draft: map[string]any{"type": channeltype.Azure, "config": speech, "models": "tts-1", "model_mapping": `{"tts-1":"gpt-4o-mini-tts"}`},
			want:  []string{"tts-1>gpt-4o-mini-tts:" + relaycontroller.PricingRequirementAzureServiceTarget}},
		{name: "priced Speech instance is ready", code: http.StatusOK,
			draft: map[string]any{"type": channeltype.Azure, "config": speech, "models": "tts-1", "model_mapping": `{"tts-1":"azure-speech-openai"}`, "model_configs": azureSpeechAdminTariff},
			want:  []string{}},
		{name: "legacy instance mapped to a Speech target", code: http.StatusOK,
			draft: map[string]any{"type": channeltype.Azure, "models": "tts-1", "model_mapping": `{"tts-1":"azure-speech-openai"}`, "model_configs": azureSpeechAdminTariff},
			want:  []string{"tts-1>azure-speech-openai:" + relaycontroller.PricingRequirementAzureServiceTarget}},
		{name: "unknown service is rejected", code: http.StatusBadRequest,
			draft: map[string]any{"type": channeltype.Azure, "config": `{"azure_service":"speach"}`, "models": "tts-1"}},
		{name: "malformed config is rejected", code: http.StatusBadRequest,
			draft: map[string]any{"type": channeltype.Azure, "config": `{"azure_service":`, "models": "tts-1"}},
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

// TestAzureSpeechResetRefuses verifies that a reset of an Azure Speech
// instance refuses instead of replacing its models with the Azure OpenAI
// defaults, and changes nothing.
func TestAzureSpeechResetRefuses(t *testing.T) {
	_, cleanup := setupUUIDContractTestEnvironment(t)
	t.Cleanup(cleanup)
	mapping, prices := `{"tts-1":"azure-speech-openai"}`, azureSpeechAdminTariff
	channel := &model.Channel{
		Type: channeltype.Azure, Name: "azure-speech-reset", Config: `{"azure_service":"speech"}`,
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

// TestAzureServiceModelDisplay verifies that the models page prices a Speech
// instance with its own tariff, keeps a legacy instance unchanged, and lists
// nothing for an instance with an unknown service.
func TestAzureServiceModelDisplay(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	tariff := map[string]model.ModelConfigLocal{azure.SpeechOpenAIVoices: {Audio: &model.AudioPricingLocal{InputUnit: "characters", InputPriceQuantity: 1e6, InputPriceUsd: 10}}}
	speech := createDisplayChannel(t, "azure-speech-display", channeltype.Azure, azure.SpeechOpenAIVoices, "public", tariff)
	require.NoError(t, model.DB.Model(speech).Update("config", `{"azure_service":"speech"}`).Error)
	unknown := createDisplayChannel(t, "azure-unknown-display", channeltype.Azure, azure.SpeechOpenAIVoices, "public", tariff)
	require.NoError(t, model.DB.Model(unknown).Update("config", `{"azure_service":"speach"}`).Error)
	legacy := createDisplayChannel(t, "azure-legacy-display", channeltype.Azure, "tts-1", "public", nil)

	catalog := fetchModelsDisplay(t, 0, "").Data
	key := func(ch *model.Channel) string { return channeltype.IdToName(ch.Type) + ":" + ch.Name }
	require.Contains(t, catalog[key(speech)].Models, azure.SpeechOpenAIVoices)
	require.Empty(t, catalog[key(unknown)].Models, fmt.Sprintf("%+v", catalog[key(unknown)]))
	require.Contains(t, catalog[key(legacy)].Models, "tts-1")
}
