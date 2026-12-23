package controller

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// relayErrorEnvelopeCase describes one upstream error body and the normalized
// attribution RelayErrorHandler must report for it.
type relayErrorEnvelopeCase struct {
	name, body, message, errorType, param string
	code                                  any
	raw                                   bool
}

// runRelayErrorEnvelopeCases parses each body as an upstream HTTP 429 response
// and requires the normalized message, type, code, param and raw-body flag.
func runRelayErrorEnvelopeCases(t *testing.T, cases []relayErrorEnvelopeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RelayErrorHandler(&http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(tc.body))})
			require.Equal(t, http.StatusTooManyRequests, got.StatusCode)
			require.Equal(t, tc.message, got.Message)
			require.Equal(t, model.ErrorType(tc.errorType), got.Type)
			require.Equal(t, tc.code, got.Code)
			require.Equal(t, tc.param, got.Param)
			require.Equal(t, tc.raw, got.MessageContainsRawBody)
			require.Error(t, got.RawError)
		})
	}
}

// TestRelayErrorEnvelopeMetadata requires equivalent flat and nested upstream
// attribution while retaining nested precedence, and the generic
// unrecognized-body message (never the raw body) for unusable bodies.
func TestRelayErrorEnvelopeMetadata(t *testing.T) {
	upstream, defaultCode := string(model.ErrorTypeUpstream), "bad_response_status_code"
	runRelayErrorEnvelopeCases(t, []relayErrorEnvelopeCase{
		{"flat", `{"message":"monthly quota","type":"TooManyRequests","code":"AccountQuotaExceeded","param":""}`, "monthly quota", "TooManyRequests", "", "AccountQuotaExceeded", false},
		{"nested", `{"error":{"message":"monthly quota","type":"TooManyRequests","code":"AccountQuotaExceeded","param":""}}`, "monthly quota", "TooManyRequests", "", "AccountQuotaExceeded", false},
		{"nested_precedence", `{"message":"outer","type":"outer","code":"outer","param":"outer","error":{"message":"inner","type":"inner","code":"inner","param":"inner"}}`, "inner", "inner", "inner", "inner", false},
		{"numeric_code", `{"message":"capacity","type":"limit","code":123}`, "capacity", "limit", "429", float64(123), false},
		{"message_only", `{"message":"capacity"}`, "capacity", upstream, "429", defaultCode, false},
		{"legacy_message", `{"msg":"capacity"}`, "capacity", upstream, "429", defaultCode, false},
		{"case_folded_keys", `{"Message":"capacity","Type":"limit","Code":"busy"}`, "capacity", "limit", "429", "busy", false},
		{"empty", `{}`, "upstream returned HTTP 429 with an unrecognized error body (2 bytes)", upstream, "429", defaultCode, false},
	})
	for _, body := range []string{`{"message":`, `<html>busy</html>`, `[1,2]`, `"busy"`} {
		got := RelayErrorHandler(&http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(body))})
		require.Equal(t, http.StatusTooManyRequests, got.StatusCode)
		require.Equal(t, "bad_response_status_code", got.Code)
		require.False(t, got.MessageContainsRawBody, "the generic message carries no body bytes")
		require.Contains(t, got.Message, "upstream returned HTTP 429 with an unrecognized error body")
		require.NotContains(t, got.Message, "busy")
	}
}

// TestRelayErrorEnvelopeErrorList requires the message and code of the first
// readable entry of Cloudflare's "errors" list, after every other known shape,
// and nothing of an entry that is not in that form.
func TestRelayErrorEnvelopeErrorList(t *testing.T) {
	const secret = "internal-account-123"
	upstream, defaultCode := string(model.ErrorTypeUpstream), "bad_response_status_code"
	generic := func(body string) string {
		return fmt.Sprintf("upstream returned HTTP 429 with an unrecognized error body (%d bytes)", len(body))
	}
	strange := `{"errors":["` + secret + `",{"message":{"account":"` + secret + `"}},7,null]}`
	object := `{"errors":{"message":"` + secret + `"}}`
	runRelayErrorEnvelopeCases(t, []relayErrorEnvelopeCase{
		{"cloudflare", `{"errors":[{"message":"AiError: This model is deprecated","code":5028}],"success":false,"result":{},"messages":[]}`, "AiError: This model is deprecated", upstream, "429", float64(5028), false},
		{"first_readable_entry", `{"errors":[{"code":1},{"message":"second","code":2},{"message":"third","code":3}]}`, "second", upstream, "429", float64(2), false},
		{"entry_without_code", `{"errors":[{"message":"capacity","code":{"account":"` + secret + `"}}]}`, "capacity", upstream, "429", defaultCode, false},
		{"after_other_shapes", `{"message":"capacity","errors":[{"message":"listed","code":7}]}`, "capacity", upstream, "429", defaultCode, false},
		{"unreadable_entries", strange, generic(strange), upstream, "429", defaultCode, false},
		{"not_a_list", object, generic(object), upstream, "429", defaultCode, false},
	})
}

