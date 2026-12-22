package adaptor

import (
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/Laisky/errors/v2"
	gutils "github.com/Laisky/go-utils/v7"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/meta"
)

const (
	extraRequestHeaderPrefix = "X-"
	channelAPIKeyPlaceholder = "{{key}}"
)

// upstreamHTTPResponse tracks the original transport reader separately from
// any body the adaptor has since buffered, substituted, or replayed. A native
// cancellation channel is present only when it matches this Gin request.
type upstreamHTTPResponse struct {
	response    *http.Response
	body        io.ReadCloser
	requestDone <-chan struct{}
	completed   bool
}

// RedirectPolicyAdaptor optionally constrains redirects for one provider without
// mutating the shared HTTP client. CheckRedirect has net/http.Client semantics.
type RedirectPolicyAdaptor interface {
	CheckRedirect(req *http.Request, via []*http.Request) error
}

// ResponseTransportOwnsCancellation reports whether this response's current
// body still delegates to the native transport reader bound to the handler's
// current request cancellation channel. Unknown, replaced, or context-rebound
// readers fall back to explicit close-on-cancel for backward compatibility.
func ResponseTransportOwnsCancellation(c *gin.Context, resp *http.Response) bool {
	identity := matchUpstreamHTTPResponse(c, resp, false)
	return identity != nil && identity.requestDone != nil && c.Request != nil &&
		identity.requestDone == c.Request.Context().Done()
}

// RecordUpstreamResponseCompleted marks the end of the latest HTTP response
// body once. The caller must have consumed the response or observed its
// protocol's successful completion. Replayed bodies cannot replace the mark.
// Parameters: c is the active Gin context and resp is the original HTTP response.
// Call only on the request goroutine. Returns nothing.
func RecordUpstreamResponseCompleted(c *gin.Context, resp *http.Response) {
	identity := matchUpstreamHTTPResponse(c, resp, true)
	if identity == nil || identity.completed {
		return
	}
	identity.completed = true
	tracing.RecordTraceTimestamp(c, model.TimestampUpstreamCompleted)
}

func matchUpstreamHTTPResponse(c *gin.Context, resp *http.Response, forCompletion bool) *upstreamHTTPResponse {
	if c == nil || resp == nil {
		return nil
	}
	value, _ := c.Get(ctxkey.UpstreamHTTPResponse)
	identity, valid := value.(*upstreamHTTPResponse)
	if !valid || identity == nil || identity.response != resp {
		return nil
	}

	// A transforming wrapper can expose completion provenance without
	// delegating cancellation ownership. Unknown readers do neither.
	// The bound keeps accidental wrapper cycles from trapping dispatch.
	body := resp.Body
	for i := 0; i < 16 && body != nil; i++ {
		if reflect.ValueOf(body).Comparable() && body == identity.body {
			return identity
		}
		if wrapper, ok := body.(interface{ Unwrap() io.ReadCloser }); ok {
			body = wrapper.Unwrap()
			continue
		}
		if forCompletion {
			if wrapper, ok := body.(interface{ UnwrapForCompletion() io.ReadCloser }); ok {
				body = wrapper.UnwrapForCompletion()
				continue
			}
		}
		break
	}
	return nil
}

// SetupCommonRequestHeader copies shared downstream headers into the upstream
// request before provider-specific and channel-specific headers are applied.
// Parameters: c is the incoming Gin context, req is the outbound upstream
// request, and meta carries stream state. Return value: none.
func SetupCommonRequestHeader(c *gin.Context, req *http.Request, meta *meta.Meta) {
	clientHeaders := ForwardableRequestHeaders(c.Request.Header)
	req.Header.Set("Content-Type", clientHeaders.Get("Content-Type"))
	req.Header.Set("Accept", clientHeaders.Get("Accept"))
	for key, values := range clientHeaders {
		if strings.HasPrefix(key, extraRequestHeaderPrefix) {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	}
	if meta.IsStream && clientHeaders.Get("Accept") == "" {
		req.Header.Set("Accept", "text/event-stream")
	}
}

// applyChannelCustomHeaders overlays channel-configured upstream headers after
// client headers and provider defaults have been populated. Parameters: req is
// the outbound upstream request, and meta carries channel configuration and API
// key material. Return value: an error when a configured header name is invalid.
func applyChannelCustomHeaders(req *http.Request, meta *meta.Meta) error {
	if req == nil || meta == nil || len(meta.Config.CustomHeaders) == 0 {
		return nil
	}

	for rawName, rawValue := range meta.Config.CustomHeaders {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		if !isValidCustomHeaderName(name) {
			return errors.Errorf("invalid custom header name %q", name)
		}
		req.Header.Set(name, expandChannelCustomHeaderValue(rawValue, meta.APIKey))
	}

	return nil
}

// expandChannelCustomHeaderValue replaces the channel API-key placeholder in a
// configured header value. Parameters: value is the stored template, and apiKey
// is the selected channel credential. Return value: the rendered header value.
func expandChannelCustomHeaderValue(value string, apiKey string) string {
	return strings.ReplaceAll(value, channelAPIKeyPlaceholder, apiKey)
}

// isValidCustomHeaderName reports whether name is a conservative HTTP header
// field-name token. Parameters: name is the administrator-provided header key.
// Return value: true when the key is safe to pass to net/http.
func isValidCustomHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
			continue
		case r >= 'A' && r <= 'Z':
			continue
		case r >= '0' && r <= '9':
			continue
		case strings.ContainsRune("!#$%&'*+-.^_`|~", r):
			continue
		default:
			return false
		}
	}
	return true
}

