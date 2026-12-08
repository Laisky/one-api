package controller

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/model"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// providerEmbeddingCall is one request a fake provider received: the method,
// path, raw body bytes and the user debit observed when it arrived.
type providerEmbeddingCall struct {
	Method, Path string
	Body         []byte
	Hold         int64
}

// providerEmbeddingRun is the observable outcome of one embeddings relay
// against a fake provider: the relay error, the client response, the request
// ID used by the ledger and every upstream call in arrival order.
type providerEmbeddingRun struct {
	apiErr    *relaymodel.ErrorWithStatusCode
	recorder  *httptest.ResponseRecorder
	requestID string
	calls     []providerEmbeddingCall
}

// providerEmbeddingAnswer is a fake provider's reply: status and JSON body.
type providerEmbeddingAnswer struct {
	Status int
	Body   string
}

// runProviderEmbeddingRelay sends body through the real embeddings relay of a
// channel of type channel whose model alias maps to actual, against a fake
// TLS provider whose answer function sees every request (method, path and raw
// body) and returns the reply. local is the channel's model_configs entry (nil
// keeps the provider catalog). It records the user debit at each upstream call
// and returns the run after detached settlement has drained.
func runProviderEmbeddingRelay(t *testing.T, channel int, actual, body string, balance int64, local *model.ModelConfigLocal,
	answer func(method, path string, body []byte) providerEmbeddingAnswer) providerEmbeddingRun {
	t.Helper()
	xaiVideoSetup(t, balance, false)
	var (
		mu    sync.Mutex
		calls []providerEmbeddingCall
	)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, readErr := io.ReadAll(r.Body)
		hold := int64(-1)
		var user model.User
		if err := model.DB.First(&user, fallbackUserID).Error; err == nil {
			hold = balance - user.Quota
		}
		mu.Lock()
		calls = append(calls, providerEmbeddingCall{Method: r.Method, Path: r.URL.Path, Body: raw, Hold: hold})
		mu.Unlock()
		reply := providerEmbeddingAnswer{Status: http.StatusBadRequest, Body: `{"error":{"message":"unreadable body"}}`}
		if readErr == nil {
			reply = answer(r.Method, r.URL.Path, raw)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.Status)
		_, _ = io.WriteString(w, reply.Body)
	}))
	defer upstream.Close()
	previous := client.HTTPClient
	client.HTTPClient = upstream.Client()
	defer func() { client.HTTPClient = previous }()
	c, w, requestID := protocolContext(t, channel, actual, "/v1/embeddings", body, upstream.URL, balance, 1, false, local)
	run := providerEmbeddingRun{apiErr: RelayTextHelper(c), recorder: w, requestID: requestID}
	drainCriticalTasks(t)
	mu.Lock()
	run.calls = append(run.calls, calls...)
	mu.Unlock()
	return run
}

// decodeJSONObject decodes raw as one JSON object for wire assertions.
// It fails the test when raw is not a JSON object.
func decodeJSONObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded), string(raw))
	return decoded
}
