package gemini

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	gmw "github.com/Laisky/one-api/internal/requestctx"
	"github.com/Laisky/zap"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/helper"
	"github.com/Laisky/one-api/common/random"
	"github.com/Laisky/one-api/common/tracing"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/adaptor/openai_compatible"
	"github.com/Laisky/one-api/relay/model"
)

// ChatResponse represents a Gemini chat generation response.
type ChatResponse struct {
	Candidates     []ChatCandidate    `json:"candidates"`
	PromptFeedback ChatPromptFeedback `json:"promptFeedback"`
	UsageMetadata  *UsageMetadata     `json:"usageMetadata,omitempty"`
	ModelVersion   string             `json:"modelVersion,omitempty"`
	ResponseId     string             `json:"responseId,omitempty"`
}

// geminiAnswerEnded reports whether a stream event ends the answer: Google states a finish
// reason, or why it blocked the prompt. Parameters: event is the event.
func geminiAnswerEnded(event *ChatResponse) bool {
	return event.PromptFeedback.BlockReason != "" || slices.ContainsFunc(event.Candidates, func(candidate ChatCandidate) bool { return candidate.FinishReason != "" })
}

// ChatCandidate represents one candidate returned by Gemini.
type ChatCandidate struct {
	Content       ChatContent        `json:"content"`
	FinishReason  string             `json:"finishReason"`
	Index         int64              `json:"index"`
	SafetyRatings []ChatSafetyRating `json:"safetyRatings"`
	// GroundingMetadata names the queries and the sources of a grounded answer.
	GroundingMetadata *GroundingMetadata `json:"groundingMetadata,omitempty"`

	// annotations, searches and code are what readGoogleAnswer and googleStreamSteps found.
	annotations model.Annotations
	searches    []model.WebSearchCall
	code        []model.CodeExecutionCall
}

// ChatSafetyRating represents Gemini safety metadata for a response or prompt.
type ChatSafetyRating struct {
	Category    string `json:"category"`
	Probability string `json:"probability"`
}

// ChatPromptFeedback represents Gemini prompt-level safety feedback.
type ChatPromptFeedback struct {
	SafetyRatings []ChatSafetyRating `json:"safetyRatings"`
	// BlockReason states why Gemini refused the prompt; it is empty for an accepted one.
	BlockReason string `json:"blockReason,omitempty"`
}

// chatToolID returns the Developer ID for this call or a distinct Chat ID for
// Vertex and older responses without IDs. The request context selects Vertex.
func (call *FunctionCall) chatToolID(c *gin.Context) string {
	if call.ID != "" && !geminiVertexPartPositions(c) {
		return call.ID
	}
	return "call_" + random.GetUUID()
}

// geminiToolCalls returns the function calls of a candidate. Every Gemini event carries
// complete calls, not argument fragments. Parameters: c is the request context, candidate
// the candidate and stream gives each call the next index of the streamed answer.
// Returns: nil without a call.
func geminiToolCalls(c *gin.Context, candidate *ChatCandidate, stream bool) []model.Tool {
	lg := gmw.GetLogger(c)
	positioned := !stream && geminiBufferedPartPositions(c, candidate)
	var calls []model.Tool
	for partIndex, part := range candidate.Content.Parts {
		if part.FunctionCall == nil {
			continue
		}
		arguments, err := json.Marshal(geminiCompleteArguments(part.FunctionCall.Arguments))
		if err != nil {
			lg.Error("failed to marshal Gemini function call arguments",
				zap.String("function_name", part.FunctionCall.FunctionName),
				zap.Error(err))
			continue
		}
		call := model.Tool{
			ExtraContent: geminiPartExtraContent(part, partIndex, positioned),
			Id:           part.FunctionCall.chatToolID(c),
			Type:         "function",
			Function:     &model.Function{Arguments: string(arguments), Name: part.FunctionCall.FunctionName},
		}
		if stream {
			index := nextGeminiCompleteToolIndex(c, candidate.Index)
			call.Index = &index
		}
		calls = append(calls, call)
	}
	return calls
}

