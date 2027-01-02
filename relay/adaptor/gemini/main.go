package gemini

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/image"
	"github.com/Laisky/one-api/common/render"
	commonsse "github.com/Laisky/one-api/common/sse"
	"github.com/Laisky/one-api/relay/adaptor/geminiOpenaiCompatible"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// https://ai.google.dev/docs/gemini_api_overview?hl=zh-cn

const (
	VisionMaxImageNum = 16
)

var mimeTypeMap = map[string]string{
	"json_object": "application/json",
	"text":        "text/plain",
}

// safetyCategories are the harm categories that take the configured threshold.
var safetyCategories = []string{
	"HARM_CATEGORY_HARASSMENT", "HARM_CATEGORY_HATE_SPEECH", "HARM_CATEGORY_SEXUALLY_EXPLICIT",
	"HARM_CATEGORY_DANGEROUS_CONTENT", "HARM_CATEGORY_CIVIC_INTEGRITY",
}

// convertRequest builds a native request. Parameters: ctx cancels downloads of input images
// and request is the Chat request, which names the upstream model. Returns: the native
// request or a sanitized validation error.
func convertRequest(ctx context.Context, request model.GeneralOpenAIRequest) (*ChatRequest, error) {
	out := &ChatRequest{
		Contents: make([]ChatContent, 0, len(request.Messages)),
		GenerationConfig: ChatGenerationConfig{
			Temperature:        request.Temperature,
			TopP:               request.TopP,
			MaxOutputTokens:    cmp.Or(request.ExplicitMaxOutputTokens(), request.FallbackMaxTokens()),
			ResponseModalities: geminiOpenaiCompatible.GetModelModalities(request.Model),
		},
		Tools:      nativeFunctionTools(&request),
		ToolConfig: convertToolChoiceToConfig(request.ToolChoice),
	}
	for _, category := range safetyCategories {
		out.SafetySettings = append(out.SafetySettings, ChatSafetySettings{Category: category, Threshold: config.GeminiSafetySetting})
	}
	if err := configureNativeGeneration(out, request); err != nil {
		return nil, errors.Wrap(err, "validation failed: reasoning effort")
	}
	generation := &out.GenerationConfig
	if geminiOpenaiCompatible.IsGeminiNanoBanana3Model(request.Model) {
		generation.ImageConfig = &NativeImageConfig{ImageSize: "1K", AspectRatio: "1:1"}
	}
	configureResponseFormat(generation, request.ResponseFormat)
	if geminiOpenaiCompatible.IsGeminiImageGenerationModel(request.Model) {
		generation.Temperature, generation.TopP = nil, nil // image models refuse them
		if generation.ResponseModalities != nil {
			generation.ResponseModalities = []string{"TEXT", "IMAGE"}
		}
	}
	if generation.TopP != nil && (*generation.TopP < 0 || *generation.TopP > 1) {
		generation.TopP = nil
	}

	var inlineBytes int64
	for _, message := range request.Messages {
		parts, err := convertMessageParts(ctx, request.Model, message, &inlineBytes)
		if err != nil {
			return nil, err
		}
		// Gemini knows only the roles user and model.
		content := ChatContent{Role: message.Role, Parts: parts}
		switch message.Role {
		case "assistant":
			content.Role = "model"
		case "tool":
			// Keep one placeholder per source message until native history
			// binds all corresponding function results in the restored call order.
			content.Role = "user"
		case "system":
			if IsModelSupportSystemInstruction(request.Model) {
				out.SystemInstruction = &ChatContent{Parts: parts}
				continue
			}
			// Other models take the instruction as a user turn. A model turn has to
			// follow it, because Gemini wants the roles to alternate.
			content.Role = "user"
			out.Contents = append(out.Contents, content, ChatContent{Role: "model", Parts: []Part{{Text: "Okay"}}})
			continue
		}
		out.Contents = append(out.Contents, content)
	}
	return out, nil
}

// configureResponseFormat applies the structured output of a Chat request. Parameters:
// generation is changed and format is the caller's response_format, which may be nil.
func configureResponseFormat(generation *ChatGenerationConfig, format *model.ResponseFormat) {
	if format == nil {
		return
	}
	generation.ResponseMimeType = mimeTypeMap[format.Type]
	if format.JsonSchema == nil {
		return
	}
	generation.ResponseMimeType = mimeTypeMap["json_object"]
	schema := cleanJsonSchemaForGemini(format.JsonSchema.Schema)
	// A schema whose top level holds only unsupported keys, such as the $ref/$defs wrapper
	// that pydantic and zod emit, is empty now. Gemini refuses an empty responseSchema, and
	// omitempty does not drop one from an `any` field.
	if fields, ok := schema.(map[string]any); !ok || len(fields) > 0 {
		generation.ResponseSchema = schema
	}
}

