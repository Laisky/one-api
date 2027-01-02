package gemini

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/apitype"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// NativeCountTransport keeps counting on the same provider endpoint and channel
// credentials as generation, including Vertex's regional/global routing.
type NativeCountTransport interface {
	GetRequestURL(*meta.Meta) (string, error)
	SetupRequestHeader(*gin.Context, *http.Request, *meta.Meta) error
}

// nativePromptCountKey identifies a preflight by its channel, its endpoint and
// the exact countTokens payload.
type nativePromptCountKey struct {
	channel  int
	endpoint string
	digest   [sha256.Size]byte
}

// nativePromptCount is the last successful preflight of a client request.
type nativePromptCount struct {
	key   nativePromptCountKey
	usage *relaymodel.Usage
}

// anyPromptPart reports whether match holds for a part of the prepared prompt.
// Parameters: request is the prepared prompt, whose system instruction counts
// too, and match inspects one part. Returns true for the first match.
func anyPromptPart(request *ChatRequest, match func(Part) bool) bool {
	for _, content := range request.Contents {
		if slices.ContainsFunc(content.Parts, match) {
			return true
		}
	}
	return request.SystemInstruction != nil && slices.ContainsFunc(request.SystemInstruction.Parts, match)
}

// HasExtendedMedia reports inputs that cannot use the legacy text/image estimate.
func HasExtendedMedia(request *ChatRequest) bool {
	return request != nil && anyPromptPart(request, func(part Part) bool {
		return part.FileData != nil || (part.InlineData != nil && !strings.HasPrefix(part.InlineData.MimeType, "image/"))
	})
}

// CountNativeChatTokens counts the prepared provider-visible prompt before
// quota reservation. It never falls back to a text-only count for media, and
// never exposes provider error bodies or media URLs to clients or logs.
// Sources: ai.google.dev/api/tokens and the Vertex CountTokens API (2026-11-02).
func CountNativeChatTokens(c *gin.Context, routing *meta.Meta, prepared *ChatRequest, transport NativeCountTransport) (*relaymodel.Usage, error) {
	if routing == nil || prepared == nil || transport == nil {
		return nil, errors.New("native media counting requires a prepared request and channel")
	}
	countMeta := *routing
	countMeta.Mode, countMeta.IsStream = relaymode.ChatCompletions, false
	endpoint, err := nativeCountEndpoint(&countMeta, transport)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	body, err := nativeCountBody(routing, prepared)
	if err != nil {
		return nil, errors.New("cannot encode native media count request")
	}
	// Admission and the opening MCP dispatch can prepare the same prompt.
	// Changes to history, system instructions or a retried tool schema must
	// trigger a fresh count even when the canonical Chat pointer is unchanged.
	const countKey = "oneapi.native_google_last_prompt_count"
	key := nativePromptCountKey{channel: routing.ChannelId, endpoint: endpoint, digest: sha256.Sum256(body)}
	last, _ := c.Get(countKey)
	if previous, ok := last.(nativePromptCount); ok && previous.key == key {
		return previous.usage, nil
	}
	count, err := postNativeCount(c, &countMeta, endpoint, body, transport)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	usage, err := nativeCountUsage(routing.ActualModelName, prepared, count)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	c.Set(countKey, nativePromptCount{key: key, usage: usage})
	return usage, nil
}

// nativeCountEndpoint derives the countTokens URL of a channel.
// Parameters: countMeta describes a buffered chat generation, and transport
// builds its URL. Returns the URL without its query, or an error that does not
// repeat it.
func nativeCountEndpoint(countMeta *meta.Meta, transport NativeCountTransport) (string, error) {
	generation, err := transport.GetRequestURL(countMeta)
	if err != nil {
		return "", errors.New("cannot construct native media count endpoint")
	}
	u, err := url.Parse(generation)
	if err != nil || !strings.HasSuffix(u.Path, ":generateContent") {
		return "", errors.New("native media count endpoint is unsupported")
	}
	u.Path = strings.TrimSuffix(u.Path, ":generateContent") + ":countTokens"
	u.RawPath, u.RawQuery = "", ""
	return u.String(), nil
}