// TestRelayErrorEnvelopeTolerantMetadata is the regression suite for optional
// provider metadata whose JSON kind differs from the OpenAI string contract. A
// readable message must survive; the unusable field is treated as absent instead
// of turning the whole response into the raw-body fallback, which would echo
// provider internals such as the account identifier below to the client.
func TestRelayErrorEnvelopeTolerantMetadata(t *testing.T) {
	const secret = "internal-account-123"
	upstream, defaultCode := string(model.ErrorTypeUpstream), "bad_response_status_code"
	runRelayErrorEnvelopeCases(t, []relayErrorEnvelopeCase{
		{"flat_param_object", `{"message":"quota exceeded","type":"TooManyRequests","code":"AccountQuotaExceeded","param":{"account":"` + secret + `"}}`, "quota exceeded", "TooManyRequests", "429", "AccountQuotaExceeded", false},
		{"flat_param_array", `{"message":"quota exceeded","param":["` + secret + `"]}`, "quota exceeded", upstream, "429", defaultCode, false},
		{"flat_param_number", `{"message":"quota exceeded","param":7}`, "quota exceeded", upstream, "429", defaultCode, false},
		{"flat_param_null", `{"message":"quota exceeded","param":null}`, "quota exceeded", upstream, "429", defaultCode, false},
		{"flat_type_object", `{"message":"quota exceeded","type":{"name":"` + secret + `"},"code":"AccountQuotaExceeded"}`, "quota exceeded", upstream, "429", "AccountQuotaExceeded", false},
		{"flat_type_number", `{"message":"quota exceeded","type":429}`, "quota exceeded", upstream, "429", defaultCode, false},
		{"flat_code_null", `{"message":"quota exceeded","code":null}`, "quota exceeded", upstream, "429", defaultCode, false},
		{"flat_message_object_falls_back", `{"message":{"detail":"` + secret + `"},"msg":"capacity"}`, "capacity", upstream, "429", defaultCode, false},
		{"flat_header_string", `{"header":"` + secret + `","msg":"capacity"}`, "capacity", upstream, "429", defaultCode, false},
		{"flat_response_string", `{"response":"` + secret + `","err":"capacity"}`, "capacity", upstream, "429", defaultCode, false},
		{"nested_param_object", `{"error":{"message":"quota exceeded","type":"TooManyRequests","code":"AccountQuotaExceeded","param":{"account":"` + secret + `"}}}`, "quota exceeded", "TooManyRequests", "", "AccountQuotaExceeded", false},
		{"nested_type_array", `{"error":{"message":"quota exceeded","type":["` + secret + `"],"code":"AccountQuotaExceeded"}}`, "quota exceeded", "", "", "AccountQuotaExceeded", false},
		{"nested_message_object_uses_flat_message_nested_code", `{"error":{"message":{"detail":"` + secret + `"},"code":"inner"},"message":"outer","code":"outer"}`, "outer", upstream, "429", "inner", false},
		{"error_string", `{"error":"model not found"}`, "model not found", upstream, "429", defaultCode, false},
		{"error_string_with_flat_code", `{"error":"model not found","code":"model_not_found","type":"invalid_request_error"}`, "model not found", "invalid_request_error", "429", "model_not_found", false},
		{"error_number_uses_flat", `{"error":500,"message":"capacity"}`, "capacity", upstream, "429", defaultCode, false},
		{"code_out_of_range", `{"message":"capacity","code":1e400}`, "capacity", upstream, "429", defaultCode, false},
		{"code_negative_float", `{"message":"capacity","code":-1.5}`, "capacity", upstream, "429", -1.5, false},
		{"code_bool_object", `{"error":{"message":"capacity","code":{"id":"` + secret + `"}},"code":true}`, "capacity", "", "", nil, false},
	})
	for _, body := range []string{
		`{"message":"quota exceeded","param":{"account":"` + secret + `"}}`,
		`{"error":{"message":"quota exceeded","param":{"account":"` + secret + `"}}}`,
		`{"message":{"detail":"` + secret + `"},"msg":"capacity"}`,
	} {
		got := RelayErrorHandler(&http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(body))})
		require.NotContains(t, got.Message, secret, "unusable optional metadata must never echo the raw provider body")
		require.NotContains(t, got.Param, secret)
		require.False(t, got.MessageContainsRawBody)
	}
}

// TestRelayErrorOfSuccessDocument requires that a document of an HTTP 200 answer whose code
// states a success is not taken for a failure report, which would make its attempt free,
// and that every member of a failure outweighs such a code.
func TestRelayErrorOfSuccessDocument(t *testing.T) {
	for body, failure := range map[string]string{
		`{"code":0,"msg":"success","data":{}}`:               "",
		`{"code":"0","message":"done"}`:                      "",
		`{"code":200,"msg":"ok"}`:                            "",
		`{"code":"Success"}`:                                 "",
		`{"code":"","message":""}`:                           "",
		`{"code":0,"error":{"message":"overloaded"}}`:        "overloaded",
		`{"code":0,"error":"overloaded"}`:                    "overloaded",
		`{"code":0,"error_msg":"overloaded"}`:                "overloaded",
		`{"code":0,"errors":[{"message":"overloaded"}]}`:     "overloaded",
		`{"code":"","message":"overloaded"}`:                 "overloaded",
		`{"code":4000,"msg":"overloaded"}`:                   "overloaded",
		`{"code":"InvalidParameter","message":"overloaded"}`: "overloaded",
		`{"message":"overloaded"}`:                           "overloaded",
	} {
		t.Run(body, func(t *testing.T) {
			got := RelayErrorHandler(&http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))})
			if failure == "" {
				require.Equal(t, codeBadResponseStatus, got.Code)
				require.Contains(t, got.Message, "unrecognized")
				return
			}
			require.NotEqual(t, codeBadResponseStatus, got.Code)
			require.Equal(t, failure, got.Message)
		})
	}
	// The same code in an HTTP error is that error's code.
	got := RelayErrorHandler(&http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(`{"code":0,"msg":"overloaded"}`))})
	require.Equal(t, "overloaded", got.Message)
	require.EqualValues(t, 0, got.Code)
}
