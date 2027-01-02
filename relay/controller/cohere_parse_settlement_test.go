package controller

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

func TestCohereParseRelaySettlement(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))))
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	for _, tc := range []struct {
		name, modelName, format, pages, reason string
		want                                   int64
	}{
		{"markdown", "parse-v5.1", "", "1", "", 500},
		{"blocks", "parse-v5.0", "blocks", "1", "", 750},
		{"missing", "parse-v5.1", "", "", "ocr_receipt_missing", 500},
		{"invalid", "parse-v5.1", "", "-1", "ocr_receipt_invalid", 500},
		{"zero", "parse-v5.1", "", "0", "ocr_receipt_invalid", 500},
		{"fraction", "parse-v5.1", "", "1.5", "ocr_receipt_invalid", 500},
		{"duplicate", "parse-v5.1", "", "1,\"pages\":2", "ocr_receipt_invalid", 500},
		{"overage", "parse-v5.1", "", "2", "", 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := `{"id":"parse-fixture","pages":[{"type":"markdown","index":0,"markdown":{"content":"# receipt","images":[{"id":"image","bounding_box":{"top_left_x":10}}]}}],"finish_reason":"COMPLETE"`
			if tc.format == "blocks" {
				output = `{"id":"parse-fixture","pages":[{"type":"blocks","index":0,"blocks":[{"type":"table","content":"<table></table>","bounding_box":{"top_left_x":10}}]}],"finish_reason":"MAX_TOKENS"`
			}
			if tc.pages != "" {
				output += `,"meta":{"billed_units":{"pages":` + tc.pages + `}}`
			}
			output += "}"
			raw, err := json.Marshal(map[string]string{"model": tc.modelName, "file": uri, "output_format": tc.format})
			require.NoError(t, err)
			res := runOCRSettlementCase(t, ocrSettlementCase{requestID: "cohere-parse-" + tc.name, path: "/api/paas/v4/layout_parsing", channelType: channeltype.Cohere, groupRatio: 1, payload: string(raw), upstreamBody: output, userQuota: ocrTestLargeQuota, tokenQuota: ocrTestLargeQuota})
			require.Nil(t, res.apiErr)
			held := int64(500)
			if tc.modelName == "parse-v5.0" {
				held = 750
			}
			require.EqualValues(t, held, res.heldAtDispatch)
			requireOCRSettledOnce(t, res, tc.want)
			require.Equal(t, tc.modelName, res.logs[0].ModelName)
			require.Equal(t, "/v2/parse", res.forwardedPath)
			require.Equal(t, output, res.clientBody)
			var request map[string]any
			require.NoError(t, json.Unmarshal([]byte(res.forwardedBody), &request))
			require.Equal(t, tc.modelName, request["model"])
			require.Equal(t, map[string]any{"type": "image_url", "image_url": uri}, request["document"])
			require.NotContains(t, request, "file")
			if tc.format == "" {
				require.NotContains(t, request, "output_format")
			} else {
				require.Equal(t, tc.format, request["output_format"])
			}
			if tc.reason != "" {
				requireOCREstimate(t, res, tc.reason)
			} else {
				requireOCRMeasured(t, res)
			}
			if tc.name == "overage" {
				require.Equal(t, true, res.logs[0].Metadata["ocr_receipt_exceeds_allowance"])
			}
		})
	}
	t.Run("delivery_failures", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, reason string
			disconnect         bool
			contentLength      int
		}{
			{"client_disconnect", `{"pages":[],"meta":{"billed_units":{"pages":1}}}`, "", true, 0},
			{"read_error_after_complete_receipt", `{"pages":[],"meta":{"billed_units":{"pages":1}}}`, "", false, 512},
			{"truncated", `{"pages":[`, "ocr_receipt_unreadable", false, 512},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res := runOCRSettlementCase(t, ocrSettlementCase{requestID: "cohere-parse-" + tc.name, path: "/api/paas/v4/layout_parsing", channelType: channeltype.Cohere, groupRatio: 1, payload: `{"model":"parse-v5.1","file":"` + uri + `"}`, upstreamBody: tc.body, failDelivery: tc.disconnect, upstreamContentLength: tc.contentLength, userQuota: ocrTestLargeQuota, tokenQuota: ocrTestLargeQuota})
				require.NotNil(t, res.apiErr)
				require.EqualValues(t, 500, res.heldAtDispatch)
				requireOCRSettledOnce(t, res, 500)
				if tc.reason == "" {
					requireOCRMeasured(t, res)
				} else {
					requireOCREstimate(t, res, tc.reason)
				}
			})
		}
	})
	t.Run("bad_request", func(t *testing.T) {
		for i, payload := range []string{
			`{"model":"parse-v5.1","file":"data:application/pdf;base64,JVBERg=="}`,
			`{"model":"parse-v5.1","file":"https://documents.example.test/file.pdf"}`,
			`{"model":"parse-v5.1","file":"data:image/png;base64,abc"}`,
			`{"model":"parse-v5.1","file":"` + uri + `","start_page_id":1}`,
			`{"model":"parse-v5.1","file":"` + uri + `","output_format":"xml"}`,
			`{"model":"command-a-03-2025","file":"` + uri + `"}`,
		} {
			res := runOCRSettlementCase(t, ocrSettlementCase{requestID: "cohere-reject-" + string(rune('a'+i)), path: "/api/paas/v4/layout_parsing", channelType: channeltype.Cohere, groupRatio: 1, payload: payload, userQuota: ocrTestLargeQuota, tokenQuota: ocrTestLargeQuota})
			requireOCRRejectedBeforeDispatch(t, res, http.StatusBadRequest)
		}
	})
	t.Run("mapped_alias", func(t *testing.T) {
		res := runOCRSettlementCase(t, ocrSettlementCase{requestID: "cohere-parse-mapped", path: "/api/paas/v4/layout_parsing", channelType: channeltype.Cohere, groupRatio: 1, modelMapping: map[string]string{"parse-alias": "parse-v5.0"}, payload: `{"model":"parse-alias","file":"` + uri + `"}`, upstreamBody: `{"pages":[],"meta":{"billed_units":{"pages":1}}}`, userQuota: ocrTestLargeQuota, tokenQuota: ocrTestLargeQuota})
		require.Nil(t, res.apiErr)
		require.EqualValues(t, 750, res.heldAtDispatch)
		requireOCRSettledOnce(t, res, 750)
		require.Contains(t, res.forwardedBody, `"model":"parse-v5.0"`)
	})
	t.Run("operator_price", func(t *testing.T) {
		res := runOCRSettlementCase(t, ocrSettlementCase{requestID: "cohere-parse-override", path: "/api/paas/v4/layout_parsing", channelType: channeltype.Cohere, groupRatio: 1, configs: map[string]model.ModelConfigLocal{"parse-v5.1": {PerPage: &model.PerPagePricingLocal{UsdPerThousandPages: 2}}}, payload: `{"model":"parse-v5.1","file":"` + uri + `"}`, upstreamBody: `{"pages":[],"meta":{"billed_units":{"pages":1}}}`, userQuota: ocrTestLargeQuota, tokenQuota: ocrTestLargeQuota})
		require.Nil(t, res.apiErr)
		require.EqualValues(t, 1000, res.heldAtDispatch)
		requireOCRSettledOnce(t, res, 1000)
	})
}