// geminiContentParts converts the texts and images of a candidate. Parameters: c is the
// request context, candidate the candidate and stream tells that it is a piece of a streamed
// answer. Returns: the parts in order and whether one of them carries provider metadata.
func geminiContentParts(c *gin.Context, candidate *ChatCandidate, stream bool) (content []model.MessageContent, metadata bool) {
	positioned := !stream && geminiBufferedPartPositions(c, candidate)
	for partIndex, part := range candidate.Content.Parts {
		if part.FunctionCall != nil || part.ExecutableCode != nil || part.CodeExecutionResult != nil {
			continue
		}
		extra := geminiPartExtraContent(part, partIndex, positioned)
		metadata = metadata || extra != nil
		if part.Text != "" || (extra != nil && part.InlineData == nil && part.FileData == nil) {
			content = append(content, model.MessageContent{Type: model.ContentTypeText, Text: &part.Text, ExtraContent: extra})
		}
		images := geminiPartImages(part)
		if stream && len(images) > 1 {
			images = images[:1] // as countGeminiImages counts them
		}
		for _, url := range images {
			content = append(content, model.MessageContent{Type: model.ContentTypeImageURL, ImageURL: &model.ImageURL{Url: url}, ExtraContent: extra})
		}
	}
	return content, metadata
}

// responseGeminiChat2OpenAI converts a whole answer. Parameters: c is the request context
// and response the provider's answer. Returns: the Chat completion.
func responseGeminiChat2OpenAI(c *gin.Context, response *ChatResponse) *openai.TextResponse {
	converted := &openai.TextResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Object:  "chat.completion",
		Created: helper.GetTimestamp(),
		Choices: make([]openai.TextResponseChoice, 0, len(response.Candidates)),
	}
	for i, candidate := range response.Candidates {
		readGoogleAnswer(&candidate)
		message := model.Message{
			Role: "assistant", Annotations: candidate.annotations,
			WebSearchCalls: candidate.searches, CodeExecutionCalls: candidate.code,
			ToolCalls: geminiToolCalls(c, &candidate, false),
		}
		content, metadata := geminiContentParts(c, &candidate, false)
		switch {
		case metadata || len(content) > 1 || len(content) == 1 && content[0].Type != model.ContentTypeText:
			message.Content = content
		case len(content) == 1:
			message.Content = *content[0].Text
		case len(message.ToolCalls) == 0:
			message.Content = ""
		}
		converted.Choices = append(converted.Choices, openai.TextResponseChoice{
			Index: i, Message: message, FinishReason: geminiChatFinishReason(cmp.Or(candidate.FinishReason, "STOP"), len(message.ToolCalls) > 0),
		})
	}
	return converted
}

// streamResponseGeminiChat2OpenAI converts one event of a stream. Parameters: c is the
// request context and event the provider's event. Returns: the Chat chunk, or nil when the
// event has nothing for the client.
func streamResponseGeminiChat2OpenAI(c *gin.Context, event *ChatResponse) *openai.ChatCompletionsStreamResponse {
	var choices []openai.ChatCompletionsStreamResponseChoice
	for _, candidate := range event.Candidates {
		if len(candidate.Content.Parts) == 0 && candidate.FinishReason == "" && !candidate.usedGoogleTools() {
			continue
		}
		choice := openai.ChatCompletionsStreamResponseChoice{Index: int(candidate.Index), Delta: model.Message{
			Role: "assistant", Annotations: candidate.annotations,
			WebSearchCalls: candidate.searches, CodeExecutionCalls: candidate.code,
			ToolCalls: geminiToolCalls(c, &candidate, true),
		}}
		content, metadata := geminiContentParts(c, &candidate, true)
		if metadata || slices.ContainsFunc(content, func(part model.MessageContent) bool { return part.Type != model.ContentTypeText }) {
			choice.Delta.Content = content
		} else if len(content) > 0 {
			choice.Delta.Content = model.Message{Content: content}.StringContent()
		}
		if candidate.FinishReason != "" {
			reason := geminiChatFinishReason(candidate.FinishReason, geminiCompleteToolCount(c, candidate.Index) > 0)
			choice.FinishReason = &reason
		}
		choices = append(choices, choice)
	}
	if len(choices) == 0 {
		return nil
	}
	return &openai.ChatCompletionsStreamResponse{
		Id:      tracing.GenerateChatCompletionID(c),
		Created: helper.GetTimestamp(),
		Object:  "chat.completion.chunk",
		Model:   openai_compatible.ResponseModelName(c, "gemini"),
		Choices: choices,
	}
}

