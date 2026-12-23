package meta

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
)

// selectBedrockChannel puts a Bedrock channel with an inference profile map into
// c the way the distributor does for one attempt.
func selectBedrockChannel(c *gin.Context, id int, profiles, mapping map[string]string) *model.Channel {
	channel := &model.Channel{Id: id, Type: channeltype.AwsClaude}
	if err := channel.SetInferenceProfileArnMap(profiles); err != nil {
		panic(err)
	}
	c.Set(ctxkey.Channel, channel.Type)
	c.Set(ctxkey.ChannelId, id)
	c.Set(ctxkey.ChannelModel, channel)
	c.Set(ctxkey.ModelMapping, mapping)
	return channel
}

// TestInferenceProfileFollowsTheAttempt checks that the administrator's inference
// profile is known as soon as the relay metadata is, before any request is
// converted, and that it always belongs to the current channel and mapped model.
func TestInferenceProfileFollowsTheAttempt(t *testing.T) {
	t.Parallel()
	const regional = "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.anthropic.claude-opus-5-6"
	const gov = "arn:aws-us-gov:bedrock:us-gov-west-1:123456789012:application-inference-profile/abc"
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/messages", nil)
	c.Set(ctxkey.RequestModel, "public-alias")
	profiles := map[string]string{"claude-opus-5-6": regional, "claude-sonnet-5": gov}
	selectBedrockChannel(c, 1, profiles, map[string]string{"public-alias": "claude-opus-5-6"})

	m := GetByContext(c)
	require.Equal(t, regional, m.InferenceProfile, "the key is the mapped model, as at invocation")

	// A handler that maps another model stores the metadata again.
	m.ActualModelName = "claude-sonnet-5"
	Set2Context(c, m)
	require.Equal(t, gov, m.InferenceProfile)
	m.ActualModelName = "claude-haiku-4-5"
	require.Empty(t, GetByContext(c).InferenceProfile, "an unmapped model must not keep the previous profile")

	// A retry moves to a channel without a profile map, then back to a mapped one.
	selectBedrockChannel(c, 2, nil, map[string]string{"public-alias": "claude-opus-5-6"})
	require.Empty(t, GetByContext(c).InferenceProfile)
	selectBedrockChannel(c, 1, profiles, map[string]string{"public-alias": "claude-opus-5-6"})
	require.Equal(t, regional, GetByContext(c).InferenceProfile)

	// Other providers have no inference profiles, whatever their record contains.
	selectBedrockChannel(c, 3, profiles, map[string]string{"public-alias": "claude-opus-5-6"}).Type = channeltype.Anthropic
	c.Set(ctxkey.Channel, channeltype.Anthropic)
	require.Empty(t, GetByContext(c).InferenceProfile)
}
