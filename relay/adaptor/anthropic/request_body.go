package anthropic

import (
	"bytes"
	"encoding/json"
	"io"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/adaptor"
)

// PrepareRequestBody applies known-model compatibility at the final prepared HTTP boundary.
// Every model is checked for fast mode, which no bundled Claude tariff prices; models without
// a control policy keep their bytes unchanged, and no retry or second inference is introduced.
func PrepareRequestBody(c *gin.Context, name string, reader io.Reader) (io.Reader, error) {
	name = CompatibilityModel(c, name)
	isStandard52 := IsClaude52(name)
	if !isStandard52 && !IsClaudeSonnet55(name) && !IsClaudeHaiku55(name) && !IsClaude56(name) {
		return validateSpeedPreservingReader(reader)
	}
	if reader == nil {
		return nil, errors.New("validation failed: missing Claude body")
	}
	raw, err := io.ReadAll(io.LimitReader(reader, maxClaudeHTTPPayload+1))
	if err != nil {
		return nil, errors.Wrap(err, "read prepared Claude body")
	}
	if len(raw) > maxClaudeHTTPPayload {
		return nil, errors.New("validation failed: Claude body exceeds gateway 32 MiB limit")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errors.Wrap(err, "validation failed: invalid Claude JSON")
	}
	if isStandard52 {
		if fields == nil {
			return nil, errors.New("validation failed: Claude request must be an object")
		}
		if speed, exists := fields["speed"]; exists {
			var value string
			if err := json.Unmarshal(speed, &value); err != nil || value != "standard" {
				return nil, adaptor.UnbillableRequestControl(errors.New("validation failed: Claude 5.2 only supports standard speed billing; fast mode is not supported"))
			}
		}
		// Preserve opaque signed thinking and all extensions byte-for-byte.
		return bytes.NewReader(raw), nil
	}
	if err := ValidateStandardSpeed(raw); err != nil {
		return nil, err
	}
	if err := NormalizeSonnet55Controls(name, fields); err != nil {
		return nil, err
	}
	if err := NormalizeHaiku55Controls(name, fields); err != nil {
		return nil, err
	}
	if err := NormalizeClaude56Controls(name, fields); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return nil, errors.Wrap(err, "encode prepared Claude body")
	}
	return bytes.NewReader(out.Bytes()), nil
}

// validateSpeedPreservingReader applies ValidateStandardSpeed to a body that
// has no model control policy. A seekable reader is rewound to its starting
// offset and returned unchanged, so its identity and bytes are preserved;
// other readers are replaced by an in-memory copy of the same bytes.
// Parameters: reader is the prepared body and may be nil. Returns: the reader
// to forward, or a validation or read error.
func validateSpeedPreservingReader(reader io.Reader) (io.Reader, error) {
	if reader == nil {
		return nil, nil
	}
	seeker, seekable := reader.(io.ReadSeeker)
	var start int64
	if seekable {
		offset, err := seeker.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, errors.Wrap(err, "locate prepared Claude body")
		}
		start = offset
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, errors.Wrap(err, "read prepared Claude body")
	}
	if err := ValidateStandardSpeed(raw); err != nil {
		return nil, err
	}
	if !seekable {
		return bytes.NewReader(raw), nil
	}
	if _, err := seeker.Seek(start, io.SeekStart); err != nil {
		return nil, errors.Wrap(err, "rewind prepared Claude body")
	}
	return reader, nil
}
