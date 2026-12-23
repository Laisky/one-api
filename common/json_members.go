package common

import (
	"bytes"
	"encoding/json"
	"iter"
	"unicode/utf8"
)

// JSONMember is one member of a JSON object. Name is unescaped.
type JSONMember struct {
	Name  []byte
	Value json.RawMessage
}

// JSONObject holds the members of a JSON object in wire order, repeated names included.
// Reading a few members through it costs one walk over the bytes and no allocation per
// member, unlike decoding into a map.
type JSONObject []JSONMember

// ParseJSONObject lists the members of an object. Parameters: buf receives them, so that a
// caller can keep them on its stack, and valid is valid JSON, whose bytes the values share.
// Returns: the members, and false when valid is empty or no object.
func ParseJSONObject(buf JSONObject, valid []byte) (JSONObject, bool) {
	i := skipJSONSpace(valid, 0)
	if i >= len(valid) || valid[i] != '{' {
		return nil, false
	}
	object := buf[:0]
	for i = skipJSONSpace(valid, i+1); valid[i] != '}'; {
		name := i
		i = jsonStringEnd(valid, i)
		member := JSONMember{Name: jsonMemberName(valid[name:i])}
		value := skipJSONSpace(valid, skipJSONSpace(valid, i)+1)
		i = skipJSONValue(valid, value)
		member.Value = valid[value:i:i]
		object = append(object, member)
		if i = skipJSONSpace(valid, i); valid[i] == ',' {
			i = skipJSONSpace(valid, i+1)
		}
	}
	return object, true
}

// jsonMemberName unquotes a member name the way encoding/json does. Parameters: raw is a
// complete string token of valid JSON. Returns: the name, which shares the bytes of raw
// unless they hold an escape sequence or invalid UTF-8.
func jsonMemberName(raw []byte) []byte {
	name := raw[1 : len(raw)-1]
	if bytes.IndexByte(name, '\\') < 0 && utf8.Valid(name) {
		return name
	}
	var decoded string
	if json.Unmarshal(raw, &decoded) != nil {
		return nil // not reached for valid JSON
	}
	return []byte(decoded)
}

// Get returns the value of a member, the last one of a repeated name, as decoding into a map
// does. Parameters: name is the exact name. It returns nil without such a member.
func (o JSONObject) Get(name string) json.RawMessage {
	for i := len(o) - 1; i >= 0; i-- {
		if string(o[i].Name) == name {
			return o[i].Value
		}
	}
	return nil
}

// Field returns the value of a member as decoding into a struct reads it, which ignores the
// case of the name. Parameters: name is the struct field's JSON name. It returns nil without
// such a member.
func (o JSONObject) Field(name string) json.RawMessage {
	for i := len(o) - 1; i >= 0; i-- {
		if bytes.EqualFold(o[i].Name, []byte(name)) {
			return o[i].Value
		}
	}
	return nil
}

// JSONElements walks the elements of an array. Parameters: valid is valid JSON, whose bytes
// the elements share. Anything but an array has no elements.
func JSONElements(valid []byte) iter.Seq2[int, json.RawMessage] {
	return func(yield func(int, json.RawMessage) bool) {
		i := skipJSONSpace(valid, 0)
		if i >= len(valid) || valid[i] != '[' {
			return
		}
		i = skipJSONSpace(valid, i+1)
		for index := 0; valid[i] != ']'; index++ {
			end := skipJSONValue(valid, i)
			if !yield(index, valid[i:end:end]) {
				return
			}
			if i = skipJSONSpace(valid, end); valid[i] == ',' {
				i = skipJSONSpace(valid, i+1)
			}
		}
	}
}