// embeddingResponseGemini2OpenAI converts Gemini embedding results into OpenAI format.
// Parameters: response is the parsed Gemini embedding response, promptTokens is the locally counted input token total, and details is the optional modality breakdown from preflight countTokens.
// Returns: an OpenAI-compatible embedding response populated with a billing-safe usage fallback.
func embeddingResponseGemini2OpenAI(response *EmbeddingResponse, promptTokens int, details *model.UsagePromptTokensDetails) *openai.EmbeddingResponse {
	openAIEmbeddingResponse := openai.EmbeddingResponse{
		Object: "list",
		Data:   make([]openai.EmbeddingResponseItem, 0, len(response.Embeddings)),
		Model:  "gemini-embedding",
		Usage: model.Usage{
			PromptTokens:        promptTokens,
			TotalTokens:         promptTokens,
			PromptTokensDetails: details,
		},
	}
	if receipt := response.UsageMetadata; receipt != nil && receipt.PromptTokenCount > 0 {
		// What the provider counted for this answer replaces the count from before it.
		reported := buildPromptUsageFromCountTokens(&CountTokensResponse{TotalTokens: receipt.PromptTokenCount, PromptTokensDetails: receipt.PromptTokensDetails})
		openAIEmbeddingResponse.Usage.PromptTokens = reported.PromptTokens
		openAIEmbeddingResponse.Usage.TotalTokens = reported.PromptTokens
		if len(receipt.PromptTokensDetails) > 0 {
			openAIEmbeddingResponse.Usage.PromptTokensDetails = reported.PromptTokensDetails
		}
	}
	for index, item := range response.Embeddings {
		openAIEmbeddingResponse.Data = append(openAIEmbeddingResponse.Data, openai.EmbeddingResponseItem{
			Object:    `embedding`,
			Index:     index,
			Embedding: item.Values,
		})
	}
	return &openAIEmbeddingResponse
}

// embeddingPromptTokensDetailsFromContext returns the modalities of the embedding input that
// were counted before the request. Parameters: c is the request context. Returns: nil when
// nothing was counted.
func embeddingPromptTokensDetailsFromContext(c *gin.Context) *model.UsagePromptTokensDetails {
	raw, _ := c.Get(ctxkey.EmbeddingPromptTokensDetails)
	details, _ := raw.(*model.UsagePromptTokensDetails)
	return details
}

// geminiOutputImageCounts counts the images of an answer by their representation.
type geminiOutputImageCounts struct {
	Inline int
	File   int
}

// total returns the number of all images. It takes no parameters.
func (counts geminiOutputImageCounts) total() int { return counts.Inline + counts.File }

// isGeminiImageMimeType reports whether the MIME type should be treated as an image.
// Parameters: mimeType is the MIME type string from Gemini output.
// Returns: true when the MIME type is empty or starts with "image/".
func isGeminiImageMimeType(mimeType string) bool {
	return mimeType == "" || strings.HasPrefix(strings.ToLower(mimeType), "image/")
}

// hasOutputImages reports whether a part carries an inline image and an image file. Google
// sends at most one of them. It takes no parameters.
func (p *Part) hasOutputImages() (inline, file bool) {
	inline = p.InlineData != nil && p.InlineData.Data != "" && p.InlineData.MimeType != "" && isGeminiImageMimeType(p.InlineData.MimeType)
	file = p.FileData != nil && p.FileData.FileURI != "" && isGeminiImageMimeType(p.FileData.MimeType)
	return inline, file
}