// nativeFunctionTools declares the functions of request with the parameters that Gemini
// supports (https://github.com/Laisky/one-api/issues/60). Parameters: request is the Chat
// request. Returns: nil without functions, because Gemini refuses an empty declaration list
// and omitempty does not drop one from an `any` field.
func nativeFunctionTools(request *model.GeneralOpenAIRequest) []ChatTools {
	declare := func(function model.Function) model.Function {
		parameters, ok := cleanFunctionParameters(function.Parameters).(map[string]any)
		if !ok {
			parameters = map[string]any{}
		}
		return model.Function{Name: function.Name, Description: function.Description, Parameters: parameters, Required: function.Required}
	}
	var functions []model.Function
	for _, tool := range request.Tools {
		if tool.Function != nil {
			functions = append(functions, declare(*tool.Function))
		}
	}
	if len(functions) > 0 {
		return []ChatTools{{FunctionDeclarations: functions}}
	}
	var tools []ChatTools
	if len(request.Tools) == 0 {
		for _, function := range request.Functions {
			tools = append(tools, ChatTools{FunctionDeclarations: []model.Function{declare(function)}})
		}
	}
	return tools
}

// convertMessageParts converts one message. Parameters: ctx cancels image downloads,
// modelName is the upstream model, message is the Chat message and inlineBytes counts the
// inline media of the whole request. Returns: at least one part, or a validation error.
func convertMessageParts(ctx context.Context, modelName string, message model.Message, inlineBytes *int64) ([]Part, error) {
	var parts []Part
	var sources []model.NativePartReference
	add := func(part Part, extra *model.ToolExtraContent, source model.NativePartReference) {
		part.ThoughtSignature, part.Thought = model.GoogleMetadata(extra)
		part.GatewayPartIndex = nativeGatewayPosition(extra)
		parts, sources = append(parts, part), append(sources, source)
	}
	// An empty text is a part of its own when it carries metadata or a position.
	addText := func(text string, extra *model.ToolExtraContent, index int, keepEmpty bool) {
		signature, thought := model.GoogleMetadata(extra)
		if text != "" || keepEmpty || signature != "" || thought || nativeGatewayPosition(extra) != nil {
			add(Part{Text: text, TextPresent: model.GeminiTextPresent(extra)}, extra, nativeContentReference(index))
		}
	}

	if message.IsStringContent() {
		addText(message.StringContent(), message.ExtraContent, 0, false)
	}
	for index, call := range message.ToolCalls {
		// ArgumentsJSON keeps a client-supplied object, a missing `function`
		// or absent arguments from panicking here.
		rawArguments, err := call.Function.ArgumentsJSON()
		if err != nil {
			rawArguments = "{}"
		}
		var arguments any
		if err := json.Unmarshal([]byte(rawArguments), &arguments); err != nil {
			arguments = rawArguments
		}
		add(Part{SourceToolCallIndex: &index, FunctionCall: &FunctionCall{FunctionName: call.FunctionName(), Arguments: arguments}},
			call.ExtraContent, nativeToolReference(index))
	}
	var contents []model.MessageContent
	if !message.IsStringContent() {
		var err error
		if contents, err = message.ParseContentChecked(); err != nil {
			return nil, errors.Wrap(err, "validation failed: native Gemini content")
		}
	}
	images := 0
	for index, content := range contents {
		switch content.Type {
		case model.ContentTypeText:
			addText(*content.Text, content.ExtraContent, index, len(message.NativePartOrder) > 0)
		case model.ContentTypeImageURL:
			if images++; images > VisionMaxImageNum {
				continue
			}
			mimeType, data, err := image.GetImageFromUrlWithContext(ctx, content.ImageURL.Url)
			if geminiOpenaiCompatible.IsNativeNanoBananaModel(modelName) {
				if err != nil {
					return nil, errors.New("validation failed: invalid or inaccessible input image")
				}
				if mimeType, err = validateNativeImageData(mimeType, data); err != nil {
					return nil, errors.Wrap(err, "validate native image input")
				}
			}
			add(Part{InlineData: &InlineData{MimeType: mimeType, Data: data}}, content.ExtraContent, nativeContentReference(index))
		case model.ContentTypeVideoURL, model.ContentTypeFile, model.ContentTypeInputAudio:
			media, size, err := convertNativeMediaPart(modelName, content)
			if err != nil {
				return nil, errors.Wrap(err, "validation failed: native Gemini media")
			}
			if *inlineBytes += size; *inlineBytes > nativeInlineMediaLimit {
				return nil, errors.New("validation failed: aggregate inline video/audio/file input exceeds the relay limit")
			}
			add(media, content.ExtraContent, nativeContentReference(index))
		}
	}
	if len(message.NativePartOrder) > 0 || hasNativeGatewayPositions(parts) {
		ordered, err := restoreNativePartOrder(parts, sources, message.NativePartOrder)
		if err != nil {
			return nil, errors.Wrap(err, "validation failed: native part ordering")
		}
		parts = ordered
	}
	if len(parts) == 0 {
		parts = []Part{{Text: " "}} // Gemini refuses a turn without parts
	}
	return parts, nil
}

