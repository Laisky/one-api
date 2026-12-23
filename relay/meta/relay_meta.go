package meta

import (
	"encoding/json"
	"strings"
	"time"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/identity"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// IsClaudeModelName reports whether the model name belongs to the Anthropic
// Claude family (case-insensitive "claude" prefix). Used to route Claude models
// on multi-surface channels (Azure AI Foundry) to Anthropic handling.
func IsClaudeModelName(modelName string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(modelName)), "claude")
}

// AzureTargetsAnthropic reports whether this request targets an Anthropic Claude
// model on an Azure AI Foundry channel. Azure AI Foundry serves OpenAI models via
// the Azure OpenAI surface (/openai/deployments/...) but serves Claude models ONLY
// via the native Anthropic Messages API (/anthropic/v1/messages) — there is no
// OpenAI-compatible route for Claude on Foundry. The dedicated Azure adaptor
// (relay/adaptor/azure) and the chat passthrough fast-path in the relay controller
// dispatch on this predicate. It is scoped strictly to the Azure channel.
func (m *Meta) AzureTargetsAnthropic() bool {
	if m == nil || m.ChannelType != channeltype.Azure {
		return false
	}
	return IsClaudeModelName(m.OriginModelName) || IsClaudeModelName(m.ActualModelName)
}

type Meta struct {
	Mode         int
	ChannelType  int
	ChannelId    int
	ChannelUUID  string
	ChannelName  string
	TokenId      int
	TokenUUID    string
	TokenName    string
	UserId       int
	UserUUID     string
	Username     string
	Group        string
	ModelMapping map[string]string
	// BaseURL is the proxy url set in the channel config
	BaseURL  string
	APIKey   string
	APIType  int
	Config   model.ChannelConfig
	IsStream bool
	// OriginModelName is the model name from the raw user request
	OriginModelName string
	// ActualModelName is the model name after mapping
	ActualModelName string
	RequestURLPath  string
	// ResponseAPIFallback reports that the client sent a Responses request, which the
	// gateway relays as a converted Chat request
	ResponseAPIFallback bool
	// NativeResponsesUpstream reports that the upstream of such a request offers the
	// Responses API itself, so the converted request goes there like that of a Chat client
	NativeResponsesUpstream bool
	// ServerToolsOnResponses reports that this attempt sends a Chat Completions or
	// Claude Messages request to the provider's Responses API, because it declares tools
	// that the provider runs only there. Every attempt decides it anew.
	ServerToolsOnResponses bool
	PromptTokens           int // only for DoResponse
	ChannelRatio           float64
	ForcedSystemPrompt     string
	StartTime              time.Time
	// UpstreamRequestURL is the final URL sent to the upstream provider.
	// Populated by the relay layer before/after the request is dispatched.
	UpstreamRequestURL string
	// InferenceProfile is the Bedrock inference profile the administrator
	// configured for ActualModelName, or empty when the gateway selects one. It
	// decides both where the request is sent and its residency price.
	InferenceProfile string
	// ServiceTier is the processing tier stated in this attempt's upstream
	// request, empty when none is stated. Quota admission reserves its price.
	ServiceTier string
	// ObserveServiceTier reports that the tier the provider reports, not the
	// stated one, decides this attempt's price, so settlement must read it.
	ObserveServiceTier bool
	// RequestAudio is the audio this request exchanges, which quota admission
	// reserves and settlement needs to price tokens without a modality.
	RequestAudio relaymodel.RequestAudio
	// ModelChoice states the other models that this attempt lets the provider answer
	// with, nil when the request names none. Treat it as immutable.
	ModelChoice *ModelChoice
	// SafetyCheck is the content review that the caller chose, as this attempt states it
	// to the provider, nil when it states none.
	SafetyCheck json.RawMessage
	// received is the client's request before an attempt converted it to another API.
	received receivedRequest
}

// receivedRequest is what a converting attempt changes in the shared request state.
type receivedRequest struct {
	mode                  int
	target, path, escaped string
}

// restoreReceived undoes the conversion of an earlier attempt, so that the next channel
// sees the client's request. Parameters: c is the routed request. It returns nothing.
func (m *Meta) restoreReceived(c *gin.Context) {
	m.ResponseAPIFallback, m.NativeResponsesUpstream = false, false
	if m.received.target == "" {
		return // built without a request
	}
	m.Mode, m.RequestURLPath = m.received.mode, m.received.target
	c.Request.URL.Path, c.Request.URL.RawPath = m.received.path, m.received.escaped
}

// ModelChoice is the part of a request that lets the provider choose among models.
type ModelChoice struct {
	// Priced lists the provider names of the other models that have a price on the
	// channel. Admission reserves and settlement charges for them.
	Priced []string
	// Fields holds the root fields of the provider request that state the choice, with
	// the channel's model mapping applied.
	Fields map[string]json.RawMessage
}

