package controller

import (
	"bytes"
	"encoding/json"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// clientPromptCacheOptionsCtxKey caches the decoded client prompt-cache
// controls for one request, so MCP rounds and retries never re-parse the body.
const clientPromptCacheOptionsCtxKey = "client_prompt_cache_options"

// clientPromptCacheControls is the client's root prompt_cache_options and the
// explicit breakpoints its body carries, decoded once per request.
type clientPromptCacheControls struct {
	// raw is the value of the canonical prompt_cache_options key.
	raw json.RawMessage
	// present reports that the canonical key exists with a non-null value.
	present bool
	// variant reports a case-folded spelling of the key, which the gateway
	// never forwards because a case-sensitive upstream would ignore it.
	variant bool
	// breakpoints counts the client's explicit prompt_cache_breakpoint markers.
	breakpoints int
	// invalidBreakpoints distinguishes an invalid client marker from a valid one
	// that the provider's request format cannot represent.
	invalidBreakpoints bool
	// extendedBreakpoints reports a breakpoint with the 12-hour lifetime.
	extendedBreakpoints bool
}

// loadClientPromptCacheControls decodes the original client body's root
// prompt-cache controls and caches them on c. Parameter c carries the request.
// It returns the controls, the zero value for a body that is not one JSON
// object (form-bound and other bodies carry no root controls), or an error when
// the body cannot be read.
func loadClientPromptCacheControls(c *gin.Context) (clientPromptCacheControls, error) {
	if stored, exists := c.Get(clientPromptCacheOptionsCtxKey); exists {
		if controls, ok := stored.(clientPromptCacheControls); ok {
			return controls, nil
		}
	}
	body, err := common.GetRequestBody(c)
	if err != nil {
		return clientPromptCacheControls{}, errors.Wrap(err, "read client prompt-cache controls")
	}
	var controls clientPromptCacheControls
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) == nil && root != nil {
		for key, value := range root {
			switch {
			case key == promptCacheOptionsRootKey:
				controls.raw = value
				controls.present = !bytes.Equal(bytes.TrimSpace(value), []byte("null"))
			case common.JSONKeyMatches(key, promptCacheOptionsRootKey):
				controls.variant = true
			}
		}
		if controls.present {
			markers, markersErr := promptCacheBreakpoints(root)
			controls.breakpoints, controls.invalidBreakpoints = markers.Breakpoints, markersErr != nil
			controls.extendedBreakpoints = markers.Extended
		}
	}
	c.Set(clientPromptCacheOptionsCtxKey, controls)
	return controls, nil
}

// promptCacheBreakpoints summarizes the explicit prompt_cache_breakpoint markers
// in a Chat or Responses root through OpenAI's bounded structural scanner:
// Chat messages plus Responses input, tools and prompt. Caller data such as
// tool schemas and string content is never interpreted. Parameter root is not
// modified. It returns the count and lifetime of the markers alone, or the
// scanner's validation error.
func promptCacheBreakpoints(root map[string]json.RawMessage) (openai.PromptCacheWriteIntent, error) {
	probe := map[string]json.RawMessage{}
	for _, key := range []string{"input", "tools", "prompt", "messages"} {
		if value, ok := root[key]; ok {
			probe[key] = value
		}
	}
	intent, err := promptCacheWriteIntent(probe)
	if err != nil {
		return openai.PromptCacheWriteIntent{}, errors.Wrap(err, "inspect cache breakpoints")
	}
	return intent, nil
}

// promptCacheBreakpointCount counts the markers promptCacheBreakpoints reads.
// Parameter root is not modified. It returns the count or the scanner's
// validation error.
func promptCacheBreakpointCount(root map[string]json.RawMessage) (int, error) {
	markers, err := promptCacheBreakpoints(root)
	return markers.Breakpoints, err
}

// scopePromptCacheOptionsRoot makes a provider root carry exactly the
// forwardable form of the client's prompt_cache_options for one destination.
// Parameters: root is the final provider object (mutated in place), client is
// the client's raw value, forward reports whether the destination's
// promptCacheContract honors the control and extended whether it sells 12h
// writes. A destination that does not honor it never receives the key. Otherwise
// the value is validated (an unsupported mode or an unmetered lifetime is refused
// as an unbillable request control) and reduced to the metered mode, ttl and
// prewarm controls. It returns whether root changed, or the refusal.
func scopePromptCacheOptionsRoot(root map[string]json.RawMessage, client json.RawMessage, forward, extended bool) (bool, error) {
	changed := false
	for key := range root {
		if key != promptCacheOptionsRootKey && common.JSONKeyMatches(key, promptCacheOptionsRootKey) {
			delete(root, key)
			changed = true
		}
	}
	sanitized, keep := json.RawMessage(nil), false
	if forward {
		var err error
		if sanitized, keep, err = openai.SanitizePromptCacheOptions(client, extended); err != nil {
			return false, errors.Wrap(err, "validate prompt_cache_options")
		}
	}
	current, present := root[promptCacheOptionsRootKey]
	switch {
	case !keep && present:
		delete(root, promptCacheOptionsRootKey)
		return true, nil
	case keep && (!present || !bytes.Equal(bytes.TrimSpace(current), sanitized)):
		root[promptCacheOptionsRootKey] = sanitized
		return true, nil
	default:
		return changed, nil
	}
}

