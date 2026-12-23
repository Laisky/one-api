package imagen

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/vertexai/internal/googleerror"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
	"github.com/Laisky/one-api/relay/relaymode"
)

// maxSuccessBodyBytes bounds a successful predict response, which inlines up to
// sampleCount base64-encoded images.
const maxSuccessBodyBytes = 64 << 20

// imagenDefaultImageConfig returns baseline image pricing metadata for Imagen models.
func imagenDefaultImageConfig(pricePerImage float64) *adaptor.ImagePricingConfig {
	return &adaptor.ImagePricingConfig{
		PricePerImageUsd: pricePerImage,
		DefaultSize:      "1024x1024",
		DefaultQuality:   "standard",
		MinImages:        1,
		SizeMultipliers: map[string]float64{
			"1024x1024": 1,
		},
	}
}

// imagenModelConfig builds an Imagen ModelConfig with consistent metadata.
func imagenModelConfig(pricePerImage float64, description string) adaptor.ModelConfig {
	return adaptor.ModelConfig{
		Ratio:            0,
		CompletionRatio:  1.0,
		Image:            imagenDefaultImageConfig(pricePerImage),
		InputModalities:  []string{"text"},
		OutputModalities: []string{"image"},
		Description:      description,
	}
}

// ModelRatios contains all supported models and their pricing ratios
// Model list is derived from the keys of this map, eliminating redundancy
// Based on VertexAI Imagen pricing: https://cloud.google.com/vertex-ai/generative-ai/pricing
var ModelRatios = map[string]adaptor.ModelConfig{
	// -------------------------------------
	// Imagen Pricing (source: official Vertex AI pricing doc, 2025-08)

	// Imagen 4.0 GA (2025-08-14)
	"imagen-4.0-generate-001":       imagenModelConfig(0.04, "Google Imagen 4 image generation on Vertex AI."),
	"imagen-4.0-ultra-generate-001": imagenModelConfig(0.06, "Google Imagen 4 Ultra image generation on Vertex AI."),
	"imagen-4.0-fast-generate-001":  imagenModelConfig(0.02, "Google Imagen 4 Fast image generation on Vertex AI."),

	// Imagen 4.0 Public Preview (retained for backward compatibility)
	"imagen-4.0-generate-preview-06-06":       imagenModelConfig(0.04, "Google Imagen 4 preview (June 2025) on Vertex AI."),
	"imagen-4.0-ultra-generate-preview-06-06": imagenModelConfig(0.06, "Google Imagen 4 Ultra preview (June 2025) on Vertex AI."),
	"imagen-4.0-fast-generate-preview-06-06":  imagenModelConfig(0.02, "Google Imagen 4 Fast preview (June 2025) on Vertex AI."),
	"imagen-4.0-generate-preview-05-20":       imagenModelConfig(0.04, "Google Imagen 4 preview (May 2025) on Vertex AI."),
	"imagen-4.0-ultra-generate-preview-05-20": imagenModelConfig(0.06, "Google Imagen 4 Ultra preview (May 2025) on Vertex AI."),
	"imagen-4.0-fast-generate-preview-05-20":  imagenModelConfig(0.02, "Google Imagen 4 Fast preview (May 2025) on Vertex AI."),

	// Imagen 3.0 (GA)
	"imagen-3.0-generate-001":      imagenModelConfig(0.04, "Google Imagen 3 image generation on Vertex AI."),
	"imagen-3.0-generate-002":      imagenModelConfig(0.04, "Google Imagen 3 (revision 002) image generation on Vertex AI."),
	"imagen-3.0-fast-generate-001": imagenModelConfig(0.02, "Google Imagen 3 Fast image generation on Vertex AI."),
	"imagen-3.0-capability-001":    imagenModelConfig(0.04, "Google Imagen 3 edit and customize on Vertex AI."),

	// Imagen 2.x & 1.x (legacy imagegeneration@ versions)
	"imagegeneration@006": imagenModelConfig(0.02, "Google Imagen 2 (legacy) image generation and editing on Vertex AI."),
	"imagegeneration@005": imagenModelConfig(0.02, "Google Imagen 2 (legacy early GA) on Vertex AI."),
	"imagegeneration@002": imagenModelConfig(0.02, "Google Imagen 1 (legacy) image generation and editing on Vertex AI."),
}

// ModelList derived from ModelRatios for backward compatibility.
var ModelList = adaptor.GetModelListFromPricing(ModelRatios)

// Adaptor is the Vertex AI Imagen sub-adaptor.
type Adaptor struct {
}

// Init prepares the adaptor for one request; Imagen keeps no per-request state.
func (a *Adaptor) Init(meta *meta.Meta) {
	// No initialization needed
}

// ConvertRequest is unsupported for Imagen and always returns an error.
func (a *Adaptor) ConvertRequest(c *gin.Context, relayMode int, request *model.GeneralOpenAIRequest) (any, error) {
	return nil, errors.New("not implemented")
}

