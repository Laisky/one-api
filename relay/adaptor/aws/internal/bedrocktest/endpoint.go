// Package bedrocktest is a fake Amazon Bedrock runtime endpoint for adapter
// tests. It speaks the genuine HTTP and event-stream wire formats to the real
// AWS SDK, so a test observes the billing contract of an adapter - how many paid
// calls it sends, what it says about the outcome and which usage it returns -
// without any provider traffic. Only tests import it.
package bedrocktest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Laisky/errors/v2"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/aws/utils"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// PromptTokens is the admission's own prompt count in every fake request.
const PromptTokens = 9

// Target is the adapter request that a test sends to the fake endpoint.
type Target struct {
	// NewAdapter returns the adapter under test.
	NewAdapter func() utils.AwsAdapter
	// NewRequest returns a fresh client request.
	NewRequest func() *relaymodel.GeneralOpenAIRequest
	// Stream selects the streaming path.
	Stream bool
	// ClientFailsOn makes every client write that contains this text fail.
	ClientFailsOn string
	// CancelOn cancels the client request once a write that contains this text
	// was delivered.
	CancelOn string
}

// Outcome is everything an adapter reported and did for one request.
type Outcome struct {
	// Usage is the returned usage, nil when the adapter reports none.
	Usage *relaymodel.Usage
	// Failure is the returned error, nil on success.
	Failure *relaymodel.ErrorWithStatusCode
	// Path and Request are the URL path and the body of the last inference call.
	Path, Request string
	// PaidCalls counts the inference calls that reached the endpoint.
	PaidCalls int
	// CountCalls counts the CountTokens calls that reached the endpoint.
	CountCalls int
	// MarkedAtDispatch reports whether the forwarding marker was already set when
	// the first paid call arrived.
	MarkedAtDispatch bool
	// Forwarded is the forwarding marker after the adapter returned. While it is
	// set, the relay controller keeps the reservation of a failed request.
	Forwarded bool
	// Body is what the client received.
	Body string
}

// Run sends one request through the adapter and the real AWS SDK. The client
// keeps the SDK's default retry policy (three attempts, without the waits), so an
// adapter that does not opt out of it replays paid work visibly. Parameters: t is
// the test, target the adapter request and reply the endpoint's answer to every
// inference call; CountTokens calls are rejected the way Bedrock rejects them for
// a model without token counting. Returns: the observed outcome.
func Run(t *testing.T, target Target, reply http.HandlerFunc) Outcome {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	c.Writer = &clientWriter{ResponseWriter: c.Writer, failOn: target.ClientFailsOn, cancelOn: target.CancelOn, cancel: cancel}

	var paid, count atomic.Int32
	var marked atomic.Bool
	var path, sent atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/count-tokens") {
			count.Add(1)
			Reject(http.StatusBadRequest, "ValidationException")(w, r)
			return
		}
		if paid.Add(1) == 1 {
			marked.Store(c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded))
		}
		path.Store(r.URL.Path)
		sent.Store(string(body))
		reply(w, r)
	}))
	defer server.Close()
	client := bedrockruntime.New(bedrockruntime.Options{
		Region:       "test-region-1",
		BaseEndpoint: aws.String(server.URL),
		HTTPClient:   server.Client(),
		Credentials:  credentials.NewStaticCredentialsProvider("test-access", "test-secret", ""),
		Retryer: retry.NewStandard(func(options *retry.StandardOptions) {
			options.Backoff = retry.BackoffDelayerFunc(func(int, error) (time.Duration, error) { return 0, nil })
		}),
	}, utils.PreserveRequestBodyEOF)

	request := target.NewRequest()
	meta := &metalib.Meta{PromptTokens: PromptTokens, OriginModelName: request.Model, ActualModelName: request.Model, IsStream: target.Stream}
	metalib.Set2Context(c, meta)
	adapter := target.NewAdapter()
	_, err := adapter.ConvertRequest(c, relaymode.ChatCompletions, request)
	require.NoError(t, err)
	usage, failure := adapter.DoResponse(c, client, meta)
	lastPath, _ := path.Load().(string)
	lastRequest, _ := sent.Load().(string)
	return Outcome{Usage: usage, Failure: failure, Path: lastPath, Request: lastRequest, PaidCalls: int(paid.Load()), CountCalls: int(count.Load()),
		MarkedAtDispatch: marked.Load(), Forwarded: c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded), Body: recorder.Body.String()}
}

