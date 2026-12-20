package controller

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor/gemini"
	relaymodel "github.com/Laisky/one-api/relay/model"
)

// TestMCPArgumentPrecision checks all provider argument carriers, including
// native Google calls, before either schema validation or the MCP transport.
func TestMCPArgumentPrecision(t *testing.T) {
	const object = `{"count":1.5,"id":9007199254740993,"nested":[-9007199254740993,1234567890123456789]}`
	var native gemini.Part
	require.NoError(t, json.Unmarshal([]byte(`{"functionCall":{"name":"read","args":`+object+`}}`), &native))
	require.NotNil(t, native.FunctionCall)
	inputs := map[string]any{"string": object, "native": native.FunctionCall.Arguments}
	for label, wire := range map[string]string{
		"nested": `{"function":{"name":"read","arguments":` + object + `}}`,
		"flat":   `{"name":"read","arguments":` + object + `}`,
	} {
		var call relaymodel.Tool
		require.NoError(t, json.Unmarshal([]byte(wire), &call))
		require.NotNil(t, call.Function)
		inputs[label] = call.Function.Arguments
	}
	for label, raw := range inputs {
		t.Run(label, func(t *testing.T) {
			args, err := parseToolArguments(raw)
			require.NoError(t, err)
			require.Equal(t, 1.5, args["count"])
			wire, err := json.Marshal(args)
			require.NoError(t, err)
			// JSONEq would round both sides through float64.
			require.Equal(t, object, string(wire))
		})
	}
	for _, malformed := range []string{`{"id":42}{}`, `{"id":`, `[]`, `42`} {
		_, err := parseToolArguments(malformed)
		require.Error(t, err)
	}
}
