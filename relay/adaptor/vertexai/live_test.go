package vertexai

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/logger"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/realtime"
	"github.com/Laisky/one-api/relay/relaymode"
)

// unmeteredLiveGate funds all work; transport-denial tests never forward any.
type unmeteredLiveGate struct{}

// Commit ignores receipts. Parameters: record is unused. Returns: none.
func (unmeteredLiveGate) Commit(realtime.Record) {}

// Ensure funds everything. Parameters: pending is unused. Returns: nil.
func (unmeteredLiveGate) Ensure(realtime.Estimate) error { return nil }

// Finish ignores evidence. Parameters: evidence is unused. Returns: none.
func (unmeteredLiveGate) Finish(realtime.Estimate) {}

// Priceable prices everything. Parameters: e is unused. Returns: nil.
func (unmeteredLiveGate) Priceable(realtime.Estimate) error { return nil }

// vertexLiveTestMeta builds syntactically valid operator settings. Parameters:
// none. Returns: metadata without performing credential or entitlement discovery.
func vertexLiveTestMeta() *meta.Meta {
	m := &meta.Meta{ChannelType: channeltype.VertextAI, Mode: relaymode.Realtime, ActualModelName: "gemini-3.8-live"}
	m.Config.VertexAIProjectID = "fixture-project"
	m.Config.VertexAIADC = `{"type":"service_account","client_email":"fixture@example.invalid"}`
	return m
}

// TestVertexLiveRoutingUsesConfiguredLocation verifies default, regional, global,
// versioned and private-gateway routing. Parameters: t owns the test. Returns:
// none; ordinary REST's model-version global override is deliberately not reused.
// TestVertexLiveModelLocations covers the models whose locations are known.
func TestVertexLiveRoutingUsesConfiguredLocation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, location, version, base, want string
	}{
		{"default", "", "", "", "wss://us-central1-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent"},
		{"regional", "europe-west4", "", "", "wss://europe-west4-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent"},
		{"global explicit", "global", "v1beta1", "", "wss://aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
		{"gateway prefix", "asia-northeast1", "v1beta1", "https://gateway.example.test/prefix/v1/", "wss://gateway.example.test/prefix/ws/google.cloud.aiplatform.v1beta1.LlmBidiService/BidiGenerateContent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := vertexLiveTestMeta()
			m.Config.Region, m.Config.APIVersion, m.BaseURL = tc.location, tc.version, tc.base
			m.ActualModelName = "operator-configured-native-model"
			got, err := LiveRequestURL(m)
			require.NoError(t, err)
			require.Equal(t, tc.want, got, "the catalog is not a transport allowlist")
		})
	}
}

// TestVertexLiveModelLocations routes models that Google serves in few locations. The channel's
// region keeps its geography, and an operator's own endpoint keeps the region as it is.
func TestVertexLiveModelLocations(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ model, region, want string }{
		{"gemini-3.5-transcribe-live", "", "global"},
		{"gemini-3.5-transcribe-live", "global", "global"},
		{"gemini-3.5-transcribe-live", "US-central1", "us"},
		{"gemini-3.5-transcribe-live", "europe-west4", "eu"},
		{"gemini-3.5-transcribe-live", "europe-west2", "europe-west2"},
		{"gemini-3.5-transcribe-live", "asia-northeast1", "asia-northeast1"},
		{"gemini-transcribe-live-1", "", "us"},
		{"gemini-transcribe-live-1", "global", "us"},
		{"gemini-transcribe-live-1", "eu", "eu"},
		{"gemini-3.8-live", "", "us-central1"},
		{"gemini-3.8-live", "global", "us-central1"},
		{"gemini-3.8-live", "asia-south1", "asia-south1"},
		{"gemini-3.8-live", "europe-west4", "eu"},
		{"gemini-3.5-live-translate-preview", "", "global"},
		{"gemini-3.5-live-translate-preview", "us-central1", "us-central1"},
		{"gemini-live-2.5-flash-native-audio", "us-east4", "us-east4"},
		{"gemini-live-2.5-flash-native-audio", "", "us-central1"},
	} {
		t.Run(tc.model+"/"+tc.region, func(t *testing.T) {
			t.Parallel()
			m := vertexLiveTestMeta()
			m.ActualModelName, m.Config.Region = tc.model, tc.region
			require.Equal(t, tc.want, vertexLiveLocation(m))
			hosts := map[string]string{"global": "aiplatform.googleapis.com", "us": "aiplatform.us.rep.googleapis.com", "eu": "aiplatform.eu.rep.googleapis.com"}
			host := hosts[tc.want]
			if host == "" {
				host = tc.want + "-aiplatform.googleapis.com"
			}
			endpoint, err := LiveRequestURL(m)
			require.NoError(t, err)
			require.Equal(t, "wss://"+host+"/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent", endpoint)
			if tc.region != "" {
				m.BaseURL = "https://gateway.example.test"
				require.Equal(t, strings.ToLower(tc.region), vertexLiveLocation(m))
			}
		})
	}
}

