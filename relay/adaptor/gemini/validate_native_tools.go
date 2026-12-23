package gemini

import (
	"context"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/common/builtinname"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/model"
)

// Refusals that more than one check of the Nano Banana 2.1 contract reports.
const (
	nanoBananaFunctionRefusal = "function calling is not supported by Gemini Nano Banana 2.1"
	nanoBananaSearchRefusal   = "web_search is not supported by the native Gemini Nano Banana 2.1 adaptor"
	nanoBananaContentRefusal  = "input content type is not supported by the native Gemini Nano Banana 2.1 adaptor"
	nanoBananaImageRefusal    = "input image content is invalid for Gemini Nano Banana 2.1"
)

// nanoBananaImageLimit is the most reference images one request may carry.
const nanoBananaImageLimit = 14

// ValidateNativeToolSupport fails closed when Gemini's native REST adaptor
// cannot represent a requested tool. Parameters: c may provide the mapped
// upstream model, and request contains the client tool requirements. Returns
// a descriptive error before provider dispatch or quota reservation.
func ValidateNativeToolSupport(c *gin.Context, request *model.GeneralOpenAIRequest) error {
	if request == nil {
		return errors.New("gemini request is nil")
	}
	modelName := EffectiveModel(c, request.Model)
	if _, err := nativeImageThinkingLevel(modelName, request.ReasoningEffort); err != nil {
		return errors.Wrap(err, "validation failed")
	}
	// Other Gemini models retain their existing transport contracts.
	if !geminiOpenaiCompatible.IsGeminiNanoBanana21Model(modelName) {
		return nil
	}
	if request.N != nil && *request.N > 1 {
		return errors.New("native Gemini Nano Banana 2.1 supports at most one response candidate")
	}
	if request.ToolChoice != nil {
		choice, ok := request.ToolChoice.(string)
		if !ok || (choice != "" && !strings.EqualFold(choice, "auto") && !strings.EqualFold(choice, "none")) {
			return errors.New("tool choice is not supported by Gemini Nano Banana 2.1")
		}
	}
	images := 0
	for _, message := range request.Messages {
		count, err := countNanoBananaImages(message)
		if err != nil {
			return errors.WithStack(err)
		}
		images += count
	}
	if images > nanoBananaImageLimit {
		return errors.Errorf("Gemini Nano Banana 2.1 supports at most %d reference images per request", nanoBananaImageLimit)
	}
	return validateNanoBananaOutput(request)
}

// countNanoBananaImages checks one message against the inputs Nano Banana 2.1
// accepts: text and images, without function history.
// Parameters: message is the client message. Returns its number of reference
// images, or an error for input the model cannot use.
func countNanoBananaImages(message model.Message) (int, error) {
	if len(message.ToolCalls) > 0 || message.ToolCallId != "" || strings.EqualFold(message.Role, "tool") {
		return 0, errors.New("function calling history is not supported by Gemini Nano Banana 2.1")
	}
	images := 0
	switch content := message.Content.(type) {
	case nil, string:
	case []any:
		// The raw parts are read because ParseContent omits part types it does
		// not know: discarded input must be refused, not silently accepted.
		for _, raw := range content {
			part, _ := raw.(map[string]any)
			typ, _ := part["type"].(string)
			switch {
			case strings.EqualFold(typ, model.ContentTypeText):
				if _, ok := part["text"].(string); !ok {
					return 0, errors.New("input text content is invalid for Gemini Nano Banana 2.1")
				}
			case typ == model.ContentTypeImageURL:
				image, _ := part["image_url"].(map[string]any)
				url, _ := image["url"].(string)
				if strings.TrimSpace(url) == "" {
					return 0, errors.New(nanoBananaImageRefusal)
				}
				images++
			default:
				return 0, errors.New(nanoBananaContentRefusal)
			}
		}
	case []model.MessageContent:
		for _, part := range content {
			switch part.Type {
			case model.ContentTypeText:
			case model.ContentTypeImageURL:
				if part.ImageURL == nil || strings.TrimSpace(part.ImageURL.Url) == "" {
					return 0, errors.New(nanoBananaImageRefusal)
				}
				images++
			default:
				return 0, errors.New(nanoBananaContentRefusal)
			}
		}
	default:
		return 0, errors.New(nanoBananaContentRefusal)
	}
	return images, nil
}

