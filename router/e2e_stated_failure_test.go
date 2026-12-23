package router

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestE2EFailureInsideSuccessAnswer proves that a provider which states its failure in an
// HTTP 200 answer, as Zhipu's v3 API and MiniMax do, never makes the client read
// that failure as a completion: the client gets a 502 with the error, and when another
// channel is left, its answer, for which alone it pays.
func TestE2EFailureInsideSuccessAnswer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		kind         int
		base, served string
		answer       string
	}{
		{"zhipu_v3", channeltype.Zhipu, "https://open.bigmodel.cn", "chatglm_std", `{"code":1211,"msg":"stated failure","success":false}`},
		{"coze", channeltype.Coze, "https://api.coze.com", "bot-1", `{"code":4000,"msg":"stated failure"}`},
		{"ali", channeltype.Ali, "https://dashscope.aliyuncs.com", "qwen-max", `{"code":"InvalidParameter","message":"stated failure","request_id":"x"}`},
		{"ollama", channeltype.Ollama, "https://ollama.fixture.invalid", "llama3", `{"error":"stated failure"}`},
		{"openai_compatible", channeltype.OpenAICompatible, "https://compatible.fixture.invalid", "m1", `{"error":{"message":"stated failure","type":"invalid_request_error","code":"bad"}}`},
		{"error_without_type", channeltype.OpenAICompatible, "https://compatible.fixture.invalid", "m1", `{"error":{"message":"stated failure"}}`},
		{"minimax", channeltype.Minimax, "https://api.minimax.io", "MiniMax-M2", `{"base_resp":{"status_code":1024,"status_msg":"stated failure"}}`},
	} {
		failing := e2eChannel{ID: 939821, Type: tc.kind, BaseURL: tc.base, Key: "id.secret", Priority: 100, Models: e2eMiniModel,
			ModelMapping: `{"` + e2eMiniModel + `":"` + tc.served + `"}`, ModelConfigs: `{"` + tc.served + `":{"ratio":1,"completion_ratio":2}}`}
		healthy := e2eKinds()[2].channel
		healthy.ID, healthy.Key, healthy.Priority = 939822, e2eNativeKey, 10
		for _, protocol := range []string{e2eChat, e2eResponses, e2eMessages} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, protocol, stream), func(t *testing.T) {
					respond := func(call e2eCall) e2eReply {
						if call.Credential == e2eNativeKey {
							return e2eKindSuccess(call)
						}
						return e2eReply{Body: tc.answer}
					}
					path, body := e2eClientRequest(protocol, e2eMiniModel, stream, "")

					alone := newE2EEnv(t, respond, failing).post(t, path, body)
					require.Equal(t, http.StatusBadGateway, alone.Code, "%s", alone.Body)
					require.Contains(t, alone.Body, `"error"`)
					require.Contains(t, alone.Body, "stated failure")

					env := newE2EEnv(t, respond, failing, healthy)
					before := env.ledger(t)
					served := env.post(t, path, body)
					require.Equal(t, http.StatusOK, served.Code, "%s", served.Body)
					require.Len(t, env.upstream.calls, 2)
					// 10 input tokens and 3 output tokens at twice the price.
					require.EqualValues(t, 16, before.UserQuota-env.ledger(t).UserQuota)
				})
			}
		}
	}
}
