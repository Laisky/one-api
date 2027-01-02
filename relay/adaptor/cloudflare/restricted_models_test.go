package cloudflare

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	store "github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/billing/ratio"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

func TestRestrictedCatalogueAdmission(t *testing.T) {
	previousSinks := config.TraceSinks
	config.TraceSinks = []string{config.TraceSinkNone}
	t.Cleanup(func() { config.TraceSinks = previousSinks })
	a := &Adaptor{}
	for _, name := range []string{"@cf/swiss-ai/apertus-v1.5-8b", "@cf/utter-project/eurollm-9b-it", "@cf/mistral/mistral-7b-instruct-v0.2-lora"} {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, a.GetModelList(), name)
			require.True(t, a.RequiresOperatorTariff(name))
			require.Zero(t, ModelRatios[name].Ratio)
			for _, configured := range []bool{false, true} {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
				}))
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				c.Set(ctxkey.ContentType, "application/json")
				if configured {
					cfg := fmt.Sprintf(`{%q:{"ratio":1,"completion_ratio":2}}`, name)
					c.Set(ctxkey.ChannelModel, &store.Channel{ModelConfigs: &cfg})
				}
				m := &meta.Meta{Mode: relaymode.ChatCompletions, ActualModelName: name, OriginModelName: name, BaseURL: srv.URL}
				m.Config.UserID = "mock-account"
				m.Config.EndpointURLs = map[string]string{"chat_completions": srv.URL}
				resp, err := a.DoRequest(c, m, strings.NewReader(`{}`))
				if configured {
					require.NoError(t, err)
					require.NotNil(t, resp)
					require.Equal(t, http.StatusOK, resp.StatusCode)
					require.EqualValues(t, 1, calls.Load())
					_ = resp.Body.Close()
				} else {
					require.ErrorContains(t, err, "requires explicit positive input and output pricing")
					require.Nil(t, resp)
					require.Zero(t, calls.Load())
				}
				srv.Close()
			}
		})
	}
}

func TestPhoneLLMTokenTariff(t *testing.T) {
	const id = "@cf/daily-co/phonellm-mini-alpha-2"
	a := &Adaptor{}
	require.Contains(t, a.GetModelList(), id)
	cfg := ModelRatios[id]
	require.EqualValues(t, 262140, cfg.ContextLength)
	require.InDelta(t, 0.06, cfg.Ratio/ratio.MilliTokensUsd, 1e-12)
	require.InDelta(t, 0.24, cfg.Ratio*cfg.CompletionRatio/ratio.MilliTokensUsd, 1e-12)
	require.False(t, a.RequiresOperatorTariff(id))
}
