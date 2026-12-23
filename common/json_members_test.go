package common

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestJSONObjectReadsLikeEncodingJSON proves that the members of an object, its lookups and
// the elements of an array are those that encoding/json decodes, for every spelling of names
// and whitespace.
func TestJSONObjectReadsLikeEncodingJSON(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{}`, ` { } `, `{"a":1}`, "\t{ \"a\" : [1, {\"b\":\"}\"}] ,\r\n\"b\":\"x\\\"]\", \"c\" : null }\n",
		`{"a":1,"A":2,"a":3}`, `{"` + jsonEscapedForTest("delta") + `":{"x":"\\"},"d\"q":true,"":-1.5e3}`, "{\"a\xff\":1,\"é\":\"\xff\"}",
	} {
		var want map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(body), &want))
		var buf [2]JSONMember
		object, ok := ParseJSONObject(buf[:0], []byte(body))
		require.True(t, ok, body)
		names := map[string]bool{}
		for _, member := range object {
			names[string(member.Name)] = true
		}
		require.Len(t, names, len(want), body)
		for name, value := range want {
			require.Equal(t, value, object.Get(name), "%s: %q", body, name)
		}
		require.Nil(t, object.Get("missing"))
		require.Nil(t, object.Field("missing"))
	}
	for _, body := range []string{``, ` `, `null`, `7`, `"{}"`, `[{}]`} {
		_, ok := ParseJSONObject(nil, []byte(body))
		require.False(t, ok, body)
	}

	object, _ := ParseJSONObject(nil, []byte(`{"text":1,"Text":2,"TE`+string(rune(0x17F))+`T":3}`))
	require.Equal(t, `1`, string(object.Get("text")))
	require.Equal(t, `2`, string(object.Field("text")), "a struct field takes the last spelling")
	require.Equal(t, `3`, string(object.Field("test")))

	for _, body := range []string{`[]`, ` [ ] `, `[1]`, "[ {\"a\":[2]} ,\n\"],\" , null,[[]] ]", `{"a":[1]}`, `null`, ``} {
		var want []json.RawMessage
		if body != "" && json.Unmarshal([]byte(body), &want) != nil {
			want = nil
		}
		var got []json.RawMessage
		for index, element := range JSONElements([]byte(body)) {
			require.Equal(t, len(got), index)
			got = append(got, element)
		}
		require.Len(t, got, len(want), body)
		for index := range want {
			require.Equal(t, string(want[index]), string(got[index]), body)
		}
	}
	for range JSONElements([]byte(`[1,2]`)) {
		break // a caller may stop early
	}
}
