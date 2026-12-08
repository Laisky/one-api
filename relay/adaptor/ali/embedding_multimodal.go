package ali

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// DashScope native multimodal embeddings (verified 2026-11-24):
//   - https://help.aliyun.com/zh/model-studio/multimodal-embedding-api-reference
//   - https://www.alibabacloud.com/help/en/model-studio/multimodal-embedding-api-reference
//   - https://help.aliyun.com/zh/model-studio/embedding-interfaces-compatible-with-openai
//     (the OpenAI-compatible endpoint does not serve multimodal models)
//
// POST /api/v1/services/embeddings/multimodal-embedding/multimodal-embedding
// takes input.contents, a list of {text}|{image}|{video}|{multi_images}
// objects, and answers one embedding per content in
// output.embeddings[{index,embedding,type}], which maps one-to-one onto the
// OpenAI data list.

// multimodalEmbeddingContractKey stores the converted request's content
// counts for the response handler.
const multimodalEmbeddingContractKey = "ali_multimodal_embedding_contract"

// maxMultimodalEmbeddingResponseBytes bounds the buffered upstream answer.
const maxMultimodalEmbeddingResponseBytes = 32 << 20

// multimodalEmbeddingModelPrefixes lists the DashScope embedding families
// served only by the multimodal endpoint.
var multimodalEmbeddingModelPrefixes = []string{"tongyi-embedding-vision", "multimodal-embedding-", "qwen3-vl-embedding", "qwen2.5-vl-embedding"}

// MultimodalEmbeddingContent is one input.contents object, keyed by modality.
type MultimodalEmbeddingContent map[string]any

// MultimodalEmbeddingRequest is the documented DashScope multimodal body.
type MultimodalEmbeddingRequest struct {
	Model string `json:"model"`
	Input struct {
		Contents []MultimodalEmbeddingContent `json:"contents"`
	} `json:"input"`
	Parameters *MultimodalEmbeddingParameters `json:"parameters,omitempty"`
}

// MultimodalEmbeddingParameters holds the forwarded optional parameters.
type MultimodalEmbeddingParameters struct {
	Dimension int `json:"dimension,omitempty"`
}

// multimodalEmbeddingContract records the converted request's content count
// and whether it sent images and videos, which decides image-token attribution.
type multimodalEmbeddingContract struct {
	Contents, Images, Videos int
}

// IsMultimodalEmbeddingModel reports whether modelName is a DashScope
// embedding model served only by the multimodal endpoint. Parameters:
// modelName is the upstream model name. It returns true for the
// tongyi-embedding-vision, multimodal-embedding and qwen-vl-embedding families.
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
// the DashScope multimodal body: every input element becomes one content.
// Strings become {text}; typed text, image_url and video_url parts become
// {text}, {image} and {video}; DashScope-native content objects pass through
// after validation. Token IDs and unknown parts are refused. Parameters: c is
// the request context (nil allowed; it stores the content counts) and request
// the mapped request. It returns the body or a validation error.
func ConvertMultimodalEmbeddingRequest(c *gin.Context, request model.GeneralOpenAIRequest) (*MultimodalEmbeddingRequest, error) {
	var items []any
	switch input := request.Input.(type) {
	case string:
		items = []any{input}
	case []string:
		for _, text := range input {
			items = append(items, text)
		}
	case []any:
		items = input
	case map[string]any:
		items = []any{input}
	default:
		return nil, errors.New("ali multimodal embedding input validation failed: input must be a string, a content object or a list of them")
	}
	if len(items) == 0 {
		return nil, errors.New("ali multimodal embedding input validation failed: input must not be empty")
	}
	out := &MultimodalEmbeddingRequest{Model: request.Model}
	contract := multimodalEmbeddingContract{Contents: len(items)}
	out.Input.Contents = make([]MultimodalEmbeddingContent, 0, len(items))
	for _, item := range items {
		content, err := multimodalEmbeddingContent(item)
		if err != nil {
			return nil, errors.Wrap(err, "ali multimodal embedding input validation failed")
		}
		if content["image"] != nil || content["multi_images"] != nil {
			contract.Images++
		}
		if content["video"] != nil {
			contract.Videos++
		}
		out.Input.Contents = append(out.Input.Contents, content)
	}
	if request.Dimensions > 0 {
		out.Parameters = &MultimodalEmbeddingParameters{Dimension: request.Dimensions}
	}
	if c != nil {
		c.Set(multimodalEmbeddingContractKey, contract)
	}
	return out, nil
}