// ConvertImageRequest converts an OpenAI image generation or multipart edit
// request into an Imagen predict request. It accepts the gin context and the
// image request, and returns the converted request or an error for an
// unsupported response format, content type or mode.
func (a *Adaptor) ConvertImageRequest(c *gin.Context, request *model.ImageRequest) (any, error) {
	meta := meta.GetByContext(c)

	if request.ResponseFormat == nil || *request.ResponseFormat != "b64_json" {
		return nil, errors.New("only support b64_json response format")
	}
	if request.N <= 0 {
		request.N = 1 // Default to 1 if not specified
	}

	switch meta.Mode {
	case relaymode.ImagesGenerations:
		return convertImageCreateRequest(request)
	case relaymode.ImagesEdits:
		switch c.ContentType() {
		// case "application/json":
		// 	return ConvertJsonImageEditRequest(c)
		case "multipart/form-data":
			return ConvertMultipartImageEditRequest(c)
		default:
			return nil, errors.New("unsupported content type for image edit")
		}
	default:
		return nil, errors.New("not implemented")
	}
}

// DoResponse reads the Imagen predict response with a bounded read and
// dispatches it by relay mode. It accepts the gin context, the provider
// response and the relay meta, and returns the usage and the relay error, if any.
func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, meta *meta.Meta) (usage *model.Usage, wrapErr *model.ErrorWithStatusCode) {
	respBody, readErr := readImagenResponse(c, resp)
	if readErr != nil {
		return nil, readErr
	}
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	switch meta.Mode {
	case relaymode.ImagesEdits:
		return HandleImageEdit(c, resp)
	case relaymode.ImagesGenerations:
		return nil, handleImageGeneration(c, resp, respBody)
	default:
		return nil, openai.ErrorWrapper(errors.New("unsupported mode"), "unsupported_mode", http.StatusBadRequest)
	}
}

// readImagenResponse reads and closes an Imagen response body, bounding error
// bodies to googleerror.MaxBodyBytes and successful bodies to maxSuccessBodyBytes.
// It accepts the gin context and the provider response, and returns the body
// (empty for an oversized error body, which then yields a generic message) or
// a local relay error when the body cannot be read or is oversized.
func readImagenResponse(c *gin.Context, resp *http.Response) ([]byte, *model.ErrorWithStatusCode) {
	limit := int64(maxSuccessBodyBytes)
	if resp.StatusCode != http.StatusOK {
		limit = googleerror.MaxBodyBytes
	}
	respBody, tooLarge, err := googleerror.ReadBody(resp.Body, limit)
	if resp.Body != nil {
		if closeErr := resp.Body.Close(); closeErr != nil {
			gmw.GetLogger(c).Debug("close imagen response body failed", zap.Error(closeErr))
		}
	}
	if err != nil {
		return nil, openai.ErrorWrapper(err, "read_response_body_failed", http.StatusInternalServerError)
	}
	if !tooLarge {
		return respBody, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil
	}
	return nil, openai.ErrorWrapper(errors.Errorf("imagen response exceeds %d bytes", maxSuccessBodyBytes), "response_body_too_large", http.StatusBadGateway)
}

// imagenStatusError reports a provider rejection with the provider status and
// a sanitized message, never the raw body. It accepts the provider status and
// body, and returns the provider-attributed relay error.
func imagenStatusError(statusCode int, respBody []byte) *model.ErrorWithStatusCode {
	return openai.UpstreamErrorWrapper(errors.New(googleerror.Message(respBody, statusCode)), "imagen_api_error", statusCode)
}

// handleImageGeneration converts a generation response to the OpenAI image
// format and writes it. It accepts the gin context, the provider response and
// its body, and returns the relay error, if any.
func handleImageGeneration(c *gin.Context, resp *http.Response, respBody []byte) *model.ErrorWithStatusCode {
	var imageResponse CreateImageResponse

	if resp.StatusCode != http.StatusOK {
		return imagenStatusError(resp.StatusCode, respBody)
	}

	err := json.Unmarshal(respBody, &imageResponse)
	if err != nil {
		return openai.ErrorWrapper(err, "unmarshal_response_body_failed", http.StatusInternalServerError)
	}

	// Convert to OpenAI format
	openaiResp := openai.ImageResponse{
		Created: time.Now().Unix(),
		Data:    make([]openai.ImageData, 0, len(imageResponse.Predictions)),
	}

	for _, prediction := range imageResponse.Predictions {
		openaiResp.Data = append(openaiResp.Data, openai.ImageData{
			B64Json: prediction.BytesBase64Encoded,
		})
	}

	respBytes, err := json.Marshal(openaiResp)
	if err != nil {
		return openai.ErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(http.StatusOK)
	_, err = c.Writer.Write(respBytes)
	if err != nil {
		return openai.ErrorWrapper(err, "write_response_failed", http.StatusInternalServerError)
	}

	return nil
}

// GetModelList returns the Imagen models this sub-adaptor serves.
func (a *Adaptor) GetModelList() []string {
	return ModelList
}

// GetChannelName returns the sub-adaptor's channel name.
func (a *Adaptor) GetChannelName() string {
	return "vertex_ai_imagen"
}

// convertImageCreateRequest builds an Imagen generation request from the
// prompt and image count. It accepts the image request and returns the
// converted request.
func convertImageCreateRequest(request *model.ImageRequest) (any, error) {
	return CreateImageRequest{
		Instances: []createImageInstance{
			{
				Prompt: request.Prompt,
			},
		},
		Parameters: createImageParameters{
			SampleCount: request.N,
		},
	}, nil
}
