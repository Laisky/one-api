package controller

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/adaptor/openai"
	"github.com/Laisky/one-api/relay/channeltype"
	metalib "github.com/Laisky/one-api/relay/meta"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestResponseServiceTierPolicyMatrix checks raw Responses tier admission across
// models, model-ID spellings, channel types and raw service_tier encodings. Only
// OpenAI's own channel states a tier the caller omitted; OpenAI and Azure refuse
// a tier without a price; other providers receive the caller's bytes unchanged.
// Parameter t reports failures; nothing returns.
func TestResponseServiceTierPolicyMatrix(t *testing.T) {
	models := []struct {
		name string
		// native and azure list the priced tiers of each channel type.
		native, azure []string
	}{
		{"gpt-6.1-terra", []string{"priority", "flex"}, nil},
		// A non-canonical spelling has no catalog price, so only standard is sold.
		{" GPT-6.1-TERRA ", nil, nil},
		{"gpt-6-cyber", nil, nil},
		{"GPT-6-Cyber\t", nil, nil},
		{"gpt-6.2-astra", []string{"priority", "ultrafast"}, nil},
		{"gpt-6.3-astra", []string{"priority"}, nil},
		{"gpt-6.2-sol", []string{"priority", "ultrafast"}, nil},
		{"gpt-6-sol", []string{"priority", "flex"}, []string{"priority", "flex"}},
		{"gpt-6.1-sol", []string{"priority", "flex", "ultrafast"}, []string{"flex"}},
		{"gpt-5.6-cyber", nil, nil},
	}
	const unchanged = "unchanged"
	tiers := []struct {
		name, raw string // raw is the encoded service_tier; empty omits it
		tier      string // tier names a sold tier that needs a price
		native    string // native is the value stated to OpenAI
	}{
		{name: "omitted", native: `"default"`},
		{name: "standard", raw: `"default"`, native: `"default"`},
		{name: "padded_upper_standard", raw: `" DEFAULT "`, native: `"default"`},
		{name: "null", raw: `null`, native: `"default"`},
		{name: "empty", raw: `""`, native: `"default"`},
		{name: "fast", raw: `"fast"`, tier: "priority", native: `"fast"`},
		{name: "padded_priority", raw: `" Priority "`, tier: "priority", native: `"priority"`},
		{name: "flex", raw: `"flex"`, tier: "flex", native: `"flex"`},
		{name: "ultrafast", raw: `"ultrafast"`, tier: "ultrafast", native: `"ultrafast"`},
		{name: "scale", raw: `"scale"`, tier: "scale"},
		{name: "unknown", raw: `"turbo"`, tier: "turbo"},
	}
	for _, modelCase := range models {
		for channelName, channel := range map[string]int{"openai": channeltype.OpenAI, "azure": channeltype.Azure,
			"unset": 0, "openai_compatible": channeltype.OpenAICompatible, "groq": channeltype.Groq} {
			for _, tierCase := range tiers {
				name := channelName + "/" + modelCase.name + "/" + tierCase.name
				raw := `{"input":"hello"`
				if tierCase.raw != "" {
					raw += `,"service_tier":` + tierCase.raw
				}
				raw += `}`
				root := map[string]json.RawMessage{}
				require.NoError(t, json.Unmarshal([]byte(raw), &root))
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				info := &metalib.Meta{ChannelType: channel, APIType: channeltype.ToAPIType(channel), ActualModelName: modelCase.name,
					Mode: relaymode.ResponseAPI, StartTime: time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)}
				request := &openai.ResponseAPIRequest{}
				err := admitResponseServiceTier(c, info, request, []byte(raw))

				want := unchanged
				priced := modelCase.native
				switch channel {
				case channeltype.OpenAI:
					want = tierCase.native
				case channeltype.Azure:
					priced = modelCase.azure
					if tierCase.tier != "" {
						want = tierCase.native
					}
				}
				needsPrice := tierCase.tier != "" && (channel == channeltype.OpenAI || channel == channeltype.Azure)
				if needsPrice && !slices.Contains(priced, tierCase.tier) {
					require.ErrorContains(t, err, "no price for model "+modelCase.name, name)
					require.True(t, adaptor.IsUnbillableRequestControl(err), name)
					require.Empty(t, info.ServiceTier, name)
					continue
				}
				require.NoError(t, err, name)
				changed := false
				if request.ServiceTier != nil {
					changed, err = syncRootField(root, serviceTierRootKey, request.ServiceTier, true)
				}
				require.NoError(t, err, name)
				if want == unchanged {
					require.False(t, changed, name)
					require.Equal(t, tierCase.raw, string(root["service_tier"]), name)
					continue
				}
				require.Equal(t, tierCase.raw != want, changed, name)
				require.Equal(t, want, string(root["service_tier"]), name)
				require.Equal(t, strings.Trim(want, `"`), info.ServiceTier, name)
			}
		}
	}

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &metalib.Meta{ChannelType: channeltype.OpenAI, APIType: channeltype.ToAPIType(channeltype.OpenAI), ActualModelName: "gpt-6-sol", Mode: relaymode.ResponseAPI}
	err := admitResponseServiceTier(c, info, &openai.ResponseAPIRequest{}, []byte(`{"service_tier":123}`))
	require.ErrorContains(t, err, "decode service_tier")
	require.True(t, adaptor.IsUnbillableRequestControl(err))
}
