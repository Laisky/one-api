package minimax

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/model"
)

// maxFailureBytes bounds the answers that RestateFailure takes for a failure, which holds a
// code and a sentence.
const maxFailureBytes = 4 << 10

// failureStatuses are the HTTP statuses of the documented error codes that refuse a request.
// Any other code is a failure of the provider.
// Source: https://platform.minimax.io/docs/api-reference/errorcode
var failureStatuses = map[int]int{
	1002: http.StatusTooManyRequests, 1039: http.StatusTooManyRequests, 1041: http.StatusTooManyRequests, 1045: http.StatusTooManyRequests,
	2045: http.StatusTooManyRequests, 2046: http.StatusTooManyRequests, 2047: http.StatusTooManyRequests, 2056: http.StatusTooManyRequests,
	1004: http.StatusUnauthorized, 2049: http.StatusUnauthorized, 2057: http.StatusUnauthorized,
	1008: http.StatusPaymentRequired, 2053: http.StatusPaymentRequired,
	2061: http.StatusForbidden, 2022: http.StatusNotFound,
	1026: http.StatusBadRequest, 1042: http.StatusBadRequest, 1046: http.StatusBadRequest, 2013: http.StatusBadRequest, 2014: http.StatusBadRequest,
}

// peekedBody is an answer whose first bytes were read and are given again.
type peekedBody struct {
	io.Reader
	source io.ReadCloser
}

// Close closes the provider's body. It takes no parameters and returns the failure of that.
func (b peekedBody) Close() error { return errors.Wrap(b.source.Close(), "close MiniMax answer") }

// Unwrap exposes the provider's body for the cause of a cancelled read. It takes no
// parameters and returns that body.
func (b peekedBody) Unwrap() io.ReadCloser { return b.source }

// RestateFailure turns a failure that MiniMax reports with HTTP 200, as its Chat API does for
// buffered and streamed requests alike, into the error answer that other providers send.
// Parameters: resp is the provider's answer. It is changed in place when it is such a failure
// and stays readable from its start otherwise.
func RestateFailure(resp *http.Response) {
	if resp == nil || resp.Body == nil || resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "json") {
		return
	}
	head, err := io.ReadAll(io.LimitReader(resp.Body, maxFailureBytes+1))
	resp.Body = peekedBody{Reader: io.MultiReader(bytes.NewReader(head), resp.Body), source: resp.Body}
	var answer struct {
		Choices  []json.RawMessage `json:"choices"`
		BaseResp struct {
			Code    int    `json:"status_code"`
			Message string `json:"status_msg"`
		} `json:"base_resp"`
	}
	if err != nil || len(head) > maxFailureBytes || json.Unmarshal(head, &answer) != nil ||
		answer.BaseResp.Code == 0 || len(answer.Choices) > 0 {
		return // an answer, or one that its reader has to judge
	}
	status, known := failureStatuses[answer.BaseResp.Code]
	if !known {
		status = http.StatusBadGateway
	}
	restated, err := json.Marshal(map[string]any{"error": map[string]any{
		"message": answer.BaseResp.Message, "type": model.ErrorTypeUpstream, "code": strconv.Itoa(answer.BaseResp.Code),
	}})
	if err != nil {
		return // strings always encode
	}
	resp.StatusCode, resp.Status = status, strconv.Itoa(status)+" "+http.StatusText(status)
	resp.ContentLength = int64(len(restated))
	resp.Header.Del("Content-Length")
	resp.Body = peekedBody{Reader: bytes.NewReader(restated), source: resp.Body}
}
