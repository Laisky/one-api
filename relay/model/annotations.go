package model

import (
	"encoding/json"

	"github.com/Laisky/errors/v2"
)

// AnnotationTypeURLCitation marks an annotation that names the web source of a text.
const AnnotationTypeURLCitation = "url_citation"

// Annotations lists the web sources a message cites, in the order of the text.
type Annotations []AnnotationItem

// AnnotationItem is one Chat Completions message annotation.
type AnnotationItem struct {
	Type        string      `json:"type" binding:"oneof=url_citation"`
	UrlCitation UrlCitation `json:"url_citation"`
}

// UrlCitation is a URL citation when using web search. Its indexes count the characters
// (Unicode code points) of the message content from 0.
type UrlCitation struct {
	// EndIndex is the position after the last character of the cited text.
	EndIndex int `json:"end_index"`
	// StartIndex is the position of the first character of the cited text.
	StartIndex int `json:"start_index"`
	// Title is the title of the web resource.
	Title string `json:"title"`
	// Url is the URL of the web resource.
	Url string `json:"url"`
	// Content is the excerpt of the web resource that OpenRouter adds to a citation.
	Content string `json:"content,omitempty"`
}

// NewURLCitation returns the annotation of the characters [start, end) of a message.
// Parameters: start and end are the span, url and title describe the source. Returns:
// the annotation.
func NewURLCitation(start, end int, url, title string) AnnotationItem {
	return AnnotationItem{Type: AnnotationTypeURLCitation, UrlCitation: UrlCitation{StartIndex: start, EndIndex: end, Url: url, Title: title}}
}

// UnmarshalJSON keeps the URL citations of a provider's annotation list and skips every
// other element. Providers add annotation kinds of their own, and none of them may make
// a paid answer unreadable. Parameters: data is the JSON value. Returns: an error only
// when data is not JSON.
func (a *Annotations) UnmarshalJSON(data []byte) error {
	*a = nil
	if !json.Valid(data) {
		return errors.New("annotations are not valid JSON")
	}
	var elements []json.RawMessage
	if json.Unmarshal(data, &elements) != nil {
		return nil // a value that is no list holds no citation
	}
	for _, element := range elements {
		var item AnnotationItem
		if json.Unmarshal(element, &item) == nil && item.Type == AnnotationTypeURLCitation && item.UrlCitation.Url != "" {
			*a = append(*a, item)
		}
	}
	return nil
}