// multimodalEmbeddingContent converts one input element to a content object.
// Parameters: item is the decoded element. It returns the content or an error.
func multimodalEmbeddingContent(item any) (MultimodalEmbeddingContent, error) {
	switch value := item.(type) {
	case string:
		if strings.TrimSpace(value) == "" {
			return nil, errors.New("text must not be empty")
		}
		return MultimodalEmbeddingContent{"text": value}, nil
	case map[string]any:
		if kind, typed := value["type"].(string); typed {
			return multimodalTypedContent(kind, value)
		}
		return multimodalNativeContent(value)
	default:
		return nil, errors.New("token IDs and nested lists are not supported; send strings or content parts")
	}
}

// multimodalTypedContent converts an OpenAI-style {type:...} part. Parameters:
// kind is the type and part the decoded object. It returns the content.
func multimodalTypedContent(kind string, part map[string]any) (MultimodalEmbeddingContent, error) {
	switch kind {
	case "text":
		text, _ := part["text"].(string)
		return multimodalEmbeddingContent(text)
	case "image_url":
		url, err := multimodalPartURL(part["image_url"])
		if err != nil {
			return nil, errors.Wrap(err, "image_url")
		}
		return MultimodalEmbeddingContent{"image": url}, nil
	case "video_url":
		url, err := multimodalPartURL(part["video_url"])
		if err != nil {
			return nil, errors.Wrap(err, "video_url")
		}
		return MultimodalEmbeddingContent{"video": url}, nil
	default:
		return nil, errors.New("supported content parts are text, image_url and video_url")
	}
}

// multimodalPartURL returns the URL of a media payload given as a string or
// as an object with a url field. It returns an error for a missing URL.
func multimodalPartURL(value any) (string, error) {
	url, _ := value.(string)
	if object, ok := value.(map[string]any); ok {
		url, _ = object["url"].(string)
	}
	if strings.TrimSpace(url) == "" {
		return "", errors.New("needs a non-empty url")
	}
	return url, nil
}

// multimodalNativeContent validates a DashScope-native content object: keys
// text, image and video hold non-empty strings and multi_images a non-empty
// string list. Parameters: value is the decoded object. It returns a copy.
func multimodalNativeContent(value map[string]any) (MultimodalEmbeddingContent, error) {
	if len(value) == 0 {
		return nil, errors.New("content objects must not be empty")
	}
	content := make(MultimodalEmbeddingContent, len(value))
	for key, raw := range value {
		switch key {
		case "text", "image", "video":
			text, ok := raw.(string)
			if !ok || strings.TrimSpace(text) == "" {
				return nil, errors.Errorf("%s must be a non-empty string", key)
			}
			content[key] = text
		case "multi_images":
			list, ok := raw.([]any)
			if !ok || len(list) == 0 {
				return nil, errors.New("multi_images must be a non-empty list of image URLs")
			}
			for _, image := range list {
				if text, ok := image.(string); !ok || strings.TrimSpace(text) == "" {
					return nil, errors.New("multi_images must be a non-empty list of image URLs")
				}
			}
			content[key] = list
		default:
			return nil, errors.New("content objects support text, image, video and multi_images")
		}
	}
	return content, nil
}

