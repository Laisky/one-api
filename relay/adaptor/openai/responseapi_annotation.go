package openai

import (
	"encoding/json"
	"unicode/utf8"

	"github.com/Laisky/one-api/relay/model"
)

// URLCitationAnnotation is the Responses API url_citation annotation of an output_text
// part. Unlike a Chat annotation it is flat. The API requires every member, also when it
// is zero or empty. The indexes count the characters of the part's text from 0, and the
// end index is the position after the last cited character.
type URLCitationAnnotation struct {
	Type       string `json:"type"`
	StartIndex int    `json:"start_index"`
	EndIndex   int    `json:"end_index"`
	URL        string `json:"url"`
	Title      string `json:"title"`
}

// ResponseURLCitations converts the web sources of a Chat message for one output_text
// part. Parameters: annotations are the message's sources, start is the position of the
// part's first character in the message and length the number of characters in the part.
// Returns: the annotations with offsets inside the part.
func ResponseURLCitations(annotations model.Annotations, start, length int) []any {
	converted := make([]any, 0, len(annotations))
	for _, annotation := range annotations {
		citation := annotation.UrlCitation
		first := min(max(citation.StartIndex-start, 0), length)
		converted = append(converted, URLCitationAnnotation{
			Type: model.AnnotationTypeURLCitation, URL: citation.Url, Title: citation.Title,
			StartIndex: first, EndIndex: min(max(citation.EndIndex-start, first), length),
		})
	}
	return converted
}

// chatAnnotations returns the web sources that a Responses answer cites, for the Chat
// message that joins the text of all its items. Other annotations, such as those of files,
// have no form in Chat. Parameters: output holds the items in the order of the message.
// Returns: the sources with offsets in the whole message, nil for none.
func chatAnnotations(output []OutputItem) model.Annotations {
	var annotations model.Annotations
	start := 0
	for position := range output {
		item := output[position]
		if item.Type != "message" {
			start += utf8.RuneCountInString(responseItemText(&item).content)
			continue
		}
		parts := item.Content
		for i := range parts {
			item.Content = parts[i : i+1]
			length := utf8.RuneCountInString(responseItemText(&item).content)
			for _, annotation := range parts[i].Annotations {
				var citation URLCitationAnnotation
				if encoded, err := json.Marshal(annotation); err != nil || json.Unmarshal(encoded, &citation) != nil {
					continue // an annotation of another kind
				}
				if citation.Type != model.AnnotationTypeURLCitation || citation.URL == "" {
					continue
				}
				first := min(max(citation.StartIndex, 0), length)
				last := min(max(citation.EndIndex, first), length)
				annotations = append(annotations, model.NewURLCitation(start+first, start+last, citation.URL, citation.Title))
			}
			start += length
		}
	}
	return annotations
}

// responseStreamAnnotations collects the finished items of a stream, for providers whose
// terminal event does not repeat the output.
type responseStreamAnnotations struct {
	finished []OutputItem
}

// observe keeps the item of a finished-item event. Parameters: eventType is the event's
// type and output the item it carries.
func (a *responseStreamAnnotations) observe(eventType string, output []OutputItem) {
	if eventType == "response.output_item.done" {
		a.finished = append(a.finished, output...)
	}
}

// final returns the sources of the whole answer. Clients join the lists of all deltas, so
// they are sent once, with the terminal event. Parameters: output is the output of that
// event. Returns: the sources, nil for none.
func (a *responseStreamAnnotations) final(output []OutputItem) model.Annotations {
	if len(output) == 0 {
		output = a.finished
	}
	return chatAnnotations(output)
}
