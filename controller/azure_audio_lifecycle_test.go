package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

var azureRetiringAudioCases = []struct {
	model string
	dates []string
}{
	{"tts-1", []string{"2027-01-20"}},
	{"tts-1-1106", []string{"2027-01-20"}},
	{"tts-1-hd", []string{"2027-01-20"}},
	{"tts-1-hd-1106", []string{"2027-01-20"}},
	{"gpt-4o-mini-tts", []string{"2027-01-20", "2027-06-15"}},
	{"gpt-4o-mini-tts-2025-03-20", []string{"2027-01-20"}},
	{"gpt-4o-mini-tts-2025-12-15", []string{"2027-06-15"}},
	{"whisper-1", []string{"2027-02-26"}},
}

// TestAzureAudioCatalogDoesNotRecommendRetiringModels checks both admin lists.
// Parameters: t is the test handle. Returns: none.
func TestAzureAudioCatalogDoesNotRecommendRetiringModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/models", DashboardListModels)
	router.GET("/api/models/defaults", DashboardListDefaultModels)

	// fetch reads the given admin model list. Parameters: path is a route.
	// Returns: the channel-type-to-model-list map.
	fetch := func(path string) map[string][]string {
		t.Helper()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, recorder.Code)
		var response struct {
			Success bool                `json:"success"`
			Data    map[string][]string `json:"data"`
		}
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
		require.True(t, response.Success)
		return response.Data
	}

	catalog, defaults := fetch("/api/models"), fetch("/api/models/defaults")
	azure := strconv.Itoa(channeltype.Azure)
	native := strconv.Itoa(channeltype.OpenAI)
	for _, tc := range azureRetiringAudioCases {
		t.Run(tc.model, func(t *testing.T) {
			require.Contains(t, catalog[azure], tc.model, "existing and explicit selections stay supported")
			require.False(t, slices.Contains(defaults[azure], tc.model), "new Azure channels should not prefill %s", tc.model)
			require.Contains(t, defaults[native], tc.model, "Azure policy must not change other providers")
		})
	}
	require.Contains(t, defaults[azure], "gpt-transcribe", "an unaffected transcription option stays recommended")
}

// TestAzureAudioDisplayUsesAzureLifecycle verifies descriptions and the existing
// TTS and transcription prices through the models page's API.
// Parameters: t is the test handle. Returns: none.
func TestAzureAudioDisplayUsesAzureLifecycle(t *testing.T) {
	setupModelsDisplayTestEnv(t)
	var names []string
	for _, tc := range azureRetiringAudioCases {
		names = append(names, tc.model)
	}
	names = append(names, "gpt-transcribe")
	azure := createDisplayChannel(t, "azure-audio-lifecycle", channeltype.Azure, strings.Join(names, ","), "public", nil)
	native := createDisplayChannel(t, "native-audio-lifecycle", channeltype.OpenAI, strings.Join(names, ","), "public", nil)
	catalog := fetchModelsDisplay(t, 0, "").Data
	azureModels := catalog[channeltype.IdToName(azure.Type)+":"+azure.Name].Models
	nativeModels := catalog[channeltype.IdToName(native.Type)+":"+native.Name].Models

	for _, tc := range azureRetiringAudioCases {
		t.Run(tc.model, func(t *testing.T) {
			require.Contains(t, azureModels, tc.model)
			require.Contains(t, nativeModels, tc.model)
			got := azureModels[tc.model]
			for _, date := range tc.dates {
				require.Contains(t, got.Description, date)
			}
			require.NotContains(t, got.Description, "[OpenAI lifecycle:")
			require.Equal(t, nativeModels[tc.model].ModelDisplayTariff, got.ModelDisplayTariff)
		})
	}
	require.Contains(t, nativeModels["tts-1"].Description, "[OpenAI lifecycle:")
	require.Contains(t, nativeModels["tts-1"].Description, "2027-01-06")
	require.Equal(t, nativeModels["gpt-transcribe"], azureModels["gpt-transcribe"])
}

// TestAzureAudioResetRetainsConfiguredModels exercises a real model reset through
// the admin endpoint and SQLite. Parameters: t is the test handle. Returns: none.
func TestAzureAudioResetRetainsConfiguredModels(t *testing.T) {
	_, cleanup := setupUUIDContractTestEnvironment(t)
	t.Cleanup(cleanup)
	const mapping = `{"tts-1":"gpt-4o-mini-tts-2025-12-15"}`
	const prices = `{"gpt-4o-mini-tts-2025-12-15":{"ratio":3.5,"completion_ratio":2}}`
	channel := &model.Channel{
		Type: channeltype.Azure, Name: "azure-audio-reset",
		Key: "synthetic-test-key", Status: model.ChannelStatusEnabled, Group: "default",
		Models: "tts-1,whisper-1,gpt-4o-mini-tts-2025-12-15", ModelMapping: &[]string{mapping}[0], ModelConfigs: &[]string{prices}[0],
	}
	require.NoError(t, channel.Insert())
	before, beforeAbilities := resetRetentionSnapshot(t, channel.Id)
	require.NotEmpty(t, beforeAbilities)

	recorder := httptest.NewRecorder()
	channelResetTestRouter().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/channel/"+channel.UUID+"/reset_models", nil))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var response struct {
		Success bool `json:"success"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success, recorder.Body.String())

	after, afterAbilities := resetRetentionSnapshot(t, channel.Id)
	require.Equal(t, before.ModelMapping, after.ModelMapping)
	require.Equal(t, before.ModelConfigs, after.ModelConfigs)
	require.Subset(t, after.GetSupportedModelNames(), []string{"tts-1", "whisper-1", "gpt-4o-mini-tts-2025-12-15", "gpt-transcribe"})
	require.False(t, slices.Contains(after.GetSupportedModelNames(), "tts-1-hd"), "reset should not add another legacy model")
	require.Subset(t, afterAbilities, beforeAbilities)
}
