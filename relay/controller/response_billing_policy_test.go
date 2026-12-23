package controller

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
)

// TestNativeResponseRootManifestCoversTypedProtocol requires protocol additions
// to receive an explicit billing/compatibility review before being forwarded.
func TestNativeResponseRootManifestCoversTypedProtocol(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeOf(openai.ResponseAPIRequest{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		key := strings.Split(field.Tag.Get("json"), ",")[0]
		if key == "" || key == "-" {
			continue
		}
		if nativeResponseRootDenied(key) {
			require.False(t, nativeResponseRootAllowed(key), "denied typed field %s must not be admitted", key)
			continue
		}
		require.True(t, nativeResponseRootAllowed(key), "review admission policy for typed field %s", key)
	}
}

// TestNativeResponseWireRequiresTypedPolicy prevents raw-only callers from
// accidentally obtaining an unvalidated upstream request body.
func TestNativeResponseWireRequiresTypedPolicy(t *testing.T) {
	t.Parallel()
	wire, _, _, err := normalizeResponseAPIRawBody([]byte(`{"tools":[{"type":"code_interpreter"}]}`), nil, channeltype.OpenAI)
	require.Error(t, err)
	require.Empty(t, wire)
}

// TestNativeResponseMaxTurnsReachesOnlyXAI checks that xAI's limit on the rounds of its own
// paid tools is forwarded to xAI and to nobody else.
func TestNativeResponseMaxTurnsReachesOnlyXAI(t *testing.T) {
	t.Parallel()
	for channelType, want := range map[int]bool{channeltype.XAI: true, channeltype.OpenAI: false, channeltype.Azure: false, channeltype.OpenRouter: false} {
		raw := []byte(`{"model":"m","input":"hi","max_turns":2}`)
		var request openai.ResponseAPIRequest
		require.NoError(t, json.Unmarshal(raw, &request))
		wire, _, _, err := normalizeResponseAPIRawBody(raw, &request, channelType)
		require.NoError(t, err)
		var root map[string]any
		require.NoError(t, json.Unmarshal(wire, &root))
		if want {
			require.EqualValues(t, 2, root["max_turns"])
		} else {
			require.NotContains(t, root, "max_turns", channelType)
		}
	}
}