// geminiChatStream is what a streamed answer has shown so far.
type geminiChatStream struct {
	// text is the shown text for a local token count.
	text strings.Builder
	// usage is the latest receipt. Its counts are running totals, so it replaces the previous one.
	usage *UsageMetadata
	// ended tells that Google ended the answer.
	ended bool
	// delivered counts the images that reached the client; images splits the rendered ones by representation.
	delivered int
	images    geminiOutputImageCounts
}

// relay renders one event of the stream to the client. Parameters: c is the request context
// and data the JSON of the event. Returns: an error that ends the stream.
func (s *geminiChatStream) relay(c *gin.Context, data []byte) error {
	var event ChatResponse
	if err := json.Unmarshal(data, &event); err != nil {
		return errors.Wrap(err, "unmarshal stream")
	}
	if event.UsageMetadata != nil && event.UsageMetadata.TotalTokenCount > 0 {
		s.usage = event.UsageMetadata
	}
	s.ended = s.ended || geminiAnswerEnded(&event)
	if unsupportedGeminiFunctionFragments(&event) {
		return errors.New("incremental Gemini function arguments are unsupported on this relay")
	}
	seen := make(map[int64]bool, len(event.Candidates))
	for _, candidate := range event.Candidates {
		if candidate.Index < 0 || int64(int(candidate.Index)) != candidate.Index || seen[candidate.Index] {
			return errors.New("invalid or duplicate Gemini candidate index")
		}
		seen[candidate.Index] = true
	}
	if geminiHasUnrepresentedMedia(&event) {
		// A partial media projection cannot safely claim the entire
		// aggregate IMAGE-token receipt was separately image-billed.
		c.Set(ctxkey.GeminiOutputIncomplete, true)
	}
	assignGeminiStreamPartPositions(c, &event)
	for _, step := range googleStreamSteps(c, &event) {
		response := streamResponseGeminiChat2OpenAI(c, step)
		if response == nil {
			continue
		}
		for i := range response.Choices {
			s.text.WriteString(geminiShownText(&response.Choices[i].Delta))
		}
		images, delivered := countGeminiImages(step, true), 0
		err := openai_compatible.RenderStreamChunkWithBridge(c, chatStreamResponseForWire(c, response))
		if err == nil {
			delivered = images.total()
		}
		if reporter, ok := openai_compatible.StreamRewriterFromContext(c).(interface{ DeliveredImagesInLastChunk() int }); ok {
			delivered = reporter.DeliveredImagesInLastChunk()
		}
		s.delivered += delivered
		if err != nil {
			return errors.Wrap(err, "render stream")
		}
		s.images.Inline += images.Inline
		s.images.File += images.File
	}
	return nil
}

// geminiEventLine returns a line of a stream without the space around it. Parameters: line
// may exceed the buffer of the reader. Returns: the line or the error of reading its rest.
func geminiEventLine(line commonsse.Line) ([]byte, error) {
	if !line.Oversized {
		return bytes.TrimSpace(line.Small), nil
	}
	payload, err := io.ReadAll(line.Large)
	return bytes.TrimSpace(append([]byte("data: "), payload...)), errors.WithStack(err)
}

