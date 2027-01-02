package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

func TestDeepInfraPairedRerankHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, model, receipt, extra  string
		balance, hold, charge        int64
		reject, invalid, badResponse bool
	}{
		{"nemotron8b", "nvidia/Nemotron-3.5-Rerank-8B-BF16", `,"input_tokens":4000`, "", 10000, 1639, 100, false, false, false},
		{"nemotron1b", "nvidia/llama-nemotron-rerank-vl-1b-v2", `,"input_tokens":4000`, "", 10000, 103, 20, false, false, false},
		{"qwen06", "Qwen/Qwen3-Reranker-0.6B", `,"input_tokens":4000`, "", 10000, 328, 20, false, false, false},
		{"qwen4", "Qwen/Qwen3-Reranker-4B", `,"input_tokens":4000`, "", 10000, 820, 50, false, false, false},
		{"qwen8", "Qwen/Qwen3-Reranker-8B", `,"input_tokens":4000`, "", 10000, 1639, 100, false, false, false},
		{"missing_receipt", "nvidia/Nemotron-3.5-Rerank-8B-BF16", "", "", 10000, 1639, 1639, false, false, false},
		{"bad_receipt", "nvidia/Nemotron-3.5-Rerank-8B-BF16", `,"input_tokens":-1`, "", 10000, 1639, 1639, false, false, false},
		{"insufficient", "nvidia/Nemotron-3.5-Rerank-8B-BF16", `,"input_tokens":4000`, "", 1638, 1639, 0, true, false, false},
		{"unsupported_option", "nvidia/Nemotron-3.5-Rerank-8B-BF16", `,"input_tokens":4000`, `,"priority":1`, 10000, 1639, 0, true, true, false},
		{"bad_scores_valid_receipt", "nvidia/Nemotron-3.5-Rerank-8B-BF16", `,"input_tokens":4000`, "", 10000, 1639, 100, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, tc.balance, false)
			var calls atomic.Int32
			type obs struct {
				path          string
				queries, docs []string
				err           error
				held          int64
			}
			seen := make(chan obs, 1)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var body struct{ Queries, Documents []string }
				err := json.NewDecoder(r.Body).Decode(&body)
				var user model.User
				if queryErr := model.DB.First(&user, fallbackUserID).Error; queryErr != nil {
					err = queryErr
				}
				seen <- obs{path: r.URL.Path, queries: body.Queries, docs: body.Documents, err: err, held: user.Quota}
				scores := `[0.1,0.9]`
				if tc.badResponse {
					scores = `[0.1]`
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, fmt.Sprintf(`{"scores":%s%s}`, scores, tc.receipt))
			}))
			defer server.Close()
			previous := client.HTTPClient
			client.HTTPClient = server.Client()
			defer func() { client.HTTPClient = previous }()
			c, w, id := protocolContext(t, channeltype.DeepInfra, tc.model, "/v1/rerank", `{"model":"alias","query":"shared query","documents":["doc a","doc b"],"top_n":1`+tc.extra+`}`, server.URL, tc.balance, 1, false, nil)
			m := metalib.GetByContext(c)
			m.Mode = relaymode.Rerank
			metalib.Set2Context(c, m)
			apiErr := RelayRerankHelper(c)
			drainCriticalTasks(t)
			if tc.reject {
				require.NotNil(t, apiErr)
				status := http.StatusForbidden
				if tc.invalid {
					status = http.StatusBadRequest
				}
				require.Equal(t, status, apiErr.StatusCode)
				require.Zero(t, calls.Load())
				require.Equal(t, tc.balance, reloadUserQuota(t))
				var costs int64
				require.NoError(t, model.DB.Model(&model.UserRequestCost{}).Where("request_id = ?", id).Count(&costs).Error)
				require.Zero(t, costs)
				return
			}
			require.EqualValues(t, 1, calls.Load())
			o := <-seen
			require.NoError(t, o.err)
			require.Equal(t, "/v1/inference/"+tc.model, o.path)
			require.Equal(t, []string{"shared query", "shared query"}, o.queries)
			require.Equal(t, []string{"doc a", "doc b"}, o.docs)
			require.Equal(t, tc.balance-tc.hold, o.held)
			require.Equal(t, tc.balance-tc.charge, reloadUserQuota(t))
			require.Equal(t, tc.charge, requestCostQuota(t, id))
			var key model.Token
			require.NoError(t, model.DB.First(&key, fallbackTokenID).Error)
			require.Equal(t, tc.charge, key.UsedQuota)
			if tc.badResponse {
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
			} else {
				require.Nil(t, apiErr)
				require.Contains(t, w.Body.String(), `"index":1`)
				require.NotContains(t, w.Body.String(), `"index":0`)
			}
		})
	}
}
