package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/relay/adaptor"
)

// liveRESTMaxResponse bounds every buffered provider answer.
const liveRESTMaxResponse = 4 << 20

// ErrLiveNotSent marks a provider call that never left the gateway, so it cannot
// have created or changed anything.
var ErrLiveNotSent = errors.New("the provider request was not sent")

// ErrLiveReceiptPending marks a delegated response that is still running, so its
// usage may become available.
var ErrLiveReceiptPending = errors.New("delegated response is still running")

// bearer returns new request headers with a provider credential. Parameters: apiKey is the
// credential.
func bearer(apiKey string) http.Header {
	return http.Header{"Authorization": {"Bearer " + apiKey}}
}

// LiveREST sends one request to a GPT-Live HTTP endpoint with the channel
// credential. Parameters: ctx bounds the call, method and target name the
// validated endpoint, apiKey is the provider credential and body the JSON document
// or nil. Returns: as providerREST.
func LiveREST(ctx context.Context, method, target, apiKey string, body []byte) (*http.Response, error) {
	header := bearer(apiKey)
	if body != nil {
		header.Set("Content-Type", "application/json")
	}
	return providerREST(ctx, method, target, header, body)
}

// providerREST sends one request to a provider's voice API. Redirects are returned, never
// followed, so the credential stays on the configured host. Parameters: ctx bounds the
// call, method and target name the validated endpoint, header holds the credential and the
// content type and body is the document or nil. Returns: the response, whose body the
// caller closes, or an error that wraps ErrLiveNotSent when the provider cannot have
// received the request. No error contains a header.
func providerREST(ctx context.Context, method, target string, header http.Header, body []byte) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	if !liveRESTURLPattern.MatchString(target) {
		return nil, errors.Wrap(ErrLiveNotSent, "provider URL violates the URL policy")
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, errors.Wrap(ErrLiveNotSent, "build provider request")
	}
	req.Header = header
	httpClient := http.Client{}
	if client.HTTPClient != nil {
		// Inherit the relay proxy and transport settings.
		httpClient = *client.HTTPClient
	}
	httpClient.Timeout = 0
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := httpClient.Do(req)
	if err != nil {
		err = adaptor.SanitizeRequestURLError(err)
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Op == "dial" {
			return nil, errors.Wrap(ErrLiveNotSent, err.Error())
		}
		return nil, errors.Wrap(err, "call the provider")
	}
	return resp, nil
}

// ReadLiveResponse reads a bounded provider answer. Parameters: resp is the
// response. Returns: the body, or an error when it is unreadable or too large.
func ReadLiveResponse(resp *http.Response) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, liveRESTMaxResponse+1))
	if err != nil {
		return nil, errors.Wrap(err, "read GPT-Live provider answer")
	}
	if len(raw) > liveRESTMaxResponse {
		return nil, errors.New("GPT-Live provider answer is too large")
	}
	return raw, nil
}

// FetchLiveBackendReceipt asks the provider for a delegated response whose
// terminal event the gateway did not receive, and renders it as that event. The
// provider documents no recovery path for such receipts, so this is best effort: a
// failure leaves the call to be settled as an estimate. Parameters: ctx bounds the
// call, target is the channel and responseID the delegated response. Returns: the
// synthesized frame for OpenAILiveLedger.Observe, or an error when the response is
// unavailable or not finished.
func FetchLiveBackendReceipt(ctx context.Context, target LiveTarget, responseID string) ([]byte, error) {
	endpoint, err := target.SiblingRESTURL("responses", responseID)
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := LiveREST(callCtx, http.MethodGet, endpoint, target.APIKey, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf("delegated response lookup answered HTTP %d", resp.StatusCode)
	}
	raw, err := ReadLiveResponse(resp)
	if err != nil {
		return nil, err
	}
	var response struct {
		ID     string          `json:"id"`
		Status string          `json:"status"`
		Usage  json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || response.ID != responseID {
		return nil, errors.New("delegated response lookup answered another object")
	}
	switch response.Status {
	case "queued", "in_progress":
		return nil, errors.WithStack(ErrLiveReceiptPending)
	case "completed", "incomplete", "failed", "cancelled":
	default:
		return nil, errors.New("delegated response has an unknown status")
	}
	if isLiveEmpty(response.Usage) {
		return nil, errors.New("delegated response carries no usage")
	}
	return liveReceiptFrame(response.Status, raw)
}

// liveReceiptFrame wraps a retrieved response as its terminal event. Parameters:
// status is the terminal status and response the raw object. Returns: the frame.
func liveReceiptFrame(status string, response json.RawMessage) ([]byte, error) {
	frame, err := json.Marshal(map[string]any{"type": "response.event",
		"event": map[string]any{"type": "response." + status, "response": response}})
	return frame, errors.Wrap(err, "encode recovered backend receipt")
}