// StreamHandler relays a streamed answer as OpenAI Chat chunks. Parameters: c is the request
// context and resp the provider's response, which it closes. Returns: a failure, the shown
// text, and the usage of the provider's receipt, nil when the stream had none and the caller
// has to estimate it.
func StreamHandler(c *gin.Context, resp *http.Response) (*model.ErrorWithStatusCode, string, *model.Usage) {
	lg := gmw.GetLogger(c)
	common.SetEventStreamHeaders(c)
	// Select public response headers before a waiting upstream read can emit a heartbeat.
	preserveNativeChatParts(c)

	// Wrap the reader with heartbeats to prevent reverse-proxy timeouts (e.g. Cloudflare 524).
	hbr := render.NewHeartbeatLineReader(c, commonsse.NewLineReader(resp.Body, commonsse.DefaultLineBufferSize), render.DefaultHeartbeatInterval)
	defer hbr.Close()

	var stream geminiChatStream
	var streamErr error
	for streamErr == nil {
		line, err := hbr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			streamErr = err
			break
		}
		text, err := geminiEventLine(line)
		if err != nil {
			streamErr = err
			break
		}
		data, found := bytes.CutPrefix(text, []byte("data: "))
		if !found {
			continue
		}
		data = bytes.TrimSuffix(data, []byte(`"`))
		if string(data) == "[DONE]" {
			stream.ended = true
			break
		}
		streamErr = stream.relay(c, data)
	}
	if streamErr != nil {
		c.Set(ctxkey.GeminiOutputIncomplete, true)
		render.LogHeartbeatLineReaderError(c, lg, errors.Wrap(streamErr, "gemini stream"), hbr)
	}
	if stream.delivered > 0 {
		recordGeminiOutputImageCount(c, stream.delivered)
		lg.Debug("gemini stream output images counted",
			zap.String("model", c.GetString(ctxkey.RequestModel)),
			zap.Int("image_count", stream.delivered),
			zap.Int("inline_image_count", stream.images.Inline),
			zap.Int("file_image_count", stream.images.File),
		)
	}

	usage := geminiUsageMetadataToOpenAIUsage(stream.usage)
	if usage != nil && !stream.ended {
		usage.BillingEstimateReason = cmp.Or(usage.BillingEstimateReason, openai_compatible.StreamInterruptedReason)
	}
	if streamErr == nil {
		if !stream.ended {
			openai_compatible.MarkStreamInterrupted(c)
		}
		streamErr = openai_compatible.FinalizeStreamWithBridgeChecked(c, usage)
		if streamErr != nil {
			c.Set(ctxkey.GeminiOutputIncomplete, true)
		}
	}
	if err := resp.Body.Close(); err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "close_response_body_failed"), "close_response_body_failed", http.StatusInternalServerError), stream.text.String(), usage
	}
	if streamErr != nil {
		return openai.ErrorWrapper(streamErr, "gemini_stream_failed", http.StatusBadGateway), stream.text.String(), usage
	}
	return nil, stream.text.String(), usage
}

// readGeminiAnswer reads, closes and decodes a whole provider response. Parameters: resp is
// the response and target takes its JSON. Returns: a failure, or nil.
func readGeminiAnswer(resp *http.Response, target any) *model.ErrorWithStatusCode {
	fail := func(err error, code string) *model.ErrorWithStatusCode {
		return openai.ErrorWrapper(errors.Wrap(err, code), code, http.StatusInternalServerError)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fail(err, "read_response_body_failed")
	}
	if err := resp.Body.Close(); err != nil {
		return fail(err, "close_response_body_failed")
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fail(err, "unmarshal_response_body_failed")
	}
	return nil
}

// writeGeminiAnswer sends a converted answer. Parameters: c is the request context, status
// the provider's status, answer the client's JSON and usage what the request consumed.
// Returns: a failure or nil, and usage unless there is nothing to send.
func writeGeminiAnswer(c *gin.Context, status int, answer any, usage *model.Usage) (*model.ErrorWithStatusCode, *model.Usage) {
	body, err := json.Marshal(answer)
	if err != nil {
		return openai.ErrorWrapper(errors.Wrap(err, "marshal_response_body_failed"), "marshal_response_body_failed", http.StatusInternalServerError), nil
	}
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Writer.WriteHeader(status)
	if _, err = c.Writer.Write(body); err != nil {
		return openai.ErrorWrapper(errors.WithStack(err), "write_response_body_failed", http.StatusInternalServerError), usage
	}
	return nil, usage
}