// TestVertexLiveEndpointSafety distinguishes syntax/security checks from access
// policy. Parameters: t owns the test. Returns: none; no hosts are contacted.
func TestVertexLiveEndpointSafety(t *testing.T) {
	t.Parallel()
	for _, edit := range []func(*meta.Meta){
		func(m *meta.Meta) { m.Config.VertexAIProjectID = "" },
		func(m *meta.Meta) { m.Config.VertexAIProjectID = "other/project" },
		func(m *meta.Meta) { m.Config.Region = "../global" },
		func(m *meta.Meta) { m.ActualModelName = "../other-model" },
		func(m *meta.Meta) { m.Config.APIVersion = "v1alpha" },
		func(m *meta.Meta) { m.BaseURL = "http://remote.example.test" },
		func(m *meta.Meta) { m.BaseURL = "https://secret@example.test" },
		func(m *meta.Meta) { m.BaseURL = "https://example.test?key=secret" },
		func(m *meta.Meta) { m.BaseURL = "https://example.test#fragment" },
	} {
		m := vertexLiveTestMeta()
		edit(m)
		_, err := LiveRequestURL(m)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}

// TestVertexLiveUpstreamDenialsAreNotLocalModelRestrictions checks real HTTP
// upgrade rejections, OAuth isolation and sanitized errors. Parameters: t owns
// the servers and token cache entries. Returns: none; no Google account is used.
func TestVertexLiveUpstreamDenialsAreNotLocalModelRestrictions(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") != "Bearer provider-fixture" || r.Header.Get("X-Goog-Api-Key") != "" || r.URL.RawQuery != "" {
					t.Error("upstream credentials were not isolated")
				}
				http.Error(w, "private-provider-detail", status)
			}))
			t.Cleanup(upstream.Close)
			m := vertexLiveTestMeta()
			m.ActualModelName = "operator-configured-native-model"
			m.ChannelId, m.BaseURL = 984300+status, upstream.URL
			cacheKey := fmt.Sprintf("vertexai-token-%d", m.ChannelId)
			Cache.Set(cacheKey, "provider-fixture", time.Minute)
			t.Cleanup(func() { Cache.Delete(cacheKey) })
			engine := gin.New()
			engine.GET("/v1/realtime", func(c *gin.Context) {
				gmw.SetLogger(c, logger.Logger)
				gemini.SetLiveSpendGate(c, unmeteredLiveGate{})
				biz, usage := LiveHandler(c, m)
				if biz == nil || usage != nil {
					t.Error("denial was not returned before downstream upgrade")
					c.Status(http.StatusInternalServerError)
					return
				}
				c.JSON(biz.StatusCode, gin.H{"error": biz.Error})
			})
			gateway := httptest.NewServer(engine)
			t.Cleanup(gateway.Close)
			req, err := http.NewRequest(http.MethodGet, gateway.URL+"/v1/realtime", nil)
			require.NoError(t, err)
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", "websocket")
			req.Header.Set("Authorization", "Bearer caller-fixture")
			resp, err := gateway.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, status, resp.StatusCode)
			require.EqualValues(t, 1, calls.Load())
			require.Contains(t, string(body), "gemini_live_connect")
			for _, secret := range []string{"provider-fixture", "caller-fixture", "private-provider-detail"} {
				require.False(t, strings.Contains(string(body), secret))
			}
		})
	}
}
