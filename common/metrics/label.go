package metrics

import (
	"github.com/Laisky/one-api/common/utils"
)

// SanitizeLabelValue returns value with every run of invalid UTF-8 bytes
// replaced by U+FFFD so the result is safe to use as a Prometheus label value
// or as an OTLP string attribute.
//
// Why: request paths, model names, channel names and similar strings that end
// up as metric labels are caller-controlled and may carry raw bytes (for
// example GET /%c0 decodes to "/\xc0"). prometheus/client_golang panics in
// WithLabelValues on such values. OTLP exporters before v1.48.0 failed to
// marshal the whole batch because protobuf string fields must be valid UTF-8,
// and with cumulative metrics that failure repeated on every later export;
// v1.48.0 exports such values as bytes attributes instead, so sanitizing also
// keeps them ordinary string labels for every backend.
//
// Valid strings are returned unchanged without allocating.
func SanitizeLabelValue(value string) string {
	return utils.ToValidUTF8(value)
}