// GetMappedModelName returns the mapped model name and a bool indicating if the model name is mapped
func GetMappedModelName(modelName string, mapping map[string]string) string {
	if mapping == nil {
		return modelName
	}

	mappedModelName := mapping[modelName]
	if mappedModelName != "" {
		return mappedModelName
	}

	return modelName
}

// UpstreamEndpointURLOverride returns the administrator-configured full upstream
// URL override for the endpoint that matches this request's relay mode, or an
// empty string when no override is set. The relay layer uses this to redirect an
// individual endpoint (for example a non-standard rerank surface) to a custom
// upstream URL while leaving the channel's other endpoints on the BaseURL-derived
// defaults. The returned value is trimmed of surrounding whitespace.
func (m *Meta) UpstreamEndpointURLOverride() string {
	if m == nil || len(m.Config.EndpointURLs) == 0 {
		return ""
	}
	name := channeltype.RelayModeToEndpointName(m.Mode)
	if name == "" {
		return ""
	}
	return strings.TrimSpace(m.Config.EndpointURLs[name])
}

// channelBaseURL returns the base URL of the selected channel. The distributor stored it from
// the channel row, so it is an administrator's setting and never the caller's input.
// Parameters: c is the routed request. Returns: the URL, or an empty string when none is set.
func channelBaseURL(c *gin.Context) string {
	value, _ := c.Get(ctxkey.BaseURL)
	baseURL, _ := value.(string)
	return baseURL
}

// GetByContext returns the routing data of a request, building it once and following a
// change of channel during a retry. Parameters: c is the routed request. Returns: the
// request's shared Meta.
func GetByContext(c *gin.Context) *Meta {
	lg := gmw.GetLogger(c)
	if v, ok := c.Get(ctxkey.Meta); ok {
		existingMeta := v.(*Meta)
		// Check if channel information has changed (indicating a retry with new channel)
		currentChannelId := c.GetInt(ctxkey.ChannelId)
		if existingMeta.ChannelId != currentChannelId && currentChannelId != 0 {
			// Channel has changed, update the cached meta with new channel information
			if lg != nil {
				lg.Info("Channel changed during retry", zap.Int("from", existingMeta.ChannelId), zap.Int("to", currentChannelId), zap.String("action", "updating meta"))
			}
			existingMeta.ChannelType = c.GetInt(ctxkey.Channel)
			existingMeta.ChannelId = currentChannelId
			existingMeta.ChannelUUID = c.GetString(ctxkey.ChannelUUID)
			existingMeta.ChannelName = c.GetString(ctxkey.ChannelName)
			existingMeta.BaseURL = channelBaseURL(c)
			existingMeta.APIKey = strings.TrimPrefix(c.Request.Header.Get("Authorization"), "Bearer ")
			existingMeta.ChannelRatio = c.GetFloat64(ctxkey.ChannelRatio)
			existingMeta.ModelMapping = c.GetStringMapString(ctxkey.ModelMapping)
			existingMeta.ForcedSystemPrompt = c.GetString(ctxkey.SystemPrompt)
			// The previous channel's processing tier says nothing about this one.
			existingMeta.ServiceTier, existingMeta.ObserveServiceTier = "", false
			existingMeta.ModelChoice, existingMeta.SafetyCheck = nil, nil
			existingMeta.ServerToolsOnResponses = false
			existingMeta.restoreReceived(c)

			// Update config
			if cfg, ok := c.Get(ctxkey.Config); ok {
				existingMeta.Config = cfg.(model.ChannelConfig)
			}

			// Update BaseURL fallback if needed
			if existingMeta.BaseURL == "" {
				existingMeta.BaseURL = channeltype.ChannelBaseURLs[existingMeta.ChannelType]
			}

			// Update API type and actual model name
			existingMeta.APIType = channeltype.ToAPIType(existingMeta.ChannelType)
			existingMeta.ActualModelName = GetMappedModelName(existingMeta.OriginModelName, existingMeta.ModelMapping)
			existingMeta.EnsureActualModelName(existingMeta.OriginModelName)

			// Update the cached meta in context
			Set2Context(c, existingMeta)
		}
		existingMeta.resolveInferenceProfile(c)
		return existingMeta
	}

	meta := Meta{
		Mode:               relaymode.GetByPath(c.Request.URL.Path),
		ChannelType:        c.GetInt(ctxkey.Channel),
		ChannelId:          c.GetInt(ctxkey.ChannelId),
		ChannelUUID:        c.GetString(ctxkey.ChannelUUID),
		ChannelName:        c.GetString(ctxkey.ChannelName),
		TokenId:            c.GetInt(ctxkey.TokenId),
		TokenUUID:          c.GetString(ctxkey.TokenUUID),
		TokenName:          c.GetString(ctxkey.TokenName),
		UserId:             c.GetInt(ctxkey.Id),
		UserUUID:           c.GetString(ctxkey.UserUUID),
		Username:           c.GetString(ctxkey.Username),
		Group:              c.GetString(ctxkey.Group),
		ModelMapping:       c.GetStringMapString(ctxkey.ModelMapping),
		OriginModelName:    c.GetString(ctxkey.RequestModel),
		ActualModelName:    c.GetString(ctxkey.RequestModel),
		BaseURL:            channelBaseURL(c),
		APIKey:             strings.TrimPrefix(c.Request.Header.Get("Authorization"), "Bearer "),
		RequestURLPath:     c.Request.URL.String(),
		ChannelRatio:       c.GetFloat64(ctxkey.ChannelRatio), // add by Laisky
		ForcedSystemPrompt: c.GetString(ctxkey.SystemPrompt),
		StartTime:          time.Now(),
	}
	cfg, ok := c.Get(ctxkey.Config)
	if ok {
		meta.Config = cfg.(model.ChannelConfig)
	}
	if meta.BaseURL == "" {
		meta.BaseURL = channeltype.ChannelBaseURLs[meta.ChannelType]
	}
	meta.APIType = channeltype.ToAPIType(meta.ChannelType)

	meta.ActualModelName = GetMappedModelName(meta.OriginModelName, meta.ModelMapping)
	meta.EnsureActualModelName(meta.OriginModelName)

	meta.received = receivedRequest{meta.Mode, meta.RequestURLPath, c.Request.URL.Path, c.Request.URL.RawPath}
	Set2Context(c, &meta)
	return &meta
}

