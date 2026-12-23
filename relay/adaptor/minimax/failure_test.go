package minimax

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRestateFailure proves that only an HTTP 200 answer which states a failure and has no
// choices becomes an error answer, and that every other answer keeps its bytes.
func TestRestateFailure(t *testing.T) {
	long := `{"choices":[],"padding":"` + strings.Repeat("x", 2*maxFailureBytes) + `","base_resp":{"status_code":1008}}`
	for name, tc := range map[string]struct {
		contentType, body string
		status            int
		restated          string
	}{
		// Recorded on 2026-12-23 from a request with a wrong key, buffered and streamed alike.
		"wrong_key": {"application/json; charset=utf-8",
			`{"base_resp":{"status_code":1004,"status_msg":"login fail: Please carry the API secret key in the 'Authorization' field of the request header"}}`,
			http.StatusUnauthorized, `{"error":{"code":"1004","message":"login fail: Please carry the API secret key in the 'Authorization' field of the request header","type":"upstream_error"}}`},
		"rate_limit":     {"application/json", `{"choices":null,"base_resp":{"status_code":1002,"status_msg":"rate limit"}}`, http.StatusTooManyRequests, `{"error":{"code":"1002","message":"rate limit","type":"upstream_error"}}`},
		"provider_fault": {"application/json", `{"base_resp":{"status_code":1033,"status_msg":"system error"}}`, http.StatusBadGateway, `{"error":{"code":"1033","message":"system error","type":"upstream_error"}}`},
		"answer":         {"application/json", `{"choices":[{"index":0}],"base_resp":{"status_code":1027,"status_msg":"output flagged"}}`, http.StatusOK, ""},
		"success":        {"application/json", `{"choices":[{"index":0}],"base_resp":{"status_code":0,"status_msg":""}}`, http.StatusOK, ""},
		"long":           {"application/json", long, http.StatusOK, ""},
		"no_json":        {"application/json", `oops`, http.StatusOK, ""},
		"events":         {"text/event-stream", `{"base_resp":{"status_code":1002}}`, http.StatusOK, ""},
	} {
		t.Run(name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {tc.contentType}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			RestateFailure(resp)
			require.Equal(t, tc.status, resp.StatusCode)
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			if tc.restated != "" {
				require.JSONEq(t, tc.restated, string(body))
				return
			}
			require.Equal(t, tc.body, string(body))
		})
	}
	RestateFailure(nil)
}