// multimodalEmbeddingUsage is the DashScope usage object across the
// multimodal families: tongyi-embedding-vision splits input_tokens in
// input_tokens_details; qwen3-vl and multimodal-embedding-v1 report text in
// input_tokens and image_tokens at the top level.
type multimodalEmbeddingUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	ImageTokens        int `json:"image_tokens"`
	ImageCount         int `json:"image_count"`
	InputTokensDetails *struct {
		TextTokens  int `json:"text_tokens"`
		ImageTokens int `json:"image_tokens"`
		VideoTokens int `json:"video_tokens"`
	} `json:"input_tokens_details"`
}

// multimodalEmbeddingResponse is the documented DashScope answer.
type multimodalEmbeddingResponse struct {
	Output struct {
		Embeddings []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
			Type      string    `json:"type"`
		} `json:"embeddings"`
	} `json:"output"`
	Usage *multimodalEmbeddingUsage `json:"usage"`
	Error
}

// MultimodalEmbeddingHandler converts a DashScope multimodal embedding answer
// to the OpenAI embeddings shape, one data entry per content ordered by index,
// and returns billing usage mapped from the receipt's per-modality split.
// Parameters: c is the request context, resp the 2xx upstream answer and m
// the relay meta. It returns an error and the billing usage; a valid receipt
// survives a malformed vector list or a failed client write.
func MultimodalEmbeddingHandler(c *gin.Context, resp *http.Response, m *meta.Meta) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMultimodalEmbeddingResponseBytes+1))
	if err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "read ali multimodal embedding response"), "read_embedding_response_failed", http.StatusBadGateway), nil
	}
	if len(body) > maxMultimodalEmbeddingResponseBytes {
		return openai.ErrorWrapper(errors.New("ali multimodal embedding response too large"), "invalid_embedding_response", http.StatusBadGateway), nil
	}
	var payload multimodalEmbeddingResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "decode ali multimodal embedding response"), "invalid_embedding_response", http.StatusBadGateway), nil
	}
	if payload.Code != "" {
		status := resp.StatusCode
		if status < http.StatusBadRequest {
			status = http.StatusBadGateway
		}
		return model.NewUpstreamError(status, payload.Message, model.ErrorType(payload.Code), payload.Code,
			model.WithUpstreamErrorParam(payload.RequestId)), nil
	}
	contract := multimodalEmbeddingContract{}
	if raw, ok := c.Get(multimodalEmbeddingContractKey); ok {
		contract, _ = raw.(multimodalEmbeddingContract)
	}
	usage := multimodalEmbeddingBillingUsage(payload.Usage, contract, m)
	lg.Debug("received ali multimodal embedding receipt",
		zap.Int("prompt_tokens", usage.PromptTokens),
		zap.Bool("billing_estimated", usage.BillingEstimateReason != ""),
		zap.Int("contents", contract.Contents),
		zap.Int("embeddings", len(payload.Output.Embeddings)))

	embeddings := payload.Output.Embeddings
	if len(embeddings) == 0 || (contract.Contents > 0 && len(embeddings) != contract.Contents) {
		return openai.ErrorWrapper(errors.New("upstream embedding count differs from input count"), "invalid_embedding_response", http.StatusBadGateway), usage
	}
	sort.SliceStable(embeddings, func(i, j int) bool { return embeddings[i].Index < embeddings[j].Index })
	data := make([]openai.EmbeddingResponseItem, len(embeddings))
	for i, item := range embeddings {
		if item.Index != i || len(item.Embedding) == 0 {
			return openai.ErrorWrapper(errors.New("upstream embeddings are not one per input"), "invalid_embedding_response", http.StatusBadGateway), usage
		}
		data[i] = openai.EmbeddingResponseItem{Object: "embedding", Index: i, Embedding: item.Embedding}
	}
	visible := m.OriginModelName
	if visible == "" {
		visible = m.ActualModelName
	}
	public := model.Usage{PromptTokens: usage.PromptTokens, TotalTokens: usage.TotalTokens, PromptTokensDetails: multimodalEmbeddingPublicDetails(payload.Usage)}
	encoded, err := json.Marshal(openai.EmbeddingResponse{Object: "list", Data: data, Model: visible, Usage: public})
	if err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "encode ali multimodal embedding response"), "encode_embedding_response_failed", http.StatusInternalServerError), usage
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(http.StatusOK)
	if _, err := c.Writer.Write(encoded); err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "write ali multimodal embedding response"), "write_embedding_response_failed", http.StatusInternalServerError), usage
	}
	return nil, usage
}