// Set2Context stores the relay metadata of the current attempt in c, after
// resolving the fields that depend on the selected channel and mapped model.
func Set2Context(c *gin.Context, meta *Meta) {
	meta.resolveInferenceProfile(c)
	c.Set(ctxkey.Meta, meta)
}

// resolveInferenceProfile sets InferenceProfile from the channel record in c for
// the current mapped model. Parameters: c is the request context. It writes only
// a changed value, so concurrent readers of unchanged metadata are not disturbed.
func (m *Meta) resolveInferenceProfile(c *gin.Context) {
	if m == nil {
		return
	}
	profile := ""
	if m.ChannelType == channeltype.AwsClaude {
		stored, _ := c.Get(ctxkey.ChannelModel)
		if channel, ok := stored.(*model.Channel); ok && channel != nil {
			profile = strings.TrimSpace(channel.GetInferenceProfileArnMapWithContext(gmw.Ctx(c))[m.ActualModelName])
		}
	}
	if m.InferenceProfile != profile {
		m.InferenceProfile = profile
	}
}

// EnsureActualModelName guarantees that ActualModelName is populated with either the mapped
// model name or the provided raw model fallback. It also backfills OriginModelName when absent.
// This should be invoked whenever a downstream component parses a request payload that carries
// the user's explicit model selection.
func (m *Meta) EnsureActualModelName(fallback string) {
	if m == nil {
		return
	}
	fallback = strings.TrimSpace(fallback)
	if fallback == "" {
		return
	}

	if strings.TrimSpace(m.OriginModelName) == "" {
		m.OriginModelName = fallback
	}
	if strings.TrimSpace(m.ActualModelName) != "" {
		return
	}

	mapped := GetMappedModelName(fallback, m.ModelMapping)
	if strings.TrimSpace(mapped) == "" {
		mapped = fallback
	}
	m.ActualModelName = mapped
}

// Identity returns the full request identity this Meta describes, with each
// entity carrying id + uuid + name. No I/O: every value was copied off the gin
// context when the Meta was built.
//
// Return values:
//   - identity.Set: the request's user, token and channel references.
func (m *Meta) Identity() identity.Set {
	if m == nil {
		return identity.Set{}
	}
	return identity.Set{
		User:    identity.NewUserRef(m.UserId, m.UserUUID, m.Username),
		Token:   identity.NewTokenRef(m.TokenId, m.TokenUUID, m.TokenName),
		Channel: identity.NewChannelRef(m.ChannelId, m.ChannelUUID, m.ChannelName),
	}
}

// LogFields returns the request identity followed by extra, for log sites that
// do not run on the request-scoped logger (detached goroutines, helper packages).
//
// Parameters:
//   - extra: fields appended after the identity fields.
//
// Return values:
//   - []zap.Field: ready-to-log field slice.
func (m *Meta) LogFields(extra ...zap.Field) []zap.Field {
	return append(m.Identity().Zap(), extra...)
}
