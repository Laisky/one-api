package doubao

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// Volcengine Ark multimodal embeddings (verified 2026-11-24):
//   - https://docs.volcengine.com/docs/82379/1523520 (API reference)
//   - https://docs.volcengine.com/docs/82379/1409291 (guide and limits)
//   - https://docs.byteplus.com/en/docs/ModelArk/1523520 (BytePlus mirror)
//
// doubao-embedding-vision models are served only by
// POST /api/v3/embeddings/multimodal. Its input is ONE item made of typed
// content parts ({type:text|image_url|video_url}) and the answer is ONE fused
// embedding whose data field is an object, not a list. The gateway therefore
// maps one OpenAI /v1/embeddings request to one fused vector, returned as the
// single OpenAI data entry with index 0, and settles the single receipt once.

// multimodalEmbeddingContractKey stores the part counts of the converted
// request so the response handler can attribute the receipt's image tokens.
const multimodalEmbeddingContractKey = "doubao_multimodal_embedding_contract"

// maxMultimodalEmbeddingResponseBytes bounds the buffered upstream answer.
// A dense 2048-dimension vector is about 40 KiB; base64 is smaller.
const maxMultimodalEmbeddingResponseBytes = 32 << 20

// multimodalEmbeddingModelPrefixes lists the Ark model families that exist
// only on the multimodal endpoint; BytePlus ModelArk names the family skylark.
var multimodalEmbeddingModelPrefixes = []string{"doubao-embedding-vision", "skylark-embedding-vision"}

// MultimodalEmbeddingRequest is the documented /api/v3/embeddings/multimodal
// body. Dimensions (1024 or 2048) and Instructions require newer snapshots;
// Ark validates them, so the gateway forwards them unchanged.
type MultimodalEmbeddingRequest struct {
	Model          string                    `json:"model"`
	Input          []MultimodalEmbeddingPart `json:"input"`
	EncodingFormat string                    `json:"encoding_format,omitempty"`
	Dimensions     int                       `json:"dimensions,omitempty"`
	Instructions   string                    `json:"instructions,omitempty"`
}

// MultimodalEmbeddingPart is one typed content part of the fused input.
type MultimodalEmbeddingPart struct {
	Type     string                       `json:"type"`
	Text     *string                      `json:"text,omitempty"`
	ImageURL *MultimodalEmbeddingImageURL `json:"image_url,omitempty"`
	VideoURL *MultimodalEmbeddingVideoURL `json:"video_url,omitempty"`
}

// MultimodalEmbeddingImageURL is an image part: a URL or a data:image URI.
type MultimodalEmbeddingImageURL struct {
	URL string `json:"url"`
}

// MultimodalEmbeddingVideoURL is a video part with its documented
// frame-sampling controls (251215 and later).
type MultimodalEmbeddingVideoURL struct {
	URL            string   `json:"url"`
	FPS            *float64 `json:"fps,omitempty"`
	MaxFrameTokens *int     `json:"max_frame_tokens,omitempty"`
	MaxVideoTokens *int     `json:"max_video_tokens,omitempty"`
	MinFrameTokens *int     `json:"min_frame_tokens,omitempty"`
	MinFrames      *int     `json:"min_frames,omitempty"`
}

// multimodalEmbeddingContract records how many image and video parts the
// converted request sent, which decides how image_tokens are attributed.
type multimodalEmbeddingContract struct {
	Images, Videos int
}

// IsMultimodalEmbeddingModel reports whether modelName is an Ark embedding
// model served only by the multimodal endpoint. Parameters: modelName is the
// upstream model name. It returns true for the doubao/skylark vision families.
// Endpoint IDs (ep-...) carry no model name and keep the text endpoint.
func IsMultimodalEmbeddingModel(modelName string) bool {
	normalized := strings.ToLower(strings.TrimSpace(modelName))
	for _, prefix := range multimodalEmbeddingModelPrefixes {
		if strings.HasPrefix(normalized, prefix) {
			return true
		}
	}
	return false
}