// DoRequestHelper validates REST transport compatibility before preparing and sending an upstream REST request.
// Parameters: a is the provider, c is the request context, meta carries routing metadata,
// and requestBody contains the payload. Returns: the response or a wrapped error.
func DoRequestHelper(a Adaptor, c *gin.Context, meta *meta.Meta, requestBody io.Reader) (*http.Response, error) {
	if err := ValidateRequestPricing(a, c, meta); err != nil {
		return nil, err
	}
	if err := ValidateRESTModelTransport(meta); err != nil {
		return nil, errors.Wrap(err, "validate model transport")
	}
	fullRequestURL, err := a.GetRequestURL(meta)
	if err != nil {
		return nil, errors.Wrap(err, "get request url failed")
	}
	if meta != nil {
		// Honor an administrator-configured per-endpoint upstream URL override.
		// When set, it fully replaces the adaptor-computed URL for this endpoint.
		if override := meta.UpstreamEndpointURLOverride(); override != "" {
			fullRequestURL = override
		}
		meta.UpstreamRequestURL = fullRequestURL
	}

	bodySize := -1
	if requestBody != nil {
		if sized, ok := requestBody.(interface{ Len() int }); ok {
			bodySize = sized.Len()
		} else if sized64, ok := requestBody.(interface{ Size() int64 }); ok {
			bodySize = int(sized64.Size())
		}
		if seeker, ok := requestBody.(io.ReadSeeker); ok {
			currentPos, _ := seeker.Seek(0, io.SeekCurrent)
			if bodySize < 0 {
				total, err := seeker.Seek(0, io.SeekEnd)
				if err == nil {
					bodySize = int(total)
				}
			}
			_, _ = seeker.Seek(currentPos, io.SeekStart)
			_, _ = seeker.Seek(currentPos, io.SeekStart)
		}
	}

	req, err := gutils.NewReusableRequest(gmw.Ctx(c),
		c.Request.Method, fullRequestURL, requestBody)
	if err != nil {
		return nil, errors.Wrap(SanitizeRequestURLError(err), "new request failed")
	}

	req.Header.Set("Content-Type", c.GetString(ctxkey.ContentType))

	err = a.SetupRequestHeader(c, req, meta)
	if err != nil {
		return nil, errors.Wrap(err, "setup request header failed")
	}
	if err = applyChannelCustomHeaders(req, meta); err != nil {
		return nil, errors.Wrap(err, "apply channel custom headers")
	}

	// Sanitize diagnostics only: dispatch and metadata still need the original
	// query values. Sanitize the bound logger as well as each explicit URL field.
	logRequestURL := model.SanitizeLogUpstreamEndpoint(fullRequestURL)

	// Prepare tagged logger and propagate to context.
	// The request-scoped logger is already bound with the full user/token/channel
	// identity (id + uuid + name) by the auth and distributor middlewares, so only
	// the non-identity fields are added here. "adaptor" is the upstream provider
	// implementation name (e.g. "aws", "zhipu"), which is distinct from the
	// operator-chosen "channel_name" carried by the bound logger.
	lg := gmw.GetLogger(c).With(
		zap.String("url", logRequestURL),
		zap.String("adaptor", a.GetChannelName()),
		zap.String("model", meta.ActualModelName),
	)
	ctx := gmw.Ctx(c)
	ctx = gmw.SetLogger(ctx, lg)

	// Reject cancellation before attributing a possible upstream write. A custom
	// transport may ignore the context once invoked, so Client.Do must not run.
	// Existing forwarding evidence from earlier work remains untouched.
	if err = req.Context().Err(); err != nil {
		if req.Body != nil {
			err = errors.Join(err, req.Body.Close())
		}
		lg.Debug("request cancelled before upstream dispatch")
		return nil, errors.Wrap(err, "request cancelled before upstream dispatch")
	}

	// Log upstream request for billing tracking
	fields := []zap.Field{
		zap.String("method", req.Method),
		zap.String("url", logRequestURL),
		zap.Bool("body_logging_suppressed", true),
	}
	if bodySize >= 0 {
		fields = append(fields, zap.Int("body_bytes", bodySize))
	}
	lg.Debug("forwarding request to upstream channel", fields...)

	// Optionally: Record when request is forwarded to upstream (non-standard event)
	tracing.RecordTraceTimestamp(c, model.TimestampRequestForwarded)
	earlierWork := c.GetBool(ctxkey.UpstreamRequestPossiblyForwarded)
	c.Set(ctxkey.UpstreamRequestPossiblyForwarded, true)

	var redirectPolicy func(*http.Request, []*http.Request) error
	if provider, ok := a.(RedirectPolicyAdaptor); ok {
		redirectPolicy = provider.CheckRedirect
	}
	resp, err := doRequestWithRedirectPolicy(c, req, redirectPolicy)
	if err != nil {
		if RequestNotSent(c) {
			// Nothing reached the provider, so only earlier work can have cost anything.
			c.Set(ctxkey.UpstreamRequestPossiblyForwarded, earlierWork)
		}
		// Return error without logging - let the calling ErrorWrapper function handle logging
		// This prevents duplicate logging when the ErrorWrapper function handles the error
		return nil, identity.Tag(
			errors.Wrapf(err, "upstream request failed for channel %s (id: %d)", a.GetChannelName(), meta.ChannelId),
			meta.Identity().Channel)
	}
	// Add debug log for non-200 statuses to help diagnose model mapping issues
	if resp != nil && resp.StatusCode >= 400 {
		lg.Debug("upstream returned error status",
			zap.Int("status", resp.StatusCode),
			zap.String("model", meta.ActualModelName),
			zap.String("url", logRequestURL),
		)
	}

	return resp, nil
}

