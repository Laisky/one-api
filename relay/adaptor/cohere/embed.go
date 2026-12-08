package cohere

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

const embedContractKey = "cohere_embed_contract"

// embedContract records the validated output shape without changing the input DTO.
// Images counts the image parts sent, so a receipt without image tokens is
// recognized as incomplete.
type embedContract struct {
	Count      int
	Dimensions int
	Encoding   string
	Images     int
}

// embedRequest is the v2 Embed contract, not the unrelated chat payload. Text-only
// input uses texts; input carrying images uses inputs (one embedding per item).
type embedRequest struct {
	Model           string       `json:"model"`
	Texts           []string     `json:"texts,omitempty"`
	Inputs          []embedInput `json:"inputs,omitempty"`
	InputType       string       `json:"input_type"`
	EmbeddingTypes  []string     `json:"embedding_types"`
	OutputDimension int          `json:"output_dimension,omitempty"`
	Truncate        string       `json:"truncate,omitempty"`
	Priority        *int         `json:"priority,omitempty"`
}

// convertEmbedRequest maps embedding input to Cohere v2 and labels every
// refusal as a validation failure, so the client receives HTTP 400 before any
// provider request. Parameters: c is the request context (nil allowed) and
// request the mapped request. It returns the body or a validation error.
func convertEmbedRequest(c *gin.Context, request *model.GeneralOpenAIRequest) (*embedRequest, error) {
	out, err := buildEmbedRequest(c, request)
	if err != nil {
		return nil, errors.Wrap(err, "cohere embedding input validation failed")
	}
	return out, nil
}

// buildEmbedRequest maps embedding input to Cohere v2. Plain strings keep the
// historical texts body; for image-capable models, input carrying image parts
// becomes inputs. Input-type and truncation extensions are recovered from the
// body, while mapped routing fields remain authoritative. Token IDs and media
// for text-only models fail before any provider request rather than silently
// embedding their JSON string. It returns the body or an error.
func buildEmbedRequest(c *gin.Context, request *model.GeneralOpenAIRequest) (*embedRequest, error) {
	if request.Stream {
		return nil, errors.New("Cohere embeddings do not support streaming")
	}
	texts, inputs, images, err := embedInputs(request.Model, request.Input)
	if err != nil {
		return nil, errors.Wrap(err, "convert embedding input")
	}
	count := len(texts) + len(inputs)
	if count == 0 || count > 96 {
		return nil, errors.New("Cohere embeddings require between 1 and 96 inputs")
	}
	for _, text := range texts {
		if strings.TrimSpace(text) == "" {
			return nil, errors.New("Cohere embedding text must not be empty")
		}
	}
	encoding := request.EncodingFormat
	if encoding == "" {
		encoding = "float"
	}
	if encoding != "float" && encoding != "base64" {
		return nil, errors.New("encoding_format must be float or base64")
	}
	dimensions := request.Dimensions
	if dimensions != 0 {
		var supported []int
		switch request.Model {
		case "embed-v4.0":
			supported = []int{256, 512, 1024, 1536}
		case "embed-v5.0-pro", "embed-v5.0-fast":
			supported = []int{256, 512, 768, 1024, 1536, 2048}
		}
		if !slices.Contains(supported, dimensions) {
			return nil, errors.New("dimensions is not supported by the selected Cohere embedding model")
		}
	}
	out := &embedRequest{Model: request.Model, Texts: texts, Inputs: inputs, InputType: "search_document", EmbeddingTypes: []string{"float"}, OutputDimension: dimensions}
	raw := map[string]json.RawMessage{}
	if request.ExtraBody != nil {
		for _, key := range []string{"input_type", "truncate", "priority"} {
			if value, ok := request.ExtraBody[key]; ok {
				encoded, err := json.Marshal(value)
				if err != nil {
					return nil, errors.Wrap(err, "encode embedding option")
				}
				raw[key] = encoded
			}
		}
	}
	if c != nil && c.Request != nil {
		body, err := common.GetRequestBody(c)
		if err != nil {
			return nil, errors.Wrap(err, "read embedding options")
		}
		if len(body) > 0 {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				return nil, errors.Wrap(err, "decode embedding options")
			}
			for _, key := range []string{"input_type", "truncate", "priority"} {
				if value, ok := fields[key]; ok {
					raw[key] = value
				}
			}
		}
	}
	if value, ok := raw["input_type"]; ok {
		if err := json.Unmarshal(value, &out.InputType); err != nil {
			return nil, errors.Wrap(err, "decode input_type")
		}
	}
	if !slices.Contains([]string{"search_document", "search_query", "classification", "clustering"}, out.InputType) {
		return nil, errors.New("input_type is not a text embedding task")
	}
	if value, ok := raw["truncate"]; ok {
		if err := json.Unmarshal(value, &out.Truncate); err != nil {
			return nil, errors.Wrap(err, "decode truncate")
		}
	}
	if out.Truncate != "" && !slices.Contains([]string{"NONE", "START", "END"}, out.Truncate) {
		return nil, errors.New("truncate must be NONE, START, or END")
	}
	if value, ok := raw["priority"]; ok {
		if err := json.Unmarshal(value, &out.Priority); err != nil {
			return nil, errors.Wrap(err, "decode priority")
		}
	}
	if out.Priority != nil && (*out.Priority < 0 || *out.Priority > 999) {
		return nil, errors.New("priority must be between 0 and 999")
	}
	if c != nil {
		c.Set(embedContractKey, embedContract{Count: count, Dimensions: dimensions, Encoding: encoding, Images: images})
	}
	return out, nil
}

