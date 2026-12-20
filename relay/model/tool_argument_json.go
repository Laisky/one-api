package model

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/Laisky/errors/v2"
)

// ToolArgumentValue is a decode-only field for provider arguments. Value keeps
// the public string, object or scalar shape, including ordinary float64 values.
type ToolArgumentValue struct {
	Value any
}

// UnmarshalJSON reads one argument value supplied by encoding/json. It retains
// numbers that would change in a float64 round trip, including nested IDs.
func (a *ToolArgumentValue) UnmarshalJSON(data []byte) error {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return errors.Wrap(err, "decode tool arguments")
	}
	a.Value = compatibleArgumentNumbers(value)
	return nil
}

// compatibleArgumentNumbers walks a freshly decoded value in place. It returns
// legacy floats only where re-encoding preserves the supplied number.
func compatibleArgumentNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		if f, err := v.Float64(); err == nil && f > -(1<<53) && f < 1<<53 && strconv.FormatFloat(f, 'f', -1, 64) == v.String() {
			return f
		}
	case map[string]any:
		for k, item := range v {
			v[k] = compatibleArgumentNumbers(item)
		}
	case []any:
		for i, item := range v {
			v[i] = compatibleArgumentNumbers(item)
		}
	}
	return value
}
