package vertexai

import (
	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/relay/adaptor/gemini"
	"github.com/Laisky/one-api/relay/model"
)

// configureToolHistory restores Vertex v1 function results for modelName in
// converted using source IDs. It returns a validation error for ambiguous history.
func configureToolHistory(converted *gemini.ChatRequest, source *model.GeneralOpenAIRequest, modelName string) error {
	if err := gemini.ConfigureVertexToolHistory(converted, source, modelName); err != nil {
		return errors.WithStack(err)
	}
	return nil
}