// ConvertMultimodalEmbeddingRequest converts an OpenAI embeddings request to
// the Ark multimodal body. The whole input becomes one fused item: a string is
// one text part, and a list may mix strings with typed text, image_url and
// video_url parts. A list of two or more plain strings is an OpenAI batch of
// independent inputs that one fused vector cannot answer, so it is refused,
// as are token IDs and unknown parts. Parameters: c is the request context
// (nil allowed; it supplies instructions and stores the part counts) and
// request the mapped request. It returns the body or a validation error.
func ConvertMultimodalEmbeddingRequest(c *gin.Context, request *model.GeneralOpenAIRequest) (*MultimodalEmbeddingRequest, error) {
	if request == nil {
		return nil, errors.New("doubao multimodal embedding input validation failed: request is nil")
	}
	if request.Stream {
		return nil, errors.New("doubao multimodal embedding input validation failed: embeddings do not stream")
	}
	parts, err := multimodalEmbeddingParts(request.Input)
	if err != nil {
		return nil, errors.Wrap(err, "doubao multimodal embedding input validation failed")
	}
	out := &MultimodalEmbeddingRequest{Model: request.Model, Input: parts,
		EncodingFormat: request.EncodingFormat, Dimensions: request.Dimensions}
	if c != nil {
		instructions, err := multimodalEmbeddingInstructions(c, request)
		if err != nil {
			return nil, errors.Wrap(err, "doubao multimodal embedding input validation failed")
		}
		out.Instructions = instructions
		contract := multimodalEmbeddingContract{}
		for _, part := range parts {
			switch part.Type {
			case "image_url":
				contract.Images++
			case "video_url":
				contract.Videos++
			}
		}
		c.Set(multimodalEmbeddingContractKey, contract)
	}
	return out, nil
}

// multimodalEmbeddingParts converts the decoded OpenAI input to typed parts.
// Parameters: input is the request input. It returns the parts or an error
// for empty input, plain-string batches, token IDs or unsupported parts.
func multimodalEmbeddingParts(input any) ([]MultimodalEmbeddingPart, error) {
	switch value := input.(type) {
	case string:
		return multimodalEmbeddingPartsFromList([]any{value})
	case []string:
		items := make([]any, len(value))
		for i, text := range value {
			items[i] = text
		}
		return multimodalEmbeddingPartsFromList(items)
	case []any:
		return multimodalEmbeddingPartsFromList(value)
	case map[string]any:
		return multimodalEmbeddingPartsFromList([]any{value})
	default:
		return nil, errors.New("input must be a string, a content part or a list of content parts")
	}
}

// multimodalEmbeddingPartsFromList converts each list element to one part.
// Parameters: items is the input list. It returns the parts or an error.
func multimodalEmbeddingPartsFromList(items []any) ([]MultimodalEmbeddingPart, error) {
	if len(items) == 0 {
		return nil, errors.New("input must not be empty")
	}
	plain := 0
	parts := make([]MultimodalEmbeddingPart, 0, len(items))
	for _, item := range items {
		var (
			part MultimodalEmbeddingPart
			err  error
		)
		switch value := item.(type) {
		case string:
			plain++
			part, err = multimodalTextPart(value)
		case map[string]any:
			part, err = multimodalTypedPart(value)
		default:
			err = errors.New("token IDs and nested lists are not supported; send strings or typed content parts")
		}
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	if plain == len(items) && plain > 1 {
		return nil, errors.New("this model returns one fused embedding per request; send one string, or typed content parts to embed together")
	}
	return parts, nil
}

// multimodalTextPart returns a text part. Parameters: text is the content.
// It returns the part or an error for blank text.
func multimodalTextPart(text string) (MultimodalEmbeddingPart, error) {
	if strings.TrimSpace(text) == "" {
		return MultimodalEmbeddingPart{}, errors.New("text parts must not be empty")
	}
	return MultimodalEmbeddingPart{Type: "text", Text: &text}, nil
}

// multimodalTypedPart converts one {type:...} object. image_url and video_url
// accept the documented object or a bare URL string. Parameters: item is the
// decoded object. It returns the part or an error for unsupported parts.
func multimodalTypedPart(item map[string]any) (MultimodalEmbeddingPart, error) {
	kind, _ := item["type"].(string)
	switch kind {
	case "text":
		text, ok := item["text"].(string)
		if !ok {
			return MultimodalEmbeddingPart{}, errors.New("text parts need a text string")
		}
		return multimodalTextPart(text)
	case "image_url":
		var image MultimodalEmbeddingImageURL
		if err := decodeMultimodalMedia(item["image_url"], &image.URL, &image); err != nil {
			return MultimodalEmbeddingPart{}, errors.Wrap(err, "image_url")
		}
		return MultimodalEmbeddingPart{Type: kind, ImageURL: &image}, nil
	case "video_url":
		var video MultimodalEmbeddingVideoURL
		if err := decodeMultimodalMedia(item["video_url"], &video.URL, &video); err != nil {
			return MultimodalEmbeddingPart{}, errors.Wrap(err, "video_url")
		}
		return MultimodalEmbeddingPart{Type: kind, VideoURL: &video}, nil
	default:
		return MultimodalEmbeddingPart{}, errors.New("supported content parts are text, image_url and video_url")
	}
}

// decodeMultimodalMedia decodes a media payload that is a bare URL string or
// an object with a url field. Parameters: value is the payload, url receives
// the URL and target the decoded object. It returns an error when no
// non-empty URL is present or the object does not match the documented shape.
func decodeMultimodalMedia(value any, url *string, target any) error {
	switch payload := value.(type) {
	case string:
		*url = payload
	case map[string]any:
		encoded, err := json.Marshal(payload)
		if err != nil {
			return errors.Wrap(err, "encode media part")
		}
		if err := json.Unmarshal(encoded, target); err != nil {
			return errors.Wrap(err, "decode media part")
		}
	default:
		return errors.New("needs a url")
	}
	if strings.TrimSpace(*url) == "" {
		return errors.New("needs a non-empty url")
	}
	return nil
}

// multimodalEmbeddingInstructions returns the optional instructions string
// from extra_body or the request root (the root wins). Parameters: c is the
// request context and request the mapped request. It returns the value or an
// error when the field is not a string.
func multimodalEmbeddingInstructions(c *gin.Context, request *model.GeneralOpenAIRequest) (string, error) {
	var raw json.RawMessage
	if value, ok := request.ExtraBody["instructions"]; ok {
		encoded, err := json.Marshal(value)
		if err != nil {
			return "", errors.Wrap(err, "encode instructions")
		}
		raw = encoded
	}
	if c.Request != nil {
		body, err := common.GetRequestBody(c)
		if err != nil {
			return "", errors.Wrap(err, "read request body")
		}
		if len(bytes.TrimSpace(body)) > 0 {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				return "", errors.Wrap(err, "decode request body")
			}
			if value, ok := fields["instructions"]; ok {
				raw = value
			}
		}
	}
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var instructions string
	if err := json.Unmarshal(raw, &instructions); err != nil {
		return "", errors.Wrap(err, "instructions must be a string")
	}
	return instructions, nil
}

