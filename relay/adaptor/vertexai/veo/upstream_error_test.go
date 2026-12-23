package veo

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// veoLeakMarker is a stand-in for provider-internal data that must never
// reach a client-visible message.
const veoLeakMarker = "SECRET-INTERNAL-TOKEN"

// veoErrorBodyCases lists provider error bodies with the client message each
// must produce for HTTP 429.
var veoErrorBodyCases = []struct {
	name string
	body string
	want string
}{
	{"google envelope", `{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"},"debug":"` + veoLeakMarker + `"}`, "Quota exceeded"},
	{"envelope array", `[{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}]`, "Quota exceeded"},
	{"status only", `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":"` + veoLeakMarker + `"}}`, "upstream returned HTTP 429 (RESOURCE_EXHAUSTED)"},
	{"unsafe status", `{"error":{"status":"<b>` + veoLeakMarker + `</b>"}}`, "upstream returned HTTP 429"},
	{"string error", `{"error":"` + veoLeakMarker + `"}`, "upstream returned HTTP 429"},
	{"html", `<html>` + veoLeakMarker + `</html>`, "upstream returned HTTP 429"},
	{"empty", ``, "upstream returned HTTP 429"},
	{"oversized", `{"error":{"message":"` + veoLeakMarker + strings.Repeat("x", 2<<20) + `"}}`, "upstream returned HTTP 429"},
}

// TestDoResponse_CreateErrorBodyIsNeverEchoed drives rejected creates through
// DoResponse and verifies the message is the parsed provider message or the
// generic status message, never raw body bytes.
func TestDoResponse_CreateErrorBodyIsNeverEchoed(t *testing.T) {
	t.Parallel()
	for _, tc := range veoErrorBodyCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := newFakeVertex(t, http.StatusTooManyRequests, tc.body)
			usage, got := (&Adaptor{}).DoResponse(newVeoTestContext(t), provider.createLikeRelay(t), veoChatMeta())
			require.Nil(t, usage)
			requireVeoUpstreamProvenance(t, got, tc.want, "veo_api_error", http.StatusTooManyRequests)
			require.NotContains(t, got.Message, veoLeakMarker)
		})
	}
}

// TestDoResponse_PollErrorBodyIsNeverEchoed drives accepted creates whose poll
// is rejected and verifies the poll message carries only the sanitized text.
func TestDoResponse_PollErrorBodyIsNeverEchoed(t *testing.T) {
	t.Parallel()
	for _, tc := range veoErrorBodyCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			provider := newFakeVertex(t, http.StatusOK, acceptedCreateBody, pollReply{status: http.StatusTooManyRequests, body: tc.body})
			_, got := fastAdaptor().DoResponse(newVeoTestContext(t), provider.createLikeRelay(t), veoChatMeta())
			requireVeoUpstreamProvenance(t, got, "veo operation op-1 was accepted but polling failed: "+tc.want,
				"poll_request_failed_status", http.StatusTooManyRequests)
			require.NotContains(t, got.Message, veoLeakMarker)
		})
	}
}
