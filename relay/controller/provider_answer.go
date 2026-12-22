package controller

import (
	"bytes"
	"context"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	relaymodel "github.com/Laisky/one-api/relay/model"
)

// statusOriginTimeout is the code with which Cloudflare reports that the provider did
// not answer in time.
const statusOriginTimeout = 524

// refusedStatuses are the client errors with which a provider refuses a request
// before it works on it. Missing on purpose, because paid work can precede them: 408
// and 499 (the processing was cut off), 409 (the same work may already run), 424 (the
// model itself failed) and every status without a documented meaning.
var refusedStatuses = []int{
	http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden,
	http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotAcceptable, http.StatusGone,
	http.StatusLengthRequired, http.StatusRequestEntityTooLarge, http.StatusRequestURITooLong,
	http.StatusUnsupportedMediaType, http.StatusMisdirectedRequest, http.StatusUnprocessableEntity,
	http.StatusUpgradeRequired, http.StatusTooManyRequests, http.StatusRequestHeaderFieldsTooLarge,
	http.StatusUnavailableForLegalReasons,
}

// ProviderRefusedBeforeWork reports whether an HTTP client error proves that the
// provider did no billable work. It is the only such rule for refunds and for replays
// of paid work. Parameters: status is the provider's status and providerErr its
// decoded error, or nil when the body is not known. It returns false when the work
// may have happened, for example for a generated answer that could not be parsed.
func ProviderRefusedBeforeWork(status int, providerErr *relaymodel.Error) bool {
	return slices.Contains(refusedStatuses, status) && !rejectsGeneratedOutput(providerErr)
}

// ProviderRejectedVideoCreation reports whether bizErr proves the provider
// refused a video creation before admitting any job, so no billable job exists.
// Only provider-attributed (FromUpstream) answers count: a locally produced
// error proves nothing about the provider. The statuses are those of
// ProviderRefusedBeforeWork, the rule that also decides refunds: providers
// return them synchronously before creating a job (xAI documents that auth,
// missing-model and rate-limit errors precede job creation; Google AIP-151
// requires errors that prevent a long-running operation from starting to be
// returned instead of an operation; Stripe and AWS treat validation, auth and
// throttling as refusals before execution). 5xx, transport failures, timeouts and
// cancellations prove nothing because the job may exist. The relay charges such a
// creation and never replays it.
// Parameter bizErr is the attempt's normalized failure. It returns true only for
// a definitive provider rejection.
func ProviderRejectedVideoCreation(bizErr *relaymodel.ErrorWithStatusCode) bool {
	if bizErr == nil || !bizErr.FromUpstream {
		return false
	}
	if errors.Is(bizErr.RawError, context.Canceled) || errors.Is(bizErr.RawError, context.DeadlineExceeded) {
		return false
	}
	return ProviderRefusedBeforeWork(bizErr.StatusCode, &bizErr.Error)
}

// rejectsGeneratedOutput reports whether a provider error describes output that the
// model has already generated. Parameters: providerErr is the decoded error or nil.
func rejectsGeneratedOutput(providerErr *relaymodel.Error) bool {
	if providerErr == nil {
		return false
	}
	code, _ := providerErr.Code.(string)
	return strings.EqualFold(strings.TrimSpace(code), "output_parse_failed") ||
		strings.Contains(strings.ToLower(providerErr.Message), "generated output that could not be parsed")
}

// LostProviderAnswer reports whether an error status may hide finished provider work:
// only the provider itself can say that it did none. An intermediary that lost the
// provider's answer writes its own, usually an HTML page or a line of text, under
// various statuses. Parameters: resp is the answer, whose body is left readable, and
// trustGateway says that a JSON or text answer with 502 or 504 can be the provider's
// own. Returns: true when the work may have happened.
func LostProviderAnswer(resp *http.Response, trustGateway bool) bool {
	if resp.StatusCode < http.StatusInternalServerError && resp.StatusCode != http.StatusRequestTimeout {
		return false
	}
	gateway := !trustGateway &&
		(resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout)
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch {
	case err != nil:
		return true
	case media == "application/json":
		return gateway
	case media == "text/plain":
		return gateway || intermediaryAnswer(resp)
	default:
		return true
	}
}

// unsentReasons are the reasons for which an Envoy proxy reports that a request never
// reached the provider.
var unsentReasons = []string{"connection failure", "overflow", "connection timeout"}

// intermediaryAnswer reports whether a proxy between the gateway and the provider
// wrote a plain-text error after it may have forwarded the request. Parameters: resp is
// the answer, whose body is left readable. Returns: the verdict.
func intermediaryAnswer(resp *http.Response) bool {
	head := make([]byte, 512)
	// A short or failed read leaves the text that arrived, which is all there is to judge.
	n, _ := io.ReadFull(resp.Body, head)
	resp.Body = restoredResponseBody{Reader: io.MultiReader(bytes.NewReader(head[:n]), resp.Body), closer: resp.Body}
	text := strings.ToLower(strings.TrimSpace(string(head[:n])))
	switch {
	case text == "" || strings.HasPrefix(text, "error code: ") || strings.HasPrefix(text, "upstream request timeout"):
		return true
	case proxyLostUpstream(text):
		return !proxyNeverSent(text)
	default:
		return false
	}
}

