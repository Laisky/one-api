package anthropic

import (
	"bytes"
	"encoding/json"
	"io"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"
)

// PrepareRequestBody applies known-model compatibility and the processing policy
// of the selected platform at the final prepared HTTP boundary. Parameters: c
// carries the relay metadata and may be nil, name is the provider model and
// reader the prepared body. Returns: the reader to send, or a validation error.
func PrepareRequestBody(c *gin.Context, name string, reader io.Reader) (io.Reader, error) {
	return PreparePlatformRequestBody(c, requestProcessingPolicy(c), name, reader)
}

// PreparePlatformRequestBody is PrepareRequestBody for an explicit platform
// policy. Every model is checked for processing the platform cannot serve;
// models without a control policy keep their bytes unchanged, and no retry or
// second inference is introduced. The requested processing is remembered in c
// for reading the response receipt.
func PreparePlatformRequestBody(c *gin.Context, policy ProcessingPolicy, name string, reader io.Reader) (io.Reader, error) {
	name = CompatibilityModel(c, name)
	isStandard52 := IsClaude52(name)
	if !isStandard52 && !IsClaudeSonnet55(name) && !IsClaudeHaiku55(name) && !IsClaude56(name) {
		return policy.preparePreservingReader(c, name, reader)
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
	if raw, err = policy.PrepareBody(c, name, raw); err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, errors.Wrap(err, "validation failed: invalid Claude JSON")
	}
	if isStandard52 {
		if fields == nil {
			return nil, errors.New("validation failed: Claude request must be an object")
		}
		// Preserve opaque signed thinking and all extensions byte-for-byte.
		return bytes.NewReader(raw), nil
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
	body, err := encodeClaudeJSON(fields)
	if err != nil {
		return nil, err
	}
	return bytes.NewReader(body), nil
}

// preparePreservingReader applies the policy to a body that has no model control
// policy. A seekable reader is rewound to its starting offset and returned
// unchanged, so its identity and bytes are preserved; other readers, and a body
// the policy had to change, are replaced by an in-memory copy. Parameters: c
// receives the requested processing, name is the canonical model and reader the
// prepared body, which may be nil. Returns: the reader to forward, or a
// validation or read error.
func (p ProcessingPolicy) preparePreservingReader(c *gin.Context, name string, reader io.Reader) (io.Reader, error) {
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
	body, err := p.PrepareBody(c, name, raw)
	if err != nil {
		return nil, err
	}
	if !seekable || !bytes.Equal(body, raw) {
		return bytes.NewReader(body), nil
	}
	if _, err := seeker.Seek(start, io.SeekStart); err != nil {
		return nil, errors.Wrap(err, "rewind prepared Claude body")
	}
	return reader, nil
}
