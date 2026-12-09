package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestVertexLiveDashboardModelCatalog exercises the actual administrative
// dashboard handlers, not merely the adaptor method. The suggested Vertex Live
// models bill at Vertex's published Live tariffs, so both the full catalog
// (/api/models) and the zero-config defaults (/api/models/defaults) list them:
// a channel filled from the defaults is servable without operator pricing.
// Parameters: t owns the test. Returns: none. Router AdminAuth remains
// unchanged; no IAM probe occurs.
func TestVertexLiveDashboardModelCatalog(t *testing.T) {
	t.Parallel()
	// vertexModels runs handler and returns the Vertex AI list it serves.
	// Parameters: handler is the dashboard handler. Returns: the model list.
	vertexModels := func(handler gin.HandlerFunc) []string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/models", nil)
		handler(c)
		var body struct {
			Success bool                `json:"success"`
			Data    map[string][]string `json:"data"`
		}
		require.Equal(t, http.StatusOK, w.Code)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		require.True(t, body.Success)
		return body.Data[fmt.Sprint(channeltype.VertextAI)]
	}
	catalog := vertexModels(DashboardListModels)
	defaults := vertexModels(DashboardListDefaultModels)
	for _, name := range []string{"gemini-3.8-live"} {
		require.Contains(t, catalog, name, "%s stays addable from the full catalog", name)
		require.Contains(t, defaults, name, "%s bills at Vertex's published Live tariff, so it is a default", name)
	}
	for _, name := range append(vertexLegacyLiveModelIDs(), "gemini-live-2.5-flash-native-audio") {
		require.NotContains(t, catalog, name, "dashboard suggestions do not determine operator-configured eligibility")
		require.NotContains(t, defaults, name, "dashboard suggestions do not determine operator-configured eligibility")
	}
	require.Contains(t, catalog, "gemini-3.8-flash")
	require.Contains(t, defaults, "gemini-3.8-flash")
}

// TestVertexLiveDefaultPricingDoesNotBorrowDeveloperRates exercises the actual
// admin default-pricing handler. "Load Default" offers Vertex's own Live tariff
// for gemini-3.8-live (including the Vertex-only avatar video output price the
// Developer API catalog lacks) and nothing for Live IDs Vertex does not price.
// Parameters: t owns the test. Returns: none.
func TestVertexLiveDefaultPricingDoesNotBorrowDeveloperRates(t *testing.T) {
	t.Parallel()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/channel/default-pricing?type=%d", channeltype.VertextAI), nil)
	GetChannelDefaultPricing(c)
	var body struct {
		Success bool              `json:"success"`
		Data    map[string]string `json:"data"`
	}
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success)
	var prices map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(body.Data["model_configs"]), &prices))
	require.Contains(t, prices, "gemini-3.8-live")
	var live struct {
		Ratio float64 `json:"ratio"`
		Video struct {
			OutputTokenRatio float64 `json:"output_token_ratio"`
		} `json:"video"`
	}
	require.NoError(t, json.Unmarshal(prices["gemini-3.8-live"], &live))
	require.InDelta(t, 0.375, live.Ratio, 1e-12, "$0.75/1M text input")
	require.InDelta(t, 1/0.75, live.Video.OutputTokenRatio, 1e-12, "$1.00/1M avatar video output, a Vertex-only row")
	require.NotContains(t, prices, "gemini-3.8-live-extended-thinking")
	require.Contains(t, prices, "gemini-3.8-flash")
}
