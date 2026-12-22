package vertexai

import (
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// LiveRequestURL builds Vertex's native Bidi endpoint without probing project
// entitlements or restricting model IDs to the bundled catalog. Parameters: m
// supplies administrator-owned routing. Returns: a TLS URL or configuration error.
// Source: https://cloud.google.com/vertex-ai/generative-ai/docs/live-api/start-manage-session.
func LiveRequestURL(m *meta.Meta) (string, error) {
	if m == nil || m.ChannelType != channeltype.VertextAI || m.Mode != relaymode.Realtime {
		return "", errors.Wrap(gemini.ErrLiveProtocol, "invalid Vertex Live transport")
	}
	if err := gemini.ValidateLiveModelName(m.ActualModelName); err != nil {
		return "", err
	}
	if !validLiveResourceSegment(m.Config.VertexAIProjectID) || !validLiveResourceSegment(vertexLiveLocation(m)) {
		return "", errors.Wrap(gemini.ErrLiveProtocol, "Vertex Live requires a valid project and location")
	}
	version := m.Config.APIVersion
	if version == "" {
		version = "v1"
	}
	if version != "v1" && version != "v1beta1" {
		return "", errors.Wrap(gemini.ErrLiveProtocol, "Vertex Live API version must be v1 or v1beta1")
	}
	base := m.BaseURL
	if base == "" {
		base = "https://" + vertexHost(vertexLiveLocation(m))
	}
	if override := m.UpstreamEndpointURLOverride(); override != "" {
		return gemini.ResolveLiveEndpoint(override, "", true)
	}
	return gemini.ResolveLiveEndpoint(base, "/ws/google.cloud.aiplatform."+version+".LlmBidiService/BidiGenerateContent", false)
}

// liveLocations lists where Google serves the Live models that not every region has. The
// first location is the default. Any other location answers "Publisher model … was not found"
// to the setup, as us-central1 and europe-west4 did for both transcription models and
// global and europe-west4 for gemini-3.8-live on 2026-12-22. Sources, read on that day: the model pages under
// https://docs.cloud.google.com/gemini/platform/models/gemini/.
var liveLocations = map[string][]string{
	"gemini-3.8-live":                   {"us-central1", "us", "eu", "asia-south1"},
	"gemini-3.5-live-translate-preview": {globalLocation},
	"gemini-3.5-transcribe-live":        {globalLocation, "us", "eu"},
	"gemini-transcribe-live-1":          {"us", "eu"},
}

// vertexLiveLocation returns the location of a session. The administrator's region is kept
// unless Google is known not to serve the model there: then the multi-region that contains
// it is used, and a channel without a geography (global) gets the model's default. A region
// that no location of the model contains is kept as well, so that data never leaves it and
// Google's answer decides. Parameters: m is validated metadata. Returns: the location;
// us-central1 without a region and without a known location of the model.
func vertexLiveLocation(m *meta.Meta) string {
	region, served := strings.ToLower(strings.TrimSpace(m.Config.Region)), liveLocations[m.ActualModelName]
	switch {
	case region == "" && len(served) == 0:
		return "us-central1"
	case region == "":
		return served[0]
	case len(served) == 0 || slices.Contains(served, region) || m.BaseURL != "" || m.UpstreamEndpointURLOverride() != "":
		return region
	}
	wider := ""
	switch {
	case region == globalLocation:
		wider = served[0]
	case strings.HasPrefix(region, "us-"):
		wider = "us"
	case strings.HasPrefix(region, "europe-") && !slices.Contains(nonEUEuropeanRegions, region):
		wider = "eu"
	}
	if slices.Contains(served, wider) {
		return wider
	}
	return region
}

// validLiveResourceSegment validates syntax, not upstream permission or regional
// availability. Parameters: value is one resource segment. Returns: whether it
// is nonempty and cannot escape its path position.
func validLiveResourceSegment(value string) bool {
	if len(value) == 0 || len(value) > 128 || value == "." || value == ".." {
		return false
	}
	for _, c := range value {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("-_.:", c)) {
			return false
		}
	}
	return true
}

// LiveHandler authenticates using the selected Vertex channel's existing OAuth
// credential path, then delegates native frames and receipts to the shared pump.
// Parameters: c is authenticated and m is mapped metadata. Returns: a safe
// pre-upgrade error or the sealed ledger. Caller bearer tokens are never forwarded.
func LiveHandler(c *gin.Context, m *meta.Meta) (*model.ErrorWithStatusCode, *model.Usage) {
	endpoint, err := LiveRequestURL(m)
	if err != nil {
		return openai.ErrorWrapper(err, "vertex_live_configuration", http.StatusBadRequest), nil
	}
	if strings.TrimSpace(m.Config.VertexAIADC) == "" {
		return openai.ErrorWrapper(errors.Wrap(gemini.ErrLiveProtocol, "missing Vertex channel credentials"), "vertex_live_configuration", http.StatusBadRequest), nil
	}
	if !websocket.IsWebSocketUpgrade(c.Request) {
		return openai.ErrorWrapper(errors.Wrap(gemini.ErrLiveProtocol, "WebSocket upgrade required"), "gemini_live_upgrade", http.StatusBadRequest), nil
	}
	token, err := getToken(c.Request.Context(), m.ChannelId, m.Config.VertexAIADC)
	if err != nil || strings.TrimSpace(token) == "" {
		// Credential-client errors may contain credential or endpoint details.
		return openai.ErrorWrapper(errors.Wrap(gemini.ErrLiveProtocol, "Vertex OAuth credential exchange failed"), "vertex_live_authentication", http.StatusBadGateway), nil
	}
	resource := "projects/" + m.Config.VertexAIProjectID + "/locations/" + vertexLiveLocation(m) + "/publishers/google/models/" + m.ActualModelName
	return gemini.LiveHandlerWithTransport(c, m, gemini.LiveTransport{
		Endpoint: endpoint, Headers: http.Header{"Authorization": []string{"Bearer " + token}},
		ModelResource: resource,
	})
}
