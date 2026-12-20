package controller

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestClaudeDiscoveryOwnership checks whether a converted catalog respects tool choice
// and retains ownership when a provider rewrites the function's name.
func TestClaudeDiscoveryOwnership(t *testing.T) {
	const balance int64 = 1_000_000
	for _, tc := range []struct {
		name, tool string
		disabled   bool
	}{
		{"plain", "probe", false},
		{"namespaced", "inventory.lookup", false},
		{"disabled", "probe", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xaiVideoSetup(t, balance, false)
			prior := config.MCPMaxToolRounds
			config.MCPMaxToolRounds = 2
			t.Cleanup(func() { config.MCPMaxToolRounds = prior })
			_, localCalls := heliumMCPRegisterNamedProbe(t, tc.tool, nil)

			var rounds atomic.Int32
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Tools []struct {
						Declarations []struct {
							Name string `json:"name"`
						} `json:"function_declarations"`
					} `json:"tools"`
					Config *gemini.ToolConfig `json:"tool_config"`
				}
				if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&request); err != nil {
					http.Error(w, "invalid native request", http.StatusBadRequest)
					return
				}
				round := rounds.Add(1)
				part := `{"text":"finished"}`
				if round == 1 {
					declared := ""
					for _, group := range request.Tools {
						for _, fn := range group.Declarations {
							declared = fn.Name
						}
					}
					if tc.disabled {
						if declared != "" && (request.Config == nil || request.Config.FunctionCallingConfig.Mode != "NONE") {
							t.Errorf("tool_choice none still permits the declared function %q", declared)
						}
						// Even an unsolicited call must never be executed locally.
						declared = tc.tool
					} else if declared == "" {
						http.Error(w, "expected a discovered function", http.StatusBadRequest)
						return
					}
					part = fmt.Sprintf(`{"functionCall":{"name":%q,"args":{}}}`, declared)
				}
				w.Header().Set("Content-Type", "application/json")
				if _, err := fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[%s]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`, part); err != nil {
					t.Errorf("write fixture: %v", err)
				}
			}))
			t.Cleanup(upstream.Close)
			old := client.HTTPClient
			client.HTTPClient = upstream.Client()
			t.Cleanup(func() { client.HTTPClient = old })
			choice := ""
			if tc.disabled {
				choice = `,"tool_choice":{"type":"none"}`
			}
			payload := `{"model":"alias","max_tokens":128,"messages":[{"role":"user","content":"Hi"}],"tools":[{"type":"tool_search_tool_regex_20251119","name":"tool_search_tool_regex"}]` + choice + `}`
			c, w, id := protocolContext(t, channeltype.Gemini, "gemini-helium", "/v1/messages", payload, upstream.URL, balance, 1, false, &model.ModelConfigLocal{Ratio: 1, CompletionRatio: 1})
			responseNamespaceCleanLedger(t, id)
			apiErr := RelayClaudeMessagesHelper(c)
			drainCriticalTasks(t)
			if tc.disabled {
				require.Zero(t, localCalls.Load(), "tool_choice none must prohibit local execution")
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
				require.EqualValues(t, 1, rounds.Load())
				require.EqualValues(t, 5, requestCostQuota(t, id))
				require.Equal(t, balance-5, reloadUserQuota(t))
				return
			}
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusOK, w.Code)
			require.EqualValues(t, 1, localCalls.Load(), w.Body.String())
			require.EqualValues(t, 2, rounds.Load())
			require.Contains(t, w.Body.String(), "finished")
			require.EqualValues(t, 10, requestCostQuota(t, id))
			require.Equal(t, balance-10, reloadUserQuota(t))
		})
	}
}
