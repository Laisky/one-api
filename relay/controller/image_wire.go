package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	relayadaptor "github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/replicate"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// imageWireRequest is the body one image request sends the provider and
// whether that body carries the normalized request. Billing reads what the
// provider is asked to render from it (renderedImageRequest) instead of
// re-inferring the wire request from the client's copy.
type imageWireRequest struct {
	// body is the exact provider request body.
	body io.Reader
	// reencoded reports that body carries the normalized request (defaults
	// applied, n clamped). When false the provider receives the client's own
	// values: the body is forwarded verbatim, or an edit is rewritten from
	// the client's body with only its model (and Azure-only fields) changed.
	reencoded bool
}

// imageClientValues are the size, quality, and image count exactly as the
// client sent them, before catalog or channel defaults and clamping.
type imageClientValues struct {
	Size    string
	Quality string
	N       int
}

// imageRendered describes what the provider renders for one image request:
// the basis of every image reservation and of the charge when no usable
// receipt arrives.
type imageRendered struct {
	Size          string
	Quality       string
	Count         int
	PartialImages int
}

// buildImageWireRequest builds the provider request body for an image
// request. An edit that must name another model, or reach Azure, is rewritten
// from the client's own body, since the typed request cannot carry reference
// images, the mask, or edit-only controls; a mapped JSON request (and every
// Azure request) is re-encoded so the provider renders the model billing
// priced; channel types with their own image schema are converted; anything
// else is forwarded verbatim. Parameters: c is the request context, meta the
// relay metadata, provider the initialized adaptor, req the normalized and
// validated request (model already mapped), rawBody the client's body,
// isModelMapped whether the channel maps the model, and together the
// prepared Together AI request (nil for other channels). Returns: the wire
// request, or a client-facing error.
func buildImageWireRequest(c *gin.Context, meta *metalib.Meta, provider relayadaptor.Adaptor, req *relaymodel.ImageRequest,
	rawBody []byte, isModelMapped bool, together *togetherImageRequest) (imageWireRequest, *relaymodel.ErrorWithStatusCode) {
	wire := imageWireRequest{reencoded: true}
	editRewritten := false
	if meta.Mode == relaymode.ImagesEdits && (isModelMapped || meta.ChannelType == channeltype.Azure) {
		var omit []string
		if meta.ChannelType == channeltype.Azure {
			omit = azureImageEditOmittedFields
		}
		rewritten, ok, rewriteErr := rewriteImageEditBody(c, rawBody, req.Model, omit)
		if rewriteErr != nil {
			return wire, openai.ErrorWrapper(rewriteErr, "invalid_image_request", http.StatusBadRequest)
		}
		if ok {
			wire.body, wire.reencoded, editRewritten = bytes.NewReader(rewritten), false, true
		}
	}
	// Re-encode a mapped request whenever the typed request was decoded from the
	// body as JSON, so the provider renders the model that billing priced.
	if editRewritten {
		lg := gmw.GetLogger(c)
		lg.Debug("rewrote image edit body for the provider model",
			zap.String("model", req.Model), zap.Bool("azure", meta.ChannelType == channeltype.Azure))
	} else if common.IsJSONRequestBody(c, rawBody) &&
		isModelMapped || meta.ChannelType == channeltype.Azure { // make Azure channel request body
		requestToMarshal := any(req)
		if meta.Mode != relaymode.ImagesEdits &&
			(meta.ChannelType == channeltype.OpenAI || meta.ChannelType == channeltype.Azure) {
			requestToMarshal = buildOpenAIImageRequestForChannel(req, meta.ChannelType)
		} else if meta.ChannelType == channeltype.Azure {
			// Azure documents neither control for image edits either; keep
			// omitting them as before they were decoded.
			scoped := *req
			scoped.SafetyIdentifier, scoped.Complexity = "", ""
			requestToMarshal = &scoped
		}
		jsonStr, err := json.Marshal(requestToMarshal)
		if err != nil {
			return wire, openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
		}
		wire.body = bytes.NewBuffer(jsonStr)
	} else {
		wire.body, wire.reencoded = c.Request.Body, false
	}

	// these adaptors need to convert the request
	var converted any
	convert := true
	switch meta.ChannelType {
	case channeltype.Zhipu,
		channeltype.Zai,
		channeltype.Ali,
		channeltype.VertextAI,
		channeltype.Baidu,
		channeltype.XAI:
		finalRequest, err := convertImageRequestForUpstream(c, req, provider.ConvertImageRequest)
		if err != nil {
			// Check if this is a validation error and preserve the correct HTTP status code for AWS Bedrock
			if strings.Contains(err.Error(), "does not support image generation") {
				return wire, openai.ErrorWrapper(err, "invalid_request_error", http.StatusBadRequest)
			}
			return wire, openai.ErrorWrapper(err, "convert_image_request_failed", http.StatusInternalServerError)
		}
		converted = finalRequest
	case channeltype.SiliconFlow:
		siliconFlow, err := openai.ConvertSiliconFlowImage(c, req)
		if err != nil {
			return wire, openai.ErrorWrapper(err, "invalid_image_request", http.StatusBadRequest)
		}
		converted = siliconFlow
	case channeltype.Replicate:
		finalRequest, err := convertImageRequestForUpstream(c, req, replicate.ConvertImageRequest)
		if err != nil {
			if shouldTreatConvertRequestErrorAsBadRequest(err) {
				return wire, openai.ErrorWrapper(err, "invalid_image_request", http.StatusBadRequest)
			}
			return wire, openai.ErrorWrapper(err, "convert_image_request_failed", http.StatusInternalServerError)
		}
		converted = finalRequest
	case channeltype.TogetherAI:
		encoded, err := together.body(req.Model)
		if err != nil {
			return wire, openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
		}
		return imageWireRequest{body: bytes.NewReader(encoded), reencoded: true}, nil
	case channeltype.OpenAI:
		if meta.Mode == relaymode.ImagesEdits {
			return wire, nil
		}
		converted = buildOpenAIImageRequestForChannel(req, meta.ChannelType)
	default:
		convert = false
	}
	if !convert {
		return wire, nil
	}
	encoded, err := json.Marshal(converted)
	if err != nil {
		return wire, openai.ErrorWrapper(err, "marshal_image_request_failed", http.StatusInternalServerError)
	}
	return imageWireRequest{body: bytes.NewReader(encoded), reencoded: true}, nil
}