// validateNanoBananaOutput refuses the tools and the answer formats that Nano
// Banana 2.1 does not offer, instead of dropping them silently.
// Parameters: request is the client request. Returns an error naming the first
// unsupported control.
func validateNanoBananaOutput(request *model.GeneralOpenAIRequest) error {
	if request.WebSearchOptions != nil {
		return errors.New(nanoBananaSearchRefusal)
	}
	if len(request.Tools) > 0 {
		tool := request.Tools[0]
		switch {
		case builtinname.Normalize(tool.Type) == "web_search":
			return errors.New(nanoBananaSearchRefusal)
		case tool.Function != nil || strings.EqualFold(tool.Type, "function"):
			return errors.New(nanoBananaFunctionRefusal)
		}
		return errors.New("tool type is not supported by the native Gemini Nano Banana 2.1 adaptor")
	}
	if format := request.ResponseFormat; format != nil && (format.JsonSchema != nil || (format.Type != "" && !strings.EqualFold(format.Type, "text"))) {
		return errors.New("structured output is not supported by Gemini Nano Banana 2.1")
	}
	if len(request.Functions) > 0 {
		return errors.New(nanoBananaFunctionRefusal)
	}
	if request.FunctionCall != nil {
		if choice, ok := request.FunctionCall.(string); !ok || !strings.EqualFold(choice, "none") {
			return errors.New(nanoBananaFunctionRefusal)
		}
	}
	return nil
}

// nativeImageThinkingLevel selects the contract for the actual upstream model.
// The Nano Banana default remains omitted for backward compatibility; Flash-Lite
// Image explicitly uses minimal unless the caller selects high.
func nativeImageThinkingLevel(modelName string, requested *string) (string, error) {
	switch {
	case geminiOpenaiCompatible.IsGeminiNanoBanana21Model(modelName):
		return resolveNativeThinkingLevel(requested, []string{"minimal", "medium", "high"}, "")
	case strings.EqualFold(modelName, "gemini-3.1-flash-lite-image"):
		return resolveNativeThinkingLevel(requested, []string{"minimal", "high"}, "minimal")
	default:
		return "", nil
	}
}

// configureNanoBananaThinking serializes only a validated model-specific level.
func configureNanoBananaThinking(out *ChatRequest, request model.GeneralOpenAIRequest) error {
	requested := request.ReasoningEffort
	if request.Reasoning != nil && request.Reasoning.Effort != nil {
		if requested != nil && !strings.EqualFold(*requested, *request.Reasoning.Effort) {
			return errors.New("validation failed: conflicting reasoning effort controls")
		}
		requested = request.Reasoning.Effort
	}
	level, err := nativeImageThinkingLevel(request.Model, requested)
	if err != nil {
		return err
	}
	if level != "" {
		out.GenerationConfig.ThinkingConfig = &ThinkingConfig{ThinkingLevel: level}
	}
	return nil
}

// EffectiveModel resolves the mapped upstream model without modifying the request.
func EffectiveModel(c *gin.Context, modelName string) string {
	if c != nil {
		if raw, ok := c.Get(ctxkey.Meta); ok {
			if m, ok := raw.(*meta.Meta); ok && m.ActualModelName != "" {
				return m.ActualModelName
			}
		}
	}
	return modelName
}

// ConvertNativeRequestChecked resolves mapped model contracts and preserves
// conversion errors for all native Gemini and Vertex requests. The source
// request is copied by value; its public model alias is never overwritten.
func ConvertNativeRequestChecked(c *gin.Context, request model.GeneralOpenAIRequest) (*ChatRequest, error) {
	request.Model = EffectiveModel(c, request.Model)
	converted, err := convertRequest(requestContext(c), request)
	if err != nil {
		return nil, errors.Wrap(err, "convert native Gemini request")
	}
	if geminiOpenaiCompatible.IsGeminiNanoBanana21Model(request.Model) {
		// A client no-tools constraint must not become an unsupported native
		// function-calling configuration on Nano Banana 2.1.
		converted.ToolConfig = nil
	}
	return converted, nil
}

// requestContext returns the HTTP request context carried by c, or
// context.Background when c has no request, so conversions stay cancellable.
func requestContext(c *gin.Context) context.Context {
	if c == nil || c.Request == nil {
		return context.Background()
	}
	return c.Request.Context()
}