// clientWriter is the client's connection. It satisfies the streaming renderer's
// close notification and can fail or disconnect at a chosen point.
type clientWriter struct {
	gin.ResponseWriter
	failOn, cancelOn string
	cancel           context.CancelFunc
	once             sync.Once
}

// CloseNotify returns a channel that never fires; a disconnect is modelled by the
// request context instead. It takes no parameters.
func (w *clientWriter) CloseNotify() <-chan bool { return nil }

// Write delivers p, or fails or cancels at the configured text. Parameters: p is
// the body fragment. Returns: the delivered bytes and the write error.
func (w *clientWriter) Write(p []byte) (int, error) {
	if w.failOn != "" && strings.Contains(string(p), w.failOn) {
		return 0, errors.WithStack(io.ErrClosedPipe)
	}
	n, err := w.ResponseWriter.Write(p)
	if w.cancelOn != "" && strings.Contains(string(p), w.cancelOn) {
		w.once.Do(w.cancel)
	}
	return n, errors.WithStack(err)
}

// WriteString delivers s through Write. Parameters: s is the body fragment.
// Returns: the delivered bytes and the write error.
func (w *clientWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

// Reject answers with a typed AWS error. Parameters: status is the HTTP status
// and code the AWS error type. Returns: the handler.
func Reject(status int, code string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Amzn-Errortype", code)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"message":"synthetic `+code+`"}`)
	}
}

// Reset drops the connection after the request arrived, before any response
// byte. Parameters: the handler arguments are unused.
func Reset(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

// JSON answers a buffered call with body. Parameters: body is the raw payload and
// headers are alternating header names and values. Returns: the handler.
func JSON(body string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		_, _ = io.WriteString(w, body)
	}
}

// StreamEnd is how a fake event stream ends after its last frame.
type StreamEnd int

const (
	// EndClean closes the stream properly.
	EndClean StreamEnd = iota
	// EndReset drops the connection.
	EndReset
	// EndIdle sends nothing more until the caller goes away.
	EndIdle
)

// Stream answers a streaming call with frames. Parameters: end is how the stream
// ends and frames are encoded event-stream messages. Returns: the handler.
func Stream(end StreamEnd, frames ...[]byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		w.Header().Set("X-Amzn-Bedrock-Content-Type", "application/json")
		for _, frame := range frames {
			_, _ = w.Write(frame)
		}
		w.(http.Flusher).Flush()
		switch end {
		case EndReset:
			// Let the client read the delivered frames before the connection breaks.
			time.Sleep(50 * time.Millisecond)
			panic(http.ErrAbortHandler)
		case EndIdle:
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		}
	}
}

// Event encodes one event-stream event. Parameters: t is the test, kind the event
// type and payload its JSON value. Returns: the encoded message.
func Event(t *testing.T, kind string, payload any) []byte {
	return encode(t, "event", ":event-type", kind, payload)
}

// Exception encodes one modeled in-stream exception. Parameters: t is the test and
// kind the exception type, such as throttlingException. Returns: the encoded
// message.
func Exception(t *testing.T, kind string) []byte {
	return encode(t, "exception", ":exception-type", kind, map[string]string{"message": "synthetic " + kind})
}

// Chunk encodes one InvokeModelWithResponseStream chunk. Parameters: t is the test
// and body the model's own JSON. Returns: the encoded message.
func Chunk(t *testing.T, body string) []byte {
	return Event(t, "chunk", map[string][]byte{"bytes": []byte(body)})
}

// encode builds one event-stream message. Parameters: t is the test, message the
// message type, header and kind the type header and payload the JSON value.
// Returns: the encoded message.
func encode(t *testing.T, message, header, kind string, payload any) []byte {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	var headers eventstream.Headers
	headers.Set(":message-type", eventstream.StringValue(message))
	headers.Set(header, eventstream.StringValue(kind))
	headers.Set(":content-type", eventstream.StringValue("application/json"))
	var out bytes.Buffer
	require.NoError(t, eventstream.NewEncoder().Encode(&out, eventstream.Message{Headers: headers, Payload: raw}))
	return out.Bytes()
}