// proxyLostUpstream reports whether text is an Envoy proxy's report about a provider
// connection that failed. Parameters: text is the lower-case answer.
func proxyLostUpstream(text string) bool {
	return strings.Contains(text, "upstream connect error") || strings.Contains(text, "reset before headers")
}

// proxyNeverSent reports whether an Envoy proxy states that it could not forward the
// request at all. Parameters: text is the lower-case answer.
func proxyNeverSent(text string) bool {
	return proxyLostUpstream(text) &&
		slices.ContainsFunc(unsentReasons, func(reason string) bool { return strings.Contains(text, reason) })
}

// lostRelayAnswer applies LostProviderAnswer to a relayed request. A JSON error with a
// message is the provider's own under every status; a gateway or timeout status
// without one can only come from an intermediary. Parameters: resp is the error
// answer, body its bounded body and providerErr the error decoded from it, or nil.
// Returns: true when the provider may have done the work.
func lostRelayAnswer(resp *http.Response, body []byte, providerErr *relaymodel.Error) bool {
	if providerErr != nil {
		return false
	}
	if intermediaryStatus(resp.StatusCode) {
		return !proxyNeverSent(strings.ToLower(string(body)))
	}
	return LostProviderAnswer(resp, true)
}

// intermediaryStatus reports whether status says that an intermediary gave up waiting
// for the provider, unless a provider error body proves the opposite. Parameters:
// status is the HTTP status. It returns the verdict.
func intermediaryStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusBadGateway, http.StatusGatewayTimeout, statusOriginTimeout:
		return true
	default:
		return false
	}
}

// peekUpstreamError reads the bounded body of an upstream error answer and leaves the
// response as it was for the code that renders it. Parameters: resp is the answer.
// Returns: the body bytes and the provider error they carry, or nil when the body is
// no JSON error with a message.
func peekUpstreamError(resp *http.Response) ([]byte, *relaymodel.Error) {
	if resp.Body == nil {
		return nil, nil
	}
	original := resp.Body
	body, readErr := relaymodel.ReadBoundedUpstreamBody(original)
	rest := io.Reader(original)
	if readErr != nil {
		rest = failedReader{readErr} // the renderer must see the same failure
	}
	resp.Body = restoredResponseBody{Reader: io.MultiReader(bytes.NewReader(body), rest), closer: original}
	if readErr != nil || len(body) > relaymodel.MaxUpstreamErrorBodyBytes {
		return body, nil
	}
	envelope, err := decodeUpstreamErrorEnvelope(body)
	if err != nil {
		return body, nil // not JSON: an intermediary's page, which the caller judges
	}
	providerErr := envelope.Error
	if providerErr.Message == "" {
		providerErr.Message = envelope.ToMessage()
	}
	if providerErr.Code == nil {
		providerErr.Code = envelope.Code
	}
	if providerErr.Message == "" {
		return body, nil
	}
	return body, &providerErr
}

// failedReader replays the read failure of an inspected body.
type failedReader struct{ err error }

// Read returns the stored failure. Parameter p stays unchanged.
func (r failedReader) Read(p []byte) (int, error) {
	return 0, errors.Wrap(r.err, "read inspected upstream body")
}

// recordUpstreamErrorAnswer decides from a provider's error answer whether the attempt
// did paid work. A definitive refusal is refunded at once, whether or not the relay
// retries; every other verdict is kept for the retry loop. Parameters: c is the
// attempt's context and resp the answer without a usage receipt, whose body stays
// readable. It returns nothing.
func recordUpstreamErrorAnswer(c *gin.Context, resp *http.Response) {
	if recordAnswerVerdict(c, resp) {
		c.Set(upstreamClientRejectionKey, true)
	}
}

// recordAnswerVerdict keeps the verdict about a provider's error answer for the retry
// loop. Parameters: c is the attempt's context and resp the answer, whose body stays
// readable. It returns whether the provider refused the request before any work.
func recordAnswerVerdict(c *gin.Context, resp *http.Response) bool {
	if c == nil || resp == nil || resp.StatusCode < http.StatusBadRequest {
		return false
	}
	body, providerErr := peekUpstreamError(resp)
	refused, verdict := ProviderRefusedBeforeWork(resp.StatusCode, providerErr), attemptUnpaid
	switch {
	case refused:
	case rejectsGeneratedOutput(providerErr):
		verdict = attemptOutputRejected
	case lostRelayAnswer(resp, body, providerErr):
		verdict = attemptAnswerLost
	}
	c.Set(attemptVerdictKey, verdict)
	return refused
}