// DoRequest sends req using the shared client and its existing redirect policy.
// It returns the upstream response or a wrapped transport error.
func DoRequest(c *gin.Context, req *http.Request) (*http.Response, error) {
	return doRequestWithRedirectPolicy(c, req, nil)
}

// doRequestWithRedirectPolicy optionally overrides redirects on a client copy,
// retaining its transport, connection pool and timeout. Other providers' shared
// client configuration remains unchanged, including under concurrent requests.
func doRequestWithRedirectPolicy(c *gin.Context, req *http.Request, redirectPolicy func(*http.Request, []*http.Request) error) (*http.Response, error) {
	// keep logger from context if available
	httpClient := client.HTTPClient
	if httpClient == nil {
		client.Init()
		httpClient = client.HTTPClient
		if httpClient == nil {
			httpClient = http.DefaultClient
		}
	}
	if redirectPolicy != nil {
		localClient := *httpClient
		localClient.CheckRedirect = redirectPolicy
		httpClient = &localClient
	}
	c.Set(ctxkey.UpstreamHTTPResponse, nil)
	req, transportObservation := observeTransportRequest(req, httpClient.Transport)
	resp, err := httpClient.Do(req)
	transportObservation.complete(gmw.GetLogger(c), req.Context(), resp, err)
	RecordRequestDelivery(c, err != nil && transportObservation.notSent(err))
	c.Set(providerAnsweredKey, err == nil && resp != nil && resp.StatusCode/100 == 2)
	if err != nil {
		return nil, errors.Wrap(SanitizeRequestURLError(err), "perform upstream request")
	}
	if resp == nil {
		return nil, errors.New("resp is nil")
	}

	// net/http.Transport already interrupts Body.Read when req.Context()
	// is canceled. Record the exact response so the stream handler can
	// avoid racing the native cancellation with another Body.Close().
	// Keep the old cancellation watcher for custom RoundTrippers.
	transport := httpClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	identity := &upstreamHTTPResponse{response: resp, body: resp.Body}
	if _, native := transport.(*http.Transport); native && c.Request != nil &&
		req.Context().Done() != nil &&
		req.Context().Done() == c.Request.Context().Done() {
		// Inspect the supplied outbound request, not resp.Request:
		// http.Client.Timeout can wrap the latter in a derived deadline
		// context with a different Done channel that still propagates cancel.
		identity.requestDone = req.Context().Done()
	}
	c.Set(ctxkey.UpstreamHTTPResponse, identity)

	// Client.Do returns when response headers are available, not when its
	// streaming or buffered body has been consumed.
	tracing.RecordTraceTimestamp(c, model.TimestampFirstUpstreamResponse)

	if req.Body != nil {
		_ = req.Body.Close()
	}
	if c.Request != nil && c.Request.Body != nil {
		_ = c.Request.Body.Close()
	}

	return resp, nil
}
