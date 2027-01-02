package router

import (
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// TestE2ECohereParse runs the shipped router, token auth, distributor and
// billing controller; the TLS fixture intercepts every provider dial.
func TestE2ECohereParse(t *testing.T) {
	const native = "https://api.cohere.com"
	const key = "e2e-cohere-parse"
	const path = "/api/paas/v4/layout_parsing"
	const response = `{"id":"parsed","pages":[{"type":"blocks","index":0,"blocks":[{"type":"text","content":"Keep exact response","bounding_box":{"top_left_x":10}}]}],"meta":{"billed_units":{"pages":1}},"finish_reason":"COMPLETE"}`
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(e2ePNG(t, 4, 4))
	payload := `{"model":"parse-alias","file":"` + uri + `","output_format":"blocks"}`
	channel := e2eChannel{ID: 939866, Type: channeltype.Cohere, Key: key, BaseURL: native, Models: "parse-alias", ModelMapping: `{"parse-alias":"parse-v5.1"}`}
	responder := func(e2eCall) e2eReply {
		return e2eReply{Status: http.StatusOK, ContentType: "application/json", Body: response}
	}
	t.Run("default_endpoint_selects_cohere", func(t *testing.T) {
		env := newE2EEnv(t, responder, channel, e2eChannel{ID: 939867, Type: channeltype.OpenAI, Key: "no-ocr", Priority: 10, BaseURL: e2eNativeOpenAIBase, Models: "parse-alias"})
		before := env.ledger(t)
		res := env.post(t, path, payload)
		require.Equal(t, http.StatusOK, res.Code, res.Body)
		require.Equal(t, response, res.Body)
		require.Empty(t, env.upstream.callsFor("no-ocr"))
		calls := env.upstream.callsFor(key)
		require.Len(t, calls, 1)
		require.Equal(t, "/v2/parse", calls[0].Path)
		require.Equal(t, "parse-v5.1", calls[0].Body["model"])
		require.Equal(t, "blocks", calls[0].Body["output_format"])
		require.Equal(t, map[string]any{"type": "image_url", "image_url": uri}, calls[0].Body["document"])
		require.EqualValues(t, 500, before.UserQuota-calls[0].UserQuota)
		row := env.requireSettled(t, res, before, 500, false)
		require.Equal(t, "page", row.Metadata["ocr_billing_unit"])
	})
	t.Run("operator_can_disable_ocr", func(t *testing.T) {
		disabled := channel
		disabled.Config = `{"supported_endpoints":["chat_completions"]}`
		env := newE2EEnv(t, responder, disabled)
		before := env.ledger(t)
		res := env.post(t, path, payload)
		require.GreaterOrEqual(t, res.Code, 400, res.Body)
		require.Empty(t, env.upstream.callsFor(key))
		require.Equal(t, before, env.ledger(t))
	})
	t.Run("parse_is_not_chat", func(t *testing.T) {
		env := newE2EEnv(t, responder, channel)
		before := env.ledger(t)
		res := env.post(t, "/v1/chat/completions", `{"model":"parse-alias","messages":[{"role":"user","content":"not an image"}]}`)
		require.GreaterOrEqual(t, res.Code, 400, res.Body)
		require.Empty(t, env.upstream.callsFor(key))
		require.Equal(t, before, env.ledger(t))
	})
}