// applyClientPromptCacheOptions applies the destination's prompt-cache
// contract to a converted provider body. Chat and Responses clients may send
// OpenAI's root prompt_cache_options, which native OpenAI GPT-5.6+ and
// OpenRouter GPT-5.6/GPT-6 document on both Chat Completions and Responses.
// Conversions between protocols used to drop it, so an explicit opt-out was
// billed as the automatic cache write the client had disabled. Parameters: c
// carries the original client body, meta identifies the destination and body
// is the final serialized provider payload. It returns the body to dispatch:
// unchanged for every other host and ingress format (historical behavior),
// otherwise carrying the validated, sanitized client value. The value is not
// forwarded when the conversion lost explicit breakpoints the client placed,
// because explicit mode without them would disable caching the client asked
// for; that request keeps its historical implicit caching, which admission
// funds. An invalid value is refused before any reservation or dispatch.
func applyClientPromptCacheOptions(c *gin.Context, meta *metalib.Meta, body []byte) ([]byte, error) {
	if len(body) == 0 {
		return body, nil
	}
	client, applies, err := clientPromptCacheControlsFor(c, meta)
	if err != nil {
		return nil, errors.Wrap(err, "resolve client prompt-cache controls")
	}
	if !applies {
		return body, nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return nil, errors.New("prompt-cache controls require a JSON object provider body")
	}
	forward := client.present
	if forward && client.breakpoints > 0 {
		sent, countErr := promptCacheBreakpointCount(root)
		if countErr != nil || sent < client.breakpoints {
			forward = false
			gmw.GetLogger(c).Debug("kept implicit prompt caching: client breakpoints do not survive this route",
				zap.String("model", meta.ActualModelName),
				zap.Int("channel_type", meta.ChannelType),
				zap.Int("client_breakpoints", client.breakpoints))
		}
	}
	contract := promptCacheContractFor(meta, meta.ActualModelName)
	changed, err := scopePromptCacheOptionsRoot(root, client.raw, forward, contract.extended)
	if err != nil {
		return nil, errors.Wrap(err, "scope provider prompt-cache controls")
	}
	if !changed {
		return body, nil
	}
	patched, err := json.Marshal(root)
	if err != nil {
		return nil, errors.Wrap(err, "encode provider prompt_cache_options")
	}
	return patched, nil
}

// clientPromptCacheControlsFor resolves whether the client's prompt-cache
// controls apply to the destination and validates them. Parameters: c carries
// the original client body and meta identifies the destination. It returns the
// controls and true for a Chat or Responses client whose destination honors
// prompt_cache_options and whose body carries any spelling of it; false for
// every other request; or a refusal for an invalid value. Callers that reserve
// quota before serializing (the Responses-to-Chat fallback) call it first, so a
// refusal never follows a reservation.
func clientPromptCacheControlsFor(c *gin.Context, meta *metalib.Meta) (clientPromptCacheControls, bool, error) {
	if c == nil || c.Request == nil || c.Request.URL == nil || meta == nil {
		return clientPromptCacheControls{}, false, nil
	}
	switch relaymode.GetByPath(c.Request.URL.Path) {
	case relaymode.ChatCompletions, relaymode.ResponseAPI:
	default:
		return clientPromptCacheControls{}, false, nil
	}
	contract := promptCacheContractFor(meta, meta.ActualModelName)
	if !contract.forwardsPromptCacheOptions() {
		return clientPromptCacheControls{}, false, nil
	}
	client, err := loadClientPromptCacheControls(c)
	if err != nil {
		return clientPromptCacheControls{}, false, errors.Wrap(err, "load client prompt-cache controls")
	}
	if !client.present && !client.variant {
		return client, false, nil
	}
	if client.present {
		// An invalid control is refused on every route, exactly as native
		// Responses refuses it, before survival of breakpoints is considered.
		if _, _, err := openai.SanitizePromptCacheOptions(client.raw, contract.extended); err != nil {
			return clientPromptCacheControls{}, false, errors.Wrap(err, "validate client prompt_cache_options")
		}
		if client.invalidBreakpoints {
			// The scanner can include the client's raw TTL in its error. Use
			// a stable refusal instead of echoing arbitrary request data.
			return clientPromptCacheControls{}, false, adaptor.UnbillableRequestControl(
				errors.New("invalid prompt_cache_breakpoint; use an object with a 30m or 12h TTL"))
		}
		if client.extendedBreakpoints && !contract.extended {
			return clientPromptCacheControls{}, false, errors.WithStack(openai.ErrExtendedLifetimeUnsupported())
		}
	}
	return client, true, nil
}
