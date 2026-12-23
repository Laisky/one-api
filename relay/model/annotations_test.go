package model

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMessageAnnotationsTolerateOtherProviders proves a message keeps its URL citations
// in the documented shape, and that annotations of other kinds or shapes never make the
// message, whose tokens are paid for, unreadable.
func TestMessageAnnotationsTolerateOtherProviders(t *testing.T) {
	const citation = `{"type":"url_citation","url_citation":{"end_index":2,"start_index":0,"title":"T","url":"https://example.com"}}`
	for name, tc := range map[string]struct {
		annotations string
		kept        int
	}{
		"documented":     {`[` + citation + `]`, 1},
		"null":           {`null`, 0},
		"empty":          {`[]`, 0},
		"object":         {`{"a":1}`, 0},
		"text":           {`"none"`, 0},
		"other_kinds":    {`[{"type":"file","file":{"hash":"h"}},` + citation + `,7,null]`, 1},
		"other_shape":    {`[{"type":"url_citation","url":"https://example.com"}]`, 0},
		"broken_indexes": {`[{"type":"url_citation","url_citation":{"start_index":"0","url":"https://example.com"}}]`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			var message Message
			require.NoError(t, json.Unmarshal([]byte(`{"role":"assistant","content":"ok","annotations":`+tc.annotations+`}`), &message))
			require.Equal(t, "ok", message.StringContent())
			require.Len(t, message.Annotations, tc.kept)
			encoded, err := json.Marshal(message)
			require.NoError(t, err)
			if tc.kept == 0 {
				require.NotContains(t, string(encoded), "annotations")
				return
			}
			require.JSONEq(t, `{"role":"assistant","content":"ok","annotations":[`+citation+`]}`, string(encoded))
		})
	}
}
