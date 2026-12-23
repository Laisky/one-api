package router

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/state"
)

// TestE2EResponseContinuedOnAnotherChannelKeepsItsModelName proves that a Responses turn
// which a native channel cannot continue, because another channel served the turn before, is
// logged with the model that the client named and not with the one it is mapped to.
func TestE2EResponseContinuedOnAnotherChannelKeepsItsModelName(t *testing.T) {
	state.SetForTest(state.NewMemoryStore(state.DefaultLimits()))
	t.Cleanup(func() { state.SetForTest(nil) })
	env := newE2EEnv(t, e2eKindSuccess,
		e2eChannel{ID: 939831, Type: channeltype.OpenAICompatible, BaseURL: "https://compatible.fixture.invalid", Key: "first", Models: "first-model",
			ModelConfigs: `{"first-model":{"ratio":1,"completion_ratio":2}}`},
		e2eChannel{ID: 939832, Type: channeltype.OpenAI, Key: e2eNativeKey, Models: "alias", ModelMapping: `{"alias":"` + e2eMiniModel + `"}`})

	path, body := e2eClientRequest(e2eResponses, "first-model", false, "")
	first := env.post(t, path, body)
	require.Equal(t, http.StatusOK, first.Code, "%s", first.Body)
	var answer struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(first.Body), &answer))

	path, body = e2eClientRequest(e2eResponses, "alias", false, `,"previous_response_id":"`+answer.ID+`"`)
	second := env.post(t, path, body)
	require.Equal(t, http.StatusOK, second.Code, "%s", second.Body)
	require.Len(t, env.upstream.calls, 2)
	require.Contains(t, string(env.upstream.calls[1].Raw), "ack", "the turn before is sent in full")
	rows := env.logs(t, second.RequestID)
	require.Len(t, rows, 1)
	require.Equal(t, "alias", rows[0].OriginModelName)
	require.Equal(t, e2eMiniModel, rows[0].ModelName)
}
