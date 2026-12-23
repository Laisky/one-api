package validator

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

func TestValidateRerankRequest(t *testing.T) {
	t.Parallel()
	req := &model.RerankRequest{
		Model:     "cohere-rerank",
		Query:     "hello",
		Documents: []string{"doc"},
	}
	err := ValidateRerankRequest(req)
	require.NoError(t, err, "expected valid request")

	bad := &model.RerankRequest{Model: "cohere"}
	err = ValidateRerankRequest(bad)
	require.Error(t, err, "expected error for missing query")

	bad = &model.RerankRequest{Model: "cohere", Query: "hello"}
	err = ValidateRerankRequest(bad)
	require.Error(t, err, "expected error for missing documents")

	topN := 0
	bad = &model.RerankRequest{
		Model:     "cohere",
		Query:     "hello",
		Documents: []string{"doc"},
		TopN:      &topN,
	}
	err = ValidateRerankRequest(bad)
	require.Error(t, err, "expected error for invalid top_n")
}
