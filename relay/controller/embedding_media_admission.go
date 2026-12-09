package controller

import (
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/meta"
	relaymodel "github.com/Laisky/one-api/relay/model"
	quotautil "github.com/Laisky/one-api/relay/quota"
	"github.com/Laisky/one-api/relay/relaymode"
)

// maxEmbeddingInputDepth bounds how deeply nested embedding input structures
// are inspected; deeper structures are reserved as unclassified media.
const maxEmbeddingInputDepth = 8

// embeddingInputSummary is the admission view of the parts of an embedding
// input that the plain text counter (top-level strings) does not see.
type embeddingInputSummary struct {
	// textTokens counts text nested in objects and token-ID inputs.
	textTokens int
	// media counts non-text items by modality.
	media relaymodel.EmbeddingMediaItems
	// modelName selects the tokenizer; countText false skips tokenizing
	// nested text when the provider measures the prompt itself.
	modelName string
	countText bool
}

// summarizeEmbeddingInput classifies every non-string item of an embedding
// input without fetching or decoding media. Top-level strings are skipped
// because getPromptTokens already counts them, keeping text-only admission
// unchanged. It accepts the OpenAI-compatible part shapes ({"type":"image_url"}
// and friends), Jina/DashScope/SiliconFlow keys ({"image":...}, {"video":...}),
// Gemini parts (inline_data/file_data by MIME type) and grouped content
// ("content"/"parts"/"inputs" lists). Token-ID arrays count one text token per
// ID. Unrecognized objects count as unclassified media. Parameters: input is
// the decoded request input, modelName selects the tokenizer, and countText
// false skips tokenizing nested text (the provider measures it). It returns
// the summary, or an error when the request carries more non-text items than
// MaxEmbeddingMediaItems.
func summarizeEmbeddingInput(input any, modelName string, countText bool) (embeddingInputSummary, error) {
	summary := embeddingInputSummary{modelName: modelName, countText: countText}
	switch value := input.(type) {
	case nil, string:
	case []any:
		for _, item := range value {
			if _, isText := item.(string); isText {
				continue
			}
			summary.walk(item, 1)
		}
	default:
		summary.walk(value, 1)
	}
	m := summary.media
	if m.Images+m.Audios+m.Videos+m.Documents+m.Unknown > quotautil.MaxEmbeddingMediaItems {
		return embeddingInputSummary{}, errors.Errorf("embedding input carries more than %d non-text items", quotautil.MaxEmbeddingMediaItems)
	}
	return summary, nil
}

// walk adds one input value to the summary. Parameters: value is a decoded
// JSON value and depth its nesting level; values deeper than
// maxEmbeddingInputDepth count as unclassified media. It returns nothing.
func (s *embeddingInputSummary) walk(value any, depth int) {
	if depth > maxEmbeddingInputDepth {
		s.media.Unknown++
		return
	}
	switch item := value.(type) {
	case nil, bool:
	case string:
		if s.countText {
			s.textTokens += openai.CountTokenText(item, s.modelName)
		}
	case []string:
		for _, text := range item {
			s.walk(text, depth+1)
		}
	case float64, int, int64:
		// One token ID of a pre-tokenized text input.
		s.textTokens++
	case []any:
		for _, element := range item {
			s.walk(element, depth+1)
		}
	case map[string]any:
		s.walkObject(item, depth)
	default:
		s.media.Unknown++
	}
}

// walkObject classifies one input object by its "type" discriminator or, for
// untyped objects, by its modality keys; an object with no recognized key is
// counted as unclassified media. Parameters: item is the object and depth its
// nesting level. It returns nothing.
func (s *embeddingInputSummary) walkObject(item map[string]any, depth int) {
	if kind, ok := item["type"].(string); ok {
		switch strings.ToLower(kind) {
		case "text", "input_text":
			if text, ok := item["text"].(string); ok {
				s.walk(text, depth+1)
			}
		case "image_url", "image", "image_base64", "input_image":
			s.media.Images++
		case "video_url", "video", "video_base64", "input_video":
			s.media.Videos++
		case "audio_url", "audio", "audio_base64", "input_audio":
			s.media.Audios++
		case "file", "file_url", "document", "document_url", "pdf", "input_file":
			s.media.Documents++
		default:
			s.media.Unknown++
		}
		return
	}
	recognized := false
	for key, value := range item {
		switch key {
		case "text", "content", "parts", "inputs":
			s.walk(value, depth+1)
		case "image", "image_url", "image_base64":
			s.media.Images++
		case "video", "video_url", "video_base64":
			s.media.Videos++
		case "audio", "audio_url", "audio_base64", "input_audio":
			s.media.Audios++
		case "pdf", "document", "document_url", "file", "file_url":
			s.media.Documents++
		case "inline_data", "inlineData", "file_data", "fileData":
			s.addMIMEItem(value)
		default:
			continue
		}
		recognized = true
	}
	if !recognized {
		s.media.Unknown++
	}
}

// addMIMEItem classifies a Gemini inline_data/file_data part by its MIME type;
// a missing or unrecognized type counts as unclassified media. Parameters:
// value is the part's payload object. It returns nothing.
func (s *embeddingInputSummary) addMIMEItem(value any) {
	part, _ := value.(map[string]any)
	mime, _ := part["mime_type"].(string)
	if mime == "" {
		mime, _ = part["mimeType"].(string)
	}
	mime = strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.HasPrefix(mime, "image/"):
		s.media.Images++
	case strings.HasPrefix(mime, "video/"):
		s.media.Videos++
	case strings.HasPrefix(mime, "audio/"):
		s.media.Audios++
	case strings.HasPrefix(mime, "application/"), strings.HasPrefix(mime, "text/"):
		s.media.Documents++
	default:
		s.media.Unknown++
	}
}

// storeEmbeddingInputMedia records the admitted request's non-text items for
// this attempt; nil or empty media clears a previous attempt's record.
// Parameters: c is the request context and media the items. It returns nothing.
func storeEmbeddingInputMedia(c *gin.Context, media *relaymodel.EmbeddingMediaItems) {
	if media.Empty() {
		c.Set(ctxkey.EmbeddingInputMedia, (*relaymodel.EmbeddingMediaItems)(nil))
		return
	}
	stored := *media
	c.Set(ctxkey.EmbeddingInputMedia, &stored)
}

// applyEmbeddingInputEvidence attaches the admitted request's non-text items
// to an embedding receipt, so settlement prices tokens the provider did not
// attribute to a modality at the highest applicable modality price.
// Parameters: c is the request context, m the relay metadata and usage the
// receipt (nil allowed). It changes nothing for other modes or text-only input.
func applyEmbeddingInputEvidence(c *gin.Context, m *meta.Meta, usage *relaymodel.Usage) {
	if c == nil || m == nil || usage == nil || m.Mode != relaymode.Embeddings {
		return
	}
	stored, _ := c.Get(ctxkey.EmbeddingInputMedia)
	media, _ := stored.(*relaymodel.EmbeddingMediaItems)
	if media.Empty() {
		return
	}
	attached := *media
	usage.EmbeddingMedia = &attached
}
