package openai_compatible

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// TestNativeStreamCallsNumber verifies that the call pieces of every provider style merge
// by index into the same calls, with the identity in the first piece only.
func TestNativeStreamCallsNumber(t *testing.T) {
	piece := func(id string, index int, name, arguments string) model.Tool {
		tool := model.Tool{Id: id, Function: &model.Function{Name: name, Arguments: arguments}}
		if index >= 0 {
			tool.Index = &index
		}
		return tool
	}
	for name, events := range map[string][][]model.Tool{
		"empty_later_ids":     {{piece("a", -1, "one", "")}, {piece("", -1, "", "{1")}, {piece("", -1, "", "}")}, {piece("b", -1, "two", "")}, {piece("", -1, "", "{2}")}},
		"repeated_identity":   {{piece("a", -1, "one", "{1")}, {piece("a", -1, "one", "}")}, {piece("b", -1, "two", "{2")}, {piece("b", -1, "two", "}")}},
		"interleaved_indexes": {{piece("a", 0, "one", ""), piece("b", 1, "two", "")}, {piece("", 1, "", "{2")}, {piece("", 0, "", "{1}")}, {piece("", 1, "", "}")}},
		"interleaved_ids":     {{piece("a", 0, "one", "{1")}, {piece("b", 0, "two", "{2")}, {piece("a", 0, "one", "}")}, {piece("b", 0, "two", "}")}},
		"no_id":               {{piece("", 0, "one", "{1}")}, {piece("", 1, "two", "{2}")}},
	} {
		t.Run(name, func(t *testing.T) {
			var calls NativeStreamCalls
			require.False(t, calls.Seen())
			names, arguments, ids := map[int]string{}, map[int]string{}, map[int]string{}
			for _, event := range events {
				calls.Number(event)
				for _, got := range event {
					require.NotNil(t, got.Index)
					names[*got.Index] += got.Function.Name
					arguments[*got.Index] += got.Function.Arguments.(string)
					ids[*got.Index] += got.Id
				}
			}
			require.True(t, calls.Seen())
			require.Equal(t, map[int]string{0: "one", 1: "two"}, names)
			require.Equal(t, map[int]string{0: "{1}", 1: "{2}"}, arguments)
			require.NotEmpty(t, ids[0])
			require.NotEmpty(t, ids[1])
			require.NotEqual(t, ids[0], ids[1])
			if name != "no_id" {
				require.Equal(t, map[int]string{0: "a", 1: "b"}, ids)
			}
		})
	}
}
