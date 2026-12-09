package cohere

import (
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
)

// Cohere v2 Embed image input (verified 2026-11-24):
//   - https://docs.cohere.com/reference/embed
//   - https://docs.cohere.com/docs/multimodal-embeddings
//   - https://docs.cohere.com/docs/cohere-embed
//
// inputs is a list of at most 96 items, each {content:[parts]} with parts
// {type:"text",text} or {type:"image_url",image_url:{url}}, where url is a
// base64 data URI; every item yields one embedding that fuses its parts.

// embedInput is one Cohere v2 inputs item; its parts are embedded together.
type embedInput struct {
	Content []embedContent `json:"content"`
}

// embedContent is one text or image part of an inputs item.
type embedContent struct {
	Type     string         `json:"type"`
	Text     string         `json:"text,omitempty"`
	ImageURL *embedImageURL `json:"image_url,omitempty"`
}

// embedImageURL carries an image as a base64 data URI.
type embedImageURL struct {
	URL string `json:"url"`
}

// embedAcceptsImages reports whether the gateway sends image input to
// modelName. The catalog's declared input modalities are the single source of
// truth: Embed v4 and Embed 5 publish per-image-token tariffs, while Embed v3
// (one image per request through images, no published image tariff) is
// declared text-only. Parameters: modelName is the upstream model. It returns
// true when the catalog entry lists the image modality.
func embedAcceptsImages(modelName string) bool {
	cfg, ok := ModelRatios[modelName]
	return ok && cfg.Embedding != nil && slices.Contains(cfg.InputModalities, "image")
}

// embedInputs converts OpenAI embedding input to Cohere texts or inputs.
// Plain strings keep the texts field. When any element is not a string and
// the model accepts images, every element becomes one inputs item: a string or
// a typed text/image_url part is a one-part item, while a nested part list or
// a Cohere-native {content:[...]} object fuses its parts into one embedding.
// Parameters: modelName is the upstream model and input the request input.
// It returns texts or inputs, the image part count, or an error for token
// IDs, media sent to a text-only model, remote image URLs or unknown parts.
func embedInputs(modelName string, input any) ([]string, []embedInput, int, error) {
	var items []any
	switch value := input.(type) {
	case string:
		return []string{value}, nil, 0, nil
	case []string:
		return append([]string{}, value...), nil, 0, nil
	case []any:
		items = value
	case map[string]any:
		items = []any{value}
	default:
		return nil, nil, 0, errors.New("Cohere embeddings require a string, a string array or content parts")
	}
	texts := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			texts = nil
			break
		}
		texts = append(texts, text)
	}
	if texts != nil {
		return texts, nil, 0, nil
	}
	if !embedAcceptsImages(modelName) {
		return nil, nil, 0, errors.Errorf("%s accepts only text strings here, not token IDs or media", modelName)
	}
	inputs := make([]embedInput, 0, len(items))
	images := 0
	for _, item := range items {
		parts, err := embedInputParts(item)
		if err != nil {
			return nil, nil, 0, err
		}
		for _, part := range parts {
			if part.Type == "image_url" {
				images++
			}
		}
		inputs = append(inputs, embedInput{Content: parts})
	}
	return nil, inputs, images, nil
}

// embedInputParts converts one input element to the parts of one item.
// Parameters: item is the decoded element. It returns the parts or an error.
func embedInputParts(item any) ([]embedContent, error) {
	var raw []any
	switch value := item.(type) {
	case string:
		raw = []any{map[string]any{"type": "text", "text": value}}
	case []any:
		raw = value
	case map[string]any:
		if content, native := value["content"]; native && value["type"] == nil {
			list, ok := content.([]any)
			if !ok {
				return nil, errors.New("an input item's content must be a list of parts")
			}
			raw = list
		} else {
			raw = []any{value}
		}
	default:
		return nil, errors.New("token IDs are not supported; send strings or content parts")
	}
	if len(raw) == 0 {
		return nil, errors.New("an input item must contain at least one part")
	}
	parts := make([]embedContent, 0, len(raw))
	for _, element := range raw {
		part, err := embedPart(element)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	return parts, nil
}

// embedPart converts one {type:text|image_url} part. image_url accepts the
// documented object or a bare data URI string. Parameters: element is the
// decoded part. It returns the part or an error.
func embedPart(element any) (embedContent, error) {
	part, ok := element.(map[string]any)
	if !ok {
		return embedContent{}, errors.New("content parts must be objects")
	}
	switch kind, _ := part["type"].(string); kind {
	case "text":
		text, _ := part["text"].(string)
		if strings.TrimSpace(text) == "" {
			return embedContent{}, errors.New("text parts must not be empty")
		}
		return embedContent{Type: kind, Text: text}, nil
	case "image_url":
		url, _ := part["image_url"].(string)
		if object, ok := part["image_url"].(map[string]any); ok {
			url, _ = object["url"].(string)
		}
		if !strings.HasPrefix(strings.ToLower(url), "data:image/") || !strings.Contains(url, ";base64,") {
			return embedContent{}, errors.New("Cohere embeds images only from base64 data URIs (data:image/...;base64,...)")
		}
		return embedContent{Type: kind, ImageURL: &embedImageURL{URL: url}}, nil
	default:
		return embedContent{}, errors.New("supported content parts are text and image_url")
	}
}