// multimodalEmbeddingPublicDetails returns the receipt's text/image split as
// reported, for the client-visible usage. It returns nil without a split.
func multimodalEmbeddingPublicDetails(receipt *multimodalEmbeddingUsage) *model.UsagePromptTokensDetails {
	switch {
	case receipt == nil:
		return nil
	case receipt.InputTokensDetails != nil:
		d := receipt.InputTokensDetails
		return &model.UsagePromptTokensDetails{TextTokens: d.TextTokens, ImageTokens: d.ImageTokens, VideoTokens: d.VideoTokens}
	case receipt.ImageTokens > 0:
		return &model.UsagePromptTokensDetails{TextTokens: receipt.InputTokens, ImageTokens: receipt.ImageTokens}
	default:
		return nil
	}
}

// multimodalEmbeddingBillingUsage maps a DashScope receipt to billing usage.
// With input_tokens_details the prompt is the larger of input_tokens and the
// split; with top-level image_tokens, input_tokens is the text part and the
// prompt their sum (never less than total_tokens minus output_tokens). Image
// tokens of a request that sent video but no image are billed as video; with
// both they stay unattributed, priced at the highest applicable price. A
// missing, negative or zero receipt falls back to the labelled admission
// estimate, so the reservation is retained. Parameters: receipt is the usage
// object (nil allowed), contract the request's content counts and m the relay
// meta. It returns the billing usage.
func multimodalEmbeddingBillingUsage(receipt *multimodalEmbeddingUsage, contract multimodalEmbeddingContract, m *meta.Meta) *model.Usage {
	estimate := &model.Usage{PromptTokens: m.PromptTokens, TotalTokens: m.PromptTokens,
		BillingEstimateReason: "ali_multimodal_embedding_usage_missing"}
	if receipt == nil {
		return estimate
	}
	r := receipt
	values := []int{r.InputTokens, r.OutputTokens, r.TotalTokens, r.ImageTokens, r.ImageCount}
	if d := r.InputTokensDetails; d != nil {
		values = append(values, d.TextTokens, d.ImageTokens, d.VideoTokens)
	}
	for _, value := range values {
		if value < 0 || value > math.MaxInt32 {
			return estimate
		}
	}
	var details *model.UsagePromptTokensDetails
	prompt := r.InputTokens
	switch {
	case r.InputTokensDetails != nil:
		d := r.InputTokensDetails
		details = &model.UsagePromptTokensDetails{TextTokens: d.TextTokens, ImageTokens: d.ImageTokens, VideoTokens: d.VideoTokens}
		prompt = max(r.InputTokens, d.TextTokens+d.ImageTokens+d.VideoTokens)
	case r.ImageTokens > 0:
		details = &model.UsagePromptTokensDetails{TextTokens: r.InputTokens, ImageTokens: r.ImageTokens}
		prompt = r.InputTokens + r.ImageTokens
	}
	prompt = max(prompt, r.TotalTokens-r.OutputTokens)
	if prompt <= 0 {
		return estimate
	}
	if details != nil && contract.Videos > 0 && details.VideoTokens == 0 {
		image := details.ImageTokens
		details.ImageTokens = 0
		if contract.Images == 0 {
			details.VideoTokens = image
		}
	}
	if details != nil && r.ImageCount > 0 {
		details.ImageCount = r.ImageCount
	}
	return &model.Usage{PromptTokens: prompt, TotalTokens: prompt, PromptTokensDetails: details}
}