// geminiPartImages returns the images of a part as URLs, an inline one first.
func geminiPartImages(part Part) []string {
	var urls []string
	inline, file := part.hasOutputImages()
	if inline {
		urls = append(urls, "data:"+part.InlineData.MimeType+";base64,"+part.InlineData.Data)
	}
	if file {
		urls = append(urls, part.FileData.FileURI)
	}
	return urls
}

// countGeminiImages counts the images that a Chat conversion shows. Parameters: response is
// the answer or event and stream selects the counting of the stream converter, which shows
// one image of a part. Returns: the counts.
func countGeminiImages(response *ChatResponse, stream bool) geminiOutputImageCounts {
	var counts geminiOutputImageCounts
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			inline, file := part.hasOutputImages()
			if part.FunctionCall != nil && !stream {
				continue
			}
			if inline {
				counts.Inline++
			}
			if file && !(stream && inline) {
				counts.File++
			}
		}
	}
	return counts
}

// geminiHasUnrepresentedMedia reports output media for which this gateway has
// no complete downstream representation. Gemini's IMAGE-token receipt is
// aggregate, not per candidate or per image. If any media part is dropped or
// ambiguous, excluding the entire IMAGE-token bucket after billing only the
// visible images could undercharge. Retain conservative token pricing instead.
func geminiHasUnrepresentedMedia(response *ChatResponse) bool {
	for _, candidate := range response.Candidates {
		for _, part := range candidate.Content.Parts {
			inline, file := part.hasOutputImages()
			if part.InlineData != nil && (!inline || part.FunctionCall != nil || part.FileData != nil) ||
				part.FileData != nil && (!file || part.FunctionCall != nil || part.FileData.MimeType == "") {
				return true
			}
		}
	}
	return false
}

// recordGeminiOutputImageCount adds count images to the ones that the request already has.
// Parameters: c is the request context and count the number of images.
func recordGeminiOutputImageCount(c *gin.Context, count int) {
	c.Set(ctxkey.OutputImageCount, c.GetInt(ctxkey.OutputImageCount)+count)
}

// geminiUsageMetadataToOpenAIUsage maps Gemini's authoritative usageMetadata into model.Usage.
// Parameters: meta is the Gemini usage metadata from a streaming or non-streaming response.
// Returns: an OpenAI-compatible usage snapshot, or nil when meta is nil.
func geminiUsageMetadataToOpenAIUsage(meta *UsageMetadata) *model.Usage {
	if meta == nil {
		return nil
	}

	usage := &model.Usage{
		PromptTokens:         meta.promptTokens(),
		CompletionTokens:     meta.CandidatesTokenCount + meta.ThoughtsTokenCount,
		TotalTokens:          meta.TotalTokenCount,
		CandidateImageTokens: geminiCandidateImageTokens(meta),
	}
	if meta.CachedContentTokenCount > 0 {
		usage.PromptTokensDetails = &model.UsagePromptTokensDetails{
			CachedTokens: meta.CachedContentTokenCount,
		}
	}
	if meta.ThoughtsTokenCount > 0 {
		usage.CompletionTokensDetails = &model.UsageCompletionTokensDetails{
			ReasoningTokens: meta.ThoughtsTokenCount,
		}
	}
	applyNativeGoogleAudioReceipt(usage, meta.PromptTokensDetails, meta.CacheTokensDetails)
	return usage
}

// geminiCandidateImageTokens extracts only provider-reported IMAGE output tokens.
// Parameters: meta is Gemini's usage receipt. Returns: a nonnegative count
// bounded by candidatesTokenCount, not an estimated count per image.
func geminiCandidateImageTokens(meta *UsageMetadata) int {
	if meta == nil || meta.CandidatesTokenCount <= 0 {
		return 0
	}
	count := 0
	for _, entry := range meta.CandidatesTokensDetails {
		if !strings.EqualFold(entry.Modality, "IMAGE") || entry.TokenCount <= 0 {
			continue
		}
		// Bound cumulative counts without overflow, even for malformed receipts.
		count += min(entry.TokenCount, meta.CandidatesTokenCount-count)
		if count == meta.CandidatesTokenCount {
			break
		}
	}
	return count
}