// nativeCountBody encodes exactly the token-bearing fields of the prompt.
// Parameters: routing selects the Developer API envelope or Vertex's flat body,
// and prepared is the provider-visible request. Returns the JSON body.
func nativeCountBody(routing *meta.Meta, prepared *ChatRequest) ([]byte, error) {
	prompt := struct {
		Model             string        `json:"model,omitempty"`
		Contents          []ChatContent `json:"contents"`
		SystemInstruction *ChatContent  `json:"systemInstruction,omitempty"`
		Tools             []ChatTools   `json:"tools,omitempty"`
	}{Contents: prepared.Contents, SystemInstruction: prepared.SystemInstruction, Tools: prepared.Tools}
	var payload any = prompt
	if routing.APIType == apitype.Gemini {
		prompt.Model = "models/" + routing.ActualModelName
		payload = struct {
			Request any `json:"generateContentRequest"`
		}{prompt}
	}
	body, err := json.Marshal(payload)
	return body, errors.WithStack(err)
}

// postNativeCount sends one countTokens request with the channel's credentials.
// Parameters: c is the client request, countMeta and transport authenticate the
// call, and endpoint and body are what is sent. Returns the reported count, or
// an error that names no provider detail.
func postNativeCount(c *gin.Context, countMeta *meta.Meta, endpoint string, body []byte, transport NativeCountTransport) (*CountTokensResponse, error) {
	ctx, cancel := context.WithTimeout(gmw.Ctx(c), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("cannot create native media count request")
	}
	if err = transport.SetupRequestHeader(c, req, countMeta); err != nil {
		return nil, errors.New("cannot authenticate native media count request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	response, err := cmp.Or(client.HTTPClient, http.DefaultClient).Do(req)
	if err != nil {
		return nil, errors.New("native media token counting failed")
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, errors.New("native media token counting failed")
	}
	var count CountTokensResponse
	if err := json.Unmarshal(data, &count); err != nil || count.Error != nil || count.TotalTokens <= 0 {
		return nil, errors.New("native media token count is missing or invalid")
	}
	return &count, nil
}

// nativeCountUsage turns a reported count into the usage to reserve. It assumes
// no implicit-cache hits: the full prompt is counted.
// Parameters: modelName is the upstream model, prepared is the counted prompt,
// and count is the provider's answer. Returns an error for a prompt beyond the
// context limit and for a count that cannot be priced.
func nativeCountUsage(modelName string, prepared *ChatRequest, count *CountTokensResponse) (*relaymodel.Usage, error) {
	limit := geminiOpenaiCompatible.ModelRatios[strings.ToLower(modelName)].ContextLength
	if geminiOpenaiCompatible.IsGeminiNanoBanana3Model(modelName) {
		limit = 131072
	}
	if limit > 0 && int64(count.TotalTokens) > int64(limit) {
		return nil, errors.New("validation failed: media input exceeds the model context limit")
	}
	if _, valid := nativeModalityCount(count.PromptTokensDetails, "AUDIO", count.TotalTokens); !valid {
		return nil, errors.New("native media token detail is invalid")
	}
	usage := buildPromptUsageFromCountTokens(count)
	applyNativeGoogleAudioReceipt(usage, count.PromptTokensDetails, nil)
	// Audio can have a separate price: absence of a modality receipt must never
	// make audio input look like cheaper text. Uniform video/PDF totals suffice.
	if usage.PromptTokensDetails == nil || usage.PromptTokensDetails.AudioTokens <= 0 {
		if anyPromptPart(prepared, isAudioPart) {
			return nil, errors.New("native audio token count lacks modality details")
		}
	}
	return usage, nil
}

// isAudioPart reports whether part carries or references audio.
func isAudioPart(part Part) bool {
	switch {
	case part.FileData != nil:
		return strings.HasPrefix(part.FileData.MimeType, "audio/")
	case part.InlineData != nil:
		return strings.HasPrefix(part.InlineData.MimeType, "audio/")
	}
	return false
}
