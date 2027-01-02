package controller

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/typesafe"
)

type typeSafeRegionalTransport func(*http.Request) (*http.Response, error)

func (tr typeSafeRegionalTransport) RoundTrip(r *http.Request) (*http.Response, error) { return tr(r) }

func TestTypeSafeRegionalTariffHTTP(t *testing.T) {
	const balance int64 = 100_000
	for _, tc := range []struct {
		name, base, override, host string
		local, rate                float64
		charge                     int64
	}{
		{"global", "https://api.typesafe.ai", "", "api.typesafe.ai", -1, .021, 210},
		{"regional", "https://api.us.typesafe.ai/v1", "", "api.us.typesafe.ai", -1, .0231, 231},
		{"override_to_regional", "https://api.typesafe.ai", "https://api.us.typesafe.ai/v1/systemone", "api.us.typesafe.ai", -1, .0231, 231},
		{"override_to_global", "https://api.us.typesafe.ai", "https://api.typesafe.ai/v1/systemone", "api.typesafe.ai", -1, .021, 210},
		{"operator", "https://api.us.typesafe.ai", "", "api.us.typesafe.ai", .04, .04, 400},
		{"custom_endpoint", "https://api.us.typesafe.ai.example.invalid", "", "api.us.typesafe.ai.example.invalid", -1, .021, 210},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, id := systemOneContext(t, tc.base, balance, false, 1, tc.local)
			if tc.override != "" {
				c.Set(ctxkey.Config, model.ChannelConfig{EndpointURLs: map[string]string{"systemone": tc.override}})
			}
			old := client.HTTPClient
			t.Cleanup(func() { client.HTTPClient = old })
			calls := 0
			client.HTTPClient = &http.Client{Transport: typeSafeRegionalTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, tc.host, r.URL.Hostname())
				require.Equal(t, "/v1/systemone", r.URL.Path)
				hold, err := typesafe.InputQuota(typesafe.AdmissionInputTokens, tc.rate, 1)
				require.NoError(t, err)
				require.Equal(t, balance-hold, reloadUserQuota(t))
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"model":"jev-1.13.0","answers":{"q":{"type":"noul","noul":0.95}},"usage":{"input_tokens":%d,"output_tokens":999999}}`, 10000)))}, nil
			})}
			RelaySystemOne(c)
			drainCriticalTasks(t)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Equal(t, 1, calls)
			require.Equal(t, balance-tc.charge, reloadUserQuota(t))
			require.Equal(t, tc.charge, requestCostQuota(t, id))
			var token model.Token
			require.NoError(t, model.DB.First(&token, fallbackTokenID).Error)
			require.Equal(t, balance-tc.charge, token.RemainQuota)
		})
	}
}