// embedResponse normalizes ordered embeddings and bills the provider's billed
// units, not its larger raw token counts. A valid receipt survives client write
// failures. Missing receipts are surfaced as an explicitly labelled estimate.
func embedResponse(c *gin.Context, resp *http.Response, m *meta.Meta) (*model.Usage, *model.ErrorWithStatusCode) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, (32<<20)+1))
	if err != nil {
		return nil, openai.ErrorWrapper(errors.WithStack(err), "read_embedding_response", http.StatusBadGateway)
	}
	if len(body) > 32<<20 {
		return nil, openai.ErrorWrapper(errors.New("embedding response too large"), "invalid_embedding_response", http.StatusBadGateway)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, buildRerankError(body, resp.StatusCode)
	}
	var payload struct {
		Embeddings struct {
			Float [][]float64 `json:"float"`
		} `json:"embeddings"`
		Meta struct {
			BilledUnits *embedBilledUnits `json:"billed_units"`
		} `json:"meta"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, openai.ErrorWrapper(errors.WithStack(err), "invalid_embedding_response", http.StatusBadGateway)
	}
	if payload.Message != "" {
		return nil, buildRerankError(body, http.StatusBadGateway)
	}
	contract := embedContract{}
	if raw, ok := c.Get(embedContractKey); ok {
		contract, _ = raw.(embedContract)
	}
	usage, err := embedUsage(payload.Meta.BilledUnits, contract, m)
	if err != nil {
		return nil, openai.ErrorWrapper(errors.Wrap(err, "cohere embedding receipt"), "invalid_embedding_usage", http.StatusBadGateway)
	}
	if len(payload.Embeddings.Float) == 0 || (contract.Count > 0 && len(payload.Embeddings.Float) != contract.Count) {
		return usage, openai.ErrorWrapper(errors.New("upstream embedding count differs from input count"), "invalid_embedding_response", http.StatusBadGateway)
	}
	data := make([]map[string]any, len(payload.Embeddings.Float))
	dimension := contract.Dimensions
	if dimension == 0 {
		dimension = len(payload.Embeddings.Float[0])
	}
	for index, vector := range payload.Embeddings.Float {
		if dimension == 0 || len(vector) != dimension {
			return usage, openai.ErrorWrapper(errors.New("upstream embedding dimensions differ"), "invalid_embedding_response", http.StatusBadGateway)
		}
		var embedding any = vector
		if contract.Encoding == "base64" {
			encoded := make([]byte, 4*len(vector))
			for i, value := range vector {
				if math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value) > math.MaxFloat32 {
					return usage, openai.ErrorWrapper(errors.New("embedding is outside float32 range"), "invalid_embedding_response", http.StatusBadGateway)
				}
				binary.LittleEndian.PutUint32(encoded[i*4:], math.Float32bits(float32(value)))
			}
			embedding = base64.StdEncoding.EncodeToString(encoded)
		}
		data[index] = map[string]any{"object": "embedding", "index": index, "embedding": embedding}
	}
	visible := m.OriginModelName
	if visible == "" {
		visible = m.ActualModelName
	}
	encoded, err := json.Marshal(map[string]any{"object": "list", "model": visible, "data": data, "usage": usage})
	if err != nil {
		return usage, openai.ErrorWrapper(errors.WithStack(err), "encode_embedding_response", http.StatusBadGateway)
	}
	c.Header("Content-Type", "application/json")
	if id := resp.Header.Get("X-Request-ID"); id != "" {
		c.Header("X-Request-ID", id)
	}
	c.Status(http.StatusOK)
	if _, err := c.Writer.Write(encoded); err != nil {
		return usage, openai.ErrorWrapper(errors.WithStack(err), "write_embedding_response", http.StatusInternalServerError)
	}
	return usage, nil
}

// embedBilledUnits is the Cohere meta.billed_units object. Cohere documents
// every field as an optional number; images counts billed images.
type embedBilledUnits struct {
	InputTokens float64 `json:"input_tokens"`
	ImageTokens float64 `json:"image_tokens"`
	TextTokens  float64 `json:"text_tokens"`
	Images      float64 `json:"images"`
}

// embedUsage maps billed units to billing usage. Text is text_tokens when
// reported, else input_tokens; the prompt is text plus image tokens, never
// less than input_tokens. A request that sent images whose receipt carries no
// image tokens (Cohere's documented image example reports only {"images":1})
// cannot be priced from the receipt, so it is labelled an estimate and the
// reservation, which holds a per-image allowance, is retained. Missing billed
// units are labelled the same way. Parameters: units is the receipt (nil
// allowed), contract the converted request's shape and m the relay meta. It
// returns the usage, or an error for negative, out-of-range or NaN counts.
// Fractional counts round up.
func embedUsage(units *embedBilledUnits, contract embedContract, m *meta.Meta) (*model.Usage, error) {
	if units == nil {
		return &model.Usage{PromptTokens: m.PromptTokens, TotalTokens: m.PromptTokens,
			BillingEstimateReason: "cohere_embedding_billed_units_missing"}, nil
	}
	counts := make([]int, 4)
	for i, value := range []float64{units.InputTokens, units.ImageTokens, units.TextTokens, units.Images} {
		if math.IsNaN(value) || value < 0 || value > math.MaxInt32 {
			return nil, errors.New("invalid billed token counts")
		}
		counts[i] = int(math.Ceil(value))
	}
	input, imageTokens, textTokens, images := counts[0], counts[1], counts[2], counts[3]
	text := input
	if textTokens > 0 {
		text = textTokens
	}
	prompt := max(text+imageTokens, input)
	details := &model.UsagePromptTokensDetails{TextTokens: text, ImageTokens: imageTokens}
	usage := &model.Usage{PromptTokens: prompt, TotalTokens: prompt, PromptTokensDetails: details}
	if imageTokens == 0 && (images > 0 || contract.Images > 0) {
		details.ImageCount = max(images, contract.Images)
		usage.BillingEstimateReason = "cohere_embedding_image_tokens_missing"
	}
	return usage, nil
}
