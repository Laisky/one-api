package azure

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	dbmodel "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/quota"
)

// TestFoundryFastDeploymentsBillTwiceTheStandardRates checks that a fast-speed
// Foundry deployment costs exactly the published fast price in every token
// category, whether or not the receipt repeats the speed, and that a standard
// deployment advertises no fast price. Parameter t reports a mismatch.
func TestFoundryFastDeploymentsBillTwiceTheStandardRates(t *testing.T) {
	t.Parallel()
	const million = 1_000_000
	// USD per million tokens: input, output, cache read, 5m write, 1h write.
	published := map[string][5]float64{
		"claude-opus-5-5-fast":   {8, 40, .4, 10, 16},
		"claude-fable-5-2-fast":  {16, 80, .4, 20, 32},
		"claude-mythos-5-2-fast": {16, 80, .4, 20, 32},
	}
	provider := &Adaptor{}
	provider.Init(&meta.Meta{ChannelType: channeltype.Azure})
	catalog := provider.GetDefaultModelPricing()
	require.Len(t, FoundryFastClaudeModels, len(published))
	for name, usd := range published {
		require.Contains(t, provider.GetModelList(), name)
		require.Empty(t, catalog[FoundryFastClaudeModels[name]].ServiceTiers, "a standard deployment rejects the speed control")
		for _, speed := range []string{"", "standard", "fast"} {
			receipts := []*relaymodel.Usage{
				{PromptTokens: million}, {CompletionTokens: million},
				{PromptTokensDetails: &relaymodel.UsagePromptTokensDetails{CachedTokens: million}},
				{CacheWrite5mTokens: million}, {CacheWrite1hTokens: million},
			}
			for index, usage := range receipts {
				usage.PromptCache, usage.Speed = relaymodel.PromptCacheExcluded, speed
				result := quota.Compute(quota.ComputeInput{Usage: usage, ModelName: name, GroupRatio: 1,
					ModelRatio: provider.GetModelRatio(name), PricingAdaptor: provider, RequestTime: time.Now().UTC()})
				require.InDelta(t, usd[index]*500_000, result.TotalQuota, 1, "%s speed=%q category %d", name, speed, index)
				require.False(t, result.UnpricedUsage, "%s speed=%q category %d", name, speed, index)
			}
		}
	}
}

// TestFoundryRefusesUnservedProcessing checks that a control Foundry does not
// serve is refused with HTTP 400 before any upstream call, and that a fast-speed
// deployment is called without a speed field. Parameter t reports a mismatch.
func TestFoundryRefusesUnservedProcessing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&dbmodel.Trace{}))
	previous := dbmodel.DB
	dbmodel.DB = db
	t.Cleanup(func() { dbmodel.DB = previous })
	for name, tc := range map[string]struct {
		model, controls string
		refused         string
	}{
		"fast on a standard deployment": {"claude-opus-5-5", `,"speed":"fast"`, "-fast"},
		"fast on a fast deployment":     {"claude-opus-5-5-fast", `,"speed":"fast"`, "without speed"},
		"location":                      {"claude-opus-5-6", `,"inference_geo":"us"`, "deployment type"},
		"fast fallback":                 {"claude-opus-5-5", `,"fallbacks":[{"model":"claude-opus-5","speed":"fast"}]`, "fallbacks"},
		"fast deployment":               {"claude-opus-5-5-fast", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				require.Equal(t, "/anthropic/v1/messages", r.URL.Path)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			m := &meta.Meta{ChannelType: channeltype.Azure, BaseURL: server.URL, APIKey: "test",
				OriginModelName: tc.model, ActualModelName: tc.model}
			meta.Set2Context(c, m)
			provider := &Adaptor{}
			provider.Init(m)
			body := `{"model":"` + tc.model + `","max_tokens":8,"messages":[{"role":"user","content":"hi"}]` + tc.controls + `}`
			resp, err := provider.DoRequest(c, m, bytes.NewBufferString(body))
			if tc.refused == "" {
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())
				require.Equal(t, 1, calls)
				return
			}
			require.ErrorContains(t, err, tc.refused)
			require.True(t, adaptor.IsUnbillableRequestControl(err), "%v", err)
			require.Zero(t, calls)
		})
	}
}