// Handler relays a whole answer as an OpenAI Chat completion. Parameters: c is the request
// context, resp the provider's response, which it closes, promptTokens the local count of
// the prompt and modelName the upstream model. Returns: a failure, and the usage of the
// provider's receipt or, without one, an estimate.
func Handler(c *gin.Context, resp *http.Response, promptTokens int, modelName string) (*model.ErrorWithStatusCode, *model.Usage) {
	lg := gmw.GetLogger(c)
	var answer ChatResponse
	if failure := readGeminiAnswer(resp, &answer); failure != nil {
		return failure, nil
	}
	if unsupportedGeminiFunctionFragments(&answer) {
		return openai.ErrorWrapper(errors.New("incremental Gemini function arguments are unsupported on this relay"), "unsupported_gemini_function_arguments", http.StatusBadGateway), geminiUsageMetadataToOpenAIUsage(answer.UsageMetadata)
	}
	lg.Debug("gemini response received",
		zap.String("model", modelName),
		zap.Int("candidates_count", len(answer.Candidates)),
		zap.Bool("has_usage_metadata", answer.UsageMetadata != nil),
	)
	if len(answer.Candidates) == 0 {
		return &model.ErrorWithStatusCode{
			Error: model.Error{
				Message:  "No candidates returned",
				Type:     model.ErrorTypeServer,
				Code:     500,
				RawError: errors.New("No candidates returned"),
			},
			StatusCode: resp.StatusCode,
		}, nil
	}
	for i, candidate := range answer.Candidates {
		lg.Debug("gemini candidate details",
			zap.String("model", modelName),
			zap.Int("candidate_index", i),
			zap.Int("parts_count", len(candidate.Content.Parts)),
			zap.String("finish_reason", candidate.FinishReason),
		)
	}

	if geminiHasUnrepresentedMedia(&answer) {
		c.Set(ctxkey.GeminiOutputIncomplete, true)
	}
	if images := countGeminiImages(&answer, false); images.total() > 0 {
		recordGeminiOutputImageCount(c, images.total())
		lg.Debug("gemini output images counted",
			zap.String("model", modelName),
			zap.Int("image_count", images.total()),
			zap.Int("inline_image_count", images.Inline),
			zap.Int("file_image_count", images.File),
		)
	}

	response := responseGeminiChat2OpenAI(c, &answer)
	response.Model = modelName
	if answer.UsageMetadata != nil && answer.UsageMetadata.TotalTokenCount > 0 {
		response.Usage = *geminiUsageMetadataToOpenAIUsage(answer.UsageMetadata)
	} else {
		var text strings.Builder
		for i := range response.Choices {
			text.WriteString(geminiShownText(&response.Choices[i].Message))
		}
		response.Usage = *openai.ResponseText2Usage(text.String(), modelName, promptTokens)
		response.Usage.BillingEstimateReason = "gemini_response_missing_usage_receipt"
	}
	return writeGeminiAnswer(c, resp.StatusCode, ChatResponseForWire(c, response), &response.Usage)
}

// geminiShownText joins everything a converted message shows, for a local token count: text,
// thought summaries and tool calls. Parameters: message is a message or stream delta.
func geminiShownText(message *model.Message) string {
	var text strings.Builder
	text.WriteString(message.StringContent())
	text.WriteString(message.ReasoningText())
	for index := range message.ToolCalls {
		text.WriteString(message.ToolCalls[index].CallText())
	}
	return text.String()
}

// EmbeddingHandler relays a Gemini embedding answer in OpenAI's format. Parameters: c is the
// request context, resp the provider's response and promptTokens the input count from before
// the request, for an answer without a receipt. Returns: a failure or the usage of the answer.
func EmbeddingHandler(c *gin.Context, resp *http.Response, promptTokens int) (*model.ErrorWithStatusCode, *model.Usage) {
	var answer EmbeddingResponse
	if failure := readGeminiAnswer(resp, &answer); failure != nil {
		return failure, nil
	}
	if answer.Error != nil {
		return model.NewUpstreamError(resp.StatusCode, answer.Error.Message, model.ErrorTypeGemini, answer.Error.Code), nil
	}
	response := embeddingResponseGemini2OpenAI(&answer, promptTokens, embeddingPromptTokensDetailsFromContext(c))
	return writeGeminiAnswer(c, resp.StatusCode, response, &response.Usage)
}