// multimodalEmbeddingUsage is the documented Ark usage object. Video frames
// are reported inside image_tokens and video timeline tokens inside
// text_tokens; video_tokens is read in case Ark starts reporting it.
type multimodalEmbeddingUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails *struct {
		TextTokens  int `json:"text_tokens"`
		ImageTokens int `json:"image_tokens"`
		VideoTokens int `json:"video_tokens"`
	} `json:"prompt_tokens_details"`
}

// multimodalEmbeddingItem is one embedding of the answer's data field.
type multimodalEmbeddingItem struct {
	Index     *int            `json:"index"`
	Embedding json.RawMessage `json:"embedding"`
}

// MultimodalEmbeddingHandler converts an Ark multimodal embedding answer to
// the OpenAI embeddings shape. The fused vector (data object) becomes the
// single data entry with index 0; a data list, should Ark return one, keeps
// its order. The receipt's usage object is forwarded unchanged, while billing
// usage attributes image_tokens to video for video-only requests and leaves
// them unattributed for requests that mixed images and video. Parameters: c
// is the request context, resp the 2xx upstream answer and m the relay meta.
// It returns an error and the billing usage; a valid receipt survives a
// malformed vector list or a failed client write.
func MultimodalEmbeddingHandler(c *gin.Context, resp *http.Response, m *meta.Meta) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMultimodalEmbeddingResponseBytes+1))
	if err != nil {
		return openai_compatible.ErrorWrapper(errors.Wrap(err, "read doubao multimodal embedding response"), "read_embedding_response_failed", http.StatusBadGateway), nil
	}
	if len(body) > maxMultimodalEmbeddingResponseBytes {
		return openai_compatible.ErrorWrapper(errors.New("doubao multimodal embedding response too large"), "invalid_embedding_response", http.StatusBadGateway), nil
	}
	var payload struct {
		Data  json.RawMessage `json:"data"`
		Usage json.RawMessage `json:"usage"`
		Error *model.Error    `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return openai_compatible.ErrorWrapper(errors.Wrap(err, "decode doubao multimodal embedding response"), "invalid_embedding_response", http.StatusBadGateway), nil
	}
	if payload.Error != nil && (payload.Error.Message != "" || payload.Error.Code != nil) {
		status := resp.StatusCode
		if status < http.StatusBadRequest {
			status = http.StatusBadGateway
		}
		message := payload.Error.Message
		if message == "" {
			message = "doubao multimodal embedding failed upstream"
		}
		return openai_compatible.UpstreamErrorWrapper(errors.New(message), "upstream_embedding_error", status), nil
	}
	contract := multimodalEmbeddingContract{}
	if raw, ok := c.Get(multimodalEmbeddingContractKey); ok {
		contract, _ = raw.(multimodalEmbeddingContract)
	}
	usage := multimodalEmbeddingBillingUsage(payload.Usage, contract, m)
	lg.Debug("received doubao multimodal embedding receipt",
		zap.Int("prompt_tokens", usage.PromptTokens),
		zap.Bool("billing_estimated", usage.BillingEstimateReason != ""),
		zap.Int("image_parts", contract.Images),
		zap.Int("video_parts", contract.Videos))

	items, err := multimodalEmbeddingItems(payload.Data)
	if err != nil {
		return openai_compatible.ErrorWrapper(errors.Wrap(err, "doubao multimodal embedding response"), "invalid_embedding_response", http.StatusBadGateway), usage
	}
	data := make([]map[string]any, len(items))
	for i, item := range items {
		index := i
		if item.Index != nil && len(items) > 1 {
			index = *item.Index
		}
		data[i] = map[string]any{"object": "embedding", "index": index, "embedding": item.Embedding}
	}
	var publicUsage any = map[string]int{"prompt_tokens": usage.PromptTokens, "total_tokens": usage.TotalTokens}
	if usage.BillingEstimateReason == "" {
		publicUsage = payload.Usage
	}
	visible := m.OriginModelName
	if visible == "" {
		visible = m.ActualModelName
	}
	encoded, err := json.Marshal(map[string]any{"object": "list", "data": data, "model": visible, "usage": publicUsage})
	if err != nil {
		return openai_compatible.ErrorWrapper(errors.Wrap(err, "encode doubao multimodal embedding response"), "encode_embedding_response_failed", http.StatusInternalServerError), usage
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(http.StatusOK)
	if _, err := c.Writer.Write(encoded); err != nil {
		return openai_compatible.ErrorWrapper(errors.Wrap(err, "write doubao multimodal embedding response"), "write_embedding_response_failed", http.StatusInternalServerError), usage
	}
	return nil, usage
}

// multimodalEmbeddingItems decodes the answer's data field, which Ark
// documents as one object and which a list is also accepted for. Parameters:
// raw is the data field. It returns the items or an error when no item
// carries a numeric list or base64 string vector.
func multimodalEmbeddingItems(raw json.RawMessage) ([]multimodalEmbeddingItem, error) {
	trimmed := bytes.TrimSpace(raw)
	var items []multimodalEmbeddingItem
	switch {
	case len(trimmed) > 0 && trimmed[0] == '{':
		var item multimodalEmbeddingItem
		if err := json.Unmarshal(trimmed, &item); err != nil {
			return nil, errors.Wrap(err, "decode data object")
		}
		items = []multimodalEmbeddingItem{item}
	case len(trimmed) > 0 && trimmed[0] == '[':
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, errors.Wrap(err, "decode data list")
		}
	default:
		return nil, errors.New("data carries no embedding")
	}
	if len(items) == 0 {
		return nil, errors.New("data carries no embedding")
	}
	for _, item := range items {
		vector := bytes.TrimSpace(item.Embedding)
		if len(vector) < 2 || (vector[0] != '[' && vector[0] != '"') || string(vector) == "[]" || string(vector) == `""` {
			return nil, errors.New("an embedding is missing or empty")
		}
	}
	return items, nil
}

// multimodalEmbeddingBillingUsage maps the Ark usage object to billing usage.
// Prompt tokens are the largest of prompt_tokens, total_tokens and the
// modality sum, so a receipt never bills less than it reports. Ark reports
// video frames as image_tokens: a video-only request bills them as video, a
// request with images and video leaves them unattributed (settled at the
// highest applicable price). A missing, malformed or negative receipt falls
// back to the admission estimate, labelled so the reservation is retained.
// Parameters: raw is the usage object, contract the request's part counts and
// m the relay meta. It returns the billing usage.
func multimodalEmbeddingBillingUsage(raw json.RawMessage, contract multimodalEmbeddingContract, m *meta.Meta) *model.Usage {
	estimate := &model.Usage{PromptTokens: m.PromptTokens, TotalTokens: m.PromptTokens,
		BillingEstimateReason: "doubao_multimodal_embedding_usage_missing"}
	var receipt multimodalEmbeddingUsage
	if len(bytes.TrimSpace(raw)) == 0 || json.Unmarshal(raw, &receipt) != nil {
		return estimate
	}
	text, image, video := 0, 0, 0
	if d := receipt.PromptTokensDetails; d != nil {
		text, image, video = d.TextTokens, d.ImageTokens, d.VideoTokens
	}
	if receipt.PromptTokens < 0 || receipt.TotalTokens < 0 || text < 0 || image < 0 || video < 0 ||
		text > math.MaxInt32 || image > math.MaxInt32 || video > math.MaxInt32 {
		return estimate
	}
	prompt := max(receipt.PromptTokens, receipt.TotalTokens, text+image+video)
	if prompt <= 0 {
		return estimate
	}
	usage := &model.Usage{PromptTokens: prompt, TotalTokens: prompt}
	if receipt.PromptTokensDetails == nil {
		return usage
	}
	details := &model.UsagePromptTokensDetails{TextTokens: text, ImageTokens: image, VideoTokens: video}
	if contract.Videos > 0 && video == 0 {
		details.ImageTokens = 0
		if contract.Images == 0 {
			details.VideoTokens = image
		}
	}
	usage.PromptTokensDetails = details
	return usage
}
