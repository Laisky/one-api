package middleware

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/ctxkey"
	"github.com/Laisky/one-api/common/errkind"
	"github.com/Laisky/one-api/model"
	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/relaymode"
)

// TestSelectLiveSessionChannelTriesEachOnce verifies that channels which already refused a
// call are never offered again, across priorities, and that running out of channels is
// an explicit configuration error. Parameters: t is the test handle.
func TestSelectLiveSessionChannelTriesEachOnce(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	createLiveTestChannel(t, db, 861, channeltype.OpenAI, liveTestModel, 300, "")
	createLiveTestChannel(t, db, 862, channeltype.OpenAI, liveTestModel, 300, "")
	createLiveTestChannel(t, db, 863, channeltype.OpenAI, liveTestModel, 100, "")
	createLiveTestChannel(t, db, 864, channeltype.OpenAI, "gpt-live-1", 300, "")

	c, _ := newLiveRequestContext(t, "/v1/live/sessions/live_1/accept", false, 808)
	c.Set(ctxkey.Group, "default")
	tried := map[int]bool{}
	var order []int
	for range 3 {
		require.NoError(t, SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, tried))
		id := c.GetInt(ctxkey.ChannelId)
		require.False(t, tried[id], "channel %d was offered twice", id)
		tried[id] = true
		order = append(order, id)
	}
	require.ElementsMatch(t, []int{861, 862}, order[:2], "the highest priority goes first")
	require.Equal(t, 863, order[2])
	err := SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, tried)
	require.Equal(t, errkind.Config, errkind.Of(err), "%v", err)

	c.Set(ctxkey.SpecificChannelId, 862)
	err = SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, tried)
	require.Equal(t, errkind.Config, errkind.Of(err), "a pinned channel is tried once: %v", err)
	require.NoError(t, SelectLiveSessionChannel(c, liveTestModel, relaymode.Live, nil))
	require.Equal(t, 862, c.GetInt(ctxkey.ChannelId))
}

// TestBindOwnedLiveSessionChannel verifies that a new session can be derived from an
// owned one only on the same channel, and only while the caller may still use it.
// Parameters: t is the test handle.
func TestBindOwnedLiveSessionChannel(t *testing.T) {
	db := setupLiveChannelTestDB(t)
	createLiveTestChannel(t, db, 871, channeltype.OpenAI, liveTestModel, 300, "")
	owned := createLiveTestChannel(t, db, 872, channeltype.OpenAI, liveTestModel, 100, "")
	channelUUID := uuid.NewString()
	require.NoError(t, db.Model(owned).Update("uuid", channelUUID).Error)
	bind := func(group, allowed, requestModel string, id int, identity string) (int, error) {
		c, _ := newLiveRequestContext(t, "/v1/live/sessions/live_1/fork", false, 809)
		c.Set(ctxkey.Group, group)
		if allowed != "" {
			c.Set(ctxkey.AvailableModels, allowed)
		}
		err := BindOwnedLiveSessionChannel(c, requestModel, id, identity)
		return c.GetInt(ctxkey.ChannelId), err
	}

	bound, err := bind("default", "", liveTestModel, owned.Id, channelUUID)
	require.NoError(t, err)
	require.Equal(t, owned.Id, bound, "the session's channel is used, not the preferred one")

	for name, tc := range map[string]struct {
		group, allowed, model string
		id                    int
		identity              string
		kind                  errkind.Kind
	}{
		"model outside the allow-list": {"default", "gpt-4o", liveTestModel, owned.Id, channelUUID, errkind.Forbidden},
		"group without the channel":    {"vip", "", liveTestModel, owned.Id, channelUUID, errkind.Config},
		"model removed":                {"default", "", "gpt-live-1", owned.Id, channelUUID, errkind.Config},
		"channel deleted":              {"default", "", liveTestModel, 999, channelUUID, errkind.Config},
		"id reused by another channel": {"default", "", liveTestModel, owned.Id, uuid.NewString(), errkind.Config},
	} {
		bound, err := bind(tc.group, tc.allowed, tc.model, tc.id, tc.identity)
		require.Equal(t, tc.kind, errkind.Of(err), "%s: %v", name, err)
		require.Zero(t, bound, name)
	}
	require.NoError(t, db.Model(owned).Update("status", model.ChannelStatusManuallyDisabled).Error)
	_, err = bind("default", "", liveTestModel, owned.Id, channelUUID)
	require.Equal(t, errkind.Config, errkind.Of(err), "a disabled channel starts nothing new: %v", err)
}
