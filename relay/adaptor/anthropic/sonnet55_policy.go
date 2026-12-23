package anthropic

import (
	"encoding/json"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/meta"
)

// IsClaudeSonnet55 matches the published native ID, not third-party model namespaces.
func IsClaudeSonnet55(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "claude-sonnet-5-5")
}

// CompatibilityModel resolves a known Azure origin for an opaque deployment name.
// A mapped canonical model takes precedence; other providers never inherit an origin policy.
func CompatibilityModel(c *gin.Context, wireModel string) string {
	if _, known := ModelRatios[wireModel]; known || c == nil {
		return wireModel
	}
	value, exists := c.Get(ctxkey.Meta)
	if !exists {
		return wireModel
	}
	m, ok := value.(*meta.Meta)
	if !ok || m == nil || m.ChannelType != channeltype.Azure {
		return wireModel
	}
	if _, known := ModelRatios[m.OriginModelName]; known {
		return m.OriginModelName
	}
	return wireModel
}

// NormalizeSonnet55Controls validates and normalizes only the documented Sonnet 5.5 controls.
// It mutates top-level raw fields, never conversation content or unrelated extensions.
// Source: https://platform.claude.com/docs/en/models/sonnet-5-5/migration-guide (2026-09-28).
func NormalizeSonnet55Controls(name string, obj map[string]json.RawMessage) error {
	if !IsClaudeSonnet55(name) {
		return nil
	}
	return sonnet55Controls.normalize(obj)
}

// sonnet55Controls are the documented controls of Sonnet 5.5.
var sonnet55Controls = modelControls{
	label:         "Sonnet 5.5",
	modes:         map[string]string{"adaptive": "adaptive", "enabled": "adaptive", "between_tools": "between_tools", "disabled": "between_tools"},
	nullIsDefault: true,
	effort:        "high",
	steady:        "between_tools",
	steadyName:    "between_tools",
}