// renderedImageRequest resolves what the provider renders for a wire
// request. A re-encoded body carries the normalized request, so its size,
// quality, and clamped count are what the provider receives. A body that
// carries the client's values instead renders the client's own positive n,
// which a channel max_images clamp only applied to the gateway's copy:
// strict GPT Image models render exactly that n, and every other model is
// held for the larger of it and the normalized count, since a min_images
// raise may reflect a provider minimum. For such a body an omitted size or
// quality is the provider's own default, auto. Both bodies carry the client's
// streamed partial_images, which add output tokens. Parameters: req is the
// normalized request, client the pre-default client values, normalizedCount
// the normalized billed count, reencoded whether the body was re-encoded, and
// strict whether the model uses strict GPT Image billing. Returns: the
// rendered request.
func renderedImageRequest(req *relaymodel.ImageRequest, client imageClientValues, normalizedCount int, reencoded, strict bool) imageRendered {
	rendered := imageRendered{
		Size:          normalizeImageSizeKey(req.Size),
		Quality:       normalizeImageQualityKey(req.Quality),
		Count:         normalizedCount,
		PartialImages: requestedPartialImages(req),
	}
	if reencoded {
		return rendered
	}
	if normalizeImageSizeKey(client.Size) == "" {
		rendered.Size = "auto"
	}
	if normalizeImageQualityKey(client.Quality) == "" {
		rendered.Quality = "auto"
	}
	// A non-positive n keeps the normalized count; the provider rejects it or
	// renders its own default of at least one image.
	if client.N > 0 {
		rendered.Count = client.N
		if !strict {
			rendered.Count = max(normalizedCount, client.N)
		}
	}
	return rendered
}
